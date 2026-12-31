package sfn

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/sfnapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
)

// A TimerInvoke that looked its cell up before a reset and reads it after
// claims nothing for the dropped execution (store.Cell.Retired), so an
// execution started after the reset under the same names finds its task
// free and invokes its own function. The handler is taken in its two steps
// here, the Lookup and claimTask, because nothing else can put a reset
// between them: the reset holds the gate's exclusive side, as the admin API
// takes it (internal/server/admin/reset.go resetCells).
func TestAResetBeforeTheClaimLeavesTheTaskFree(t *testing.T) {
	kerneltest.Run(t, func(k *kerneltest.K) {
		s := New(k.Deps(sfnapi.Service()), Options{})
		var calls atomic.Int32
		held := make(chan struct{})
		k.Stub(lambdaapi.OpInvoke, func(_ context.Context, _ *kernel.Call, in *lambdaapi.InvokeInput) (*lambdaapi.InvokeOutput, *awserr.Error) {
			calls.Add(1)
			<-held
			return &lambdaapi.InvokeOutput{StatusCode: 200, Payload: in.Payload}, nil
		})
		start := func() {
			k.Helper()
			machine, err := k.Invoke(k.Context(), sfnapi.OpCreateStateMachine, &sfnapi.CreateStateMachineInput{
				Name:       "m",
				Definition: `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:lambda:` + k.Scope.Region.String() + `:` + k.Scope.Account.String() + `:function:f","End":true}}}`,
				RoleArn:    "arn:aws:iam::" + k.Scope.Account.String() + ":role/r",
			})
			if err != nil {
				k.Fatalf("CreateStateMachine = %v", err.Message)
			}
			if _, err := k.Invoke(k.Context(), sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine.StateMachineArn, Name: new("x")}); err != nil {
				k.Fatalf("StartExecution = %v", err.Message)
			}
			synctest.Wait()
		}
		start()
		cell, ok := s.cells.Lookup(k.Scope)
		if !ok || calls.Load() != 1 {
			k.Fatalf("before the reset: cell %t, Invoke calls %d; want the execution's cell and its task invoked", ok, calls.Load())
		}
		release := k.Kernel.Gate().Exclusive()
		s.Reset(kernel.ResetScope{})
		release()
		k.Kernel.Timers().Scheduler().Clear()

		exec := executionRef{machine: machineRef{scope: k.Scope, name: "m"}, name: "x"}
		if _, claimed := s.claimTask(cell, exec, 1); claimed {
			k.Errorf("claimTask claimed task 1 of %s in the cell the reset dropped", exec.arn())
		}
		start()
		if n := calls.Load(); n != 2 {
			k.Errorf("Invoke calls = %d, want 2: the execution started after the reset invokes its own task", n)
		}
		close(held)
		if p, err := k.Kernel.Settle(k.Context(), time.Minute); err != nil {
			k.Fatalf("Settle = %v, %v", p, err)
		}
	}, kerneltest.Services(sfnapi.Service(), lambdaapi.Service()))
}
