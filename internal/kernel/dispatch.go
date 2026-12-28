package kernel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
	"time"

	"github.com/sustinbebustin/understudy/internal/access"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// Decoded is what the edge hands the kernel. The kernel is the only caller
// of journal.Begin, journal.End and the access recorder, so a rejected
// decode and a 501 are journaled by the same code as a handled call.
//
//sumtype:decl
type Decoded interface{ isDecoded() }

// Ok is a decoded input: a *In from Kernel.NewInput for a typed operation,
// a RawExchange for a raw HTTP operation. Wire carries the client's
// original request to a BindRaw handler; nil means Synthesized. In is nil
// only for an unbound operation, which Dispatch answers with 501 before it
// reads the input.
type Ok struct {
	In   any
	Wire Wire
}

// Rejected is a request the edge refused before the handler: a body that
// does not decode, an operation the service does not model. Partial is
// the *In the codec was binding when it refused, holding the members it
// bound before the one it refused, in the input's member order; nil when
// decoding never began. Only WithRefusalHeaders reads it: it is never
// validated or handled.
type Rejected struct {
	Err     *awserr.Error
	Partial any
}

// Unauthenticated is a request the edge refused at authentication:
// credentials that cannot be read or do not verify, or a body the
// signature could not be checked against. It is journaled like
// Rejected, but no IAM action is recorded for it, since on AWS such a call
// never reaches authorization.
type Unauthenticated struct{ Err *awserr.Error }

func (Ok) isDecoded()              {}
func (Rejected) isDecoded()        {}
func (Unauthenticated) isDecoded() {}

// Result is what the pipeline returns to the edge or to Invoke.
//
//sumtype:decl
type Result interface{ isResult() }

// Output is a handler's output, the HTTP status to send it with, and the
// response headers the handler set with Call.SetSuccessHeader. The edge
// writes Headers beside the codec's answer, replacing a header of the same
// name; only a successful call has an Output, so a failure never sends
// them.
type Output struct {
	Out    any
	Status int
	// Headers are the handler's success headers; nil when it set none.
	Headers http.Header
}

// Failure is the error the call answers with.
type Failure struct{ Err *awserr.Error }

// StatusOKFailure is S3's 200-with-error answer (CompleteMultipartUpload,
// CopyObject, UploadPartCopy): the codec renders Err with status 200. Only
// a StatusOKError fault rule produces it.
type StatusOKFailure struct{ Err *awserr.Error }

func (Output) isResult()          {}
func (Failure) isResult()         {}
func (StatusOKFailure) isResult() {}

// DecodedError is a Dispatch that cannot run the pipeline: no decoded
// input, or an input for an operation the service does not model.
type DecodedError struct {
	Op     ref.OperationID
	Reason string
}

func (e *DecodedError) Error() string {
	return fmt.Sprintf("kernel.Dispatch of %s: %s", e.Op, e.Reason)
}

// PanicError is service code that panicked during a call: a validator,
// check, resource resolver or the Authorizer (steps 7 and 8) or the handler
// (step 9). The stack goes to the journal and the log, never to the client.
type PanicError struct {
	Op    string
	Value any
	// Stack is the panicking goroutine's stack.
	Stack string
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("the %s call panicked: %v", e.Op, e.Value)
}

// Dispatch runs pipeline steps 6 to 12 of ARCHITECTURE.md 4 for c: journal
// begin; for a modeled, bound operation the generated and typed
// validators, authorization, request-phase faults, the handler,
// after-commit faults; the access record; journal end. An unknown
// operation, an unbound one (501) and a rejected decode end after step 6,
// journaled and access-recorded like any other call; an unauthenticated
// request ends there too, journaled but not access-recorded.
func (k *Kernel) Dispatch(ctx context.Context, c *Call, d Decoded) Result {
	bnd, _ := k.bindings.lookup(c.op)
	k.begin(ctx, c, d, bnd)
	used := secondariesBefore(bnd)
	res, inj := k.pipeline(ctx, c, d, bnd, &used)
	if _, unauthenticated := d.(Unauthenticated); inj == nil && !unauthenticated {
		k.recordAccess(ctx, c, bnd, res, used)
	}
	k.end(ctx, c, res, inj)
	return res
}

// pipeline runs steps 7 to 10, setting *used to what the binding says
// about the secondary IAM actions a valid input used (WithActions). Step 8
// authorizes the call before the request-phase fault rules
// (iam-enforcement-surfaces.md 12.1), so a denied call reaches neither
// them nor the handler, and ends as a Failure, not an injected fault. A
// panic anywhere in them, in the bound validators, checks, resolvers and
// the Authorizer as much as in the handler, becomes Internal carrying the
// stack, so steps 11 and 12 still record the call and the client gets 500
// InternalFailure.
func (k *Kernel) pipeline(ctx context.Context, c *Call, d Decoded, bnd *binding, used *secondaries) (res Result, inj *fault.Injection) {
	defer func() {
		if v := recover(); v != nil {
			res, inj = Failure{Err: awserr.Internalf(&PanicError{Op: c.label, Value: v, Stack: string(debug.Stack())})}, nil
		}
	}()
	var in Ok
	switch d := d.(type) {
	case Rejected:
		return Failure{Err: refusal(bnd, c, d.Partial, d.Err)}, nil
	case Unauthenticated:
		return Failure(d), nil
	case Ok:
		in = d
	case nil:
		return Failure{Err: awserr.Internalf(&DecodedError{Op: c.opID, Reason: "no decoded input"})}, nil
	}
	switch {
	case c.op == nil:
		return Failure{Err: awserr.Internalf(&DecodedError{Op: c.opID, Reason: "an input for an operation the service does not model; the edge rejects such requests"})}, nil
	case bnd == nil:
		return Failure{Err: NotImplemented(c.op)}, nil
	}
	if err := bnd.validate(in.In); err != nil {
		return Failure{Err: refusal(bnd, c, in.In, err)}, nil
	}
	c.Touch(bnd.resources(c, in.In)...)
	scoped, resolved := bnd.scoping(c, in.In)
	c.scoped = scoped
	c.Touch(resolved...)
	*used = bnd.secondaries(c, in.In)
	c.keys = bnd.conditionKeys(c, in.In)
	c.actionKeys = bnd.actionConditionKeys(c, in.In)
	c.denialResource = bnd.denialResourceOf(c, in.In)
	c.chosenPrimary = bnd.primaryOf(c, in.In)
	if err := k.resolveFirst(ctx, c, bnd, in.In); err != nil {
		return Failure{Err: refusal(bnd, c, in.In, err)}, nil
	}
	if err := k.authorize(ctx, c, bnd, *used, c.keys); err != nil {
		return Failure{Err: refusal(bnd, c, in.In, err)}, nil
	}
	items := bnd.items(in.In)
	if res, inj, stop := k.before(ctx, c, items); stop {
		return res, inj
	}
	out, err := k.handle(ctx, c, bnd, in)
	if err != nil {
		return Failure{Err: err}, nil
	}
	// An AuthorizedAfterResolve call that neither wrote nor invoked is asked
	// now, and a denial replaces its output.
	if err := c.authorizeDeferred(); err != nil {
		k.discard(ctx, c, out)
		return Failure{Err: refusal(bnd, c, in.In, err)}, nil
	}
	if res, inj, hit := k.after(ctx, c, items); hit {
		k.discard(ctx, c, out)
		return res, inj
	}
	if k.strict {
		if err := checkStrict(c.op, out); err != nil {
			k.discard(ctx, c, out)
			return Failure{Err: err}, nil
		}
	}
	status := c.op.SuccessCode
	if status == 0 {
		status = http.StatusOK
	}
	return Output{Out: out, Status: status, Headers: c.successHeaders()}, nil
}

// before runs the request-phase fault rules (step 8) on a call whose input
// carries items transaction items (WithItemCount). It reports stop when a
// rule answers the call; a latency rule holds the call for its wall time
// and lets the rules after it decide. Evaluate decides every rule at once,
// so the call's Target.OnLatency is signalled, before the first hold, only
// once the call has drawn all its fault hits. A hold the client left, or
// one that ended on an internal call its caller withdrew meanwhile
// (Target.Withdrawn), stops the call there: time passed during the hold, so
// what the caller checked before the call may no longer be true.
func (k *Kernel) before(ctx context.Context, c *Call, items int) (Result, *fault.Injection, bool) {
	if k.faults == nil {
		return nil, nil, false
	}
	decision := k.faults.Evaluate(fault.BeforeHandler, k.matchInput(c, items))
	for {
		switch d := decision.(type) {
		case fault.Fail:
			k.journalFault(ctx, c, d.Injection)
			return Failure{Err: d.Err}, &d.Injection, true
		case fault.Delay:
			k.journalFault(ctx, c, d.Injection)
			if signal := c.onLatency; signal != nil {
				c.onLatency = nil
				signal()
			}
			err := k.wallDelay(ctx, d.Wall)
			if err == nil && c.withdrawn != nil && c.withdrawn() {
				err = withdrawal()
			}
			if err != nil {
				k.journalSpent(ctx, c, d.Then)
				return Failure{Err: err}, nil, true
			}
			decision = d.Then
		case fault.None, fault.FailAfterCommit, fault.FailStatusOK, fault.Drop, fault.RespondHTTP, fault.TimeOutHTTP, nil:
			return nil, nil, false
		}
	}
}

// withdrawal is the answer of an internal call whose caller withdrew it
// (Target.Withdrawn), when a latency hold ended or at a Write:
// RequestAborted, as for a client that left, in words the journal reader
// can tell from that.
func withdrawal() *awserr.Error {
	err := awserr.RequestAborted()
	err.Message = "The caller withdrew the call before it took effect."
	return err
}

// journalSpent journals the hits of decision, the rules after a latency
// hold the client left or the caller withdrew the call during: Evaluate
// decided them with the latency rule, so their budgets are spent although
// they never answer the call.
func (k *Kernel) journalSpent(ctx context.Context, c *Call, decision fault.Decision) {
	for {
		switch d := decision.(type) {
		case fault.Fail:
			k.journalFault(ctx, c, d.Injection)
			return
		case fault.Delay:
			k.journalFault(ctx, c, d.Injection)
			decision = d.Then
		case fault.None, fault.FailAfterCommit, fault.FailStatusOK, fault.Drop, fault.RespondHTTP, fault.TimeOutHTTP, nil:
			return
		}
	}
}

// after runs the after-commit fault rules (step 10) on a call whose handler
// succeeded.
func (k *Kernel) after(ctx context.Context, c *Call, items int) (Result, *fault.Injection, bool) {
	if k.faults == nil {
		return nil, nil, false
	}
	switch d := k.faults.Evaluate(fault.AfterHandler, k.matchInput(c, items)).(type) {
	case fault.FailAfterCommit:
		k.journalFault(ctx, c, d.Injection)
		return Failure{Err: d.Err}, &d.Injection, true
	case fault.FailStatusOK:
		k.journalFault(ctx, c, d.Injection)
		return StatusOKFailure{Err: d.Err}, &d.Injection, true
	case fault.None, fault.Fail, fault.Delay, fault.Drop, fault.RespondHTTP, fault.TimeOutHTTP, nil:
	}
	return nil, nil, false
}

// handle runs the handler (step 9); pipeline recovers its panics.
func (k *Kernel) handle(ctx context.Context, c *Call, bnd *binding, in Ok) (any, *awserr.Error) {
	w := in.Wire
	if w == nil {
		w = Synthesized{}
	}
	return bnd.run(ctx, c, in.In, w)
}

// wallDelay holds the call for d of wall time, which a frozen clock cannot
// stretch; it answers RequestAborted when the client leaves first.
func (k *Kernel) wallDelay(ctx context.Context, d time.Duration) *awserr.Error {
	<-k.clock.Until(ctx, k.clock.WallDeadline(k.clock.Wall().Add(d)))
	if ctx.Err() != nil {
		return awserr.RequestAborted()
	}
	return nil
}

func (k *Kernel) matchInput(c *Call, items int) fault.MatchInput {
	return fault.MatchInput{Service: c.opID.Service, Op: c.opID, Touched: c.Touched(), Scope: c.scope, Origin: c.origin, Items: items}
}

// begin opens the call's journal event (step 6).
func (k *Kernel) begin(ctx context.Context, c *Call, d Decoded, bnd *binding) {
	call := journal.APICall{
		Op:          c.opID,
		RequestID:   c.id,
		Origin:      c.origin,
		Principal:   identity.Render(c.principal),
		Mode:        modeName(c.mode),
		TraceHeader: c.trace,
		Input:       k.redacted(ctx, c, d, bnd),
	}
	id, err := k.journal.Begin(journal.Event{Cause: c.cause, Links: c.links, At: c.admitted, Scope: c.scope, Detail: call})
	if err != nil {
		k.log.LogAttrs(ctx, slog.LevelWarn, "journal refused a call; it runs unrecorded",
			slog.String("op", c.label), slog.String("request_id", string(c.id)), slog.String("error", err.Error()))
		return
	}
	c.event = id
	if c.cause.Trace == 0 && c.cause.Parent == 0 {
		c.cause.Trace = id
	}
	if u, ok := c.link.(Unminted); ok {
		c.Record(ctx, u.Scope, u.advisory())
	}
}

// redacted renders the input for the journal through the generated Redact.
func (k *Kernel) redacted(ctx context.Context, c *Call, d Decoded, bnd *binding) journal.Redacted {
	in, ok := d.(Ok)
	if !ok || bnd == nil || in.In == nil {
		return journal.Redacted{}
	}
	data, err := bnd.redact(in.In)
	if err == nil {
		var r journal.Redacted
		if r, err = journal.NewRedacted(data); err == nil {
			return r
		}
	}
	k.log.LogAttrs(ctx, slog.LevelWarn, "input not journaled",
		slog.String("op", c.label), slog.String("request_id", string(c.id)), slog.String("error", err.Error()))
	return journal.Redacted{}
}

// end records the call's outcome (step 12) and logs the cause of an
// Internal error, which the client never sees.
func (k *Kernel) end(ctx context.Context, c *Call, res Result, inj *fault.Injection) {
	var outcome journal.Outcome
	switch r := res.(type) {
	case Output:
		outcome = journal.OK{}
	case Failure:
		outcome = k.failed(ctx, c, r.Err, inj)
	case StatusOKFailure:
		outcome = k.failed(ctx, c, r.Err, inj)
	}
	if c.event == 0 || outcome == nil {
		return
	}
	if err := k.journal.End(c.event, outcome, c.elapsed(), c.Touched()...); err != nil {
		k.log.LogAttrs(ctx, slog.LevelWarn, "journal refused a call's outcome",
			slog.String("op", c.label), slog.String("request_id", string(c.id)), slog.String("error", err.Error()))
	}
}

func (k *Kernel) failed(ctx context.Context, c *Call, e *awserr.Error, inj *fault.Injection) journal.Outcome {
	id := journal.ErrorIdentity{Shape: string(e.ID.Shape)}
	if inj != nil {
		return journal.Injected{Rule: inj.Rule, Identity: id}
	}
	failed := journal.Failed{Identity: id, Status: e.ID.Status, Message: e.Message}
	if in, ok := e.Origin.(awserr.Internal); ok {
		cause := internalCause(in)
		k.log.LogAttrs(ctx, slog.LevelError, "internal failure",
			slog.String("op", c.label), slog.String("request_id", string(c.id)), slog.String("cause", cause))
		failed.Message += " Cause: " + cause
	}
	return failed
}

// internalCause renders the cause of an Internal error for the journal and
// the log, with the stack of a panic; the client only ever sees the generic
// message.
func internalCause(in awserr.Internal) string {
	if in.Cause == nil {
		return "unknown; the Internal error carries no cause"
	}
	cause := in.Cause.Error()
	if p, ok := errors.AsType[*PanicError](in.Cause); ok {
		cause += "\n" + p.Stack
	}
	return cause
}

func (k *Kernel) journalFault(ctx context.Context, c *Call, inj fault.Injection) {
	_, err := k.journal.Append(journal.Event{
		Cause:  ref.Cause{Parent: c.event, Trace: c.cause.Trace},
		At:     c.admitted,
		Scope:  c.scope,
		Detail: journal.FaultInjected{Rule: inj.Rule, Hit: inj.Hit, Of: inj.Of},
	})
	if err != nil {
		k.log.LogAttrs(ctx, slog.LevelWarn, "journal refused a fault hit",
			slog.String("rule", string(inj.Rule)), slog.String("error", err.Error()))
	}
}

// recordAccess records the pairs the call needed (step 11): the actions
// recordedActions selects from the operation's list and what its binding
// declared, each paired as step 8 pairs it (pairsOf, with the binding's
// WithResourcesFor scoping, over the resources touched when step 8 or the
// deferred authorization formed its pairs: pairingResources), then each
// pair the handler asked about through Authorize. An AuthorizedInHandler
// binding's primary action, which step 8 never asks, is recorded only
// through the handler's Authorize, never on "*". It records nothing for an
// anonymous caller, a service acting on its own behalf (AsPlatform), which
// no policy grants, or a call with no pair, such as an internal operation
// that declares no action. Each execution role the handler asked about
// through AuthorizeAs is recorded apart (recordRoleAsks), whoever the
// caller. Dispatch skips it for an injected fault and for an
// Unauthenticated request. bnd is nil for an unbound operation.
func (k *Kernel) recordAccess(ctx context.Context, c *Call, bnd *binding, res Result, used secondaries) {
	if k.access == nil || c.op == nil {
		return
	}
	var outcome access.Outcome = access.Succeeded{}
	switch r := res.(type) {
	case Failure:
		outcome = access.Failed{Code: r.Err.ID.Shape.Name()}
	case StatusOKFailure:
		outcome = access.Failed{Code: r.Err.ID.Shape.Name()}
	case Output:
	}
	k.recordCaller(ctx, c, bnd, outcome, used)
	k.recordRoleAsks(ctx, c, outcome)
}

// recordCaller records the caller's entry for recordAccess.
func (k *Kernel) recordCaller(ctx context.Context, c *Call, bnd *binding, outcome access.Outcome, used secondaries) {
	if _, platform := c.mode.(AsPlatform); platform {
		return
	}
	principal, ok := accessPrincipal(c.principal)
	if !ok {
		return
	}
	actions := k.recordedActions(ctx, c, used)
	paired := actions
	if primary, ok := c.primary(); ok && bnd != nil && bnd.authorization == inHandler {
		paired = slices.DeleteFunc(slices.Clone(actions), func(a registry.IAMAction) bool { return a == primary })
	}
	pairs := pairsOf(paired, c.op.Service.IAMPrefix, c.pairingResources(), c.scoped)
	recorded := accessPairs(pairs, AuthzQuery{Keys: c.keys, ActionKeys: c.actionKeys}.KeysFor(passRoleAction()))
	// recorded is pairs mapped one to one; a pair the handler asked about
	// keeps the iam:PassedToService it was asked with even when step 8's
	// pairing already holds it without one.
	for _, a := range c.authorizedPairs() {
		asked := accessPairs([]Pair{a.pair}, a.keys)[0]
		switch i := slices.Index(pairs, a.pair); {
		case i < 0:
			pairs = append(pairs, a.pair)
			recorded = append(recorded, asked)
		case recorded[i].PassedToService == "":
			recorded[i] = asked
		}
	}
	if len(pairs) == 0 {
		return
	}
	if bnd != nil && bnd.granted != nil {
		for i, p := range pairs {
			if r, ok := p.Resource.(ResourceARN); ok {
				recorded[i].GrantedByResource = bnd.granted(c, r.ARN)
			}
		}
	}
	err := k.access.Record(access.Entry{
		Principal: principal,
		Mode:      accessMode(c),
		Service:   c.op.Service.IAMPrefix,
		Actions:   actions,
		Resources: c.Touched(),
		Pairs:     recorded,
		Outcome:   outcome,
		At:        c.admitted.Wire(),
	})
	if err != nil {
		k.log.LogAttrs(ctx, slog.LevelWarn, "access recorder refused a call",
			slog.String("op", c.label), slog.String("request_id", string(c.id)), slog.String("error", err.Error()))
	}
}

// recordRoleAsks records, for each question the handler asked through
// AuthorizeAs about an execution role, its pairs as the role's own use
// (access.AsExecutionRole), with the call's outcome and admission
// instant: Lambda asks whether a function's execution role may write to
// its SNS or SQS destination or dead-letter target before storing it
// (iam-enforcement-surfaces.md 8.5), and the policy rendered for the role
// must grant that for the same configuration to pass under enforce. A
// role ARN that names no role resolves to an anonymous principal and is
// not recorded.
func (k *Kernel) recordRoleAsks(ctx context.Context, c *Call, outcome access.Outcome) {
	for _, a := range c.roleAsks() {
		k.recordRoleUse(ctx, c.op, c.id, a, outcome, c.admitted.Wire())
	}
}

// recordRoleUse records a's pairs as the execution role's own use
// (access.AsExecutionRole) in a call of op with request id id, admitted at
// at. A role ARN that names no role resolves to an anonymous principal and
// is not recorded.
func (k *Kernel) recordRoleUse(ctx context.Context, op *registry.Operation, id ids.RequestID, a roleAsk, outcome access.Outcome, at time.Time) {
	principal, ok := accessPrincipal(a.principal)
	if !ok {
		return
	}
	actions := make([]registry.IAMAction, 0, len(a.query.Pairs))
	for _, p := range a.query.Pairs {
		if !slices.Contains(actions, p.Action) {
			actions = append(actions, p.Action)
		}
	}
	err := k.access.Record(access.Entry{
		Principal: principal,
		Mode:      access.AsExecutionRole{},
		Service:   op.Service.IAMPrefix,
		Actions:   actions,
		Pairs:     accessPairs(a.query.Pairs, a.query.Keys),
		Outcome:   outcome,
		At:        at,
	})
	if err != nil {
		k.log.LogAttrs(ctx, slog.LevelWarn, "access recorder refused an execution role's use a call asked about",
			slog.String("op", op.ID.String()), slog.String("request_id", string(id)), slog.String("role", principal.String()), slog.String("error", err.Error()))
	}
}

// accessPairs maps step 8's pairs onto the access record's, an iam:PassRole
// pair with the one iam:PassedToService keys supply, so the rendered policy
// grants the pass on that condition (iam-enforcement-surfaces.md 12.6).
// keys are the ones an iam:PassRole pair was asked with
// (AuthzQuery.KeysFor).
func accessPairs(pairs []Pair, keys ConditionKeys) []access.Pair {
	var passedTo string
	if v := keys["iam:PassedToService"]; len(v) == 1 {
		passedTo = v[0]
	}
	out := make([]access.Pair, 0, len(pairs))
	for _, p := range pairs {
		var scope access.Scope = access.AnyResource{}
		switch r := p.Resource.(type) {
		case ResourceARN:
			scope = access.OnResource{ARN: r.ARN}
		case AnyResource:
		}
		pair := access.Pair{Action: p.Action, Resource: scope}
		if p.Action == passRoleAction() {
			pair.PassedToService = passedTo
		}
		out = append(out, pair)
	}
	return out
}

// accessPrincipal maps a caller onto the access recorder's principals: a
// role session is its role; an anonymous caller has nothing to record.
func accessPrincipal(p identity.Principal) (access.Principal, bool) {
	switch p := p.(type) {
	case identity.Root:
		return access.Root{Account: p.Account}, true
	case identity.User:
		return access.User{Account: p.Account, Path: p.Path, Name: p.Name}, true
	case identity.AssumedRole:
		return access.Role{Account: p.Account, Path: p.Role.Path, Name: p.Role.Name}, true
	case identity.ServicePrincipal:
		return access.ServicePrincipal{Name: p.Name}, true
	case identity.Anonymous, nil:
	}
	return nil, false
}

// accessMode is how the access record says c was authorized. A call
// forwarded for a delivery is recorded as the delivery: the service
// principal has no identity policy, so the target's own policy must allow
// it from the delivery's source, as the queue's does.
func accessMode(c *Call) access.Mode {
	switch m := c.mode.(type) {
	case AsCaller:
		if d, ok := c.ForwardedDelivery(); ok {
			return access.AsService{Source: d.Source, SourceAccount: d.SourceAccount}
		}
		return access.AsCaller{}
	case AsExecutionRole:
		return access.AsExecutionRole{}
	case AsService:
		return access.AsService{Source: m.Source, SourceAccount: m.SourceAccount}
	case AsPlatform:
		// recordAccess records no AsPlatform call; Direct keeps the switch
		// whole.
	}
	return access.Direct{}
}
