package outbox_test

import (
	"errors"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/api/sfnapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/outbox"
	"github.com/sustinbebustin/understudy/internal/ref"
)

// ruleExecution is the name of the execution EventBridge starts for an
// event, <event id>_<uuid-shaped id>, as recorded
// (testdata/parity/sfn/SFN-09/04-list.json).
const ruleExecution = "c0b994c3-4517-5d32-a438-c80b59610a54_de0b4877-ea28-82ed-c77f-fb82ea7c6c11"

// toMachine is a rule's delivery to the state machine flow as the target's
// RoleArn, dead-lettered to events-dlq, with the given retries.
func toMachine(retries int) delivery.Request {
	dlq := arn("sqs", "events-dlq")
	return delivery.Request{
		Source: busRule(), Mechanism: delivery.EventsToStates,
		Target: delivery.StateMachine{ARN: arn("states", "stateMachine:flow"), Input: `{"id":"1"}`, Name: ruleExecution},
		Policy: delivery.EventBridgeTarget{MaxAge: 24 * time.Hour, MaxAttempts: retries},
		As:     delivery.ExecutionRole{Role: aws.ARN{Partition: "aws", Service: "iam", Account: "000000000000", Resource: "role/starter"}},
		DLQ:    &dlq,
	}
}

// An events-to-states attempt is one StartExecution as a session of the
// target's RoleArn (API_PutTargets: for "AWS Step Functions state machines
// ... EventBridge relies on IAM roles"; stepfunctions-api.md 10.1). A
// retry keeps the execution name and input, so it starts the same
// execution: inferred, SFN-09 recorded no retry.
func TestEventsToStatesStartsAnExecutionAsTheTargetRole(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		calls := stubStarts(k, func(n int) *awserr.Error {
			if n == 0 {
				return throttled("")
			}
			return nil
		})
		enqueue(k, o, toMachine(185), source(k))
		settled(k)
		advance(k, time.Hour)
		got := calls.all()
		if len(got) != 2 {
			k.Fatalf("%d StartExecution calls, want the throttled one and its retry", len(got))
		}
		for i, c := range got {
			if c.in.StateMachineArn != arn("states", "stateMachine:flow").String() || deref(c.in.Name) != ruleExecution || deref(c.in.Input) != `{"id":"1"}` {
				k.Errorf("StartExecution %d = %s name %q input %q, want flow, %s, {\"id\":\"1\"}", i, c.in.StateMachineArn, deref(c.in.Name), deref(c.in.Input), ruleExecution)
			}
			if r, ok := c.principal.(identity.AssumedRole); !ok || r.Account.String() != "000000000000" || r.Role.Name != "starter" {
				k.Errorf("StartExecution %d by %#v, want a session of role starter", i, c.principal)
			}
		}
		noAdvisories(k)
		events := deliveries(k)
		if d := detail[journal.Delivery](k, events[len(events)-1]); d.Outcome != (journal.Delivered{}) || d.From != busRule() || d.To != arn("states", "stateMachine:flow") || d.Mechanism != delivery.EventsToStates {
			k.Errorf("last delivery = %+v, want Delivered from the rule to the state machine under events-to-states", d)
		}
	}, kerneltest.Services(sfnapi.Service()))
}

// A failed events-to-states delivery leaves the execution's input in the
// dead-letter queue with the EventBridge attributes (eb-rule-dlq.html),
// sent as events.amazonaws.com, which the queue's policy grants
// (iam-enforcement-surfaces.md 8.1). A state machine that no longer exists
// is not retried: its ERROR_CODE NO_RESOURCE is inferred from the page's
// code list, since Step Functions answers StateMachineDoesNotExist with
// 400 rather than 404, and no recording shows a state machine's dead
// letter.
func TestEventsToStatesDeadLetter(t *testing.T) {
	for name, c := range map[string]struct {
		err       *awserr.Error
		code      string
		message   string
		condition string
	}{
		"a missing state machine": {
			sfnapi.ErrStateMachineDoesNotExist("State Machine Does Not Exist: 'flow'"),
			"NO_RESOURCE", "State Machine Does Not Exist: 'flow'", "",
		},
		"retries that ran out": {throttled(""), "THROTTLING", "slow down", "MaximumRetryAttempts"},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(k *kerneltest.K, o *outbox.Outbox) {
				q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
				calls := stubStarts(k, func(int) *awserr.Error { return c.err })
				enqueue(k, o, toMachine(0), source(k))
				settled(k)
				advance(k, time.Hour)
				if n := len(calls.all()); n != 1 {
					k.Errorf("%d StartExecution calls, want 1", n)
				}
				got := q.sent()
				if len(got) != 1 || got[0].in.MessageBody != `{"id":"1"}` || got[0].principal != (identity.ServicePrincipal{Name: "events.amazonaws.com"}) {
					k.Fatalf("dead letters = %+v, want one holding the execution's input, sent as events.amazonaws.com", got)
				}
				for attr, want := range map[string]string{
					"RULE_ARN": busRule().String(), "TARGET_ARN": arn("states", "stateMachine:flow").String(),
					"ERROR_CODE": c.code, "ERROR_MESSAGE": c.message, "RETRY_ATTEMPTS": "0", "EXHAUSTED_RETRY_CONDITION": c.condition,
				} {
					if v := stringAttr(got[0], attr); v != want {
						k.Errorf("%s = %q, want %q", attr, v, want)
					}
				}
			}, kerneltest.Services(sfnapi.Service()))
		})
	}
}

// The dead letter of a target EventBridge delivers to as its RoleArn, a
// state machine or an event bus, is sent as events.amazonaws.com with the
// rule's account as aws:SourceAccount, which EventBridge sends to a queue
// it delivers to (events.delivery.source-account-sqs, aws-recorded,
// IAM-ENF-22). That its dead letters carry it too is inferred: the
// dead-letter queue page names only aws:SourceArn
// (iam-enforcement-surfaces.md 8.1).
func TestADeadLetterOfARoleTargetCarriesTheRulesAccount(t *testing.T) {
	account, err := aws.ParseAccountID(busRule().Account)
	if err != nil {
		t.Fatal(err)
	}
	dlq := arn("sqs", "events-dlq")
	bus := toBus(theirBus(), delivery.EventBridgeTarget{MaxAge: 24 * time.Hour, MaxAttempts: 0})
	bus.As, bus.DLQ = toMachine(0).As, &dlq
	for name, req := range map[string]delivery.Request{"a state machine": toMachine(0), "an event bus": bus} {
		t.Run(name, func(t *testing.T) {
			run(t, func(k *kerneltest.K, o *outbox.Outbox) {
				letters := stubModes(k, func(string) *awserr.Error { return nil })
				stubStarts(k, func(int) *awserr.Error { return throttled("") })
				stubBus(k, func(int) string { return "InternalFailure" })
				enqueue(k, o, req, source(k))
				settled(k)
				advance(k, time.Hour)
				want := kernel.AsService{Name: "events.amazonaws.com", Source: busRule(), SourceAccount: account}
				if got := letters.all(); len(got) != 1 || got[0].queue != "events-dlq" || got[0].mode != want {
					k.Errorf("dead letters = %+v, want one to events-dlq sent as %#v", got, want)
				}
			}, kerneltest.Services(sfnapi.Service(), eventbridgeapi.Service()))
		})
	}
}

// Enqueue takes events-to-states only for a state machine, with or without
// a role: the producer sends none for a RoleArn that names no role.
func TestEnqueueEventsToStatesChecks(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		noRole := toMachine(0)
		noRole.As = nil
		if _, err := o.Enqueue(noRole, ref.Cause{}, k.Clock.Now()); err != nil {
			k.Errorf("Enqueue without a role = %v, want it queued", err)
		}
		notRole := toMachine(0)
		notRole.As = delivery.ExecutionRole{Role: arn("sqs", "q")}
		queue := toMachine(0)
		queue.Target = delivery.SQSQueue{ARN: arn("sqs", "q"), Body: "{}"}
		invoked := toMachine(0)
		invoked.Invocation = &delivery.SchedulerInvocation{}
		for name, c := range map[string]struct {
			req   delivery.Request
			field string
		}{
			"a queue as the role":   {notRole, "As.Role"},
			"a queue as the target": {queue, "Target.ARN"},
			"a schedule invocation": {invoked, "Invocation"},
		} {
			_, err := o.Enqueue(c.req, ref.Cause{}, k.Clock.Now())
			if rerr, ok := errors.AsType[*outbox.RequestError](err); !ok || rerr.Field != c.field {
				k.Errorf("%s: Enqueue = %v, want a *RequestError for %s", name, err, c.field)
			}
		}
	}, kerneltest.Services(sfnapi.Service()))
}
