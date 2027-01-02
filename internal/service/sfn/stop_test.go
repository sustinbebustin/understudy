package sfn_test

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/logsapi"
	"github.com/sustinbebustin/understudy/internal/api/sfnapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/logs"
	"github.com/sustinbebustin/understudy/internal/service/sfn"
	"github.com/sustinbebustin/understudy/internal/store"
)

// What a Lambda task's answer does once understudy is stopping
// (kernel.Kernel.BeginStop) is understudy's own contract, not AWS's: the
// StartExecution coverage note.

// reinvoked loads sections into a new kernel, whose stub Lambda echoes its
// payload, and checks that the execution exec then succeeds after invokes
// invocations.
func reinvoked(t *testing.T, sections []store.Section, exec string, invokes int) {
	t.Helper()
	run(t, func(h *harness) {
		if err := h.svc.Import(sections); err != nil {
			h.Fatal(err)
		}
		h.svc.Rearm(h.Clock.Now())
		h.settled()
		if d := h.describeExecution(exec); d.Status != sfnapi.ExecutionStatusSucceeded {
			h.Errorf("execution after the load = %s, want SUCCEEDED; history:\n%s", d.Status, shape(h.history(exec)))
		}
		if n := len(h.invoked()); n != invokes {
			h.Errorf("Invoke calls after the load = %d, want %d", n, invokes)
		}
	})
}

// A failure that arrives while understudy stops may be the stop's doing: a
// Lambda that ended the invocation or refused it, or a function that failed
// on a call to understudy. It changes nothing, not even with a Catch that
// matches it, sends no status change event, and a load invokes the task
// again. A result is kept.
func TestStoppingKeepsAResultAndDiscardsAFailure(t *testing.T) {
	succeeded, unchanged := sfnapi.ExecutionStatusSucceeded, sfnapi.ExecutionStatusRunning
	for _, tc := range []struct {
		name    string
		out     *lambdaapi.InvokeOutput
		err     *awserr.Error
		want    sfnapi.ExecutionStatus
		invokes int // after a load of the state the stop saved
	}{
		{"result", &lambdaapi.InvokeOutput{StatusCode: 200, Payload: []byte(`{}`)}, nil, succeeded, 0},
		{"cut short", nil, lambdaapi.ErrServiceException("context canceled"), unchanged, 1},
		{"function error", &lambdaapi.InvokeOutput{StatusCode: 200, FunctionError: new("Unhandled"), Payload: []byte(`{"errorType":"ConnectionError","errorMessage":"refused"}`)}, nil, unchanged, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var exec string
			var sections []store.Section
			run(t, func(h *harness) {
				started, held := make(chan struct{}), make(chan struct{})
				h.answer(func(*kernel.Call, *lambdaapi.InvokeInput) (*lambdaapi.InvokeOutput, *awserr.Error) {
					close(started)
					<-held
					return tc.out, tc.err
				})
				machine := h.create("m", `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"`+h.functionArn("f")+`","End":true,`+
					`"Catch":[{"ErrorEquals":["States.ALL"],"Next":"C"}]},"C":{"Type":"Pass","End":true}}}`)
				exec = must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")}).ExecutionArn
				<-started
				before := h.history(exec)
				h.Kernel.BeginStop()
				close(held)
				h.settled()
				if d := h.describeExecution(exec); d.Status != tc.want {
					h.Errorf("execution = %s, want %s", d.Status, tc.want)
				}
				if after := h.history(exec); tc.want == unchanged && shape(after) != shape(before) {
					h.Errorf("history =\n%s\nwant it unchanged:\n%s", shape(after), shape(before))
				}
				want := "RUNNING"
				if tc.want == succeeded {
					want = "RUNNING SUCCEEDED"
				}
				if got := statuses(h, h.events()); got != want {
					h.Errorf("status change events = %s, want %s", got, want)
				}
				var err error
				if sections, err = h.svc.Export(); err != nil {
					h.Fatal(err)
				}
			})
			reinvoked(t, sections, exec, tc.invokes)
		})
	}
}

// A task that falls due while understudy stops is not invoked: Lambda
// would refuse it. It is in flight, so a load invokes it.
func TestStoppingInvokesNoTask(t *testing.T) {
	var exec string
	var sections []store.Section
	run(t, func(h *harness) {
		machine := h.legacyTaskMachine("m", h.functionArn("f"))
		h.Kernel.BeginStop()
		exec = h.start(machine, "x", nil)
		if n := len(h.invoked()); n != 0 {
			h.Errorf("Invoke calls = %d, want none", n)
		}
		if d := h.describeExecution(exec); d.Status != sfnapi.ExecutionStatusRunning {
			h.Errorf("execution = %s, want RUNNING", d.Status)
		}
		var err error
		if sections, err = h.svc.Export(); err != nil {
			h.Fatal(err)
		}
	})
	reinvoked(t, sections, exec, 1)
}

// A stop keeps a result only for the execution whose task invoked the
// function. The answer of a function that an execution dropped by a reset
// had invoked is still dropped when it arrives while understudy stops, a
// result included: the execution started after the reset under the same
// names stays RUNNING until its own function answers, and that result,
// which also arrives during the stop, is kept.
func TestStoppingDropsTheAnswerOfAnExecutionAResetDropped(t *testing.T) {
	const own = `{"from":"the execution started after the reset"}`
	for _, tc := range []struct {
		name string
		late heldAnswer
	}{
		{"result", answered(`{"from":"the dropped execution"}`)},
		{"service error", heldAnswer{err: lambdaapi.ErrServiceException("from the dropped execution")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run(t, func(h *harness) {
				held := heldInvokes(h, tc.late, answered(own))
				defer held.releaseAll()
				machine := h.legacyTaskMachine("m", h.functionArn("f"))
				must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")})
				<-held.started[0]
				h.svc.Reset(kernel.ResetScope{})
				h.Kernel.Timers().Scheduler().Clear()
				machine = h.legacyTaskMachine("m", h.functionArn("f"))
				exec := must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")}).ExecutionArn
				<-held.started[1]
				before := h.history(exec)
				h.Kernel.BeginStop()
				held.release(0)
				synctest.Wait()
				if d := h.describeExecution(exec); d.Status != sfnapi.ExecutionStatusRunning {
					h.Errorf("after the dropped execution's function answered during the stop: %s, output %s, want RUNNING: its own function has not answered", d.Status, val(d.Output))
				}
				if after := h.history(exec); shape(after) != shape(before) {
					h.Errorf("history =\n%s\nwant it unchanged:\n%s", shape(after), shape(before))
				}
				held.release(1)
				h.settled()
				if d := h.describeExecution(exec); d.Status != sfnapi.ExecutionStatusSucceeded || !sameJSON(h, val(d.Output), own) {
					h.Errorf("execution = %s, output %s, want SUCCEEDED with its own function's %s; history:\n%s",
						d.Status, val(d.Output), own, shape(h.history(exec)))
				}
			})
		})
	}
}

// A result that arrives as the kernel ends its work is still the
// function's: Run returns, and the final checkpoint is taken, only once it
// is applied and the execution's end is on the event bus.
func TestShutdownKeepsAResult(t *testing.T) {
	var (
		svc  *sfn.Service
		exec string
		bus  []busEvent
	)
	kerneltest.Run(t, func(k *kerneltest.K) {
		logs.New(k.Deps(logsapi.Service()), logs.Options{})
		h := &harness{K: k, svc: sfn.New(k.Deps(sfnapi.Service()), sfn.Options{})}
		k.Stub(eventbridgeapi.OpPutServiceEventInternal, func(_ context.Context, _ *kernel.Call, in *eventbridgeapi.PutServiceEventInternalInput) (*eventbridgeapi.PutServiceEventInternalOutput, *awserr.Error) {
			bus = append(bus, busEvent{in: *in})
			return &eventbridgeapi.PutServiceEventInternalOutput{}, nil
		})
		started := make(chan struct{})
		k.Stub(lambdaapi.OpInvoke, func(ctx context.Context, _ *kernel.Call, _ *lambdaapi.InvokeInput) (*lambdaapi.InvokeOutput, *awserr.Error) {
			close(started)
			<-ctx.Done()
			return &lambdaapi.InvokeOutput{StatusCode: 200, Payload: []byte(`{}`)}, nil
		})
		machine := h.legacyTaskMachine("m", h.functionArn("f"))
		exec = must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")}).ExecutionArn
		<-started
		svc = h.svc
	}, kerneltest.Services(sfnapi.Service(), lambdaapi.Service(), logsapi.Service(), eventbridgeapi.Service()))
	if got := statuses(t, bus); got != "RUNNING SUCCEEDED" {
		t.Errorf("status change events = %s, want RUNNING SUCCEEDED", got)
	}
	sections, err := svc.Export()
	if err != nil {
		t.Fatal(err)
	}
	reinvoked(t, sections, exec, 0)
}
