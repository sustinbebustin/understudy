package lambda_test

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/service/lambda/launcher"
	"github.com/sustinbebustin/understudy/internal/service/lambda/runtimeapi"
)

// A runtime that posts an error and exits, as aws-lambda-go does on every
// panic (lambda-api.md 9.8), is gone before its container's exit is known.
// An invocation leased its environment meanwhile runs in another one, as
// on AWS: "Lambda re-initializes the extension and runtime together with
// the next invocation" (lambda-api.md 9.6,
// https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtime-environment.html).
func TestAnInvocationTheExitedRuntimeNeverTookRunsElsewhere(t *testing.T) {
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{"action":"fail"}`))
		h.runtime.Endpoints()[0].StopPolling()

		done := h.invokeInBackground(invokeInput("fn", `{"n":1}`))
		synctest.Wait()
		h.output.Print("exiting")
		h.launcher.Crash(h.launcher.Started()[0].Container.ID, launcher.Exited{Code: 1})
		h.wait(done)

		calls := s.invoked()
		if len(calls) != 2 || string(calls[1].Payload) != `{"n":1}` {
			t.Fatalf("the function saw %d events, the last %s; want the failing one, then the next once", len(calls), calls[len(calls)-1].Payload)
		}
		if started, live := len(h.started()), len(h.launcher.Live()); started != 2 || live != 1 {
			t.Errorf("started %d containers with %d live, want a second one in place of the exited one", started, live)
		}
		events := h.invocations()
		if len(events) != 2 {
			t.Fatalf("the journal holds %d invocations, want one for each Invoke", len(events))
		}
		first, second := invocationOf(t, events[0]), invocationOf(t, events[1])
		if second.Outcome != (journal.InvocationOK{}) || !second.Cold || second.Env == first.Env {
			t.Errorf("the next invocation = %+v, want a cold start in another environment than %s that succeeds", second, first.Env)
		}

		// Its log is in the second environment's stream alone, and the
		// first keeps what its runtime printed while exiting.
		h.output.End()
		synctest.Wait()
		h.settle()
		messages := h.logs.messages()
		start := "START RequestId: " + string(calls[1].RequestID) + " Version: $LATEST\n"
		at := slices.Index(messages, start)
		if at < 1 || !strings.HasPrefix(messages[at-1], "INIT_START ") || slices.Contains(messages[at+1:], start) {
			t.Errorf("messages = %q, want one %q, after the second environment's INIT_START", messages, start)
		}
		if !slices.Contains(messages, "exiting\n") {
			t.Errorf("messages = %q, want the exiting runtime's last line kept", messages)
		}
	})
}

// A runtime that dies with the event in hand fails that invocation
// (lambda-api.md 8.3): the handler may have acted on it, so understudy
// never runs it again.
func TestARuntimeThatDiesRunningAnInvocationFailsIt(t *testing.T) {
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		s.setDuring(func(runtimeapi.Invocation) {
			h.launcher.Crash(h.launcher.Started()[0].Container.ID, launcher.Exited{Code: 2})
		})
		out := h.invoke(invokeInput("fn", `{"action":"block"}`))
		calls := s.invoked()
		want := `{"errorType":"Runtime.ExitError","errorMessage":"RequestId: ` + string(calls[1].RequestID) + ` Error: Runtime exited with error: exit status 2"}`
		if out.FunctionError == nil || *out.FunctionError != "Unhandled" || string(out.Payload) != want {
			t.Errorf("Invoke = %v %s, want Unhandled %s", out.FunctionError, out.Payload, want)
		}
		if len(calls) != 2 || len(h.started()) != 1 {
			t.Errorf("the function saw %d events in %d containers, want each once in the one that died", len(calls), len(h.started()))
		}
	})
}
