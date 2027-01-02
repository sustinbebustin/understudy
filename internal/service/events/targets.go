package events

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/service/events/envelope"
)

// maxTargets is how many targets a rule may have
// (secrets-logs-events-alarms.md 4.5).
const maxTargets = 5

// bindTargets binds the target operations.
func (s *Service) bindTargets(b eventbridgeapi.Binder) {
	b.PutTargets(s.putTargets,
		registry.Partial{Note: "Lambda function, SQS queue and SNS topic targets in the rule's region, Step Functions state machine targets in the rule's account and region, and event bus targets in any served account and region; " +
			"RoleArn, RetryPolicy and DeadLetterConfig are stored, and the retry policy and dead-letter queue apply to deliveries; " +
			"an event bus or state machine target with a RoleArn is delivered as a session of that role, which under iam.enforce=enforce must trust events.amazonaws.com and be allowed events:PutEvents on the bus or states:StartExecution on the state machine, " +
			"and one events.amazonaws.com cannot assume is not retried and goes to the dead-letter queue with ERROR_CODE FAILED_TO_ASSUME_ROLE; the session name and the trust request's aws:SourceArn and aws:SourceAccount are inferred; " +
			"the RoleArn of a function, queue or topic target is not assumed, so under iam.enforce=enforce those deliveries and a bus or state machine target whose RoleArn names no IAM role (which AWS fails with FAILED_TO_ASSUME_ROLE) are decided for events.amazonaws.com against the target's policy; " +
			"PutTargets does not check that a state machine exists, and an event for one that does not is not retried and goes to the dead-letter queue with ERROR_CODE NO_RESOURCE, as does every event for a version or alias ARN, since understudy publishes neither; " +
			"a retry names the same execution, so one made after that execution ended goes to the dead-letter queue with ERROR_CODE ERROR_FROM_TARGET (Execution Already Exists) though the event's execution ran; " +
			"these and that a put without RoleArn is refused on a state machine target that has one are inferred (SFN-09 recorded none of them); " +
			"that the dead letter of a bus or state machine target is sent with aws:SourceAccount, the rule's account, is inferred from events.delivery.source-account-sqs; " +
			"a delivery the target refuses is not retried and goes to the dead-letter queue with ERROR_CODE NO_PERMISSIONS (events.delivery.denied-code), else is dropped; no topic policy is added (events.put-targets.sns-policy); " +
			"a target with HttpParameters, KinesisParameters, EcsParameters, BatchParameters, RunCommandParameters, RedshiftDataParameters, SageMakerPipelineParameters or AppSyncParameters, " +
			"fails its entry with NotImplemented; " +
			notePassRole + "; " +
			"a rule on another account's or region's bus answers NotImplemented"},
		namedRule(func(in *eventbridgeapi.PutTargetsInput) *string { return in.EventBusName },
			func(in *eventbridgeapi.PutTargetsInput) string { return in.Rule }))
	b.RemoveTargets(s.removeTargets, registry.Partial{Note: noteForeignBus},
		namedRule(func(in *eventbridgeapi.RemoveTargetsInput) *string { return in.EventBusName },
			func(in *eventbridgeapi.RemoveTargetsInput) string { return in.Rule }))
	b.ListTargetsByRule(s.listTargetsByRule, registry.Partial{Note: noteForeignBus},
		namedRule(func(in *eventbridgeapi.ListTargetsByRuleInput) *string { return in.EventBusName },
			func(in *eventbridgeapi.ListTargetsByRuleInput) string { return in.Rule }))
}

// putTargets adds targets to a rule of one of the caller's buses or
// replaces those with the same Id. A request-level problem (inputs,
// placeholders, a FIFO queue's message group, the dead-letter queue, the
// target limit) fails the whole request; a target understudy cannot deliver
// to, or with a member it does not model, fails its entry. Like the rule,
// the bus is looked up after the targets are checked.
func (s *Service) putTargets(_ context.Context, c *kernel.Call, in *eventbridgeapi.PutTargetsInput) (*eventbridgeapi.PutTargetsOutput, *awserr.Error) {
	bus, err := ownBusName(c.Scope(), in.EventBusName)
	if err != nil {
		return nil, err
	}
	scope := c.Scope()
	parsed := make([]Target, len(in.Targets))
	for i := range in.Targets {
		t, err := parseTarget(scope, &in.Targets[i])
		if err != nil {
			return nil, err
		}
		parsed[i] = t
	}
	failed := []eventbridgeapi.PutTargetsResultEntry{}
	accepted := make([]Target, 0, len(parsed))
	for i := range in.Targets {
		if message, refused := refusal(scope, &in.Targets[i]); refused {
			failed = append(failed, eventbridgeapi.PutTargetsResultEntry{
				TargetId: new(in.Targets[i].Id), ErrorCode: new(codeNotImplemented), ErrorMessage: new(message),
			})
			continue
		}
		accepted = append(accepted, parsed[i])
	}
	r := ruleRef{scope: scope, bus: bus, name: in.Rule}
	_, err = kernel.Write(c, s.cells, r.scope, func(st *State, now clock.Instant, tx *kernel.Tx) (struct{}, *awserr.Error) {
		if err := st.requireBus(r.bus); err != nil {
			return struct{}{}, err
		}
		prev, ok := st.rule(r.bus, r.name)
		if !ok {
			return struct{}{}, errRuleNotFound(r.name, r.bus)
		}
		targets, seq, err := merged(r.scope, prev.Targets, accepted, st.TargetSeq)
		if err != nil {
			return struct{}{}, err
		}
		rule := prev
		rule.Targets = targets
		if len(prev.Targets) == 0 && len(rule.Targets) > 0 {
			s.setSchedule(tx, r, &prev, &rule, now)
		}
		st.setRule(r.bus, rule)
		st.TargetSeq = seq
		st.used(c.Admitted())
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}
	return &eventbridgeapi.PutTargetsOutput{FailedEntryCount: int32(len(failed)), FailedEntries: failed}, nil //nolint:gosec // at most 100 targets, the model's limit
}

// merged is current, a rule's targets in scope, with accepted put: each
// replaces the target with its Id, keeping its Seq, or is added with the
// next number after seq. It returns the targets and the scope's last Seq,
// or the refusal of a target without the role it needs (withRole) or of
// more than maxTargets.
func merged(scope aws.Scope, current, accepted []Target, seq uint64) ([]Target, uint64, *awserr.Error) {
	targets := slices.Clone(current)
	for _, t := range accepted {
		i := slices.IndexFunc(targets, func(o Target) bool { return o.ID == t.ID })
		var replaced *Target
		if i >= 0 {
			replaced = &targets[i]
		}
		t, err := withRole(scope, t, replaced)
		if err != nil {
			return nil, 0, err
		}
		if replaced != nil {
			t.Seq = replaced.Seq
			targets[i] = t
			continue
		}
		seq++
		t.Seq = seq
		targets = append(targets, t)
	}
	if len(targets) > maxTargets {
		return nil, 0, errTooManyTargets()
	}
	return targets, seq, nil
}

// parseTarget checks a PutTargets entry for a rule in scope and returns it
// as stored: at most one input form, each well formed, a message group for a
// FIFO queue, no input form for an event bus, and a dead-letter queue
// deadLetterQueue accepts. Whether it has the RoleArn it needs can depend
// on the target it replaces (withRole).
func parseTarget(scope aws.Scope, t *eventbridgeapi.Target) (Target, *awserr.Error) {
	input, err := parseInput(t)
	if err != nil {
		return Target{}, err
	}
	out := Target{ID: t.Id, ARN: t.Arn, RoleARN: copyOf(t.RoleArn), Input: input}
	if p := t.SqsParameters; p != nil {
		out.SQS = &SQSParameters{MessageGroupID: copyOf(p.MessageGroupId)}
	}
	dt, _ := targetOf(scope, t.Arn)
	switch dt := dt.(type) {
	case queueTarget:
		if dt.fifo() && (out.SQS == nil || out.SQS.MessageGroupID == nil || *out.SQS.MessageGroupID == "") {
			return Target{}, errFIFONeedsGroup(t.Id)
		}
	case busTarget:
		if err := checkBusInput(scope, dt, t); err != nil {
			return Target{}, err
		}
	}
	if d := t.DeadLetterConfig; d != nil {
		if d.Arn != nil {
			if _, ok := deadLetterQueue(scope, *d.Arn); !ok {
				return Target{}, errInvalidParameter("DeadLetterConfig.Arn")
			}
		}
		out.DeadLetter = &DeadLetterConfig{ARN: copyOf(d.Arn)}
	}
	if p := t.RetryPolicy; p != nil {
		out.Retry = &RetryPolicy{MaximumRetryAttempts: copyOf(p.MaximumRetryAttempts), MaximumEventAgeInSeconds: copyOf(p.MaximumEventAgeInSeconds)}
	}
	return out, nil
}

// checkBusInput checks a PutTargets entry t whose ARN is the event bus dt,
// for a rule in scope: no bus target takes an input form. A bus of the
// rule's account, in any region, refuses the whole call (AWS-recorded,
// eventbridge-buses.md 6.2, EBB-08); another account's bus is refused with
// the PutTargets page's sentence (API_PutTargets; the refusal's text is
// unrecorded, eventbridge-buses.md 6.3, EBB-09).
func checkBusInput(scope aws.Scope, dt busTarget, t *eventbridgeapi.Target) *awserr.Error {
	switch {
	case t.Input == nil && t.InputPath == nil && t.InputTransformer == nil:
		return nil
	case dt.crossAccount(scope):
		return errCrossAccountInput()
	}
	return errBusTargetInput(t.Id)
}

// withRole is t, a target of a rule in scope, as stored in place of
// replaced, the rule's target with t's Id, if any. A state machine target
// needs a RoleArn (AWS-recorded, stepfunctions-api.md 10.1, SFN-09), and so
// does every event bus target: one of the rule's own account, in any
// region, as AWS refuses it (AWS-recorded, eventbridge-buses.md 6.2,
// EBB-08), and another account's (events.bus-target.cross-account-role:
// "EventBridge now requires all new cross account event bus targets to add
// IAM roles", eb-cross-account.html; the refusal's text is unrecorded, 6.3,
// EBB-09). For an event bus, a call without one keeps the role of the target
// it replaces when the Arn is the same ("a PutTargets call without a role on
// the same target (same Id and Arn) will not remove the role",
// API_PutTargets, which says so of a cross-account bus; for one of the
// rule's own account it is inferred). The page says it of no other target,
// so a state machine target is refused whatever it replaces, which is
// inferred: SFN-09 recorded a new target. So is that a missing rule is
// reported before a missing role: every recorded refusal named an existing
// rule. The fan-out delivers as the role (targetRole).
func withRole(scope aws.Scope, t Target, replaced *Target) (Target, *awserr.Error) {
	dt, ok := targetOf(scope, t.ARN)
	if !ok || !dt.needsRole() || t.RoleARN != nil {
		return t, nil
	}
	bus, isBus := dt.(busTarget)
	switch {
	case isBus && replaced != nil && replaced.ARN == t.ARN && replaced.RoleARN != nil:
		t.RoleARN = replaced.RoleARN
		return t, nil
	case isBus && bus.crossAccount(scope):
		return Target{}, errCrossAccountRole(t.ID)
	}
	return Target{}, errTargetRole(t.ARN)
}

// refusal is why understudy does not add a PutTargets entry, which fails
// the entry with NotImplemented: its ARN is not a target understudy
// delivers to from a rule in scope, or it sets a member understudy does
// not model. Storing it would make deliveries fail, or the member be
// ignored, silently.
func refusal(scope aws.Scope, t *eventbridgeapi.Target) (string, bool) {
	if _, ok := targetOf(scope, t.Arn); !ok {
		return msgUnsupportedTarget(scope, t.Arn), true
	}
	var unmodeled []string
	for _, m := range []struct {
		name string
		set  bool
	}{
		{"KinesisParameters", t.KinesisParameters != nil},
		{"RunCommandParameters", t.RunCommandParameters != nil},
		{"EcsParameters", t.EcsParameters != nil},
		{"BatchParameters", t.BatchParameters != nil},
		{"HttpParameters", t.HttpParameters != nil},
		{"RedshiftDataParameters", t.RedshiftDataParameters != nil},
		{"SageMakerPipelineParameters", t.SageMakerPipelineParameters != nil},
		{"AppSyncParameters", t.AppSyncParameters != nil},
	} {
		if m.set {
			unmodeled = append(unmodeled, m.name)
		}
	}
	if len(unmodeled) > 0 {
		return msgUnsupportedParameters(unmodeled), true
	}
	return "", false
}

// parseInput reads a target's input form: at most one of Input (JSON),
// InputPath (a supported path) and InputTransformer (compiled the way
// deliveries will compile it); none means the matched event.
func parseInput(t *eventbridgeapi.Target) (Input, *awserr.Error) {
	var forms []Input
	if t.Input != nil {
		if _, ok := envelope.ParseJSON(*t.Input); !ok {
			return nil, errInvalidParameter("Input")
		}
		forms = append(forms, ConstantInput{JSON: *t.Input})
	}
	if t.InputPath != nil {
		if _, err := envelope.ParsePath(*t.InputPath); err != nil {
			return nil, errInvalidParameter("InputPath")
		}
		forms = append(forms, PathInput{Path: *t.InputPath})
	}
	if tr := t.InputTransformer; tr != nil {
		_, err := envelope.NewTransformer(tr.InputPathsMap, tr.InputTemplate)
		if pe, ok := errors.AsType[*envelope.PlaceholderError](err); ok {
			return nil, errInvalidPlaceholder(t.Id, pe.Name)
		}
		if err != nil {
			return nil, errInvalidParameter("InputPathsMap")
		}
		forms = append(forms, TransformedInput{Variables: maps.Clone(tr.InputPathsMap), Template: tr.InputTemplate})
	}
	switch len(forms) {
	case 0:
		return MatchedEvent{}, nil
	case 1:
		return forms[0], nil
	}
	return nil, errInputsExclusive(t.Id)
}

// removeTargets removes the targets with the given Ids from a rule of one
// of the caller's buses. An Id the rule has no target for is ignored.
func (s *Service) removeTargets(_ context.Context, c *kernel.Call, in *eventbridgeapi.RemoveTargetsInput) (*eventbridgeapi.RemoveTargetsOutput, *awserr.Error) {
	bus, err := ownBusName(c.Scope(), in.EventBusName)
	if err != nil {
		return nil, err
	}
	r := ruleRef{scope: c.Scope(), bus: bus, name: in.Rule}
	_, err = kernel.Write(c, s.cells, r.scope, func(st *State, _ clock.Instant, tx *kernel.Tx) (struct{}, *awserr.Error) {
		if err := st.requireBus(r.bus); err != nil {
			return struct{}{}, err
		}
		rule, ok := st.rule(r.bus, r.name)
		if !ok {
			return struct{}{}, errRuleNotFound(r.name, r.bus)
		}
		kept := slices.DeleteFunc(slices.Clone(rule.Targets), func(t Target) bool { return slices.Contains(in.Ids, t.ID) })
		if len(kept) == len(rule.Targets) {
			tx.Unchanged()
			return struct{}{}, nil
		}
		rule.Targets = kept
		st.setRule(r.bus, rule)
		st.used(c.Admitted())
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}
	return &eventbridgeapi.RemoveTargetsOutput{FailedEntries: []eventbridgeapi.RemoveTargetsResultEntry{}}, nil
}

// listTargetsByRule lists the targets of a rule of one of the caller's
// buses in creation order, each as PutTargets sent it.
func (s *Service) listTargetsByRule(_ context.Context, c *kernel.Call, in *eventbridgeapi.ListTargetsByRuleInput) (*eventbridgeapi.ListTargetsByRuleOutput, *awserr.Error) {
	bus, err := ownBusName(c.Scope(), in.EventBusName)
	if err != nil {
		return nil, err
	}
	r := ruleRef{scope: c.Scope(), bus: bus, name: in.Rule}
	var rule Rule
	var ok bool
	if err := s.readBus(r.scope, r.bus, func(st *State) { rule, ok = st.rule(r.bus, r.name) }); err != nil {
		return nil, err
	}
	if !ok {
		return nil, errRuleNotFound(r.name, r.bus)
	}
	stored, next, err := page(listingTargets, slices.Clone(rule.Targets), creationKey, in.NextToken, in.Limit)
	if err != nil {
		return nil, err
	}
	out := make([]eventbridgeapi.Target, len(stored))
	for i := range stored {
		out[i] = stored[i].api()
	}
	return &eventbridgeapi.ListTargetsByRuleOutput{Targets: out, NextToken: next}, nil
}

// creationKey orders targets by creation, which Seq records and a
// replacement keeps, and which a deletion leaves alone. It is fixed-width
// so the keys sort as the numbers do.
func creationKey(t Target) string {
	return fmt.Sprintf("%020d", t.Seq)
}

// api returns the target as PutTargets sent it.
func (t *Target) api() eventbridgeapi.Target {
	out := eventbridgeapi.Target{Id: t.ID, Arn: t.ARN, RoleArn: copyOf(t.RoleARN)}
	switch in := t.Input.(type) {
	case MatchedEvent:
	case ConstantInput:
		out.Input = new(in.JSON)
	case PathInput:
		out.InputPath = new(in.Path)
	case TransformedInput:
		out.InputTransformer = &eventbridgeapi.InputTransformer{InputPathsMap: maps.Clone(in.Variables), InputTemplate: in.Template}
	}
	if t.SQS != nil {
		out.SqsParameters = &eventbridgeapi.SqsParameters{MessageGroupId: copyOf(t.SQS.MessageGroupID)}
	}
	if t.DeadLetter != nil {
		out.DeadLetterConfig = &eventbridgeapi.DeadLetterConfig{Arn: copyOf(t.DeadLetter.ARN)}
	}
	if t.Retry != nil {
		out.RetryPolicy = &eventbridgeapi.RetryPolicy{MaximumRetryAttempts: copyOf(t.Retry.MaximumRetryAttempts), MaximumEventAgeInSeconds: copyOf(t.Retry.MaximumEventAgeInSeconds)}
	}
	return out
}
