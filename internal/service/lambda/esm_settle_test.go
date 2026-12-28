package lambda_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/iamapi"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/logsapi"
	"github.com/sustinbebustin/understudy/internal/api/snsapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/outbox"
	"github.com/sustinbebustin/understudy/internal/service/lambda/esm"
	"github.com/sustinbebustin/understudy/internal/service/lambda/runtimeapi"
	"github.com/sustinbebustin/understudy/internal/service/sns"
	"github.com/sustinbebustin/understudy/internal/service/sqs"
)

// The tests below settle the way GET /_understudy/v1/settle does: with
// Kernel.Settle alone (h.settle), never the harness's quiesce, whose
// synctest.Wait lets every woken goroutine run first. Settle answers only
// once the invocation a wake leads to has run (GLOSSARY "Settle",
// ARCHITECTURE.md 16): a wake of a mapping's poller or of the pollers'
// supervisor is tracked work until the poll it asks for is armed. Each test
// takes one of the routes a wake reaches a poller by.

// A send to a mapped queue: the wake is an effect of the SendMessage write.
func TestSettleWaitsForMappingWokenBySend(t *testing.T) {
	rec := &recorder{}
	runESM(t, rec, func(h *execHarness) {
		url, arn := h.queue("orders", nil)
		h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{})
		h.quiesce()
		h.send(url, "first")
		h.settle()
		wantBodies(h, rec.bodies(), [][]string{{"first"}})
		if visible, inFlight := h.depth(url); visible != 0 || inFlight != 0 {
			h.Fatalf("queue holds %d visible and %d in flight once settled, want none", visible, inFlight)
		}
	})
}

// A mapping created on a queue that already holds a message: the wake is
// the supervisor's, an effect of the CreateEventSourceMapping write, and
// the supervisor starts the poller and asks for its first step.
func TestSettleWaitsForMappingCreatedOnABackloggedQueue(t *testing.T) {
	rec := &recorder{}
	runESM(t, rec, func(h *execHarness) {
		url, arn := h.queue("orders", nil)
		h.send(url, "waiting")
		h.quiesce()
		h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{})
		h.settle()
		wantBodies(h, rec.bodies(), [][]string{{"waiting"}})
	})
}

// A delayed message becoming receivable under an advance: the wake comes
// from the sqs.delay timer's handler, outside any write.
func TestSettleWaitsForMappingWokenWhenADelayEnds(t *testing.T) {
	rec := &recorder{}
	runESM(t, rec, func(h *execHarness) {
		url, arn := h.queue("orders", nil)
		h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{})
		h.quiesce()
		call(h.harness, sqsapi.OpSendMessage, &sqsapi.SendMessageInput{QueueUrl: url, MessageBody: "delayed", DelaySeconds: new(int32(5))})
		h.quiesce()
		wantBodies(h, rec.bodies(), nil)
		if _, err := h.Clock.Advance(5 * time.Second); err != nil {
			h.Fatal(err)
		}
		h.settle()
		wantBodies(h, rec.bodies(), [][]string{{"delayed"}})
	})
}

// A failed batch returning to its queue under an advance: the wake comes
// from the sqs.visibility timer's handler.
func TestSettleWaitsForMappingWokenWhenAVisibilityTimeoutEnds(t *testing.T) {
	rec := &recorder{}
	fail := true
	rec.answer = func(context.Context, sqsEvent) runtimeapi.Outcome {
		if fail {
			return runtimeapi.FunctionError{Type: "Error", Payload: []byte(`{"errorMessage":"boom"}`)}
		}
		return runtimeapi.Success{Payload: []byte("null")}
	}
	runESM(t, rec, func(h *execHarness) {
		url, arn := h.queue("orders", map[sqsapi.QueueAttributeName]string{sqsapi.QueueAttributeNameVisibilityTimeout: "30"})
		h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{})
		h.quiesce()
		h.send(url, "retried")
		h.quiesce()
		wantBodies(h, rec.bodies(), [][]string{{"retried"}})
		rec.mu.Lock()
		fail = false
		rec.mu.Unlock()
		if _, err := h.Clock.Advance(30 * time.Second); err != nil {
			h.Fatal(err)
		}
		h.settle()
		wantBodies(h, rec.bodies(), [][]string{{"retried"}, {"retried"}})
	})
}

// Queue state replaced under a live mapping, as a load that leaves the
// Lambda state alone does: the wake is SQS's Rearm, for the queues the
// load left holding a visible message.
func TestSettleWaitsForMappingWokenBySQSRearm(t *testing.T) {
	rec := &recorder{}
	runESMWithQueues(t, rec, func(h *execHarness, queues *sqs.Service) {
		url, arn := h.queue("orders", nil)
		h.send(url, "kept")
		holding := h.snapshot(queues).queues
		h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{})
		h.quiesce()
		wantBodies(h, rec.bodies(), [][]string{{"kept"}})
		queues.Reset(kernel.ResetScope{})
		if err := queues.Import(holding); err != nil {
			h.Fatal(err)
		}
		queues.Rearm(h.Clock.Now())
		h.settle()
		wantBodies(h, rec.bodies(), [][]string{{"kept"}, {"kept"}})
	})
}

// Lambda state replaced beside a queue that holds a message, as a load
// that brings an enabled mapping does: RearmPollers wakes the supervisor,
// outside any write, and no other wake reaches the new poller. The queue's
// state stays, so SQS's Rearm, which a whole load runs while the drain
// still refuses invocations, has no part here.
func TestSettleWaitsForMappingsRearmedAfterALoad(t *testing.T) {
	rec := &recorder{}
	runESMWithQueues(t, rec, func(h *execHarness, queues *sqs.Service) {
		url, arn := h.queue("orders", nil)
		m := h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{})
		h.quiesce()
		enabled := h.snapshot(queues).mappings
		call(h.harness, lambdaapi.OpDeleteEventSourceMapping, &lambdaapi.DeleteEventSourceMappingInput{UUID: *m.UUID})
		h.quiesce()
		h.send(url, "waiting")
		h.quiesce()
		wantBodies(h, rec.bodies(), nil)
		if err := h.x.Drain(h.Context(), kernel.ResetScope{}); err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if err := h.svc.Import(enabled); err != nil {
			h.Fatal(err)
		}
		h.svc.Rearm(h.Clock.Now())
		h.x.RearmPollers()
		h.settle()
		wantBodies(h, rec.bodies(), [][]string{{"waiting"}})
	})
}

// A mapping disabled and enabled again while the step that saw it disabled
// still runs: the enable's pass of the supervisor finds the old poller
// registered and starts no other, and the send's wake reaches that poller
// and is lost with it. The wake that recovers both is the retiring step's
// own, of the supervisor (pollers.retire), from inside tracked work that
// then ends. The new poller's first step receives the message into its
// batching window, which is what the queue's depth shows.
func TestSettleWaitsForMappingRestartedByARetiredPoller(t *testing.T) {
	runESM(t, &recorder{}, func(h *execHarness) {
		h.Clock.Freeze()
		url, arn := h.queue("orders", nil)
		m := h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{MaximumBatchingWindowInSeconds: new(int32(60))})
		h.quiesce()
		h.send(url, "held")
		h.quiesce()
		h.faultESM(sqsapi.OpHoldVisibility.Descriptor().ID, fault.Latency{Wall: time.Second})
		call(h.harness, lambdaapi.OpUpdateEventSourceMapping, &lambdaapi.UpdateEventSourceMappingInput{UUID: *m.UUID, Enabled: new(false)})
		synctest.Wait() // the disabling step is held in the release of its batch
		call(h.harness, lambdaapi.OpUpdateEventSourceMapping, &lambdaapi.UpdateEventSourceMappingInput{UUID: *m.UUID, Enabled: new(true)})
		h.send(url, "after")
		time.Sleep(time.Second)
		h.settle()
		// "held" stays in flight until its visibility timeout ends.
		if visible, inFlight := h.depth(url); visible != 0 || inFlight != 2 {
			h.Fatalf("queue holds %d visible and %d in flight once settled, want the new poller to have received the message sent while the old one retired: 0 and 2", visible, inFlight)
		}
	})
}

// A record put to a mapped Kinesis stream: the wake is an effect of the
// PutRecord write, on the stream's shardlog.WaitKey.
func TestSettleWaitsForKinesisMappingWokenByAPut(t *testing.T) {
	runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
		h.createStream(1)
		h.mapStream(lambdaapi.CreateEventSourceMappingInput{})
		h.start()
		h.put("k", "", "first")
		h.settle()
		if got := h.invocations(); len(got) != 1 || len(got[0]) != 1 || got[0][0] != "first" {
			h.Fatalf("invocations received %q, want [[\"first\"]]", got)
		}
	})
}

// A record arriving on a mapped DynamoDB stream: the fake stream wakes the
// stream's shardlog.WaitKey directly, as the feed's write does through its
// Tx (internal/service/dynamodb/streamfeed.go).
func TestSettleWaitsForDynamoDBStreamMappingWokenByARecord(t *testing.T) {
	runStream(t, esm.StreamFidelity{}, func(h *streamHarness) {
		h.mapStream(lambdaapi.CreateEventSourceMappingInput{})
		h.start()
		h.stream.add(h.Clock.Now(), "a")
		h.settle()
		if got := h.rec.ids(); len(got) != 1 || len(got[0]) != 1 || got[0][0] != "a" {
			h.Fatalf("invocations received %q, want [[\"a\"]]", got)
		}
	})
}

// A publish to a topic whose subscribed queue is mapped: the send that
// wakes the poller is the outbox's delivery attempt, so Settle is already
// waiting, on the attempt, when the wake happens, and is woken by the
// attempt's end beside the poller. This is the flow where an untracked
// wake showed most often: it was early in 18 to 47 of 100 rounds over HTTP
// on an idle machine.
func TestSettleWaitsForMappingBehindAnSNSDelivery(t *testing.T) {
	rec := &recorder{}
	box := outbox.New()
	kerneltest.Run(t, func(k *kerneltest.K) {
		if err := box.Bind(k.Kernel, outbox.Options{}); err != nil {
			k.Fatal(err)
		}
		sqs.New(k.Deps(sqsapi.Service()), sqs.Options{})
		sns.New(k.Deps(snsapi.Service()), sns.Options{})
		withExec(k, rec.handle, nil, func(h *execHarness) {
			h.x.StartPollers()
			_, arn := h.queue("orders", nil)
			topic := call(h.harness, snsapi.OpCreateTopic, &snsapi.CreateTopicInput{Name: "events"}).TopicArn
			call(h.harness, snsapi.OpSubscribe, &snsapi.SubscribeInput{
				TopicArn: *topic, Protocol: "sqs", Endpoint: new(arn),
				Attributes: map[string]string{"RawMessageDelivery": "true"},
			})
			h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{})
			h.quiesce()
			bodies := []string{"one", "two", "three", "four", "five"}
			want := make([][]string, 0, len(bodies))
			for _, body := range bodies {
				call(h.harness, snsapi.OpPublish, &snsapi.PublishInput{TopicArn: topic, Message: body})
				h.settle()
				want = append(want, []string{body})
				wantBodies(h, rec.bodies(), want)
			}
		})
	}, kerneltest.Deliver(box), kerneltest.Services(lambdaapi.Service(), iamapi.Service(), logsapi.Service(), sqsapi.Service(), snsapi.Service()))
}

// A mapping with nothing to read holds no settle, whatever its source
// (docs/guide/streams.md "Delivering to Lambda": "an idle mapping does not
// keep /_understudy/v1/settle waiting"; ARCHITECTURE.md 16, parked waiters
// never count). The timeout runs on the bubble's wall clock, so a mapping
// that counted while idle would fail here, not hang.
func TestIdleMappingsDoNotHoldSettle(t *testing.T) {
	settled := func(h *execHarness) {
		h.Helper()
		h.quiesce()
		if pending, err := h.Kernel.Settle(h.Context(), time.Second); err != nil || len(pending) != 0 {
			h.Fatalf("Settle with an idle mapping = %v, %v; want settled with nothing pending", pending, err)
		}
	}
	t.Run("sqs", func(t *testing.T) {
		runESM(t, &recorder{}, func(h *execHarness) {
			_, arn := h.queue("orders", nil)
			h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{})
			settled(h)
		})
	})
	t.Run("kinesis", func(t *testing.T) {
		runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
			h.createStream(1)
			h.mapStream(lambdaapi.CreateEventSourceMappingInput{})
			h.start()
			settled(h.execHarness)
		})
	})
	t.Run("dynamodb stream", func(t *testing.T) {
		runStream(t, esm.StreamFidelity{}, func(h *streamHarness) {
			h.mapStream(lambdaapi.CreateEventSourceMappingInput{})
			h.start()
			settled(h.execHarness)
		})
	})
}
