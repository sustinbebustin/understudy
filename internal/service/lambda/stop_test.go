package lambda_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/lambda/esm"
	"github.com/sustinbebustin/understudy/internal/service/lambda/runtimeapi"
	"github.com/sustinbebustin/understudy/internal/store"
)

// What Lambda's queues do once understudy is stopping
// (kernel.Kernel.BeginStop) is understudy's own contract, not AWS's
// (ADR 0023): Lambda is about to refuse invocations, and a function that
// fails may have failed on a call understudy no longer serves.

// Once understudy is stopping no step of a poller starts: a batch held for
// its batching window is not invoked when the window closes, since Lambda
// would refuse it. Its messages stay in flight, as received (ADR 0023).
func TestStoppingPollerStartsNoStep(t *testing.T) {
	rec := &recorder{}
	runESM(t, rec, func(h *execHarness) {
		url, arn := h.queue("orders", nil)
		h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{MaximumBatchingWindowInSeconds: new(int32(5))})
		h.send(url, "held")
		h.quiesce()
		if visible, inFlight := h.depth(url); visible != 0 || inFlight != 1 {
			h.Fatalf("queue holds %d visible and %d in flight, want the message held for its window", visible, inFlight)
		}
		h.Kernel.BeginStop()
		h.advancePolled(5 * time.Second)
		wantBodies(h, rec.bodies(), nil)
		if visible, inFlight := h.depth(url); visible != 0 || inFlight != 1 {
			h.Errorf("queue holds %d visible and %d in flight, want 0 and 1", visible, inFlight)
		}
	})
}

// A backlog stays in its queue unreceived once understudy is stopping. The
// batch in flight still ends: a function that succeeds has its messages
// deleted.
func TestStoppingPollerLeavesTheBacklog(t *testing.T) {
	rec := &recorder{}
	runESM(t, rec, func(h *execHarness) {
		rec.answer = func(context.Context, sqsEvent) runtimeapi.Outcome {
			h.Kernel.BeginStop()
			return runtimeapi.Success{Payload: []byte("null")}
		}
		url, arn := h.queue("orders", nil)
		h.send(url, "a", "b", "c")
		h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{BatchSize: new(int32(1))})
		h.quiesce()
		wantBodies(h, rec.bodies(), [][]string{{"a"}})
		if visible, inFlight := h.depth(url); visible != 2 || inFlight != 0 {
			h.Errorf("queue holds %d visible and %d in flight, want 2 and 0", visible, inFlight)
		}
	})
}

// A step that is filling its batch when understudy begins to stop makes no
// further receive: only the messages of the receive under way are in
// flight.
func TestStoppingPollerFillsItsBatchNoFurther(t *testing.T) {
	rec := &recorder{}
	runESM(t, rec, func(h *execHarness) {
		url, arn := h.queue("orders", nil)
		bodies := make([]string, 25)
		for i := range bodies {
			bodies[i] = "m" + strconv.Itoa(i)
		}
		h.send(url, bodies...)
		h.faultESM(sqsapi.OpReceiveMessage.Descriptor().ID, fault.Latency{Wall: time.Second})
		h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{BatchSize: new(int32(25)), MaximumBatchingWindowInSeconds: new(int32(60))})
		synctest.Wait() // the step's first receive is held
		h.Kernel.BeginStop()
		time.Sleep(time.Second)
		h.quiesce()
		if visible, inFlight := h.depth(url); visible != 15 || inFlight != 10 {
			h.Errorf("queue holds %d visible and %d in flight, want 15 and the 10 of one receive (sqs.md 7.1)", visible, inFlight)
		}
		wantBodies(h, rec.bodies(), nil)
	})
}

// asyncSections is the asynchronous queue as a snapshot saves it.
func (h *execHarness) asyncSections() []store.Section {
	h.Helper()
	release := h.Kernel.Gate().Exclusive()
	defer release()
	sections, err := h.x.AsyncQueue().Export()
	if err != nil {
		h.Fatal(err)
	}
	return sections
}

// logTo sends the kernel's diagnostics to b.
func logTo(b *bytes.Buffer) kerneltest.Option {
	return kerneltest.Log(slog.New(slog.NewTextHandler(b, nil)))
}

// wantKeptLine checks that logs has one line starting with msg when the
// stop kept the work for the next start, and none otherwise.
func wantKeptLine(t *testing.T, logs, msg string, kept bool) {
	t.Helper()
	want := 0
	if kept {
		want = 1
	}
	if got := strings.Count(logs, `msg="`+msg); got != want {
		t.Errorf("the log has %d lines %q, want %d:\n%s", got, msg, want, logs)
	}
}

// An asynchronous attempt that ends while understudy stops keeps a result
// and counts nothing else: a failure and an attempt cut short leave the
// event queued as it was, with no retry spent, no requeue that could bring
// it to its maximum age, and nothing sent. The log says that it was kept.
func TestStoppingKeepsAnAsyncResultAndCountsNoFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  runtimeapi.Outcome
		err  error
		sent string // the queue its record goes to, "" when the event stays
	}{
		{"result", runtimeapi.Success{Payload: []byte(`{}`)}, nil, successQueue},
		{"function error", runtimeapi.FunctionError{Type: "Unhandled", Payload: []byte(`{"errorType":"ConnectionError"}`)}, nil, ""},
		{"cut short", nil, errors.New("the environment was removed"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			var gate chan struct{}
			handler := func(context.Context, runtimeapi.Invocation) (runtimeapi.Outcome, error) {
				<-gate
				return tc.out, tc.err
			}
			runDestinations(t, handler, func(h *destHarness) {
				gate = make(chan struct{})
				h.createFunction("fn")
				call(h.harness, lambdaapi.OpPutFunctionEventInvokeConfig, &lambdaapi.PutFunctionEventInvokeConfigInput{
					FunctionName: "fn", MaximumRetryAttempts: new(int32(0)), MaximumEventAgeInSeconds: new(int32(60)),
					DestinationConfig: &lambdaapi.DestinationConfig{
						OnSuccess: &lambdaapi.OnSuccess{Destination: new(successQueue)},
						OnFailure: &lambdaapi.OnFailure{Destination: new(failureQueue)},
					},
				})
				h.invoke(fnEvent(`{}`))
				synctest.Wait()
				// A requeue's second of delay would bring the event to its
				// maximum age, which discards it.
				if _, err := h.Clock.Advance(59500 * time.Millisecond); err != nil {
					h.Fatal(err)
				}
				before := h.asyncSections()
				h.Kernel.BeginStop()
				close(gate)
				h.settle()
				if tc.sent != "" {
					queueTarget(h, h.onlyDelivery(), tc.sent)
					if res := h.x.AsyncQueue().Resources(h.Scope); len(res) != 0 {
						h.Errorf("queue after a result = %+v, want it empty", res)
					}
					return
				}
				if got := h.sink.lambda(); len(got) != 0 {
					h.Errorf("deliveries = %+v, want none", got)
				}
				if diff := cmp.Diff(before, h.asyncSections()); diff != "" {
					h.Errorf("the queue as a snapshot saves it changed (-before +after):\n%s", diff)
				}
			}, logTo(&logs))
			wantKeptLine(t, logs.String(), "an asynchronous Lambda invocation got no result while understudy was stopping", tc.sent == "")
		})
	}
}

// An asynchronous event accepted while understudy stops is queued and not
// attempted, so the next start attempts it.
func TestStoppingStartsNoAsyncAttempt(t *testing.T) {
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		h.Kernel.BeginStop()
		h.invoke(fnEvent(`{}`))
		h.settle()
		if n := len(s.invoked()); n != 0 {
			h.Errorf("%d attempts, want none", n)
		}
		if res := h.x.AsyncQueue().Resources(h.Scope); len(res) != 1 {
			h.Errorf("queue = %+v, want the event", res)
		}
	})
}

// A stream batch that fails while understudy stops is not discarded, though
// it has no retry left: its on-failure destination gets nothing and the
// checkpoint stays before what failed, so the next start reads it again. A
// success, and the records before the lowest a function reports, move the
// checkpoint as ever (lambda-stream-sources.md 5.5). The log says that the
// rest was kept.
func TestStoppingDiscardsNoStreamBatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(seqs []string) runtimeapi.Outcome
		passed int // how many of the three records the checkpoint passes
	}{
		{"success", func([]string) runtimeapi.Outcome { return runtimeapi.Success{Payload: []byte("null")} }, 3},
		{"function error", func([]string) runtimeapi.Outcome { return alwaysFail(streamEvent{}) }, 0},
		{"partial failure", func(seqs []string) runtimeapi.Outcome {
			return runtimeapi.Success{Payload: []byte(`{"batchItemFailures":[{"itemIdentifier":"` + seqs[1] + `"}]}`)}
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
				h.createStream(1)
				url, failed := h.queue("failed", nil)
				put := h.putAll("1", "2", "3").Records
				seqs := make([]string, len(put))
				for i := range put {
					seqs[i] = deref(put[i].SequenceNumber)
				}
				h.rec.setAnswer(func([]json.RawMessage) runtimeapi.Outcome {
					h.Kernel.BeginStop()
					return tc.answer(seqs)
				})
				m := h.mapStream(lambdaapi.CreateEventSourceMappingInput{
					MaximumRetryAttempts: new(int32(0)), DestinationConfig: onFailureTo(failed),
					FunctionResponseTypes: []lambdaapi.FunctionResponseType{"ReportBatchItemFailures"},
				})
				h.start()
				h.advancePolled(time.Minute)
				if got := h.invocations(); len(got) != 1 || !slices.Equal(got[0], []string{"1", "2", "3"}) {
					h.Fatalf("invocations received %q, want the three records once", got)
				}
				if got := h.failures(url); len(got) != 0 {
					h.Errorf("on-failure records = %+v, want none", got)
				}
				var moves []string
				for _, change := range h.mappingChanges(deref(m.EventSourceMappingArn)) {
					if _, to, _ := strings.Cut(change, "->"); strings.HasPrefix(to, "AFTER ") {
						moves = append(moves, to)
					}
				}
				var want []string
				if tc.passed > 0 {
					want = []string{"AFTER " + seqs[tc.passed-1]}
				}
				if !slices.Equal(moves, want) {
					h.Errorf("checkpoint moves = %q, want %q", moves, want)
				}
			}, logTo(&logs))
			wantKeptLine(t, logs.String(), "an event source mapping keeps the stream batch that failed while understudy was stopping", tc.passed < 3)
		})
	}
}
