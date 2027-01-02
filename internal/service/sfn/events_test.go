package sfn_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/sfnapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy/document"
	"github.com/sustinbebustin/understudy/internal/ref"
)

// events returns the events put on the bus since the last call, after
// checking how each was put: as states.amazonaws.com through the
// sfn-execution mechanism, on the default bus of the execution's account and
// Region, from source aws.states with the execution's ARN as its one
// resource (stepfunctions-api.md 6.7).
func (h *harness) events() []busEvent {
	h.Helper()
	h.mu.Lock()
	got := h.bus
	h.bus = nil
	h.mu.Unlock()
	for i := range got {
		e := &got[i]
		if e.principal != (identity.ServicePrincipal{Name: "states.amazonaws.com"}) || e.origin != (ref.Internal{Via: ref.SFNExecution}) || e.scope != h.Scope {
			h.Errorf("event put as %#v from %#v in %v, want states.amazonaws.com through sfn-execution in %v", e.principal, e.origin, e.scope, h.Scope)
		}
		if e.in.Source != "aws.states" || e.in.DetailType != "Step Functions Execution Status Change" ||
			len(e.in.Resources) != 1 || !equal(e.detail(h, "executionArn"), document.String(e.in.Resources[0])) {
			h.Errorf("event = %q %q %v, want aws.states, Step Functions Execution Status Change and the execution's ARN", e.in.Source, e.in.DetailType, e.in.Resources)
		}
	}
	return got
}

// detail reads the member key of the event's detail, nil when it lacks it.
func (e *busEvent) detail(tb testing.TB, key string) document.Value {
	tb.Helper()
	return at(decode(tb, *e.in.SensitiveDetail), key)
}

// statuses are the detail.status values of events, in order.
func statuses(tb testing.TB, events []busEvent) string {
	tb.Helper()
	out := make([]string, len(events))
	for i := range events {
		out[i] = fmt.Sprint(events[i].detail(tb, "status"))
	}
	return strings.Join(out, " ")
}

// detail is a status change event's detail as AWS writes it, in the member
// order LocalStack recorded for RUNNING and SUCCEEDED
// (localstack@8b9a79f v2/base/test_base.snapshot.json:L383-L462;
// stepfunctions-api.md 6.7). stop, output, outputDetails, failure and
// cause are JSON text, null included.
type detail struct {
	machine, name, status              string
	start                              time.Time
	stop, input, output, outputDetails string
	redriveStatus, redriveReason       string
	failure, cause                     string
}

func (h *harness) wantDetail(got busEvent, d detail) {
	h.Helper()
	want := fmt.Sprintf(`{"executionArn":"%s","stateMachineArn":"%s","name":"%s","status":"%s","startDate":%d,"stopDate":%s,`+
		`"input":%s,"output":%s,"stateMachineVersionArn":null,"stateMachineAliasArn":null,"redriveCount":0,"redriveDate":null,`+
		`"redriveStatus":"%s","redriveStatusReason":"%s","inputDetails":{"included":true},"outputDetails":%s,"error":%s,"cause":%s}`,
		h.executionArn(d.machine, d.name), h.machineArn(d.machine), d.name, d.status, d.start.UnixMilli(), d.stop,
		d.input, d.output, d.redriveStatus, d.redriveReason, d.outputDetails, d.failure, d.cause)
	if *got.in.SensitiveDetail != want {
		h.Errorf("%s detail = %s\nwant %s", d.status, *got.in.SensitiveDetail, want)
	}
}

// millis is t in epoch milliseconds, as JSON.
func millis(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

// A Standard execution puts an event at RUNNING and one at SUCCEEDED, whose
// members, order and nulls LocalStack recorded; the dates are epoch
// milliseconds, a member without a value is null and input and output are
// JSON text (stepfunctions-api.md 6.7; aws-doc
// dg/eventbridge-integration). Each event is admitted at its transition, so
// the one a Wait's timer raised carries the timer's due instant.
func TestStatusChangeEventsOfASucceededExecution(t *testing.T) {
	run(t, func(h *harness) {
		machine := h.create("w", `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":60,"End":true}}}`)
		started := h.now()
		h.start(machine, "x", new(`{"order": 42}`))
		running := h.events()
		if len(running) != 1 {
			h.Fatalf("a started execution put %d events, want 1", len(running))
		}
		h.wantDetail(running[0], detail{
			machine: "w", name: "x", status: "RUNNING", start: started, stop: "null",
			input: `"{\"order\": 42}"`, output: "null", outputDetails: "null",
			redriveStatus: "NOT_REDRIVABLE", redriveReason: "Execution is RUNNING and cannot be redriven", failure: "null", cause: "null",
		})
		if !running[0].at.Wire().Equal(started) {
			h.Errorf("RUNNING event admitted at %v, want the start %v", running[0].at.Wire(), started)
		}

		h.advance(time.Hour)
		stopped := started.Add(time.Minute)
		succeeded := h.events()
		if len(succeeded) != 1 {
			h.Fatalf("a finished execution put %d events, want 1", len(succeeded))
		}
		h.wantDetail(succeeded[0], detail{
			machine: "w", name: "x", status: "SUCCEEDED", start: started, stop: millis(stopped),
			input: `"{\"order\": 42}"`, output: `"{\"order\":42}"`, outputDetails: `{"included":true}`,
			redriveStatus: "NOT_REDRIVABLE", redriveReason: "Execution is SUCCEEDED and cannot be redriven", failure: "null", cause: "null",
		})
		if !succeeded[0].at.Wire().Equal(stopped) {
			h.Errorf("SUCCEEDED event admitted at %v, want the stop %v", succeeded[0].at.Wire(), stopped)
		}
	})
}

// The FAILED, TIMED_OUT and ABORTED details follow AWS's documented
// examples (aws-doc dg/eventbridge-integration; stepfunctions-api.md 6.7),
// since no recording shows one: a failed and a timed-out execution is
// REDRIVABLE with a reason, an aborted one is NOT_REDRIVABLE, and a timeout
// has the error States.Timeout. The documented timeout also has a cause;
// that it is a placeholder, and the event's null, is inferred (SFN-17).
func TestStatusChangeEventsOfExecutionsThatDoNotSucceed(t *testing.T) {
	const noOutput = "null"
	closed := func(h *harness, d detail) {
		h.Helper()
		got := h.events()
		if s := statuses(h, got); s != "RUNNING "+d.status {
			h.Fatalf("events = %q, want RUNNING then %s", s, d.status)
		}
		d.start, d.stop = h.now(), millis(h.now())
		if d.status == "TIMED_OUT" {
			d.start = d.start.Add(-5 * time.Second)
		}
		d.name, d.input, d.output, d.outputDetails = "x", `"{}"`, noOutput, noOutput
		h.wantDetail(got[1], d)
	}
	run(t, func(h *harness) {
		h.start(h.create("bad", failMachine), "x", nil)
		closed(h, detail{
			machine: "bad", status: "FAILED", redriveStatus: "REDRIVABLE", redriveReason: "Execution is FAILED and is redrivable",
			failure: `"Bad"`, cause: `"because"`,
		})

		h.start(h.create("silent", `{"StartAt":"F","States":{"F":{"Type":"Fail"}}}`), "x", nil)
		closed(h, detail{
			machine: "silent", status: "FAILED", redriveStatus: "REDRIVABLE", redriveReason: "Execution is FAILED and is redrivable",
			failure: "null", cause: "null",
		})

		h.start(h.create("slow", `{"StartAt":"W","TimeoutSeconds":5,"States":{"W":{"Type":"Wait","Seconds":60,"End":true}}}`), "x", nil)
		h.advance(5 * time.Second)
		closed(h, detail{
			machine: "slow", status: "TIMED_OUT", redriveStatus: "REDRIVABLE", redriveReason: "Execution is TIMED_OUT and is redrivable",
			failure: `"States.Timeout"`, cause: "null",
		})

		stopped := h.create("stopped", waitMachine)
		arn := h.start(stopped, "x", nil)
		must(h, sfnapi.OpStopExecution, &sfnapi.StopExecutionInput{ExecutionArn: arn})
		closed(h, detail{
			machine: "stopped", status: "ABORTED", redriveStatus: "NOT_REDRIVABLE", redriveReason: "Execution is ABORTED and cannot be redriven",
			failure: "null", cause: "null",
		})

		halted := h.create("halted", waitMachine)
		arn = h.start(halted, "x", nil)
		must(h, sfnapi.OpStopExecution, &sfnapi.StopExecutionInput{ExecutionArn: arn, Error: new("Halt"), Cause: new("by hand")})
		closed(h, detail{
			machine: "halted", status: "ABORTED", redriveStatus: "NOT_REDRIVABLE", redriveReason: "Execution is ABORTED and cannot be redriven",
			failure: `"Halt"`, cause: `"by hand"`,
		})
	})
}

// StartExecution and StopExecution answer once their own event is on the
// bus, as a Parameter Store change does.
func TestStatusChangeEventIsPutBeforeTheCallAnswers(t *testing.T) {
	run(t, func(h *harness) {
		machine := h.create("w", waitMachine)
		out := must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")})
		if s := statuses(h, h.events()); s != "RUNNING" {
			h.Errorf("events once StartExecution answered = %q, want RUNNING", s)
		}
		must(h, sfnapi.OpStopExecution, &sfnapi.StopExecutionInput{ExecutionArn: out.ExecutionArn})
		if s := statuses(h, h.events()); s != "ABORTED" {
			h.Errorf("events once StopExecution answered = %q, want ABORTED", s)
		}
	})
}

// An execution puts events when its status changes and at no other time: a
// repeated start of a running execution and a stop of a closed one, which
// both answer 200 (stepfunctions-api.md 6.1, 6.4), a refused start, and the
// steps between states put none.
func TestStatusChangeEventsReportOnlyStatusChanges(t *testing.T) {
	run(t, func(h *harness) {
		machine := h.create("w", `{"StartAt":"P","States":{"P":{"Type":"Pass","Next":"W"},"W":{"Type":"Wait","Seconds":60,"Next":"Q"},"Q":{"Type":"Pass","End":true}}}`)
		arn := h.start(machine, "x", nil)
		h.start(machine, "x", nil)
		wantError(h, errOf(call(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x"), Input: new(`{"other":1}`)})),
			"ExecutionAlreadyExists", 400, "Execution Already Exists: '"+arn+"'")
		if s := statuses(h, h.events()); s != "RUNNING" {
			h.Errorf("events of one running execution = %q, want RUNNING", s)
		}
		h.advance(time.Minute)
		must(h, sfnapi.OpStopExecution, &sfnapi.StopExecutionInput{ExecutionArn: arn})
		h.settled()
		if s := statuses(h, h.events()); s != "SUCCEEDED" {
			h.Errorf("events of the execution's end and a stop after it = %q, want SUCCEEDED", s)
		}
		h.advance(91 * 24 * time.Hour)
		if s := statuses(h, h.events()); s != "" {
			h.Errorf("events of the execution's expiry = %q, want none", s)
		}
	})
}

// An execution that ends in its Lambda task's answer, and one that ends
// because its machine was deleted, put their terminal event like any other.
// The deleted machine's has the error, cause and redrive status
// DescribeExecution was recorded giving while the machine was DELETING
// (SFN-06); that the event repeats the redrive status is inferred
// (stepfunctions-api.md 6.7).
func TestStatusChangeEventsOfALambdaTaskAndADeletedMachine(t *testing.T) {
	// inferred, SFN-17
	run(t, func(h *harness) {
		task := h.create("task", `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"`+h.functionArn("f")+`","End":true}}}`)
		h.start(task, "ok", nil)
		if s := statuses(h, h.events()); s != "RUNNING SUCCEEDED" {
			h.Errorf("events of a Lambda task's execution = %q, want RUNNING SUCCEEDED", s)
		}
		h.answer(func(*kernel.Call, *lambdaapi.InvokeInput) (*lambdaapi.InvokeOutput, *awserr.Error) {
			return &lambdaapi.InvokeOutput{StatusCode: 200, FunctionError: new("Unhandled"), Payload: []byte(`{"errorType":"Boom"}`)}, nil
		})
		h.start(task, "bad", nil)
		if s := statuses(h, h.events()); s != "RUNNING FAILED" {
			h.Errorf("events of a failing Lambda task's execution = %q, want RUNNING FAILED", s)
		}

		deleted := h.create("deleted", `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":60,"Next":"P"},"P":{"Type":"Pass","End":true}}}`)
		started := h.now()
		h.start(deleted, "x", nil)
		must(h, sfnapi.OpDeleteStateMachine, &sfnapi.DeleteStateMachineInput{StateMachineArn: deleted})
		h.advance(time.Minute)
		got := h.events()
		if s := statuses(h, got); s != "RUNNING FAILED" {
			h.Fatalf("events of a deleted machine's execution = %q, want RUNNING FAILED", s)
		}
		h.wantDetail(got[1], detail{
			machine: "deleted", name: "x", status: "FAILED", start: started, stop: millis(started.Add(time.Minute)),
			input: `"{}"`, output: "null", outputDetails: "null",
			redriveStatus: "REDRIVABLE", redriveReason: "Execution is FAILED and is redrivable",
			failure: `"States.Runtime"`, cause: `"State machine deleted has been deleted"`,
		})
	})
}

// At the history event limit the event gives the redrive status and reason
// DescribeExecution was recorded giving (ASL-16); that the event repeats
// them is inferred (stepfunctions-api.md 6.7).
func TestStatusChangeEventAtTheHistoryLimit(t *testing.T) {
	// inferred, SFN-17
	run(t, func(h *harness) {
		h.start(h.create("loop", `{"StartAt":"A","States":{"A":{"Type":"Pass","Next":"C"},
			"C":{"Type":"Choice","Choices":[{"Variable":"$.stop","IsPresent":true,"Next":"S"}],"Default":"A"},"S":{"Type":"Succeed"}}}`), "x", nil)
		h.settled()
		got := h.events()
		if s := statuses(h, got); s != "RUNNING FAILED" {
			h.Fatalf("events = %q, want RUNNING FAILED", s)
		}
		if want := `"redriveStatus":"NOT_REDRIVABLE","redriveStatusReason":"Execution has exceeded the maximum history event limit"`; !strings.Contains(*got[1].in.SensitiveDetail, want) {
			h.Errorf("detail = %s, want %s", *got[1].in.SensitiveDetail, want)
		}
	})
}

// "If the combined escaped input and escaped output sent to EventBridge
// exceeds 248 KiB, then the input is excluded. Similarly, if the escaped
// output exceeds 248 KiB, then the output is excluded." (aws-doc
// dg/eventbridge-integration; stepfunctions-api.md 6.7). An excluded member
// is null with included false, and the escaped size is that of the JSON
// text's own escapes without its quotes (inferred, SFN-17).
func TestStatusChangeEventExcludesDataOverTheLimit(t *testing.T) {
	// inferred, SFN-17
	const limit = 248 * 1024
	// text is a JSON string of n bytes once escaped: its two quotes escape
	// to two bytes each.
	text := func(n int) string { return `"` + strings.Repeat("a", n-4) + `"` }
	run(t, func(h *harness) {
		// echo answers its input, so input and output escape to the same size.
		echo := h.create("echo", `{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}}`)
		// quiet answers {}, two bytes.
		quiet := h.create("quiet", `{"StartAt":"P","States":{"P":{"Type":"Pass","Result":{},"End":true}}}`)
		// loud answers more than the limit on its own.
		loud := h.create("loud", `{"StartAt":"P","States":{"P":{"Type":"Pass","Result":`+text(limit+1)+`,"End":true}}}`)
		for name, c := range map[string]struct {
			machine, input      string
			runningInput        bool
			endInput, endOutput bool
		}{
			"both-at-limit":       {echo, text(limit / 2), true, true, true},
			"combined-over":       {echo, text(limit/2 + 1), true, false, true},
			"output-at-limit":     {echo, text(limit), true, false, true},
			"output-over":         {echo, text(limit + 1), false, false, false},
			"input-with-output":   {quiet, text(limit - 2), true, true, true},
			"input-by-one-byte":   {quiet, text(limit - 1), true, false, true},
			"input-alone-is-big":  {quiet, text(limit + 1), false, false, true},
			"output-alone-is-big": {loud, "{}", true, false, false},
		} {
			h.start(c.machine, name, new(c.input))
			got := h.events()
			if s := statuses(h, got); s != "RUNNING SUCCEEDED" {
				h.Fatalf("%s: events = %q, want RUNNING SUCCEEDED", name, s)
			}
			for _, want := range []struct {
				event    *busEvent
				member   string
				included bool
			}{
				{&got[0], "input", c.runningInput},
				{&got[1], "input", c.endInput},
				{&got[1], "output", c.endOutput},
			} {
				details := want.event.detail(h, want.member+"Details")
				if _, null := want.event.detail(h, want.member).(document.Null); null == want.included || !equal(details, document.Map{{Key: "included", Value: document.Bool(want.included)}}) {
					h.Errorf("%s: %s is null: %t, its details = %v; want included %t", name, want.member, null, details, want.included)
				}
			}
		}
	})
}

// A reset or a snapshot load drops the status change events not yet on the
// bus with the executions they report, as it drops pending deliveries: a
// rule created afterwards sees none of them. A latency rule holds the first
// event inside the kernel here, and the second waits behind it. A reset of
// another Region leaves both.
func TestStatusChangeEventsAreWithdrawnByAReset(t *testing.T) {
	elsewhere, err := aws.KnownRegions().Parse("eu-west-1")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		clear func(h *harness) error
		want  string
	}{
		"reset":                   {func(h *harness) error { h.svc.Reset(kernel.ResetScope{}); return nil }, ""},
		"load":                    {func(h *harness) error { return h.svc.Import(nil) }, ""},
		"reset of another Region": {func(h *harness) error { h.svc.Reset(kernel.ResetScope{Regions: []aws.Region{elsewhere}}); return nil }, "SUCCEEDED FAILED"},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			run(t, func(h *harness) {
				h.start(h.create("good", `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":59,"End":true}}}`), "x", nil)
				h.start(h.create("bad", `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":60,"Next":"F"},"F":{"Type":"Fail"}}}`), "x", nil)
				h.events()
				if _, rerr := h.Faults.Add(fault.Rule{
					Match:   fault.Match{Operations: []ref.OperationID{eventbridgeapi.OpPutServiceEventInternal.Descriptor().ID}},
					Phase:   fault.Request,
					Action:  fault.Latency{Wall: 2 * time.Second},
					Trigger: fault.Always{},
				}); rerr != nil {
					h.Fatal(rerr)
				}
				if _, err := h.Clock.Advance(time.Minute); err != nil {
					h.Fatal(err)
				}
				synctest.Wait()
				if s := statuses(h, h.events()); s != "" {
					h.Fatalf("events while the rule holds them = %q, want none", s)
				}
				if err := c.clear(h); err != nil {
					h.Fatal(err)
				}
				h.settled()
				if s := statuses(h, h.events()); s != c.want {
					h.Errorf("events after the %s = %q, want %q", name, s, c.want)
				}
			}, kerneltest.Log(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))))
			if logs.Len() > 0 {
				t.Errorf("logged %s, want no warning about an event the reset withdrew", logs.String())
			}
		})
	}
}

// An event EventBridge does not take is lost with a warning naming the
// execution, and the execution's status stands.
func TestStatusChangeEventThatIsLostLeavesTheExecution(t *testing.T) {
	var logs bytes.Buffer
	run(t, func(h *harness) {
		h.mu.Lock()
		h.busErr = eventbridgeapi.ErrInternalException("the bus is closed")
		h.mu.Unlock()
		arn := h.start(h.create("m", resultMachine), "x", nil)
		if d := h.describeExecution(arn); d.Status != sfnapi.ExecutionStatusSucceeded {
			h.Errorf("status = %s, want SUCCEEDED", d.Status)
		}
		for _, want := range []string{"Step Functions Execution Status Change", arn, "the bus is closed"} {
			if !strings.Contains(logs.String(), want) {
				h.Errorf("log = %s, want it to name %q", logs.String(), want)
			}
		}
	}, kerneltest.Log(slog.New(slog.NewTextHandler(&logs, nil))))
}
