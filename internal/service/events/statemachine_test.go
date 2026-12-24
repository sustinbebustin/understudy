package events_test

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

const machineARN = "arn:aws:states:us-east-1:000000000000:stateMachine:flow"

// uuidShape is the form of both halves of the execution name EventBridge
// gives (testdata/parity/sfn/SFN-09/04-list.json).
var uuidShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// startOf returns the StartExecution of a rule's delivery to a state
// machine.
func startOf(t *testing.T, d kernel.Delivery) delivery.StateMachine {
	t.Helper()
	target, ok := d.Request.Target.(delivery.StateMachine)
	if !ok || d.Request.Mechanism.String() != "events-to-states" {
		t.Fatalf("delivery = %+v, want a state machine over events-to-states", d.Request)
	}
	return target
}

// wantExecutionName checks that name is the recorded form,
// <event id>_<uuid-shaped id>, for the event id.
func wantExecutionName(t *testing.T, name, id string) {
	t.Helper()
	event, own, ok := strings.Cut(name, "_")
	if !ok || event != id || !uuidShape.MatchString(own) || own == id || len(name) != 73 {
		t.Errorf("execution name = %q, want %s_<uuid-shaped id>, 73 characters", name, id)
	}
}

// A state machine target is one StartExecution per matched event, as the
// target's RoleArn. Recorded (SFN-09, 2026-11-03; stepfunctions-api.md
// 10.1): the execution is named <event id>_<uuid-shaped id>, 73 characters,
// the first half the PutEvents EventId
// (testdata/parity/sfn/SFN-09/04-list.json), and its input is the whole
// event as compact JSON in the order version, id, detail-type, source,
// account, time, region, resources, detail
// (testdata/parity/sfn/SFN-09/05-describe.json). The retry policy and
// dead-letter queue are the target's, as for any other target.
func TestStateMachineTargetStartsAnExecutionPerEvent(t *testing.T) {
	run(t, func(h *harness) {
		rule := must(h, eventbridgeapi.OpPutRule, &eventbridgeapi.PutRuleInput{Name: "start", EventPattern: new(`{"source": ["us1103.test"]}`)}).RuleArn
		target := eventbridgeapi.Target{
			Id: "sfn", Arn: machineARN, RoleArn: new(invokerRole),
			RetryPolicy:      &eventbridgeapi.RetryPolicy{MaximumRetryAttempts: new(int32(2)), MaximumEventAgeInSeconds: new(int32(600))},
			DeadLetterConfig: &eventbridgeapi.DeadLetterConfig{Arn: new("arn:aws:sqs:us-east-1:000000000000:dlq")},
		}
		h.target("start", target)
		if listed := must(h, eventbridgeapi.OpListTargetsByRule, &eventbridgeapi.ListTargetsByRuleInput{Rule: "start"}).Targets; !reflect.DeepEqual(listed, []eventbridgeapi.Target{target}) {
			t.Errorf("ListTargetsByRule = %+v\nwant %+v", listed, target)
		}
		at := time.Date(2026, 11, 3, 16, 39, 51, 0, time.UTC)
		e := entry("us1103.test", "t", `{"k":"v"}`)
		e.Time = &at
		out := h.putEvents(e, e)
		got := h.sink.take()
		if len(got) != 2 {
			t.Fatalf("%d deliveries, want one per event", len(got))
		}
		for i := range got {
			req, start, id := got[i].Request, startOf(t, got[i]), deref(out.Entries[i].EventId)
			want := `{"version":"0","id":"` + id + `","detail-type":"t","source":"us1103.test","account":"000000000000",` +
				`"time":"2026-11-03T16:39:51Z","region":"us-east-1","resources":[],"detail":{"k":"v"}}`
			if start.ARN.String() != machineARN || start.Input != want {
				t.Errorf("StartExecution of %s with input\n%s\nwant %s with\n%s", start.ARN, start.Input, machineARN, want)
			}
			wantExecutionName(t, start.Name, id)
			if req.Source.String() != deref(rule) || req.As != (delivery.ExecutionRole{Role: h.mustARN(invokerRole)}) ||
				req.Policy != (delivery.EventBridgeTarget{MaxAge: 10 * time.Minute, MaxAttempts: 2}) ||
				req.DLQ == nil || req.DLQ.String() != "arn:aws:sqs:us-east-1:000000000000:dlq" {
				t.Errorf("request = %+v, want it from %s as %s with the target's retry policy and dead-letter queue", req, deref(rule), invokerRole)
			}
		}
		if v := h.switchValue("sfn.events.target-execution-name"); v != "<event id>_<uuid>" {
			t.Errorf("sfn.events.target-execution-name = %q, want the recorded form <event id>_<uuid>", v)
		}
	})
}

// A scheduled rule starts an execution per fire, its input the scheduled
// event (secrets-logs-events-alarms.md 4.3) and its name built from that
// event's id. The name of a scheduled event's execution is inferred from
// SFN-09, which recorded a PutEvents event.
func TestScheduledRuleStartsAStateMachine(t *testing.T) {
	run(t, func(h *harness) {
		must(h, eventbridgeapi.OpPutRule, &eventbridgeapi.PutRuleInput{Name: "timer", ScheduleExpression: new("rate(5 minutes)")})
		h.target("timer", eventbridgeapi.Target{Id: "sfn", Arn: machineARN, RoleArn: new(invokerRole)})
		h.advance(5 * time.Minute)
		got := h.sink.take()
		if len(got) != 2 {
			t.Fatalf("%d deliveries at creation and one interval later, want 2", len(got))
		}
		names := make([]string, len(got))
		for i := range got {
			start, ev := startOf(t, got[i]), decode(t, got[i])
			if ev.Source != "aws.events" || ev.DetailType != "Scheduled Event" || string(ev.Detail) != `{}` {
				t.Errorf("input = %s, want the scheduled event", start.Input)
			}
			wantExecutionName(t, start.Name, ev.ID)
			names[i] = start.Name
		}
		if names[0] == names[1] {
			t.Errorf("both fires named their execution %s", names[0])
		}
	})
}

// A state machine target takes Input, InputPath and InputTransformer as
// any other target does (secrets-logs-events-alarms.md 4.6; the
// PutTargets page's Step Functions example sets Input).
func TestStateMachineTargetInputForms(t *testing.T) {
	run(t, func(h *harness) {
		h.patternRule("start", `{"source": ["shop"]}`)
		for name, c := range map[string]struct {
			target eventbridgeapi.Target
			want   string
		}{
			"Input":     {eventbridgeapi.Target{Input: new(`{"fixed":true}`)}, `{"fixed":true}`},
			"InputPath": {eventbridgeapi.Target{InputPath: new("$.detail")}, `{"total":250}`},
			"InputTransformer": {eventbridgeapi.Target{InputTransformer: &eventbridgeapi.InputTransformer{
				InputPathsMap: map[string]string{"total": "$.detail.total"}, InputTemplate: `{"sum":<total>}`,
			}}, `{"sum":250}`},
		} {
			c.target.Id, c.target.Arn, c.target.RoleArn = "sfn", machineARN, new(invokerRole)
			h.target("start", c.target)
			out := h.putEvents(entry("shop", "order", `{"total":250}`))
			got := h.sink.take()
			if len(got) != 1 {
				t.Fatalf("%s: %d deliveries, want 1", name, len(got))
			}
			start := startOf(t, got[0])
			if start.Input != c.want {
				t.Errorf("%s: execution input = %s, want %s", name, start.Input, c.want)
			}
			wantExecutionName(t, start.Name, deref(out.Entries[0].EventId))
		}
	})
}

// A state machine target without a RoleArn refuses the whole PutTargets
// call, naming the target's Arn: 400 ValidationException "RoleArn is
// required for target <state machine ARN>." (recorded,
// testdata/parity/events/SFN-09/01-target-without-role.json;
// stepfunctions-api.md 10.1). A put without a role on a target with the
// same Id and Arn keeps the stored role, inferred from what
// API_PutTargets says of a bus target (eventbridge-buses.md 6.3).
func TestPutTargetsRequiresARoleForAStateMachine(t *testing.T) {
	run(t, func(h *harness) {
		h.patternRule("start", `{"source": ["shop"]}`)
		list := func() []eventbridgeapi.Target {
			return must(h, eventbridgeapi.OpListTargetsByRule, &eventbridgeapi.ListTargetsByRuleInput{Rule: "start"}).Targets
		}
		_, err := call(h, eventbridgeapi.OpPutTargets, &eventbridgeapi.PutTargetsInput{Rule: "start", Targets: []eventbridgeapi.Target{
			{Id: "q", Arn: queueARN},
			{Id: "sfn", Arn: machineARN},
		}})
		wantError(t, err, "ValidationException", "RoleArn is required for target "+machineARN+".")
		if n := len(list()); n != 0 {
			t.Errorf("%d targets stored after the refused call, want none", n)
		}

		h.target("start", eventbridgeapi.Target{Id: "sfn", Arn: machineARN, RoleArn: new(invokerRole)})
		h.target("start", eventbridgeapi.Target{Id: "sfn", Arn: machineARN, InputPath: new("$.detail")})
		want := []eventbridgeapi.Target{{Id: "sfn", Arn: machineARN, RoleArn: new(invokerRole), InputPath: new("$.detail")}}
		if listed := list(); !reflect.DeepEqual(listed, want) {
			t.Errorf("ListTargetsByRule after a put without RoleArn = %+v\nwant %+v", listed, want)
		}
		_, err = call(h, eventbridgeapi.OpPutTargets, &eventbridgeapi.PutTargetsInput{Rule: "start", Targets: []eventbridgeapi.Target{{Id: "sfn", Arn: machineARN + ":live"}}})
		wantError(t, err, "ValidationException", "RoleArn is required for target "+machineARN+":live.")
	})
}

// A states ARN is a target when it names a state machine of the rule's
// account and region, or one of its versions or aliases, which
// StartExecution takes (stepfunctions-api.md 6.1). Anything else fails its
// entry with NotImplemented and is not stored: AWS sends events to state
// machines in neither another region nor another account
// (eb-service-cross-account.html lists the cross-account targets, and Step
// Functions is none), and its answer to such a target is unrecorded.
func TestPutTargetsStateMachineARNs(t *testing.T) {
	run(t, func(h *harness) {
		h.patternRule("start", `{"source": ["shop"]}`)
		accepted := []string{machineARN, machineARN + ":3", machineARN + ":live"}
		for i, arn := range accepted {
			h.target("start", eventbridgeapi.Target{Id: string(rune('a' + i)), Arn: arn, RoleArn: new(invokerRole)})
		}
		for _, arn := range []string{
			"arn:aws:states:us-east-1:000000000000:activity:a",
			"arn:aws:states:us-east-1:000000000000:stateMachine:",
			"arn:aws:states:us-east-1:000000000000:execution:flow:e",
			machineARN + ":",
			machineARN + ":1:2",
			"arn:aws:states:eu-west-1:000000000000:stateMachine:flow",
			"arn:aws:states:us-east-1:111111111111:stateMachine:flow",
		} {
			out := must(h, eventbridgeapi.OpPutTargets, &eventbridgeapi.PutTargetsInput{Rule: "start", Targets: []eventbridgeapi.Target{{Id: "no", Arn: arn, RoleArn: new(invokerRole)}}})
			if out.FailedEntryCount != 1 || deref(out.FailedEntries[0].ErrorCode) != "NotImplemented" || !strings.Contains(deref(out.FailedEntries[0].ErrorMessage), arn) {
				t.Errorf("PutTargets %s = %+v, want a NotImplemented entry naming it", arn, out)
			}
		}
		h.putEvents(entry("shop", "order", `{}`))
		if got := targetARNs(h.sink.take()); !slices.Equal(got, accepted) {
			t.Errorf("delivered to %v, want %v", got, accepted)
		}
	})
}

// The execution's own id is drawn only for a state machine target, so a
// seeded run without one keeps the ids it had (ADR 0018).
func TestStateMachineTargetLeavesTheEventIDStreamAlone(t *testing.T) {
	ids := func(target eventbridgeapi.Target) (out []string) {
		run(t, func(h *harness) {
			h.patternRule("r", `{"source": ["shop"]}`)
			h.target("r", target)
			for range 3 {
				out = append(out, deref(h.putEvents(entry("shop", "order", `{}`)).Entries[0].EventId))
			}
		})
		return out
	}
	queue := ids(eventbridgeapi.Target{Id: "t", Arn: queueARN})
	machine := ids(eventbridgeapi.Target{Id: "t", Arn: machineARN, RoleArn: new(invokerRole)})
	if !slices.Equal(queue, machine) {
		t.Errorf("event ids with a state machine target = %v, want those of a queue target %v", machine, queue)
	}
}
