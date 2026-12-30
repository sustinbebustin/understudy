package sfn_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/logsapi"
	"github.com/sustinbebustin/understudy/internal/api/sfnapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/logs"
	"github.com/sustinbebustin/understudy/internal/service/sfn"
	"github.com/sustinbebustin/understudy/internal/store"
)

// heldInvoke makes the stub Lambda hold its first invocation until release
// is called, and counts every invocation.
func heldInvoke(h *harness) (calls *atomic.Int32, started <-chan struct{}, release func()) {
	calls = new(atomic.Int32)
	start, held := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(held) }) }
	h.answer(func(_ *kernel.Call, in *lambdaapi.InvokeInput) (*lambdaapi.InvokeOutput, *awserr.Error) {
		if calls.Add(1) == 1 {
			close(start)
			<-held
		}
		return &lambdaapi.InvokeOutput{StatusCode: 200, Payload: in.Payload}, nil
	})
	return calls, start, release
}

// A Rearm that follows a reset of another account, as every admin reset
// does, does not invoke a Lambda task again while its function runs: only
// a snapshot load re-invokes (the StartExecution coverage note).
func TestRearmDoesNotInvokeARunningTaskAgain(t *testing.T) {
	run(t, func(h *harness) {
		calls, started, release := heldInvoke(h)
		defer release()
		machine := h.legacyTaskMachine("m", h.functionArn("f"))
		out := must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")})
		<-started
		other, err := aws.ParseAccountID("999999999999")
		if err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{Accounts: []aws.AccountID{other}})
		h.Kernel.Timers().Scheduler().Clear()
		h.svc.Rearm(h.Clock.Now())
		synctest.Wait()
		if n := calls.Load(); n != 1 {
			h.Errorf("Invoke calls while the first runs = %d, want 1", n)
		}
		release()
		h.settled()
		if d := h.describeExecution(out.ExecutionArn); d.Status != sfnapi.ExecutionStatusSucceeded {
			h.Errorf("execution = %s, want SUCCEEDED", d.Status)
		}
		if n := calls.Load(); n != 1 {
			h.Errorf("Invoke calls = %d, want 1", n)
		}
	})
}

// heldAnswer is how the stub Lambda answers one invocation it held.
type heldAnswer struct {
	out *lambdaapi.InvokeOutput
	err *awserr.Error
}

// answered is a function's result with the payload body.
func answered(body string) heldAnswer {
	return heldAnswer{out: &lambdaapi.InvokeOutput{StatusCode: 200, Payload: []byte(body)}}
}

// heldInvocations are the invocations a stub Lambda holds, in the order
// they arrive.
type heldInvocations struct {
	calls   atomic.Int32
	started []chan struct{}
	held    []chan struct{}
	once    []sync.Once
}

// heldInvokes makes the stub Lambda hold its invocation i, for each of
// answers, until release(i), and then give answers[i]; started[i] is closed
// when that invocation arrives. Any later invocation fails the test.
func heldInvokes(h *harness, answers ...heldAnswer) *heldInvocations {
	c := &heldInvocations{once: make([]sync.Once, len(answers))}
	for range answers {
		c.started = append(c.started, make(chan struct{}))
		c.held = append(c.held, make(chan struct{}))
	}
	h.answer(func(_ *kernel.Call, _ *lambdaapi.InvokeInput) (*lambdaapi.InvokeOutput, *awserr.Error) {
		i := int(c.calls.Add(1)) - 1
		if i >= len(answers) {
			h.Errorf("Invoke call %d, want no more than %d", i+1, len(answers))
			return nil, lambdaapi.ErrServiceException("an invocation the test did not expect")
		}
		close(c.started[i])
		<-c.held[i]
		return answers[i].out, answers[i].err
	})
	return c
}

// release lets the held invocation i answer.
func (c *heldInvocations) release(i int) {
	c.once[i].Do(func() { close(c.held[i]) })
}

// releaseAll lets every held invocation answer, so a failing test still
// lets the bubble end.
func (c *heldInvocations) releaseAll() {
	for i := range c.held {
		c.release(i)
	}
}

// A reset of the execution's own scope frees its task: an execution of the
// same name started after the reset invokes its function even while the
// dropped execution's function still runs, and waits for that invocation.
// The answer of the dropped execution's function, a result or an error, is
// dropped with it (stateful.go Reset: "the running invocations of their
// executions"; docs/guide/snapshots.md, Resetting: "A reset drops state").
func TestResetFreesTheTaskOfADroppedExecution(t *testing.T) {
	const own = `{"from":"the execution started after the reset"}`
	for _, tc := range []struct {
		name string
		late heldAnswer
	}{
		{"result", answered(`{"from":"the dropped execution"}`)},
		{"function error", heldAnswer{out: &lambdaapi.InvokeOutput{
			StatusCode: 200, FunctionError: new("Unhandled"),
			Payload: []byte(`{"errorType":"Dropped","errorMessage":"from the dropped execution"}`),
		}}},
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
				out := must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")})
				synctest.Wait()
				if n := held.calls.Load(); n != 2 {
					h.Fatalf("Invoke calls = %d, want the dropped execution's and the new one's", n)
				}
				held.release(0)
				synctest.Wait()
				if d := h.describeExecution(out.ExecutionArn); d.Status != sfnapi.ExecutionStatusRunning {
					h.Errorf("after the dropped execution's function answered: %s, output %s, want RUNNING: its own function has not answered", d.Status, val(d.Output))
				}
				held.release(1)
				h.settled()
				if d := h.describeExecution(out.ExecutionArn); d.Status != sfnapi.ExecutionStatusSucceeded || !sameJSON(h, val(d.Output), own) {
					h.Errorf("execution after the reset = %s, output %s, want SUCCEEDED with its own function's %s; history:\n%s",
						d.Status, val(d.Output), own, shape(h.history(out.ExecutionArn)))
				}
			})
		})
	}
}

// The retention expiry removes a closed execution and frees its name
// (stepfunctions-api.md 6.1) and its task: an execution started under that
// name invokes its function even while the function of the removed one,
// stopped while it ran, still runs, and takes only its own invocation's
// answer.
func TestRetentionExpiryFreesTheTaskOfAStoppedExecution(t *testing.T) {
	const own = `{"from":"the execution started after the expiry"}`
	run(t, func(h *harness) {
		held := heldInvokes(h, answered(`{"from":"the expired execution"}`), answered(own))
		defer held.releaseAll()
		machine := h.legacyTaskMachine("m", h.functionArn("f"))
		stopped := must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")}).ExecutionArn
		<-held.started[0]
		must(h, sfnapi.OpStopExecution, &sfnapi.StopExecutionInput{ExecutionArn: stopped})
		if _, err := h.Clock.Advance(90 * 24 * time.Hour); err != nil {
			h.Fatal(err)
		}
		synctest.Wait()
		wantError(h, errOf(call(h, sfnapi.OpDescribeExecution, &sfnapi.DescribeExecutionInput{ExecutionArn: stopped})),
			"ExecutionDoesNotExist", 400, "Execution Does Not Exist: '"+stopped+"'")
		out := must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")})
		synctest.Wait()
		if n := held.calls.Load(); n != 2 {
			h.Fatalf("Invoke calls = %d, want the expired execution's and the new one's", n)
		}
		held.release(0)
		synctest.Wait()
		if d := h.describeExecution(out.ExecutionArn); d.Status != sfnapi.ExecutionStatusRunning {
			h.Errorf("after the expired execution's function answered: %s, output %s, want RUNNING: its own function has not answered", d.Status, val(d.Output))
		}
		held.release(1)
		h.settled()
		if d := h.describeExecution(out.ExecutionArn); d.Status != sfnapi.ExecutionStatusSucceeded || !sameJSON(h, val(d.Output), own) {
			h.Errorf("execution after the expiry = %s, output %s, want SUCCEEDED with its own function's %s; history:\n%s",
				d.Status, val(d.Output), own, shape(h.history(out.ExecutionArn)))
		}
	})
}

// A snapshot load forgets the invocations running before it, so the answer
// of one is not applied to the loaded execution: Rearm invokes the task
// again, and that invocation's result is the task's (the StartExecution
// coverage note; stateful.go Import).
func TestSnapshotLoadDropsTheAnswerOfTheInvocationBeforeIt(t *testing.T) {
	const own = `{"from":"the invocation after the load"}`
	run(t, func(h *harness) {
		held := heldInvokes(h, answered(`{"from":"the invocation before the load"}`), answered(own))
		defer held.releaseAll()
		machine := h.legacyTaskMachine("m", h.functionArn("f"))
		out := must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")})
		<-held.started[0]
		sections, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		h.Kernel.Timers().Scheduler().Clear()
		if err := h.svc.Import(sections); err != nil {
			h.Fatalf("Import = %v", err)
		}
		h.svc.Rearm(h.Clock.Now())
		synctest.Wait()
		if n := held.calls.Load(); n != 2 {
			h.Fatalf("Invoke calls = %d, want the one before the load and the re-invoke", n)
		}
		held.release(0)
		synctest.Wait()
		if d := h.describeExecution(out.ExecutionArn); d.Status != sfnapi.ExecutionStatusRunning {
			h.Errorf("after the function invoked before the load answered: %s, output %s, want RUNNING: the re-invoked function has not answered", d.Status, val(d.Output))
		}
		held.release(1)
		h.settled()
		if d := h.describeExecution(out.ExecutionArn); d.Status != sfnapi.ExecutionStatusSucceeded || !sameJSON(h, val(d.Output), own) {
			h.Errorf("execution after the load = %s, output %s, want SUCCEEDED with the re-invoked function's %s", d.Status, val(d.Output), own)
		}
	})
}

// An Import that is refused changes no state (store.Partitioned.Import), so
// it forgets no running invocation either: the function's answer still ends
// its execution, which nothing would invoke again.
func TestAFailedImportKeepsTheRunningInvocation(t *testing.T) {
	const own = `{"from":"the running invocation"}`
	run(t, func(h *harness) {
		held := heldInvokes(h, answered(own))
		defer held.releaseAll()
		machine := h.legacyTaskMachine("m", h.functionArn("f"))
		out := must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")})
		<-held.started[0]
		sections, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		for i := range sections {
			sections[i].Version--
		}
		if _, ok := errors.AsType[*store.VersionMismatchError](h.svc.Import(sections)); !ok {
			h.Fatal("Import of sections of an older version was not refused with a VersionMismatchError")
		}
		held.release(0)
		h.settled()
		if d := h.describeExecution(out.ExecutionArn); d.Status != sfnapi.ExecutionStatusSucceeded || !sameJSON(h, val(d.Output), own) {
			h.Errorf("execution after the refused Import = %s, output %s, want SUCCEEDED with %s", d.Status, val(d.Output), own)
		}
	})
}

// A Lambda task whose invocation is cut short by the kernel stopping, as at
// shutdown before the final checkpoint, stays in flight: it is not failed,
// so a load of the state saved then invokes it again (the StartExecution
// coverage note).
func TestShutdownLeavesTheTaskInFlight(t *testing.T) {
	var (
		svc  *sfn.Service
		exec string
	)
	// The stub needs the invocation's context, which the harness's answer
	// does not see, so this kernel binds its own.
	kerneltest.Run(t, func(k *kerneltest.K) {
		logs.New(k.Deps(logsapi.Service()), logs.Options{})
		h := &harness{K: k, svc: sfn.New(k.Deps(sfnapi.Service()), sfn.Options{})}
		started := make(chan struct{})
		k.Stub(lambdaapi.OpInvoke, func(ctx context.Context, _ *kernel.Call, _ *lambdaapi.InvokeInput) (*lambdaapi.InvokeOutput, *awserr.Error) {
			close(started)
			<-ctx.Done()
			return nil, awserr.Internalf(ctx.Err())
		})
		machine := h.legacyTaskMachine("m", h.functionArn("f"))
		exec = must(h, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine, Name: new("x")}).ExecutionArn
		<-started
		svc = h.svc
	}, kerneltest.Services(sfnapi.Service(), lambdaapi.Service(), logsapi.Service()))
	sections, err := svc.Export()
	if err != nil {
		t.Fatal(err)
	}
	run(t, func(h *harness) {
		if err := h.svc.Import(sections); err != nil {
			h.Fatal(err)
		}
		h.svc.Rearm(h.Clock.Now())
		h.settled()
		if d := h.describeExecution(exec); d.Status != sfnapi.ExecutionStatusSucceeded {
			h.Errorf("execution after load = %s, want SUCCEEDED from the re-invoked task; history:\n%s", d.Status, shape(h.history(exec)))
		}
	})
}
