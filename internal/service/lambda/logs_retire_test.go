package lambda_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/iamapi"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/logsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/service/lambda/launcher"
	"github.com/sustinbebustin/understudy/internal/service/lambda/pool"
	"github.com/sustinbebustin/understudy/internal/service/lambda/pool/pooltest"
	"github.com/sustinbebustin/understudy/internal/service/lambda/runtimeapi"
	"github.com/sustinbebustin/understudy/internal/service/logs"
)

// lastWords is what a python3.13 runtime prints when its Runtime API goes
// away while it waits in GET /next, as its interface client writes it.
const lastWords = "[ERROR] [1798321623952] LAMBDA_RUNTIME Failed to get next invocation. No Response from endpoint"

// logsHarness is an execHarness over the real CloudWatch Logs service,
// whose runtimes behave as real ones do: one still running when its Runtime
// API closes prints lastWords.
type logsHarness struct {
	*execHarness
	logs *logs.Service
}

func runWithLogs(t *testing.T, handler pooltest.Handler, fn func(h *logsHarness), opts ...execOptions) {
	t.Helper()
	var svc *logs.Service
	overReal := func(c *execConfig) {
		containers, ok := c.pool.Launcher.(printingLauncher)
		if !ok {
			t.Fatalf("the harness starts containers through a %T, want printingLauncher", c.pool.Launcher)
		}
		c.pool.Runtime = dyingRuntime{Runtime: c.pool.Runtime, containers: containers}
		c.bindLogs = func(k *kerneltest.K) { svc = logs.New(k.Deps(logsapi.Service()), logs.Options{}) }
	}
	runExec(t, handler, func(h *execHarness) { fn(&logsHarness{execHarness: h, logs: svc}) }, append([]execOptions{overReal}, opts...)...)
}

// dyingRuntime opens endpoints whose runtime, if its container still runs
// when they close, prints lastWords.
type dyingRuntime struct {
	pool.Runtime
	containers printingLauncher
}

func (r dyingRuntime) Open(ctx context.Context) (pool.Endpoint, error) {
	e, err := r.Runtime.Open(ctx)
	if err != nil {
		return nil, err
	}
	return &dyingEndpoint{Endpoint: e, containers: r.containers}, nil
}

type dyingEndpoint struct {
	pool.Endpoint
	containers printingLauncher
	once       sync.Once
}

func (e *dyingEndpoint) Close() error {
	e.once.Do(func() {
		started := e.containers.Started()
		for i := range started {
			if id := started[i].Container.ID; started[i].Slot.RuntimeAPI == e.Addr() && e.containers.Running(id) {
				e.containers.output.PrintTo(id, lastWords)
			}
		}
	})
	return e.Endpoint.Close()
}

// groups names the log groups that exist.
func (h *logsHarness) groups() []string {
	h.Helper()
	out := call(h.harness, logsapi.OpDescribeLogGroups, &logsapi.DescribeLogGroupsInput{})
	names := make([]string, len(out.LogGroups))
	for i := range out.LogGroups {
		names[i] = *out.LogGroups[i].LogGroupName
	}
	return names
}

func (h *logsHarness) messages(group string) []string {
	h.Helper()
	out := call(h.harness, logsapi.OpFilterLogEvents, &logsapi.FilterLogEventsInput{LogGroupName: &group})
	messages := make([]string, len(out.Events))
	for i := range out.Events {
		messages[i] = *out.Events[i].Message
	}
	return messages
}

// count is how many messages of fn's log group are message.
func (h *logsHarness) count(message string) int {
	h.Helper()
	n := 0
	for _, m := range h.messages("/aws/lambda/fn") {
		if m == message {
			n++
		}
	}
	return n
}

func (h *logsHarness) deleteGroup(group string) {
	h.Helper()
	call(h.harness, logsapi.OpDeleteLogGroup, &logsapi.DeleteLogGroupInput{LogGroupName: group})
}

func (h *logsHarness) deleteFunction() {
	h.Helper()
	call(h.harness, lambdaapi.OpDeleteFunction, &lambdaapi.DeleteFunctionInput{FunctionName: "fn"})
}

// reset is the admin API's reset of everything: the drain, the state of
// both services dropped under the gate, and the rearm.
func (h *logsHarness) reset() {
	h.Helper()
	if err := h.x.Drain(h.Context(), kernel.ResetScope{}); err != nil {
		h.Fatal(err)
	}
	release := h.Kernel.Gate().Exclusive()
	h.svc.Reset(kernel.ResetScope{})
	h.logs.Reset(kernel.ResetScope{})
	release()
	h.x.RearmPollers()
}

// hold holds every call of op Lambda makes itself for d.
func (h *logsHarness) hold(op ref.OperationID, d time.Duration) {
	h.Helper()
	h.faultInternal(op, fault.Latency{Wall: d}, fault.Always{})
}

// resetDuring resets while an invocation of fn that has printed a line
// runs, and lets it finish once the reset waits for it.
func (h *logsHarness) resetDuring(s *script) {
	h.Helper()
	s.setDuring(func(runtimeapi.Invocation) { h.output.Print("before the reset") })
	running := h.invokeInBackground(invokeInput("fn", `{"action":"block"}`))
	synctest.Wait()
	go s.unblock()
	h.reset()
	h.wait(running)
}

// A reset leaves nothing of an invocation it waited for: "A reset drops
// state" (docs/guide/snapshots.md). The log group must not come back
// whether delivery creates it for the first time or knew it from before.
func TestAResetLeavesNoLogGroupOfARunningInvocation(t *testing.T) {
	for _, known := range []bool{false, true} {
		name := "first invocation"
		if known {
			name = "group known to delivery"
		}
		t.Run(name, func(t *testing.T) {
			s := newScript()
			runWithLogs(t, s.handle, func(h *logsHarness) {
				h.createFunction("fn")
				if known {
					h.invoke(invokeInput("fn", `{}`))
					h.settle()
				}
				// Long enough that the batch is still unwritten when the
				// invocation has ended.
				h.hold(logsapi.OpPutLogEventsInternal.Descriptor().ID, 100*time.Millisecond)
				h.resetDuring(s)
				h.settle()
				if got := h.groups(); len(got) != 0 {
					h.Fatalf("log groups after the reset = %q holding %q, want none", got, h.messages(got[0]))
				}
				// Delivery starts over in the new state.
				h.createFunction("fn")
				h.invoke(invokeInput("fn", `{}`))
				h.settle()
				if got := h.messages("/aws/lambda/fn"); len(got) == 0 || !strings.HasPrefix(got[0], "INIT_START ") {
					h.Errorf("messages of an invocation after the reset = %q, want its log from INIT_START", got)
				}
			})
		})
	}
}

// A delivery a latency rule holds past the drain does not reach the new
// state when the hold ends, and holds the reset up for a second at most.
func TestAResetWithdrawsALogDeliveryALatencyRuleHolds(t *testing.T) {
	for _, op := range []ref.OperationID{logsapi.OpCreateLogGroup.Descriptor().ID, logsapi.OpPutLogEventsInternal.Descriptor().ID} {
		t.Run(op.Name, func(t *testing.T) {
			s := newScript()
			runWithLogs(t, s.handle, func(h *logsHarness) {
				h.createFunction("fn")
				h.hold(op, time.Hour)
				start := time.Now()
				h.resetDuring(s)
				if took := time.Since(start); took > 2*time.Second {
					h.Errorf("the reset took %s, want it not to wait for the held delivery", took)
				}
				time.Sleep(2 * time.Hour)
				h.settle()
				if got := h.groups(); len(got) != 0 {
					h.Errorf("log groups after the hold ended = %q, want none", got)
				}
			})
		})
	}
}

// A drain writes what the invocations it waited for logged before it
// returns, so a reset of lambda alone, which keeps the log groups, loses
// none of it.
func TestADrainWritesTheLogsOfItsInvocations(t *testing.T) {
	s := newScript()
	runWithLogs(t, s.handle, func(h *logsHarness) {
		h.createFunction("fn")
		h.hold(logsapi.OpPutLogEventsInternal.Descriptor().ID, 100*time.Millisecond)
		s.setDuring(func(runtimeapi.Invocation) { h.output.Print("before the reset") })
		running := h.invokeInBackground(invokeInput("fn", `{"action":"block"}`))
		synctest.Wait()
		go s.unblock()
		h.drainAll()
		got := h.messages("/aws/lambda/fn")
		if len(got) != 5 || got[2] != "before the reset\n" || !strings.HasPrefix(got[4], "REPORT ") {
			h.Errorf("messages once the drain returned = %q, want the invocation's log from INIT_START to REPORT", got)
		}
		h.wait(running)
	})
}

// A drain of one account ends the log delivery of that account alone: an
// environment of another stays warm, and its next invocation is logged.
func TestADrainOfAnotherAccountKeepsLogDelivery(t *testing.T) {
	runWithLogs(t, newScript().handle, func(h *logsHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		h.settle()
		other, err := aws.ParseAccountID("111111111111")
		if err != nil {
			h.Fatal(err)
		}
		if err := h.x.Drain(h.Context(), kernel.ResetScope{Accounts: []aws.AccountID{other}}); err != nil {
			h.Fatal(err)
		}
		h.x.RearmPollers()
		h.invoke(invokeInput("fn", `{}`))
		h.settle()
		reports := 0
		for _, m := range h.messages("/aws/lambda/fn") {
			if strings.HasPrefix(m, "REPORT ") {
				reports++
			}
		}
		if n := len(h.started()); reports != 2 || n != 1 {
			h.Errorf("%d REPORT lines from %d environments, want 2 from 1", reports, n)
		}
	})
}

// A function's log group holds what the function and Lambda wrote, not what
// its runtime prints when understudy ends an environment: AWS freezes an
// idle one in GET /next and ends it with SIGKILL, so it prints nothing
// (https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtime-environment.html,
// "Shutdown phase"). Nothing the function printed before is lost.
func TestARetiredEnvironmentsLastWordsAreNotLogged(t *testing.T) {
	update := func(h *logsHarness) {
		call(h.harness, lambdaapi.OpUpdateFunctionConfiguration, &lambdaapi.UpdateFunctionConfigurationInput{FunctionName: "fn", Timeout: new(int32(9))})
		h.invoke(invokeInput("fn", `{}`))
	}
	updateCode := func(h *logsHarness) {
		call(h.harness, lambdaapi.OpUpdateFunctionCode, &lambdaapi.UpdateFunctionCodeInput{FunctionName: "fn", ZipFile: zipOf(t, "#!/bin/sh\necho v2\n")})
		h.invoke(invokeInput("fn", `{}`))
	}
	idle := func(*logsHarness) { time.Sleep(pool.DefaultIdleTimeout + time.Minute) }
	evicted := func(h *logsHarness) {
		h.createFunction("other")
		h.invoke(invokeInput("other", `{}`))
	}
	timeout := func(h *logsHarness) { h.invoke(invokeInput("fn", `{"action":"timeout"}`)) }
	for _, tc := range []struct {
		name   string
		retire func(h *logsHarness)
		opts   []execOptions
	}{
		{"UpdateFunctionConfiguration", update, nil},
		{"UpdateFunctionCode", updateCode, nil},
		{"idle timeout", idle, nil},
		{"global cap", evicted, []execOptions{globalCap(1)}},
		{"DeleteFunction", func(h *logsHarness) { h.deleteFunction() }, nil},
		{"function timeout", timeout, nil},
		{"drain", func(h *logsHarness) { h.drainAll() }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runWithLogs(t, newScript().handle, func(h *logsHarness) {
				h.createFunction("fn")
				h.invoke(invokeInput("fn", `{}`))
				h.output.Print("background work")
				synctest.Wait()
				first := h.launcher.Live()
				tc.retire(h)
				synctest.Wait()
				h.settle()
				if live := h.launcher.Live(); slices.Contains(live, first[0]) {
					h.Fatal("the environment to retire still runs")
				}
				got := h.messages("/aws/lambda/fn")
				if slices.Contains(got, lastWords+"\n") {
					h.Errorf("messages = %q, want none the runtime printed as its environment ended", got)
				}
				if !slices.Contains(got, "background work\n") {
					h.Errorf("messages = %q, want the line printed before the environment retired", got)
				}
			}, tc.opts...)
		})
	}
}

// What an invocation printed is logged however late the Docker daemon
// delivers it, also when its environment is removed as soon as it ends: no
// line is taken for the runtime's own.
func TestLateOutputOfARetiredEnvironmentIsLogged(t *testing.T) {
	const printed = 50
	for _, tc := range []struct {
		name string
		// payload is the invocation's; during runs once it has printed.
		payload string
		during  func(h *logsHarness, s *script)
	}{
		{"DeleteFunction", `{"action":"block"}`, func(h *logsHarness, s *script) { h.deleteFunction(); s.unblock() }},
		{"drain", `{"action":"block"}`, func(h *logsHarness, s *script) {
			go s.unblock()
			h.drainAll()
			// A reset of lambda alone keeps the log groups, and must find the
			// lines written once its drain returned.
			if n := h.count("line\n"); n != printed {
				h.Errorf("%d of %d lines are logged once the drain returned", n, printed)
			}
		}},
		{"function timeout", `{"action":"timeout"}`, func(*logsHarness, *script) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScript()
			runWithLogs(t, s.handle, func(h *logsHarness) {
				h.createFunction("fn")
				// The next invocation runs in a container already followed.
				h.invoke(invokeInput("fn", `{}`))
				h.output.Lag()
				s.setDuring(func(runtimeapi.Invocation) {
					for range printed {
						h.output.Print("line")
					}
				})
				running := h.invokeInBackground(invokeInput("fn", tc.payload))
				synctest.Wait()
				tc.during(h, s)
				h.wait(running)
				synctest.Wait()
				h.settle()
				if n := h.count("line\n"); n != printed {
					h.Errorf("%d of %d lines are logged, want all", n, printed)
				}
				if n := h.count(lastWords + "\n"); n != 0 {
					h.Error("the runtime's last words are logged")
				}
				if live := h.launcher.Live(); len(live) != 0 {
					h.Errorf("containers %q are left", live)
				}
			})
		})
	}
}

// A container Docker does not end when asked to loses its Runtime API all
// the same; what it prints from then on is not the function's.
func TestAnEnvironmentThatCannotBeKilledIsMuted(t *testing.T) {
	runWithLogs(t, pooltest.Echo, func(h *logsHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		h.output.Print("background work")
		synctest.Wait()
		h.launcher.FailNextKill(errors.New("daemon unavailable"))
		start := time.Now()
		h.drainAll()
		if took := time.Since(start); took != 0 {
			h.Errorf("the drain waited %s for the output of a container that was not killed", took)
		}
		h.settle()
		if h.count("background work\n") != 1 || h.count(lastWords+"\n") != 0 {
			h.Errorf("messages = %q, want the function's line and none of the runtime's", h.messages("/aws/lambda/fn"))
		}
	})
}

// An invocation admitted before a drain may start its environment after the
// drain removed the idle ones; that environment goes before the drain
// returns.
func TestADrainRemovesAnEnvironmentStartedWhileItWaits(t *testing.T) {
	runWithLogs(t, pooltest.Echo, func(h *logsHarness) {
		h.createFunction("fn")
		// The invocation reads its role before it leases an environment.
		h.hold(iamapi.OpResolveRole.Descriptor().ID, time.Second)
		running := h.invokeInBackground(invokeInput("fn", `{}`))
		synctest.Wait()
		if n := len(h.started()); n != 0 {
			h.Fatalf("%d containers started before the drain, want the invocation held ahead of its lease", n)
		}
		h.drainAll()
		h.wait(running)
		if n, live := len(h.started()), h.launcher.Live(); n != 1 || len(live) != 0 {
			h.Errorf("%d containers started and %q are left after the drain, want one and none", n, live)
		}
	})
}

// holdColdStart stops the next cold start where it makes the runtime's image
// present: after its slot is leased and before its environment enters the
// pool (Execution.lease). held closes once it is there; release lets it go
// on.
func (h *logsHarness) holdColdStart() (held <-chan struct{}, release func()) {
	entered, gate := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.images.setDuring(func() {
		once.Do(func() { close(entered) })
		<-gate
	})
	return entered, func() { close(gate) }
}

// coldStartHeld fails the test unless a cold start waits where holdColdStart
// stops it, with no container started yet.
func (h *logsHarness) coldStartHeld(held <-chan struct{}) {
	h.Helper()
	synctest.Wait()
	select {
	case <-held:
	default:
		h.Fatal("no cold start asked for its image, want the invocation held after its slot's lease")
	}
	if n := len(h.started()); n != 0 {
		h.Fatalf("%d containers started, want the invocation held ahead of the pool", n)
	}
}

// drainedAfter drains every scope and rearms the pollers, once the
// invocation running has ended, and fails the test if the drain went on
// waiting after that or left a container: an environment the drain misses
// keeps its output open, and the drain then waits ten seconds for its end.
func (h *logsHarness) drainedAfter(running <-chan *awserr.Error, drained <-chan error) {
	h.Helper()
	h.wait(running)
	ended := time.Now()
	if err := <-drained; err != nil {
		h.Fatal(err)
	}
	h.x.RearmPollers()
	if waited := time.Since(ended); waited != 0 {
		h.Errorf("the drain waited %s after its last invocation ended, want it to wait for no output of an environment it left running", waited)
	}
	if n, live := len(h.started()), h.launcher.Live(); n != 1 || len(live) != 0 {
		h.Errorf("%d containers started and %q are left after the drain, want one and none", n, live)
	}
}

// An invocation that leased its slot before a drain may still be preparing
// its code and image when the drain removes the idle environments, and puts
// its own into the pool only after that. That one goes before the drain
// returns as well: "From the moment it is called no invocation of scope
// starts ... whose environments are removed on release" (Execution.Drain),
// and a reset "is faster than a restart" (docs/guide/snapshots.md).
func TestADrainRemovesAnEnvironmentLeasedBeforeItAndStartedDuringIt(t *testing.T) {
	runWithLogs(t, pooltest.Echo, func(h *logsHarness) {
		h.createFunction("fn")
		held, release := h.holdColdStart()
		running := h.invokeInBackground(invokeInput("fn", `{}`))
		h.coldStartHeld(held)
		drained := make(chan error, 1)
		go func() { drained <- h.x.Drain(h.Context(), kernel.ResetScope{}) }()
		// The drain has removed what was idle and waits for the invocation.
		synctest.Wait()
		release()
		h.drainedAfter(running, drained)
	})
}

// A drain removes every environment of its scope, also one no generation
// owns any more: that of an invocation whose function was deleted while it
// prepared its code, which DeleteFunction could not see either.
func TestADrainRemovesAnEnvironmentItsFunctionsDeletionMissed(t *testing.T) {
	runWithLogs(t, pooltest.Echo, func(h *logsHarness) {
		h.createFunction("fn")
		held, release := h.holdColdStart()
		running := h.invokeInBackground(invokeInput("fn", `{}`))
		h.coldStartHeld(held)
		h.deleteFunction()
		release()
		drained := make(chan error, 1)
		go func() { drained <- h.x.Drain(h.Context(), kernel.ResetScope{}) }()
		h.drainedAfter(running, drained)
	})
}

// A drain that gives up waiting cannot reach the environment of an
// invocation that is still preparing its code then. That one stays, idle
// and owned by no generation, and the next drain of its scope removes it
// without waiting for its output.
func TestADrainRemovesAnEnvironmentAnEarlierDrainGaveUpOn(t *testing.T) {
	runWithLogs(t, pooltest.Echo, func(h *logsHarness) {
		h.createFunction("fn")
		held, release := h.holdColdStart()
		running := h.invokeInBackground(invokeInput("fn", `{}`))
		h.coldStartHeld(held)
		ctx, cancel := context.WithTimeout(h.Context(), time.Second)
		defer cancel()
		if err := h.x.Drain(ctx, kernel.ResetScope{}); !errors.Is(err, context.DeadlineExceeded) {
			h.Fatalf("a drain given a second while an invocation is held = %v, want it to give up waiting", err)
		}
		release()
		// The invocation ends and leaves its environment idle.
		synctest.Wait()
		drained := make(chan error, 1)
		go func() { drained <- h.x.Drain(h.Context(), kernel.ResetScope{}) }()
		h.drainedAfter(running, drained)
	})
}

// Once a client has deleted a function and its log group, in either order,
// the group does not come back by itself.
func TestADeletedLogGroupStaysDeletedWhenTheFunctionGoes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		destroy func(h *logsHarness)
	}{
		{"function first", func(h *logsHarness) { h.deleteFunction(); h.deleteGroup("/aws/lambda/fn") }},
		{"log group first", func(h *logsHarness) { h.deleteGroup("/aws/lambda/fn"); h.deleteFunction() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runWithLogs(t, pooltest.Echo, func(h *logsHarness) {
				h.createFunction("fn")
				h.invoke(invokeInput("fn", `{}`))
				h.settle()
				h.output.Print("background work")
				synctest.Wait()
				tc.destroy(h)
				time.Sleep(pool.DefaultIdleTimeout + time.Minute)
				h.settle()
				if got := h.groups(); len(got) != 0 {
					h.Errorf("log groups = %q holding %q, want none", got, h.messages(got[0]))
				}
			})
		})
	}
}

// DeleteFunction ends the environments of what it deletes, the function or
// one published version, and revokes their credentials; a running
// invocation finishes first.
func TestDeleteFunctionRemovesItsEnvironments(t *testing.T) {
	t.Run("function", func(t *testing.T) {
		s := newScript()
		runWithLogs(t, s.handle, func(h *logsHarness) {
			h.createFunction("fn")
			h.createFunction("other")
			h.invoke(invokeInput("other", `{}`))
			running := h.invokeInBackground(invokeInput("fn", `{"action":"block"}`))
			synctest.Wait()
			h.invoke(invokeInput("fn", `{}`))
			if n := len(h.launcher.Live()); n != 3 {
				h.Fatalf("%d containers run, want 3: one idle and one busy of fn, one of other", n)
			}
			h.deleteFunction()
			if n := len(h.launcher.Live()); n != 2 {
				h.Errorf("%d containers run after DeleteFunction, want 2: the busy one and other's", n)
			}
			if _, res := h.Identity.Resolve(string(h.started()[2].Credentials.AccessKeyID)); isMinted(res) {
				h.Errorf("the idle environment's key resolves as %T, want it revoked", res)
			}
			s.unblock()
			h.wait(running)
			if n := len(h.launcher.Live()); n != 1 {
				h.Errorf("%d containers run after the invocation ended, want 1: other's", n)
			}
			h.settle()
			reports := 0
			for _, m := range h.messages("/aws/lambda/fn") {
				if strings.HasPrefix(m, "REPORT ") {
					reports++
				}
			}
			if reports != 2 {
				h.Errorf("%d invocations of the deleted function logged a REPORT, want 2", reports)
			}
		})
	})
	t.Run("version", func(t *testing.T) {
		runWithLogs(t, pooltest.Echo, func(h *logsHarness) {
			h.createFunction("fn")
			version := *call(h.harness, lambdaapi.OpPublishVersion, &lambdaapi.PublishVersionInput{FunctionName: "fn"}).Version
			h.invoke(invokeInput("fn", `{}`))
			h.invoke(&lambdaapi.InvokeInput{FunctionName: "fn", Qualifier: &version})
			call(h.harness, lambdaapi.OpDeleteFunction, &lambdaapi.DeleteFunctionInput{FunctionName: "fn", Qualifier: &version})
			if n := len(h.launcher.Live()); n != 1 {
				h.Errorf("%d containers run after version %s was deleted, want $LATEST's", n, version)
			}
			h.invoke(invokeInput("fn", `{}`))
			if n := len(h.started()); n != 2 {
				h.Errorf("%d containers started, want 2: $LATEST's stayed warm", n)
			}
		})
	})
}

// An invocation of a live function creates its log group again after a
// client deleted it (ARCHITECTURE.md 14.6), in a warm environment too.
func TestAnInvocationCreatesADeletedLogGroupAgain(t *testing.T) {
	runWithLogs(t, pooltest.Echo, func(h *logsHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		h.settle()
		h.deleteGroup("/aws/lambda/fn")
		h.invoke(invokeInput("fn", `{}`))
		h.settle()
		if got := h.messages("/aws/lambda/fn"); len(got) != 3 || !strings.HasPrefix(got[0], "START ") {
			h.Errorf("messages = %q, want START, END and REPORT of the second invocation", got)
		}
	})
}

// What a function prints as it crashes between invocations is its own
// output, and is delivered: the container stopped by itself.
func TestACrashBetweenInvocationsIsStillLogged(t *testing.T) {
	runWithLogs(t, pooltest.Echo, func(h *logsHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		h.output.Print("segmentation fault")
		h.launcher.Crash(h.launcher.Live()[0], launcher.Exited{Code: 139})
		synctest.Wait()
		h.settle()
		if got := h.messages("/aws/lambda/fn"); !slices.Contains(got, "segmentation fault\n") {
			h.Errorf("messages = %q, want the line printed as the container crashed", got)
		}
	})
}
