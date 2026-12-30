package lambda_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/api/iamapi"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/logsapi"
	"github.com/sustinbebustin/understudy/internal/api/sfnapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
	serveradmin "github.com/sustinbebustin/understudy/internal/server/admin"
	"github.com/sustinbebustin/understudy/internal/service/lambda/pool/pooltest"
	"github.com/sustinbebustin/understudy/internal/service/lambda/runtimeapi"
	"github.com/sustinbebustin/understudy/internal/service/sfn"
	"github.com/sustinbebustin/understudy/internal/service/sqs"
	statesnapshot "github.com/sustinbebustin/understudy/internal/snapshot"
	"github.com/sustinbebustin/understudy/internal/store"
)

// The tests below load whole snapshots the way serve does, over Lambda's
// Execution and the real SQS and Step Functions services: into a running
// server through the admin API, whose load drains Lambda first, and at
// start through the Coordinator alone.

// loadHarness is the Execution's harness with the admin API over it.
type loadHarness struct {
	*execHarness
	coord *statesnapshot.Coordinator
	api   *serveradmin.Handler
}

// window is a Stateful without state. The harness lists it last, so its
// Rearm runs once every service has rearmed and before the load ends, and
// waits there until all the work the services' Rearm started has run as far
// as it can: a load as slow as one that has many blobs to release.
type window struct{}

func (window) Name() ref.ServiceID                   { return "window" }
func (window) SchemaVersion() int                    { return 1 }
func (window) Export() ([]store.Section, error)      { return nil, nil }
func (window) Import([]store.Section) error          { return nil }
func (window) Reset(kernel.ResetScope)               {}
func (window) ResetAll()                             {}
func (window) Rearm(clock.Instant)                   { synctest.Wait() }
func (window) Resources(aws.Scope) []kernel.Resource { return nil }
func (window) Scopes() []aws.Scope                   { return nil }

// whole is a service as the Coordinator loads it, which resets every scope.
type whole struct{ serveradmin.Service }

func (w whole) ResetAll() { w.Reset(kernel.ResetScope{}) }

// clockRuntime is the clock alone of what a snapshot holds around the
// cells.
type clockRuntime struct{ clock *clock.Clock }

func (r clockRuntime) Head() (statesnapshot.Head, error) {
	return statesnapshot.Head{Clock: statesnapshot.Clock{Mode: r.clock.Mode(), At: r.clock.Now()}}, nil
}

func (r clockRuntime) RestoreClock(c statesnapshot.Clock) error {
	_, err := r.clock.Restore(c.At, c.Mode)
	return err
}
func (clockRuntime) RestoreUnderGate(statesnapshot.Head) error { return nil }
func (r clockRuntime) Now() clock.Instant                      { return r.clock.Now() }

// runLoads runs fn over Lambda, whose functions handler answers, SQS and
// Step Functions. The pollers are not started: StartPollers is fn's.
func runLoads(t *testing.T, handler pooltest.Handler, fn func(h *loadHarness)) {
	t.Helper()
	kerneltest.Run(t, func(k *kerneltest.K) {
		queues := sqs.New(k.Deps(sqsapi.Service()), sqs.Options{})
		machines := sfn.New(k.Deps(sfnapi.Service()), sfn.Options{})
		k.Stub(eventbridgeapi.OpPutServiceEventInternal, func(context.Context, *kernel.Call, *eventbridgeapi.PutServiceEventInternalInput) (*eventbridgeapi.PutServiceEventInternalOutput, *awserr.Error) {
			return &eventbridgeapi.PutServiceEventInternalOutput{}, nil
		})
		withExec(k, handler, nil, func(eh *execHarness) {
			services := []serveradmin.Service{eh.svc, eh.x.AsyncQueue(), queues, machines, window{}}
			cfg := statesnapshot.Config{Gate: k.Kernel.Gate(), Blobs: eh.blobs, Runtime: clockRuntime{clock: k.Clock}, Effects: k.Kernel, Writer: "test"}
			for _, s := range services {
				cfg.Services = append(cfg.Services, whole{s})
			}
			coord, err := statesnapshot.NewCoordinator(cfg)
			if err != nil {
				k.Fatal(err)
			}
			api, err := serveradmin.New(serveradmin.Options{
				Kernel: k.Kernel, Faults: k.Faults, Access: k.Access, Snapshots: coord, Blobs: eh.blobs, Services: services, Regions: aws.KnownRegions(),
				ClockStart: func() (clock.Instant, clock.Mode) { return k.Clock.Now(), clock.Frozen{} },
				Uptime:     func() time.Duration { return time.Second },
				Drainer:    eh.x, Pollers: eh.x,
			})
			if err != nil {
				k.Fatal(err)
			}
			fn(&loadHarness{execHarness: eh, coord: coord, api: api})
		})
	}, kerneltest.Services(lambdaapi.Service(), iamapi.Service(), logsapi.Service(), sqsapi.Service(), sfnapi.Service(), eventbridgeapi.Service()))
}

// snapshots sends method /snapshots with body and returns the answer's.
func (h *loadHarness) snapshots(method string, body io.Reader) []byte {
	h.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(h.Context(), method, admin.Prefix+"/snapshots", body)
	h.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		h.Fatalf("%s /snapshots = %d %s", method, rec.Code, rec.Body)
	}
	return rec.Body.Bytes()
}

// save answers POST /snapshots' archive.
func (h *loadHarness) save() []byte {
	h.Helper()
	return h.snapshots(http.MethodPost, http.NoBody)
}

// load replaces the state with archive through PUT /snapshots, then
// settles as a client does (GET /settle).
func (h *loadHarness) load(archive []byte) {
	h.Helper()
	h.snapshots(http.MethodPut, bytes.NewReader(archive))
	h.settle()
}

// A message an archive holds visible in a mapped queue reaches the function
// as soon as the archive is loaded into a server that already polls the
// mapping (docs/guide/snapshots.md: load it to return to that moment), on
// its first receive: with maxReceiveCount 1, a receive whose invocation the
// load's own drain refused would send the message to the dead-letter queue
// without the function ever running.
func TestSnapshotLoadInvokesForAVisibleMessageOfAMappedQueue(t *testing.T) {
	rec := &recorder{}
	runLoads(t, rec.handle, func(h *loadHarness) {
		h.x.StartPollers()
		deadURL, deadARN := h.queue("jobs-dead", nil)
		url, arn := h.queue("jobs", map[sqsapi.QueueAttributeName]string{
			sqsapi.QueueAttributeNameVisibilityTimeout: "30",
			sqsapi.QueueAttributeNameRedrivePolicy:     `{"deadLetterTargetArn":"` + deadARN + `","maxReceiveCount":1}`,
		})
		h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{BatchSize: new(int32(1))})
		// The archive is saved while the function is busy, with "kept"
		// behind the message it runs for.
		answer := rec.gated()
		h.send(url, "busy")
		h.quiesceBusy()
		h.send(url, "kept")
		h.quiesceBusy()
		if visible, inFlight := h.depth(url); visible != 1 || inFlight != 1 {
			h.Fatalf("queue holds %d visible and %d in flight at the save, want 1 and 1", visible, inFlight)
		}
		archive := h.save()
		answer <- runtimeapi.Success{Payload: []byte("null")}
		answer <- runtimeapi.Success{Payload: []byte("null")}
		h.settle()
		wantBodies(h, rec.bodies(), [][]string{{"busy"}, {"kept"}})
		rec.mu.Lock()
		rec.answer = nil
		rec.mu.Unlock()

		h.load(archive)
		if got := rec.bodies(); len(got) != 3 || got[2][0] != "kept" {
			h.Errorf("invocations received %q once the load settled, want \"kept\" again after it", got)
		} else if n := rec.event(2).Records[0].Attributes["ApproximateReceiveCount"]; n != "1" {
			h.Errorf("the function received \"kept\" with ApproximateReceiveCount %s, want 1", n)
		}
		// "busy" was in flight at the save, so it waits out its visibility
		// timeout, which the save's moment had started.
		if visible, inFlight := h.depth(url); visible != 0 || inFlight != 1 {
			h.Errorf("queue holds %d visible and %d in flight once the load settled, want \"busy\" alone in flight: 0 and 1", visible, inFlight)
		}
		h.advancePolled(30 * time.Second)
		dead := h.receiveNow(deadURL)
		bodies := make([]string, len(dead))
		for i := range dead {
			bodies[i] = *dead[i].Body
		}
		if !slices.Equal(bodies, []string{"busy"}) {
			h.Errorf("the dead-letter queue holds %q, want only \"busy\", whose one receive was spent before the save", bodies)
		}
	})
}

// quiesceBusy waits until every goroutine is blocked, a function held in
// its invocation included, which a settle would wait for.
func (*loadHarness) quiesceBusy() { synctest.Wait() }

// The other work a service's Rearm starts at once on Lambda is run, not
// refused, too: an asynchronous event and a Step Functions task whose
// function was running at the save are invoked again as the load ends, with
// no retry's wait and no failed execution.
func TestSnapshotLoadRunsTheInvocationsItHoldsInFlight(t *testing.T) {
	s := newScript()
	runLoads(t, s.handle, func(h *loadHarness) {
		h.x.StartPollers()
		h.createFunction("fn")
		machine := call(h.harness, sfnapi.OpCreateStateMachine, &sfnapi.CreateStateMachineInput{
			Name: "flow", RoleArn: role,
			Definition: `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:lambda:us-east-1:000000000000:function:fn","End":true}}}`,
		})
		started := call(h.harness, sfnapi.OpStartExecution, &sfnapi.StartExecutionInput{StateMachineArn: machine.StateMachineArn, Input: new(`{"action":"block","by":"task"}`)})
		h.invoke(fnEvent(`{"action":"block","by":"event"}`))
		h.quiesceBusy()
		if got := byCaller(s); got["task"] != 1 || got["event"] != 1 {
			h.Fatalf("invocations running at the save = %v, want the task's and the event's", got)
		}
		archive := h.save()
		s.unblock()
		h.settle()

		h.load(archive)
		if got := byCaller(s); got["task"] != 2 || got["event"] != 2 {
			h.Errorf("invocations by caller once the load settled = %v, want each invoked once before the load and once after it", got)
		}
		exec := call(h.harness, sfnapi.OpDescribeExecution, &sfnapi.DescribeExecutionInput{ExecutionArn: started.ExecutionArn})
		if exec.Status != sfnapi.ExecutionStatusSucceeded {
			h.Errorf("the loaded execution is %s, want SUCCEEDED", exec.Status)
		}
	})
}

// byCaller counts the invocations s received by their events' "by".
func byCaller(s *script) map[string]int {
	n := map[string]int{}
	calls := s.invoked()
	for i := range calls {
		for _, by := range []string{"task", "event"} {
			if bytes.Contains(calls[i].Payload, []byte(`"by":"`+by+`"`)) {
				n[by]++
			}
		}
	}
	return n
}

// A poller that is running when a drain begins takes nothing more from its
// queue until RearmPollers follows: a receive whose invocation the drain
// refuses would spend one of the message's receives. A poller working
// through a backlog of the replaced state would otherwise go on receiving
// up to the instant the hold ends, and so could take a message of the
// loaded one; and a reset of Lambda alone, or a load that fails, would
// cost the backlog it leaves in the queue.
func TestADrainedMappingLeavesItsMessagesInTheQueue(t *testing.T) {
	rec := &recorder{}
	runESM(t, rec, func(h *execHarness) {
		url, arn := h.queue("jobs", nil)
		h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{BatchSize: new(int32(1))})
		h.quiesce()
		if err := h.x.Drain(h.Context(), kernel.ResetScope{}); err != nil {
			h.Fatal(err)
		}
		h.send(url, "first", "second")
		h.quiesce()
		if visible, inFlight := h.depth(url); visible != 2 || inFlight != 0 {
			h.Errorf("queue holds %d visible and %d in flight during the drain, want both messages visible", visible, inFlight)
		}
		h.x.RearmPollers()
		h.settle()
		wantBodies(h, rec.bodies(), [][]string{{"first"}, {"second"}})
		if visible, inFlight := h.depth(url); visible != 0 || inFlight != 0 {
			h.Errorf("queue holds %d visible and %d in flight after the drain, want none", visible, inFlight)
		}
	})
}

// A load at start, under --persist or --load-snapshot, drains nothing and
// finds no poller running: StartPollers comes after it, so the first poll of
// the mapping's queue finds a server that invokes.
func TestStartupLoadInvokesForAVisibleMessageOfAMappedQueue(t *testing.T) {
	rec := &recorder{}
	runLoads(t, rec.handle, func(h *loadHarness) {
		url, arn := h.queue("jobs", nil)
		h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{})
		h.send(url, "kept")
		saved, err := statesnapshot.Read(bytes.NewReader(h.save()), statesnapshot.ReadOptions{MaxBytes: 1 << 20, Schemas: h.coord.Schemas()})
		if err != nil {
			h.Fatal(err)
		}
		h.Kernel.Timers().Scheduler().Clear()
		if err := h.coord.Load(h.Context(), saved); err != nil {
			h.Fatal(err)
		}
		h.x.StartPollers()
		h.settle()
		wantBodies(h, rec.bodies(), [][]string{{"kept"}})
		if visible, inFlight := h.depth(url); visible != 0 || inFlight != 0 {
			h.Errorf("queue holds %d visible and %d in flight once settled, want none", visible, inFlight)
		}
	})
}
