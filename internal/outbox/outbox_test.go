package outbox_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/snsapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/outbox"
	"github.com/sustinbebustin/understudy/internal/policydoc"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/store"
)

const settle = time.Minute

// run runs fn against a kerneltest kernel with SQS in its registry and an
// outbox bound to it with the kernel's fault store.
func run(t *testing.T, fn func(k *kerneltest.K, o *outbox.Outbox), opts ...kerneltest.Option) {
	t.Helper()
	runWith(t, outbox.Options{}, fn, opts...)
}

func runWith(t *testing.T, oo outbox.Options, fn func(k *kerneltest.K, o *outbox.Outbox), opts ...kerneltest.Option) {
	t.Helper()
	kerneltest.Run(t, func(k *kerneltest.K) {
		o := outbox.New()
		oo.Faults = k.Faults
		if err := o.Bind(k.Kernel, oo); err != nil {
			k.Fatal(err)
		}
		fn(k, o)
	}, append([]kerneltest.Option{kerneltest.Services(sqsapi.Service(), lambdaapi.Service(), snsapi.Service())}, opts...)...)
}

// sent is one SendMessage a stub received.
type sent struct {
	at        clock.Instant
	queue     string
	in        sqsapi.SendMessageInput
	principal identity.Principal
	origin    ref.Origin
}

// recorder collects what a stub target received. Stubs run on attempt
// goroutines, so it locks.
type recorder[T any] struct {
	mu    sync.Mutex
	items []T
}

// add records v and returns how many items came before it.
func (r *recorder[T]) add(v T) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, v)
	return len(r.items) - 1
}

func (r *recorder[T]) all() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.items)
}

// queues stubs SendMessage: answer decides each call's error, and every
// call is recorded.
type queues struct {
	calls  recorder[sent]
	answer func(n int, in *sqsapi.SendMessageInput) *awserr.Error
}

// stubQueues binds the SendMessage stub with opts, such as
// resolvingQueues.
func stubQueues(k *kerneltest.K, answer func(n int, in *sqsapi.SendMessageInput) *awserr.Error, opts ...kernel.BindOption) *queues {
	q := &queues{answer: answer}
	kernel.Bind(k.Kernel.Binder(sqsapi.OpSendMessage.Descriptor().Service), sqsapi.OpSendMessage,
		func(_ context.Context, c *kernel.Call, in *sqsapi.SendMessageInput) (*sqsapi.SendMessageOutput, *awserr.Error) {
			n := q.calls.add(sent{
				at: c.Admitted(), queue: queueName(in.QueueUrl), in: *in,
				principal: c.Principal(), origin: c.Origin(),
			})
			if err := q.answer(n, in); err != nil {
				return nil, err
			}
			id := "m"
			return &sqsapi.SendMessageOutput{MessageId: &id}, nil
		}, registry.Full{}, opts...)
	if err := k.Kernel.BindErr(); err != nil {
		k.Fatalf("binding the SendMessage stub: %v", err)
	}
	return q
}

// resolvingQueues makes the SendMessage stub touch the queue its URL
// names, as SQS does, so a rule can match one queue's calls.
func resolvingQueues() kernel.BindOption {
	return kernel.WithResources(func(_ *kernel.Call, in *sqsapi.SendMessageInput) []aws.ARN {
		return []aws.ARN{arn("sqs", queueName(in.QueueUrl))}
	})
}

// queueName is the last path segment of a queue URL.
func queueName(url string) string { return url[strings.LastIndexByte(url, '/')+1:] }

func (q *queues) sent() []sent { return q.calls.all() }

// source stands for the call that produced the deliveries: a client call
// whose event is their parent.
func source(k *kerneltest.K) ref.Cause {
	var cause ref.Cause
	k.Stub(sqsapi.OpListQueues, func(_ context.Context, c *kernel.Call, _ *sqsapi.ListQueuesInput) (*sqsapi.ListQueuesOutput, *awserr.Error) {
		cause = ref.Cause{Parent: c.Event(), Trace: c.Cause().Trace}
		if cause.Trace == 0 {
			cause.Trace = c.Event()
		}
		return &sqsapi.ListQueuesOutput{}, nil
	})
	if _, err := k.Invoke(k.Context(), sqsapi.OpListQueues, &sqsapi.ListQueuesInput{}); err != nil {
		k.Fatal(err.AsError())
	}
	return cause
}

func arn(service, resource string) aws.ARN {
	return aws.ARN{Partition: "aws", Service: service, Region: "us-east-1", Account: "000000000000", Resource: resource}
}

func topic() aws.ARN { return arn("sns", "orders") }

func toQueue(name string, policy delivery.RetryPolicy) delivery.Request {
	return delivery.Request{
		Source:    topic(),
		Mechanism: delivery.SNSToSQS,
		Target:    delivery.SQSQueue{ARN: arn("sqs", name), Body: `{"Type":"Notification","Message":"hello"}`},
		Policy:    policy,
	}
}

func enqueue(k *kerneltest.K, o *outbox.Outbox, req delivery.Request, cause ref.Cause) ids.DeliveryID {
	k.Helper()
	id, err := o.Enqueue(req, cause, k.Clock.Now())
	if err != nil {
		k.Fatal(err)
	}
	return id
}

// load loads sections into o as a snapshot load does
// (snapshot.Coordinator's importCut): a reset of everything, then the
// import, both under the gate's exclusive side, where no cell can be read.
func load(k *kerneltest.K, o *outbox.Outbox, sections []store.Section) error {
	release := k.Kernel.Gate().Exclusive()
	defer release()
	o.Reset(kernel.ResetScope{})
	return o.Import(sections)
}

func settled(k *kerneltest.K) {
	k.Helper()
	if p, err := k.Kernel.Settle(k.Context(), settle); err != nil {
		k.Fatalf("Settle = %v, %v", p, err)
	}
}

func advance(k *kerneltest.K, d time.Duration) {
	k.Helper()
	if _, err := k.Clock.Advance(d); err != nil {
		k.Fatal(err)
	}
	settled(k)
}

// deliveries returns the Delivery events, in journal order.
func deliveries(k *kerneltest.K) []journal.Event {
	return k.Journal.Query(journal.Filter{Kind: journal.KindDelivery, Limit: 1000}).Events
}

func throttled(string) *awserr.Error { return sqsapi.ErrRequestThrottled("slow down") }

// A target that fails n times is retried on SNS's AWS-managed schedule: 3
// retries at once, 2 one second apart, then the exponential backoff, each
// attempt stamped with its due instant, until it succeeds.
func TestSNSManagedRetriesOnSchedule(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		const failures = 8
		q := stubQueues(k, func(n int, _ *sqsapi.SendMessageInput) *awserr.Error {
			if n < failures {
				return throttled("")
			}
			return nil
		})
		cause := source(k)
		t0 := k.Clock.Now()
		enqueue(k, o, toQueue("orders-queue", delivery.SNSManaged{}), cause)
		settled(k)
		advance(k, time.Minute)

		ms := time.Millisecond
		offsets := []time.Duration{0, 0, 0, 0, 1000 * ms, 2000 * ms, 3000 * ms, 4394 * ms, 6339 * ms}
		got := q.sent()
		if len(got) != len(offsets) {
			k.Fatalf("%d attempts, want %d", len(got), len(offsets))
		}
		for i, s := range got {
			if want := t0.Add(offsets[i]); s.at != want {
				k.Errorf("attempt %d at %v, want %v", i+1, s.at.Sub(t0), offsets[i])
			}
		}
		events := deliveries(k)
		if len(events) != len(offsets) {
			k.Fatalf("%d delivery events, want %d", len(events), len(offsets))
		}
		for i, ev := range events {
			d := detail[journal.Delivery](k, ev)
			if d.Attempt != i+1 || ev.Cause.Parent != cause.Parent || ev.At != t0.Add(offsets[i]) {
				k.Errorf("event %d = attempt %d at %v caused by %d; want attempt %d at %v caused by %d",
					i, d.Attempt, ev.At.Sub(t0), ev.Cause.Parent, i+1, offsets[i], cause.Parent)
			}
			var want journal.DeliveryOutcome = journal.Delivered{}
			if i < failures {
				want = journal.Retrying{Next: t0.Add(offsets[i+1])}
			}
			if d.Outcome != want {
				k.Errorf("attempt %d outcome = %#v, want %#v", i+1, d.Outcome, want)
			}
		}
		if r := o.Resources(k.Scope); len(r) != 0 {
			k.Errorf("Resources after delivery = %v, want none", r)
		}
	})
}

// storm makes deliveries that keep failing under several policies and
// returns each delivery's attempt instants, offset from the start.
func storm(t *testing.T, seed uint64) map[string][]time.Duration {
	t.Helper()
	var out map[string][]time.Duration
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return throttled("") })
		cause := source(k)
		t0 := k.Clock.Now()
		eb := delivery.EventBridgeTarget{MaxAge: 24 * time.Hour, MaxAttempts: 185}
		for _, name := range []string{"a", "b", "c"} {
			enqueue(k, o, toQueue("events-"+name, eb), cause)
			enqueue(k, o, toQueue("sns-"+name, delivery.SNSManaged{}), cause)
		}
		settled(k)
		for range 120 {
			advance(k, 10*time.Second)
		}
		out = map[string][]time.Duration{}
		sends := q.sent()
		for i := range sends {
			s := &sends[i]
			out[s.queue] = append(out[s.queue], s.at.Sub(t0))
		}
		for _, at := range out {
			slices.Sort(at)
		}
	}, kerneltest.Seed(seed))
	return out
}

// A retry storm replays identically under the same seed: the jitter of
// every EventBridge retry comes from the seeded source.
func TestRetryStormReplaysWithTheSameSeed(t *testing.T) {
	first, second := storm(t, 7), storm(t, 7)
	if !maps.EqualFunc(first, second, slices.Equal) {
		t.Fatalf("the same seed replayed differently:\n%v\n%v", first, second)
	}
	other := storm(t, 8)
	if slices.Equal(first["events-a"], other["events-a"]) {
		t.Errorf("seeds 7 and 8 drew the same EventBridge jitter: %v", first["events-a"])
	}
	if !slices.Equal(first["sns-a"], other["sns-a"]) {
		t.Errorf("the SNS schedule has no jitter, yet seeds 7 and 8 differ: %v, %v", first["sns-a"], other["sns-a"])
	}
}

// A missing queue is a client-side failure: no retry, and the message goes
// to the subscription's dead-letter queue at once, as the subscription would
// have received it (sns.md 7.1, 7.4). Both sends come from SNS delivery as
// sns.amazonaws.com: SQS tells messages from SNS apart by that, since the
// queue's own MaximumMessageSize does not apply to them.
func TestMissingQueueGoesToTheDLQAtOnce(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(_ int, in *sqsapi.SendMessageInput) *awserr.Error {
			if strings.HasSuffix(in.QueueUrl, "/gone") {
				return sqsapi.ErrQueueDoesNotExist("The specified queue does not exist.")
			}
			return nil
		})
		cause := source(k)
		dlq := arn("sqs", "orders-dlq")
		envelope := `{"Type":"Notification","MessageId":"m-1","TopicArn":"arn:aws:sns:us-east-1:000000000000:orders","Message":"hello","Timestamp":"2000-01-01T00:00:00.000Z"}`
		req := delivery.Request{
			Source:    topic(),
			Mechanism: delivery.SNSToSQS,
			Target:    delivery.SQSQueue{ARN: arn("sqs", "gone"), Body: envelope},
			Policy:    delivery.SNSManaged{},
			DLQ:       &dlq,
		}
		t0 := k.Clock.Now()
		enqueue(k, o, req, cause)
		settled(k)

		got := q.sent()
		if len(got) != 2 || got[0].queue != "gone" || got[1].queue != "orders-dlq" {
			k.Fatalf("sent %+v, want one attempt to gone, then the DLQ", got)
		}
		if dl := got[1]; dl.in.MessageBody != envelope || dl.at != t0 || len(dl.in.MessageAttributes) != 0 {
			k.Errorf("DLQ message = %q at %v with attributes %v, want the envelope at the attempt's instant", dl.in.MessageBody, dl.at, dl.in.MessageAttributes)
		}
		for _, s := range got {
			if s.principal != (identity.ServicePrincipal{Name: "sns.amazonaws.com"}) || s.origin != (ref.Internal{Via: ref.SNSDelivery}) {
				k.Errorf("SendMessage to %s by %v from %v, want sns.amazonaws.com over SNS delivery", s.queue, s.principal, s.origin)
			}
		}
		events := deliveries(k)
		if len(events) != 1 {
			k.Fatalf("delivery events = %+v, want one", events)
		}
		d := detail[journal.Delivery](k, events[0])
		if d.Outcome != (journal.DeadLettered{DLQ: dlq}) || d.Attempt != 1 || d.From != topic() || d.To != arn("sqs", "gone") {
			k.Errorf("delivery = %+v, want attempt 1 from the topic to gone, dead-lettered to %v", d, dlq)
		}
	})
}

// Under raw delivery the dead letter is the raw message with its
// attributes as SQS message attributes (sns.md 7.4).
func TestRawDeadLetterKeepsAttributes(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(_ int, in *sqsapi.SendMessageInput) *awserr.Error {
			if strings.HasSuffix(in.QueueUrl, "/gone") {
				return sqsapi.ErrQueueDoesNotExist("The specified queue does not exist.")
			}
			return nil
		})
		dlq := arn("sqs", "orders-dlq")
		req := delivery.Request{
			Source:    topic(),
			Mechanism: delivery.SNSToSQS,
			Target: delivery.SQSQueue{ARN: arn("sqs", "gone"), Body: "hello", Attributes: []delivery.MessageAttribute{
				{Name: "n", Value: delivery.NumberAttribute{Value: "99.12"}},
				{Name: "b", Value: delivery.BinaryAttribute{Value: []byte{2, 3, 4}}},
			}},
			Policy: delivery.SNSManaged{},
			DLQ:    &dlq,
		}
		enqueue(k, o, req, source(k))
		settled(k)
		got := q.sent()
		if len(got) != 2 {
			k.Fatalf("sent %+v, want the attempt and the dead letter", got)
		}
		attrs := got[1].in.MessageAttributes
		if n := attrs["n"]; n.DataType != "Number" || n.StringValue == nil || *n.StringValue != "99.12" {
			k.Errorf("attribute n = %+v, want Number 99.12", n)
		}
		if b := attrs["b"]; b.DataType != "Binary" || string(b.BinaryValue) != "\x02\x03\x04" {
			k.Errorf("attribute b = %+v, want Binary 02 03 04", b)
		}
		if got[1].in.MessageBody != "hello" {
			k.Errorf("DLQ body = %q, want the raw message", got[1].in.MessageBody)
		}
	})
}

// Without a dead-letter queue a client-side failure drops the message.
func TestMissingQueueWithoutDLQIsDropped(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error {
			return sqsapi.ErrQueueDoesNotExist("The specified queue does not exist.")
		})
		enqueue(k, o, toQueue("gone", delivery.SNSManaged{}), source(k))
		settled(k)
		if n := len(q.sent()); n != 1 {
			k.Errorf("%d attempts, want 1", n)
		}
		events := deliveries(k)
		if len(events) != 1 {
			k.Fatalf("delivery events = %+v, want one", events)
		}
		if d := detail[journal.Delivery](k, events[0]); !isDropped(d.Outcome) {
			k.Errorf("outcome = %#v, want Dropped", d.Outcome)
		}
	})
}

// A dead letter the dead-letter queue refuses is lost (sns.md 7.4): the
// delivery is dropped, and the journal gives both the target's and the
// dead-letter queue's errors.
func TestRefusedDeadLetterIsDroppedWithBothReasons(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(_ int, in *sqsapi.SendMessageInput) *awserr.Error {
			if strings.HasSuffix(in.QueueUrl, "/orders-dlq") {
				return sqsapi.ErrQueueDoesNotExist("the dead-letter queue is gone too")
			}
			return sqsapi.ErrQueueDoesNotExist("the target queue is gone")
		})
		dlq := arn("sqs", "orders-dlq")
		req := toQueue("gone", delivery.SNSManaged{})
		req.DLQ = &dlq
		enqueue(k, o, req, source(k))
		settled(k)
		advance(k, time.Hour)

		if got := q.sent(); len(got) != 2 || got[0].queue != "gone" || got[1].queue != "orders-dlq" {
			k.Fatalf("sent %+v, want one attempt to gone, then one to the DLQ", got)
		}
		events := deliveries(k)
		if len(events) != 1 {
			k.Fatalf("delivery events = %+v, want one", events)
		}
		d, ok := detail[journal.Delivery](k, events[0]).Outcome.(journal.Dropped)
		if !ok || !strings.Contains(d.Reason, "the target queue is gone") ||
			!strings.Contains(d.Reason, "the dead-letter queue "+dlq.String()+" refused it") ||
			!strings.Contains(d.Reason, "the dead-letter queue is gone too") {
			k.Errorf("outcome = %#v, want Dropped naming the target's error and the DLQ's refusal", d)
		}
		if r := o.Resources(k.Scope); len(r) != 0 {
			k.Errorf("Resources = %v, want the delivery gone", r)
		}
	})
}

// A FIFO delivery's dead letter keeps its group and deduplication ids in a
// FIFO dead-letter queue (sns.md 7.4).
func TestFIFODeadLetterKeepsGroupAndDedupIDs(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(_ int, in *sqsapi.SendMessageInput) *awserr.Error {
			if strings.HasSuffix(in.QueueUrl, "/orders.fifo") {
				return sqsapi.ErrQueueDoesNotExist("The specified queue does not exist.")
			}
			return nil
		})
		dlq := arn("sqs", "orders-dlq.fifo")
		req := toFIFO("g", "g1")
		req.DLQ = &dlq
		enqueue(k, o, req, source(k))
		settled(k)

		got := q.sent()
		if len(got) != 2 || got[1].queue != "orders-dlq.fifo" {
			k.Fatalf("sent %+v, want the attempt, then the dead letter", got)
		}
		in := got[1].in
		if in.MessageGroupId == nil || *in.MessageGroupId != "g" || in.MessageDeduplicationId == nil || *in.MessageDeduplicationId != "g1" {
			k.Errorf("dead letter group %v, dedup %v; want g and g1", in.MessageGroupId, in.MessageDeduplicationId)
		}
		if d := detail[journal.Delivery](k, deliveries(k)[0]); d.Outcome != (journal.DeadLettered{DLQ: dlq}) {
			k.Errorf("outcome = %#v, want DeadLettered to %v", d.Outcome, dlq)
		}
	})
}

// detail returns ev's detail as a D, failing the test when it is another
// kind.
func detail[D journal.Detail](k *kerneltest.K, ev journal.Event) D {
	k.Helper()
	d, ok := ev.Detail.(D)
	if !ok {
		k.Fatalf("event %d is %T, want %T", ev.ID, ev.Detail, d)
	}
	return d
}

func isDropped(o journal.DeliveryOutcome) bool {
	_, ok := o.(journal.Dropped)
	return ok
}

// A target operation understudy does not implement fails loudly: the
// delivery is dropped with the unimplemented message, never retried.
func TestUnimplementedTargetIsDroppedWithItsMessage(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		enqueue(k, o, toQueue("orders-queue", delivery.SNSManaged{}), source(k))
		settled(k)
		advance(k, time.Hour)
		events := deliveries(k)
		if len(events) != 1 {
			k.Fatalf("delivery events = %+v, want one", events)
		}
		d, ok := detail[journal.Delivery](k, events[0]).Outcome.(journal.Dropped)
		if !ok || !strings.Contains(d.Reason, "does not implement sqs.SendMessage") {
			k.Errorf("outcome = %#v, want Dropped naming the unimplemented operation", d)
		}
	})
}

// A Delivery-phase Drop rule discards the attempt: the target never sees
// it, the journal records the fault hit and a Dropped delivery, and the
// delivery is not retried.
func TestDeliveryPhaseDropRule(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
		rule, rerr := k.Faults.Add(fault.Rule{
			Match:   fault.Match{Mechanisms: []delivery.Mechanism{delivery.SNSToSQS}},
			Phase:   fault.Delivery,
			Action:  fault.DropDelivery{},
			Trigger: fault.NextN{N: 1},
		})
		if rerr != nil {
			k.Fatal(rerr)
		}
		cause := source(k)
		enqueue(k, o, toQueue("orders-queue", delivery.SNSManaged{}), cause)
		settled(k)
		advance(k, time.Hour)

		if got := q.sent(); len(got) != 0 {
			k.Errorf("the target received %+v, want nothing", got)
		}
		events := deliveries(k)
		if len(events) != 1 {
			k.Fatalf("delivery events = %+v, want one", events)
		}
		if d := detail[journal.Delivery](k, events[0]); !isDropped(d.Outcome) || events[0].Cause.Parent != cause.Parent {
			k.Errorf("delivery = %+v caused by %d, want Dropped caused by %d", d, events[0].Cause.Parent, cause.Parent)
		}
		hits := k.Journal.Query(journal.Filter{Kind: journal.KindFaultInjected}).Events
		if len(hits) != 1 || hits[0].Detail != (journal.FaultInjected{Rule: rule, Hit: 1, Of: 1}) {
			k.Errorf("fault events = %+v, want one hit of %s", hits, rule)
		}
	})
}

// Delivery-phase rules are evaluated in the order attempts fall due, not
// the order their goroutines run: a publish fanned out to two queues, with
// a rule that drops the next delivery, loses the delivery the outbox took
// first on every run.
func TestDeliveryPhaseRuleHitsAttemptsInDueOrder(t *testing.T) {
	for range 20 {
		run(t, func(k *kerneltest.K, o *outbox.Outbox) {
			q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
			if _, rerr := k.Faults.Add(fault.Rule{
				Match:   fault.Match{Mechanisms: []delivery.Mechanism{delivery.SNSToSQS}},
				Phase:   fault.Delivery,
				Action:  fault.DropDelivery{},
				Trigger: fault.NextN{N: 1},
			}); rerr != nil {
				k.Fatal(rerr)
			}
			cause := source(k)
			enqueue(k, o, toQueue("first", delivery.SNSManaged{}), cause)
			enqueue(k, o, toQueue("second", delivery.SNSManaged{}), cause)
			settled(k)

			if got := q.sent(); len(got) != 1 || got[0].queue != "second" {
				k.Fatalf("sent %+v, want only the second delivery: the rule drops the first one due", got)
			}
			var dropped []aws.ARN
			for _, ev := range deliveries(k) {
				if d := detail[journal.Delivery](k, ev); isDropped(d.Outcome) {
					dropped = append(dropped, d.To)
				}
			}
			if want := []aws.ARN{arn("sqs", "first")}; !slices.Equal(dropped, want) {
				k.Errorf("dropped deliveries to %v, want %v", dropped, want)
			}
		})
	}
}

// The target calls of attempts due together run in the order the attempts
// fell due, so the request-phase rules of those calls also hit in that
// order: a publish fanned out to two queues, with a rule that throttles the
// next SendMessage, throttles the delivery the outbox took first on every
// run.
func TestRequestPhaseRuleHitsTargetCallsInDueOrder(t *testing.T) {
	for range 20 {
		run(t, func(k *kerneltest.K, o *outbox.Outbox) {
			q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
			if _, rerr := k.Faults.Add(fault.Rule{
				Match:   fault.Match{Operations: []ref.OperationID{sqsapi.OpSendMessage.Descriptor().ID}},
				Phase:   fault.Request,
				Action:  fault.Throttle{},
				Trigger: fault.NextN{N: 1},
			}); rerr != nil {
				k.Fatal(rerr)
			}
			cause := source(k)
			enqueue(k, o, toQueue("first", delivery.None{}), cause)
			enqueue(k, o, toQueue("second", delivery.None{}), cause)
			settled(k)

			if got := q.sent(); len(got) != 1 || got[0].queue != "second" {
				k.Fatalf("sent %+v, want only the second delivery: the rule throttles the first one due", got)
			}
		})
	}
}

// The seeded ids a target mints for attempts due together follow the order
// the attempts fell due: under one seed, each queue of a fan-out gets the
// same message id on every run.
func TestTargetIDsFollowDueOrder(t *testing.T) {
	var first map[string]ids.MessageID
	for range 20 {
		run(t, func(k *kerneltest.K, o *outbox.Outbox) {
			var mu sync.Mutex
			got := map[string]ids.MessageID{}
			k.Stub(sqsapi.OpSendMessage, func(_ context.Context, _ *kernel.Call, in *sqsapi.SendMessageInput) (*sqsapi.SendMessageOutput, *awserr.Error) {
				id := k.Kernel.IDs().MessageID()
				mu.Lock()
				got[in.QueueUrl[strings.LastIndexByte(in.QueueUrl, '/')+1:]] = id
				mu.Unlock()
				return &sqsapi.SendMessageOutput{MessageId: new(string(id))}, nil
			})
			cause := source(k)
			for _, queue := range []string{"a", "b", "c"} {
				enqueue(k, o, toQueue(queue, delivery.SNSManaged{}), cause)
			}
			settled(k)

			mu.Lock()
			defer mu.Unlock()
			if first == nil {
				first = maps.Clone(got)
			} else if !maps.Equal(got, first) {
				k.Errorf("message ids = %v, want %v as on the first run with the same seed", got, first)
			}
		}, kerneltest.Seed(42))
	}
}

// A delivery held by a Delivery-phase latency rule does not hold up the
// attempts due after it: they reach their targets while it waits.
func TestDelayedAttemptDoesNotBlockOthers(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
		if _, rerr := k.Faults.Add(fault.Rule{
			Match:   fault.Match{Resource: fault.NewARNGlob(arn("sqs", "slow").String())},
			Phase:   fault.Delivery,
			Action:  fault.Latency{Wall: 2 * time.Second},
			Trigger: fault.NextN{N: 1},
		}); rerr != nil {
			k.Fatal(rerr)
		}
		cause := source(k)
		enqueue(k, o, toQueue("slow", delivery.SNSManaged{}), cause)
		enqueue(k, o, toQueue("fast", delivery.SNSManaged{}), cause)
		synctest.Wait()
		if got := q.sent(); len(got) != 1 || got[0].queue != "fast" {
			k.Fatalf("sent %+v while slow waits, want the delivery to fast", got)
		}
		settled(k)
		if got := q.sent(); len(got) != 2 || got[1].queue != "slow" {
			k.Errorf("sent %+v, want slow delivered once its wait ended", got)
		}
	})
}

// slowSendMessage adds a request-phase rule that holds every SendMessage
// to the queue slow for latency of wall time.
func slowSendMessage(k *kerneltest.K, latency time.Duration) {
	k.Helper()
	if _, rerr := k.Faults.Add(fault.Rule{
		Match: fault.Match{
			Operations: []ref.OperationID{sqsapi.OpSendMessage.Descriptor().ID},
			Resource:   fault.NewARNGlob(arn("sqs", "slow").String()),
		},
		Phase:   fault.Request,
		Action:  fault.Latency{Wall: latency},
		Trigger: fault.Always{},
	}); rerr != nil {
		k.Fatal(rerr)
	}
}

// A request-phase latency rule on one queue's SendMessage holds that
// target call alone: the kernel signals the delay before it waits, the
// outbox then releases the sequencer, and a delivery to another queue due
// after it is made and recorded while the latency runs (ADR 0018,
// amendment 2026-11-11).
func TestRequestPhaseLatencyDoesNotBlockOthers(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil }, resolvingQueues())
		slowSendMessage(k, 2*time.Second)
		cause := source(k)
		start := k.Clock.Wall()
		enqueue(k, o, toQueue("slow", delivery.None{}), cause)
		enqueue(k, o, toQueue("fast", delivery.None{}), cause)
		synctest.Wait()
		if got := q.sent(); len(got) != 1 || got[0].queue != "fast" {
			k.Fatalf("sent %+v while slow's SendMessage waits, want the delivery to fast", got)
		}
		if events := deliveries(k); len(events) != 1 || detail[journal.Delivery](k, events[0]).To != arn("sqs", "fast") {
			k.Fatalf("Delivery events %+v while slow's SendMessage waits, want fast's attempt recorded", events)
		}
		if waited := k.Clock.Wall().Sub(start); waited >= 2*time.Second {
			k.Fatalf("fast was delivered after %v of wall time, want before slow's 2s latency ended", waited)
		}
		settled(k)
		if got := q.sent(); len(got) != 2 || got[1].queue != "slow" {
			k.Errorf("sent %+v, want slow delivered once its latency ended", got)
		}
		if waited := k.Clock.Wall().Sub(start); waited < 2*time.Second {
			k.Errorf("slow was delivered after %v of wall time, want its 2s latency waited out", waited)
		}
	})
}

// Releasing the sequencer on a request-phase latency keeps the fault draws
// in sequencer order, because the kernel evaluates every request-phase rule
// before it signals: under one seed, a Probability rule on SendMessage hits
// the same attempts whether or not a latency rule delays one of them.
func TestRequestPhaseLatencyKeepsSeededFaultHits(t *testing.T) {
	names := []string{"a", "b", "slow", "c", "d", "e", "f", "g", "h"}
	delivered := func(latency bool) []string {
		var got []string
		run(t, func(k *kerneltest.K, o *outbox.Outbox) {
			q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil }, resolvingQueues())
			// Added first, so it is the same rule, on the same seeded stream,
			// in both runs.
			if _, rerr := k.Faults.Add(fault.Rule{
				Match:   fault.Match{Operations: []ref.OperationID{sqsapi.OpSendMessage.Descriptor().ID}},
				Phase:   fault.Request,
				Action:  fault.Throttle{},
				Trigger: fault.Probability{P: 0.5},
			}); rerr != nil {
				k.Fatal(rerr)
			}
			if latency {
				slowSendMessage(k, 2*time.Second)
			}
			cause := source(k)
			for _, name := range names {
				enqueue(k, o, toQueue(name, delivery.None{}), cause)
			}
			settled(k)
			for _, s := range q.sent() {
				if s.queue != "slow" {
					got = append(got, s.queue)
				}
			}
			slices.Sort(got)
		}, kerneltest.Seed(42))
		return got
	}
	want := delivered(false)
	if len(want) == 0 || len(want) == len(names)-1 {
		t.Fatalf("delivered %v without the latency rule: the seed must throttle some attempts and not others", want)
	}
	for range 10 {
		if got := delivered(true); !slices.Equal(got, want) {
			t.Errorf("delivered %v with slow's SendMessage delayed, want %v as without the delay", got, want)
		}
	}
}

// A direct call under the same rule waits out the latency before it
// returns: only a delivery attempt's target call lets the outbox move on
// early.
func TestRequestPhaseLatencyHoldsADirectCall(t *testing.T) {
	run(t, func(k *kerneltest.K, _ *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil }, resolvingQueues())
		slowSendMessage(k, 2*time.Second)
		start := k.Clock.Wall()
		url := "https://sqs.us-east-1.amazonaws.com/000000000000/slow"
		if _, err := k.Invoke(k.Context(), sqsapi.OpSendMessage, &sqsapi.SendMessageInput{QueueUrl: url, MessageBody: "hello"}); err != nil {
			k.Fatal(err.AsError())
		}
		if waited := k.Clock.Wall().Sub(start); waited < 2*time.Second {
			k.Errorf("the call returned after %v of wall time, want its 2s latency waited out", waited)
		}
		if got := q.sent(); len(got) != 1 || got[0].queue != "slow" {
			k.Errorf("sent %+v, want the one SendMessage to slow", got)
		}
		if hits := k.Journal.Query(journal.Filter{Kind: journal.KindFaultInjected}).Events; len(hits) != 1 {
			k.Errorf("fault events = %+v, want one", hits)
		}
	})
}

// call is one internal call a stub target received: who made it and how.
type call[In any] struct {
	in        In
	at        clock.Instant
	principal identity.Principal
	origin    ref.Origin
}

// SNS invokes a subscribed function asynchronously with the Records event
// as sns.amazonaws.com (lambda-events.md 4); a missing function is a
// client-side failure that goes to the subscription's dead-letter queue.
// The dead letter is the SQS-style envelope SNS built (sns.md 7.4), handed
// over as Request.DLQMessage and sent as it is, not the Lambda event.
func TestSNSToLambda(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		var invokes recorder[call[lambdaapi.InvokeInput]]
		k.Stub(lambdaapi.OpInvoke, func(_ context.Context, c *kernel.Call, in *lambdaapi.InvokeInput) (*lambdaapi.InvokeOutput, *awserr.Error) {
			invokes.add(call[lambdaapi.InvokeInput]{in: *in, at: c.Admitted(), principal: c.Principal(), origin: c.Origin()})
			if strings.HasSuffix(in.FunctionName, ":gone") {
				return nil, lambdaapi.ErrResourceNotFoundException("Function not found: " + in.FunctionName)
			}
			return &lambdaapi.InvokeOutput{StatusCode: 202}, nil
		})
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
		cause := source(k)
		dlq := arn("sqs", "orders-dlq")
		event := []byte(`{"Records":[{"EventSource":"aws:sns"}]}`)
		envelope := `{"Type":"Notification","MessageId":"m-1","TopicArn":"arn:aws:sns:us-east-1:000000000000:orders","Message":"hello","Timestamp":"2000-01-01T00:00:00.000Z"}`
		toFunction := func(name string) delivery.Request {
			return delivery.Request{
				Source:     topic(),
				Mechanism:  delivery.SNSToLambda,
				Target:     delivery.LambdaFunction{ARN: arn("lambda", "function:"+name), Event: event, Invocation: delivery.InvocationEvent},
				Policy:     delivery.SNSManaged{},
				DLQ:        &dlq,
				DLQMessage: &delivery.DeadLetterMessage{Body: envelope},
			}
		}
		enqueue(k, o, toFunction("worker"), cause)
		settled(k)
		enqueue(k, o, toFunction("gone"), cause)
		settled(k)

		calls := invokes.all()
		if len(calls) != 2 {
			k.Fatalf("invokes = %+v, want one per delivery", calls)
		}
		got := calls[0]
		if got.in.FunctionName != arn("lambda", "function:worker").String() || got.in.InvocationType == nil ||
			*got.in.InvocationType != lambdaapi.InvocationTypeEvent || !bytes.Equal(got.in.Payload, event) {
			k.Errorf("Invoke input = %+v, want an Event invoke of worker with the event", got.in)
		}
		if got.principal != (identity.ServicePrincipal{Name: "sns.amazonaws.com"}) || got.origin != (ref.Internal{Via: ref.SNSDelivery}) {
			k.Errorf("Invoke by %v from %v, want sns.amazonaws.com over SNS delivery", got.principal, got.origin)
		}
		sentToDLQ := q.sent()
		if len(sentToDLQ) != 1 || sentToDLQ[0].queue != "orders-dlq" {
			k.Fatalf("dead letters = %+v, want one in orders-dlq", sentToDLQ)
		}
		if dl := sentToDLQ[0].in; dl.MessageBody != envelope || len(dl.MessageAttributes) != 0 {
			k.Errorf("dead letter = %q with attributes %v, want the envelope SNS built", dl.MessageBody, dl.MessageAttributes)
		}
	})
}

// An EventBridge target topic gets a Publish of the event as
// events.amazonaws.com.
func TestEventsToSNS(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		var publishes recorder[call[snsapi.PublishInput]]
		k.Stub(snsapi.OpPublish, func(_ context.Context, c *kernel.Call, in *snsapi.PublishInput) (*snsapi.PublishOutput, *awserr.Error) {
			publishes.add(call[snsapi.PublishInput]{in: *in, at: c.Admitted(), principal: c.Principal(), origin: c.Origin()})
			id := "m"
			return &snsapi.PublishOutput{MessageId: &id}, nil
		})
		rule := arn("events", "rule/nightly")
		req := delivery.Request{
			Source:    rule,
			Mechanism: delivery.EventsToSNS,
			Target: delivery.SNSTopic{ARN: topic(), Message: `{"version":"0"}`, Subject: "nightly", Attributes: []delivery.MessageAttribute{
				{Name: "kind", Value: delivery.StringAttribute{Value: "scheduled"}},
			}},
			Policy: delivery.EventBridgeTarget{MaxAge: 24 * time.Hour, MaxAttempts: 185},
		}
		t0 := k.Clock.Now()
		enqueue(k, o, req, source(k))
		settled(k)
		calls := publishes.all()
		if len(calls) != 1 {
			k.Fatalf("publishes = %+v, want one", calls)
		}
		got := calls[0]
		if got.in.TopicArn == nil || *got.in.TopicArn != topic().String() || got.in.Message != `{"version":"0"}` ||
			got.in.Subject == nil || *got.in.Subject != "nightly" || got.at != t0 {
			k.Errorf("Publish input = %+v at %v, want the event to orders at %v", got.in, got.at, t0)
		}
		if a := got.in.MessageAttributes["kind"]; a.DataType != "String" || a.StringValue == nil || *a.StringValue != "scheduled" {
			k.Errorf("attribute kind = %+v, want String scheduled", a)
		}
		if got.principal != (identity.ServicePrincipal{Name: "events.amazonaws.com"}) || got.origin != (ref.Internal{Via: ref.EventsTarget}) {
			k.Errorf("Publish by %v from %v, want events.amazonaws.com over an EventBridge target", got.principal, got.origin)
		}
	})
}

// Whichever service publishes to a topic, the Publish carries understudy's
// own endpoint, since no client is behind it, so the links SNS writes into
// the envelopes are absolute, as AWS recorded them for Lambda, an alarm and
// a schedule (testdata/parity/sqs/LDL-05/02-receive.json,
// testdata/parity/sqs/CWA-12/receive-1.json,
// testdata/parity/sqs/SCH/07-recv-sns-1.json).
func TestEveryPublishToATopicCarriesUnderstudysEndpoint(t *testing.T) {
	target := delivery.SNSTopic{ARN: topic(), Message: "{}"}
	events := delivery.EventBridgeTarget{MaxAge: 24 * time.Hour, MaxAttempts: 185}
	for _, m := range delivery.Mechanisms() {
		if m.Target() != "sns" {
			continue
		}
		t.Run(m.String(), func(t *testing.T) {
			run(t, func(k *kerneltest.K, o *outbox.Outbox) {
				var got recorder[kernel.Endpoint]
				k.Stub(snsapi.OpPublish, func(_ context.Context, c *kernel.Call, _ *snsapi.PublishInput) (*snsapi.PublishOutput, *awserr.Error) {
					got.add(c.Endpoint())
					return &snsapi.PublishOutput{MessageId: new("m")}, nil
				})
				var req delivery.Request
				switch m { //nolint:exhaustive // the default fails on a mechanism that lands in SNS and has no request here
				case delivery.S3ToSNS:
					req = delivery.Request{Source: aws.ARN{Partition: "aws", Service: "s3", Resource: "uploads"}, SourceAccount: k.Scope.Account, Mechanism: m, Target: target, Policy: delivery.S3Notification{}}
				case delivery.EventsToSNS:
					req = delivery.Request{Source: arn("events", "rule/nightly"), Mechanism: m, Target: target, Policy: events}
				case delivery.LambdaToSNS, delivery.ESMToSNS:
					req = fromWorker(m, target, delivery.DestinationRecord)
				case delivery.CloudWatchToSNS:
					req = alarmNotification(k)
				case delivery.SchedulerToSNS:
					req = toSchedulerTarget(m, target, topic(), target.Message, delivery.PermanentNotRetried, 185, nil)
				default:
					k.Fatalf("%s lands in SNS but this test builds no request for it", m)
				}
				enqueue(k, o, req, source(k))
				settled(k)
				if want := []kernel.Endpoint{kerneltest.OwnEndpoint()}; !slices.Equal(got.all(), want) {
					k.Errorf("Publish endpoints = %v, want %v", got.all(), want)
				}
			})
		})
	}
}

// A Delivery-phase latency rule holds the attempt for wall time, which a
// frozen emulator clock cannot stretch, then lets it through.
func TestDeliveryPhaseLatencyRule(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
		if _, rerr := k.Faults.Add(fault.Rule{Phase: fault.Delivery, Action: fault.Latency{Wall: 2 * time.Second}, Trigger: fault.Always{}}); rerr != nil {
			k.Fatal(rerr)
		}
		t0 := k.Clock.Now()
		start := k.Clock.Wall()
		enqueue(k, o, toQueue("orders-queue", delivery.SNSManaged{}), source(k))
		settled(k)
		if waited := k.Clock.Wall().Sub(start); waited < 2*time.Second {
			k.Errorf("the attempt waited %v of wall time, want 2s", waited)
		}
		if got := q.sent(); len(got) != 1 || got[0].at != t0 {
			k.Errorf("sent %+v, want one attempt stamped %v", got, t0)
		}
		if hits := k.Journal.Query(journal.Filter{Kind: journal.KindFaultInjected}).Events; len(hits) != 1 {
			k.Errorf("fault events = %+v, want one", hits)
		}
	})
}

// Pending deliveries survive a snapshot: after a load into a new kernel,
// Rearm fires each at the instant it was due, with its attempt count kept.
func TestSnapshotThenRearmFiresAtTheRightInstants(t *testing.T) {
	var sections []store.Section
	var t0, ebRetry clock.Instant
	eb := delivery.EventBridgeTarget{MaxAge: time.Hour, MaxAttempts: 3}
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return throttled("") })
		cause := source(k)
		t0 = k.Clock.Now()
		enqueue(k, o, toQueue("sns-queue", delivery.SNSManaged{}), cause)
		enqueue(k, o, toQueue("events-queue", eb), cause)
		settled(k)
		if r := o.Resources(k.Scope); len(r) != 2 {
			k.Fatalf("Resources = %v, want both deliveries pending", r)
		}
		events := deliveries(k)
		for i := range events {
			if d := detail[journal.Delivery](k, events[i]); d.To.Resource == "events-queue" {
				r, ok := d.Outcome.(journal.Retrying)
				if !ok || d.Attempt != 1 {
					k.Fatalf("EventBridge delivery = %+v, want attempt 1 retrying", d)
				}
				ebRetry = r.Next
			}
		}
		if ebRetry.IsZero() {
			k.Fatal("no EventBridge attempt was journaled")
		}
		var err error
		if sections, err = o.Export(); err != nil {
			k.Fatal(err)
		}
	})
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
		if err := load(k, o, sections); err != nil {
			k.Fatal(err)
		}
		if k.Clock.Now() != t0 {
			k.Fatalf("the second kernel starts at %v, want %v", k.Clock.Now(), t0)
		}
		o.Rearm(k.Clock.Now())
		settled(k)
		if got := q.sent(); len(got) != 0 {
			k.Fatalf("attempts before they are due: %+v", got)
		}
		advance(k, time.Hour)
		got := q.sent()
		if len(got) != 2 {
			k.Fatalf("sent %+v, want one attempt per delivery", got)
		}
		for _, s := range got {
			switch s.queue {
			case "sns-queue":
				if want := t0.Add(time.Second); s.at != want {
					k.Errorf("SNS retry at %v, want %v: the fifth attempt, 1 s after the immediate retries", s.at, want)
				}
			case "events-queue":
				if s.at != ebRetry {
					k.Errorf("EventBridge retry at %v, want %v, the instant the first kernel scheduled", s.at, ebRetry)
				}
			}
		}
		for _, ev := range deliveries(k) {
			d := detail[journal.Delivery](k, ev)
			if want := map[string]int{"sns-queue": 5, "events-queue": 2}[d.To.Resource]; d.Attempt != want {
				k.Errorf("attempt to %s numbered %d, want %d", d.To.Resource, d.Attempt, want)
			}
		}
		if r := o.Resources(k.Scope); len(r) != 0 {
			k.Errorf("Resources after delivery = %v, want none", r)
		}
	})
}

// Settle counts an attempt in progress and returns once it completes.
func TestSettleWaitsForAnAttempt(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		release := make(chan struct{})
		stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error {
			<-release
			return nil
		})
		enqueue(k, o, toQueue("orders-queue", delivery.SNSManaged{}), source(k))
		done := make(chan error, 1)
		go func() {
			_, err := k.Kernel.Settle(context.Background(), settle)
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			k.Fatalf("Settle returned (%v) while the attempt was in progress", err)
		default:
		}
		close(release)
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				k.Errorf("Settle = %v, want nothing pending", err)
			}
		default:
			k.Fatal("Settle did not return once the attempt completed")
		}
		if n := len(deliveries(k)); n != 1 {
			k.Errorf("%d delivery events, want 1", n)
		}
	})
}

// Rearm while an attempt is in flight (a reset of another service, a clock
// reset, a failed snapshot load) re-arms the running delivery at its due
// instant, which is past. The stale timer must not start a second attempt:
// the target receives the delivery once.
func TestRearmDuringAnAttemptDoesNotDuplicateIt(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		release := make(chan struct{})
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error {
			<-release
			return nil
		})
		enqueue(k, o, toQueue("orders-queue", delivery.SNSManaged{}), source(k))
		synctest.Wait()
		if n := len(q.sent()); n != 1 {
			k.Fatalf("%d attempts in progress, want 1", n)
		}

		o.Rearm(k.Clock.Now())
		synctest.Wait()
		if n := len(q.sent()); n != 1 {
			k.Errorf("%d attempts in progress after Rearm, want still 1", n)
		}
		close(release)
		settled(k)
		advance(k, time.Hour)

		if n := len(q.sent()); n != 1 {
			k.Errorf("%d attempts, want 1", n)
		}
		if events := deliveries(k); len(events) != 1 {
			k.Errorf("delivery events = %+v, want 1", events)
		}
		if r := o.Resources(k.Scope); len(r) != 0 {
			k.Errorf("Resources = %v, want nothing pending once delivered", r)
		}
	})
}

// A reset that drops a delivery while its attempt runs discards the
// attempt's outcome: nothing claims a retry that was never scheduled, and
// the delivery is not attempted again.
func TestResetDuringAnAttemptJournalsNothing(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		release := make(chan struct{})
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error {
			<-release
			return throttled("")
		})
		enqueue(k, o, toQueue("orders-queue", delivery.SNSManaged{}), source(k))
		synctest.Wait()
		if n := len(q.sent()); n != 1 {
			k.Fatalf("%d attempts in progress, want 1", n)
		}
		o.Reset(kernel.ResetScope{})
		close(release)
		settled(k)
		advance(k, time.Hour)

		if events := deliveries(k); len(events) != 0 {
			k.Errorf("delivery events = %+v, want none for a delivery reset mid-attempt", events)
		}
		if n := len(q.sent()); n != 1 {
			k.Errorf("%d attempts, want only the one the reset interrupted", n)
		}
		if r := o.Resources(k.Scope); len(r) != 0 {
			k.Errorf("Resources = %v, want nothing pending after the reset", r)
		}
	})
}

// A snapshot load while an attempt runs can bring back the same delivery at
// the same attempt. The attempt's outcome belongs to the world it started
// in, so it changes and journals nothing, and the reloaded delivery stays
// pending until Rearm attempts it afresh.
func TestSnapshotLoadDuringAnAttemptJournalsNothing(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		release := make(chan struct{})
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error {
			<-release
			return nil
		})
		enqueue(k, o, toQueue("orders-queue", delivery.SNSManaged{}), source(k))
		synctest.Wait()
		if n := len(q.sent()); n != 1 {
			k.Fatalf("%d attempts in progress, want 1", n)
		}
		sections, err := o.Export()
		if err != nil {
			k.Fatal(err)
		}
		if err := load(k, o, sections); err != nil {
			k.Fatal(err)
		}
		close(release)
		settled(k)
		if events := deliveries(k); len(events) != 0 {
			k.Errorf("delivery events = %+v, want none from the attempt the load overtook", events)
		}
		if r := o.Resources(k.Scope); len(r) != 1 {
			k.Fatalf("Resources = %v, want the reloaded delivery pending", r)
		}

		o.Rearm(k.Clock.Now())
		settled(k)
		if n := len(q.sent()); n != 2 {
			k.Errorf("%d attempts, want the overtaken one and one after Rearm", n)
		}
		if events := deliveries(k); len(events) != 1 {
			k.Errorf("delivery events = %+v, want one, from the attempt after Rearm", events)
		}
		if r := o.Resources(k.Scope); len(r) != 0 {
			k.Errorf("Resources = %v, want nothing pending once delivered", r)
		}
	})
}

// queuedBehindOne enqueues deliveries to the queues first, second and
// third, whose stored policies would deny SNS, so each attempt that runs
// journals an Advisory. The three fall due together, so all are claimed and
// join the sequencer: the attempt to first is inside its target call until
// release is closed, and the other two wait behind it, having made no call.
// fn runs in that state.
func queuedBehindOne(t *testing.T, fn func(k *kerneltest.K, o *outbox.Outbox, q *queues, release chan<- struct{})) {
	t.Helper()
	names := []string{"first", "second", "third"}
	locked := policies{}
	for _, n := range names {
		locked[arn("sqs", n)] = nil
	}
	runWith(t, outbox.Options{Policies: locked}, func(k *kerneltest.K, o *outbox.Outbox) {
		release := make(chan struct{})
		q := stubQueues(k, func(n int, _ *sqsapi.SendMessageInput) *awserr.Error {
			if n == 0 {
				<-release
			}
			return nil
		})
		cause := source(k)
		for _, n := range names {
			enqueue(k, o, toQueue(n, delivery.SNSManaged{}), cause)
		}
		synctest.Wait()
		if got := q.sent(); len(got) != 1 || got[0].queue != "first" {
			k.Fatalf("target calls = %+v, want only the attempt to first in progress: the sequencer runs them one at a time", got)
		}
		fn(k, o, q, release)
	})
}

// sentTo counts the SendMessage calls each queue received.
func sentTo(q *queues) map[string]int {
	got := map[string]int{}
	calls := q.sent()
	for i := range calls {
		got[calls[i].queue]++
	}
	return got
}

// advisories returns the Advisory events, in journal order.
func advisories(k *kerneltest.K) []journal.Event {
	return k.Journal.Query(journal.Filter{Kind: journal.KindAdvisory}).Events
}

// A reset drops state (docs/guide/snapshots.md, "Resetting"), the deliveries
// pending into it included. An attempt still waiting on the sequencer when
// the reset lands has made no call yet, so it neither advises nor calls its
// target: a queue created under the same name after the reset receives
// nothing from before it. Only the call already in progress, which no reset
// can recall, reaches its queue.
func TestResetStopsQueuedAttempts(t *testing.T) {
	queuedBehindOne(t, func(k *kerneltest.K, o *outbox.Outbox, q *queues, release chan<- struct{}) {
		o.Reset(kernel.ResetScope{})
		close(release)
		settled(k)
		advance(k, time.Hour)

		if got, want := sentTo(q), map[string]int{"first": 1}; !maps.Equal(got, want) {
			k.Errorf("target calls per queue = %v, want %v: only the call the reset interrupted, none for the deliveries it dropped", got, want)
		}
		if a := advisories(k); len(a) != 1 {
			k.Errorf("advisories = %+v, want only the first attempt's", a)
		}
		if events := deliveries(k); len(events) != 0 {
			k.Errorf("delivery events = %+v, want none after the reset", events)
		}
		if r := o.Resources(k.Scope); len(r) != 0 {
			k.Errorf("Resources = %v, want nothing pending after the reset", r)
		}
	})
}

// A snapshot load replaces state as a reset does, and can bring back the
// deliveries the queued attempts were claimed for. Those attempts belong to
// the replaced state, so they make no call, and Rearm attempts each loaded
// delivery afresh: a queue receives a delivery once, not once from the
// stale attempt and again after the load. The call in progress at the load
// cannot be recalled, so its delivery alone is sent twice.
func TestSnapshotLoadStopsQueuedAttempts(t *testing.T) {
	queuedBehindOne(t, func(k *kerneltest.K, o *outbox.Outbox, q *queues, release chan<- struct{}) {
		sections, err := o.Export()
		if err != nil {
			k.Fatal(err)
		}
		if err := load(k, o, sections); err != nil {
			k.Fatal(err)
		}
		close(release)
		settled(k)
		if got, want := sentTo(q), map[string]int{"first": 1}; !maps.Equal(got, want) {
			k.Errorf("target calls per queue = %v, want %v: only the call the load overtook", got, want)
		}
		if events := deliveries(k); len(events) != 0 {
			k.Errorf("delivery events = %+v, want none from the attempts the load overtook", events)
		}
		if r := o.Resources(k.Scope); len(r) != 3 {
			k.Fatalf("Resources = %v, want the three reloaded deliveries pending", r)
		}

		o.Rearm(k.Clock.Now())
		settled(k)
		if got, want := sentTo(q), map[string]int{"first": 2, "second": 1, "third": 1}; !maps.Equal(got, want) {
			k.Errorf("target calls per queue = %v, want %v: the overtaken call, then each loaded delivery once", got, want)
		}
		if events := deliveries(k); len(events) != 3 {
			k.Errorf("delivery events = %+v, want three, from the attempts after Rearm", events)
		}
		if r := o.Resources(k.Scope); len(r) != 0 {
			k.Errorf("Resources = %v, want nothing pending once delivered", r)
		}
	})
}

// An attempt a Delivery-phase latency rule holds waits on its own
// goroutine, off the sequencer. A reset during the wait drops its delivery,
// so the attempt makes no target call when the wait ends. The rule's hit was
// journaled before the wait and stays.
func TestResetDuringADeliveryPhaseDelayStopsTheAttempt(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
		if _, rerr := k.Faults.Add(fault.Rule{Phase: fault.Delivery, Action: fault.Latency{Wall: 2 * time.Second}, Trigger: fault.Always{}}); rerr != nil {
			k.Fatal(rerr)
		}
		enqueue(k, o, toQueue("orders-queue", delivery.SNSManaged{}), source(k))
		synctest.Wait()
		if got := q.sent(); len(got) != 0 {
			k.Fatalf("target calls = %+v while the rule holds the attempt, want none", got)
		}
		o.Reset(kernel.ResetScope{})
		settled(k)

		if got := q.sent(); len(got) != 0 {
			k.Errorf("target calls = %+v, want none: the reset dropped the delivery during the wait", got)
		}
		if hits := k.Journal.Query(journal.Filter{Kind: journal.KindFaultInjected}).Events; len(hits) != 1 {
			k.Errorf("fault events = %+v, want the one hit journaled before the wait", hits)
		}
		if events := deliveries(k); len(events) != 0 {
			k.Errorf("delivery events = %+v, want none after the reset", events)
		}
	})
}

// A request-phase latency rule holds a target call inside the kernel,
// before its handler, and the held attempt hands the sequencer on, so every
// attempt due can be held at once. A reset during the holds drops their
// deliveries, and none of the calls reaches its target when its hold ends:
// the kernel asks the attempt first (kernel.Target.Withdrawn). No dead
// letter follows a withdrawn call, which would be one more held
// SendMessage. Each rule hit was journaled before its wait and stays.
func TestResetDuringARequestPhaseDelayStopsTheCalls(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
		if _, rerr := k.Faults.Add(fault.Rule{
			Match:   fault.Match{Operations: []ref.OperationID{sqsapi.OpSendMessage.Descriptor().ID}},
			Phase:   fault.Request,
			Action:  fault.Latency{Wall: 2 * time.Second},
			Trigger: fault.Always{},
		}); rerr != nil {
			k.Fatal(rerr)
		}
		cause := source(k)
		dlq := arn("sqs", "orders-dlq")
		for _, name := range []string{"first", "second", "third"} {
			req := toQueue(name, delivery.SNSManaged{})
			req.DLQ = &dlq
			enqueue(k, o, req, cause)
		}
		synctest.Wait()
		if got := q.sent(); len(got) != 0 {
			k.Fatalf("target calls = %+v while the rule holds them, want none", got)
		}
		hits := func() int { return len(k.Journal.Query(journal.Filter{Kind: journal.KindFaultInjected}).Events) }
		if n := hits(); n != 3 {
			k.Fatalf("%d fault hits, want 3: every attempt held at once, each having handed the sequencer on", n)
		}
		o.Reset(kernel.ResetScope{})
		settled(k)
		advance(k, time.Hour)

		if got := q.sent(); len(got) != 0 {
			k.Errorf("target calls = %+v, want none: the reset dropped the deliveries during the holds", got)
		}
		if n := hits(); n != 3 {
			k.Errorf("%d fault hits, want the 3 journaled before the waits and no dead letter's", n)
		}
		if events := deliveries(k); len(events) != 0 {
			k.Errorf("delivery events = %+v, want none after the reset", events)
		}
		if r := o.Resources(k.Scope); len(r) != 0 {
			k.Errorf("Resources = %v, want nothing pending after the reset", r)
		}
	})
}

// The attempt's check and its target's write are two steps, and a reset can
// land between them, with the call already in its handler. The kernel asks
// again at the handler's write, under the gate (kernel.Target.Withdrawn),
// so the write is refused: nothing of a dropped delivery is committed after
// the reset, in a queue created since under the same name, and no dead
// letter follows the refusal.
func TestResetBetweenTheCheckAndTheTargetsWriteCommitsNothing(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		release := make(chan struct{})
		var handled, committed recorder[string]
		// messages stands in for the target's state: SendMessage commits to
		// it with a kernel.Write, as SQS does to a queue's cell.
		messages := store.NewPartitioned(k.Kernel.Gate(), store.Codec{Marshal: json.Marshal, Unmarshal: json.Unmarshal}, func(aws.Scope) int { return 0 })
		k.Stub(sqsapi.OpSendMessage, func(_ context.Context, c *kernel.Call, in *sqsapi.SendMessageInput) (*sqsapi.SendMessageOutput, *awserr.Error) {
			queue := queueName(in.QueueUrl)
			handled.add(queue)
			<-release
			if _, err := kernel.Write(c, messages, c.Scope(), func(n *int, _ clock.Instant, _ *kernel.Tx) (int, *awserr.Error) {
				*n++
				return *n, nil
			}); err != nil {
				return nil, err
			}
			committed.add(queue)
			return &sqsapi.SendMessageOutput{MessageId: new("m")}, nil
		})
		dlq := arn("sqs", "orders-dlq")
		req := toQueue("orders-queue", delivery.SNSManaged{})
		req.DLQ = &dlq
		enqueue(k, o, req, source(k))
		synctest.Wait()
		if got := handled.all(); !slices.Equal(got, []string{"orders-queue"}) {
			k.Fatalf("SendMessage calls in their handler = %v, want the one to orders-queue, past the attempt's check", got)
		}
		o.Reset(kernel.ResetScope{})
		close(release)
		settled(k)
		advance(k, time.Hour)

		if got := committed.all(); len(got) != 0 {
			k.Errorf("SendMessage calls committed after the reset = %v, want none: the reset dropped the delivery", got)
		}
		if got := handled.all(); !slices.Equal(got, []string{"orders-queue"}) {
			k.Errorf("SendMessage calls = %v, want no dead letter and no retry after the refused write", got)
		}
		if events := deliveries(k); len(events) != 0 {
			k.Errorf("delivery events = %+v, want none after the reset", events)
		}
	})
}

// The call in progress when a reset lands can fail because the reset
// dropped its target. Its delivery was dropped too, so no dead letter
// follows: a dead-letter queue created under the same name after the reset
// receives nothing from before it.
func TestResetDuringAnAttemptSendsNoDeadLetter(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		release := make(chan struct{})
		q := stubQueues(k, func(_ int, in *sqsapi.SendMessageInput) *awserr.Error {
			if queueName(in.QueueUrl) == "orders-queue" {
				<-release
				return sqsapi.ErrQueueDoesNotExist("The specified queue does not exist.")
			}
			return nil
		})
		dlq := arn("sqs", "orders-dlq")
		req := toQueue("orders-queue", delivery.SNSManaged{})
		req.DLQ = &dlq
		enqueue(k, o, req, source(k))
		synctest.Wait()
		if n := len(q.sent()); n != 1 {
			k.Fatalf("%d attempts in progress, want 1", n)
		}
		o.Reset(kernel.ResetScope{})
		close(release)
		settled(k)

		if got, want := sentTo(q), map[string]int{"orders-queue": 1}; !maps.Equal(got, want) {
			k.Errorf("target calls per queue = %v, want %v: no dead letter for a delivery the reset dropped", got, want)
		}
		if events := deliveries(k); len(events) != 0 {
			k.Errorf("delivery events = %+v, want none after the reset", events)
		}
	})
}

// The Delivery-phase rules are evaluated when an attempt falls due, so a
// queued attempt has spent its rule's budget before a reset stops it, and a
// reset keeps the fault rules (docs/guide/snapshots.md, "Resetting"). The
// hit is journaled all the same, as for an attempt a stop finds queued, so
// the journal accounts for every hit the rule counts.
func TestResetJournalsTheFaultHitsOfQueuedAttempts(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		release := make(chan struct{})
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error {
			<-release
			return nil
		})
		rule, rerr := k.Faults.Add(fault.Rule{
			Match:   fault.Match{Resource: fault.NewARNGlob(arn("sqs", "dropped").String())},
			Phase:   fault.Delivery,
			Action:  fault.DropDelivery{},
			Trigger: fault.NextN{N: 1},
		})
		if rerr != nil {
			k.Fatal(rerr)
		}
		cause := source(k)
		enqueue(k, o, toQueue("held", delivery.SNSManaged{}), cause)
		enqueue(k, o, toQueue("dropped", delivery.SNSManaged{}), cause)
		synctest.Wait()
		if n := len(q.sent()); n != 1 {
			k.Fatalf("%d attempts in progress, want 1", n)
		}
		o.Reset(kernel.ResetScope{})
		close(release)
		settled(k)

		hits := k.Journal.Query(journal.Filter{Kind: journal.KindFaultInjected}).Events
		if len(hits) != 1 || hits[0].Detail != (journal.FaultInjected{Rule: rule, Hit: 1, Of: 1}) {
			k.Errorf("fault events = %+v, want the one hit of %s the queued attempt spent", hits, rule)
		}
		if events := deliveries(k); len(events) != 0 {
			k.Errorf("delivery events = %+v, want none after the reset", events)
		}
	})
}

// stopWithQueuedAttempts enqueues deliveries to the queues first, second and
// third, whose stored policies would deny SNS, so each attempt that runs
// journals an Advisory. The attempt to first holds the sequencer until the
// kernel stops, and its target call then fails, so nothing is committed for
// it; the other two wait behind it. Any attempt that reached its target
// would commit, and the committed recorder would hold that commit. Once the
// kernel has stopped, afterStop sees the stopped kernel and the target calls
// made, and the outbox's state is exported.
func stopWithQueuedAttempts(t *testing.T, committed *recorder[string], afterStop func(k *kerneltest.K, calls []sent)) []store.Section {
	t.Helper()
	names := []string{"first", "second", "third"}
	locked := policies{}
	for _, n := range names {
		locked[arn("sqs", n)] = nil
	}
	var sections []store.Section
	runWith(t, outbox.Options{Policies: locked}, func(k *kerneltest.K, o *outbox.Outbox) {
		q := &queues{}
		k.Stub(sqsapi.OpSendMessage, func(ctx context.Context, c *kernel.Call, in *sqsapi.SendMessageInput) (*sqsapi.SendMessageOutput, *awserr.Error) {
			queue := in.QueueUrl[strings.LastIndexByte(in.QueueUrl, '/')+1:]
			q.calls.add(sent{at: c.Admitted(), queue: queue, in: *in})
			if queue == "first" {
				<-ctx.Done()
				return nil, throttled("")
			}
			committed.add(queue)
			id := "m"
			return &sqsapi.SendMessageOutput{MessageId: &id}, nil
		})
		cause := source(k)
		for _, n := range names {
			enqueue(k, o, toQueue(n, delivery.SNSManaged{}), cause)
		}
		synctest.Wait()
		if got := q.sent(); len(got) != 1 || got[0].queue != "first" {
			k.Fatalf("sent %+v before the stop, want only the first attempt in progress", got)
		}
		// Cleanup runs once kerneltest.Run has stopped the kernel.
		k.Cleanup(func() {
			afterStop(k, q.sent())
			var err error
			if sections, err = o.Export(); err != nil {
				k.Fatal(err)
			}
		})
	})
	return sections
}

// Stopping the kernel while attempts wait behind one in progress leaves the
// waiting ones unattempted: none advises, calls its target or journals an
// outcome.
func TestStopSkipsQueuedAttempts(t *testing.T) {
	var committed recorder[string]
	stopWithQueuedAttempts(t, &committed, func(k *kerneltest.K, calls []sent) {
		if len(calls) != 1 {
			k.Errorf("target calls = %+v, want only the attempt in progress at the stop", calls)
		}
		if a := k.Journal.Query(journal.Filter{Kind: journal.KindAdvisory}).Events; len(a) != 1 {
			k.Errorf("advisories = %+v, want only the first attempt's", a)
		}
		if c := k.Journal.Query(journal.Filter{Kind: journal.KindAPICall}).Events; len(c) != 2 {
			k.Errorf("API calls = %+v, want the source call and the first attempt's", c)
		}
		if d := deliveries(k); len(d) != 0 {
			k.Errorf("delivery events = %+v, want none after the stop", d)
		}
	})
}

// The deliveries a stop left unattempted stay pending, so a Rearm after a
// snapshot load delivers each exactly once.
func TestRearmAfterStopDeliversQueuedAttemptsOnce(t *testing.T) {
	// committed records the sends each queue accepted, in both kernels.
	var committed recorder[string]
	sections := stopWithQueuedAttempts(t, &committed, func(*kerneltest.K, []sent) {})
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		stubQueues(k, func(_ int, in *sqsapi.SendMessageInput) *awserr.Error {
			committed.add(in.QueueUrl[strings.LastIndexByte(in.QueueUrl, '/')+1:])
			return nil
		})
		if err := load(k, o, sections); err != nil {
			k.Fatal(err)
		}
		o.Rearm(k.Clock.Now())
		advance(k, time.Hour)
		got := map[string]int{}
		for _, queue := range committed.all() {
			got[queue]++
		}
		if want := map[string]int{"first": 1, "second": 1, "third": 1}; !maps.Equal(got, want) {
			k.Errorf("committed sends per queue across the stop and Rearm = %v, want %v", got, want)
		}
		if r := o.Resources(k.Scope); len(r) != 0 {
			k.Errorf("Resources = %v, want nothing pending once delivered", r)
		}
	})
}

// policies is a PolicySource over a fixed table.
type policies map[aws.ARN]*policydoc.Document

func (p policies) ResourcePolicy(target aws.ARN) (*policydoc.Document, bool) {
	doc, ok := p[target]
	return doc, ok
}

// A queue whose stored policy would not let SNS send to it in AWS gets an
// Advisory, and understudy delivers anyway.
func TestAdviseWouldDenyStillDelivers(t *testing.T) {
	queue := arn("sqs", "locked")
	runWith(t, outbox.Options{Policies: policies{queue: nil}}, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
		cause := source(k)
		enqueue(k, o, toQueue("locked", delivery.SNSManaged{}), cause)
		settled(k)
		advisories := k.Journal.Query(journal.Filter{Kind: journal.KindAdvisory}).Events
		if len(advisories) != 1 {
			k.Fatalf("advisories = %+v, want one", advisories)
		}
		a := detail[journal.Advisory](k, advisories[0])
		if a.Kind != journal.AdvisoryPolicyWouldDeny || a.Resource != queue || advisories[0].Cause.Parent != cause.Parent ||
			!strings.Contains(a.Text, "sqs:SendMessage") || !strings.Contains(a.Text, "sns.amazonaws.com") {
			k.Errorf("advisory = %+v caused by %d", a, advisories[0].Cause.Parent)
		}
		if n := len(q.sent()); n != 1 {
			k.Errorf("%d attempts, want the delivery made anyway", n)
		}
		if d := detail[journal.Delivery](k, deliveries(k)[0]); d.Outcome != (journal.Delivered{}) {
			k.Errorf("outcome = %#v, want Delivered", d.Outcome)
		}
	})
}

// A policy that allows the topic to send gives no advisory.
func TestAdviseAllowedIsSilent(t *testing.T) {
	queue := arn("sqs", "open")
	doc, perr := policydoc.Parse([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"sns.amazonaws.com"},` +
		`"Action":"sqs:SendMessage","Resource":"` + queue.String() + `","Condition":{"ArnEquals":{"aws:SourceArn":"` + topic().String() + `"}}}]}`))
	if perr != nil {
		t.Fatal(perr)
	}
	runWith(t, outbox.Options{Policies: policies{queue: &doc}}, func(k *kerneltest.K, o *outbox.Outbox) {
		stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
		enqueue(k, o, toQueue("open", delivery.SNSManaged{}), source(k))
		settled(k)
		if a := k.Journal.Query(journal.Filter{Kind: journal.KindAdvisory}).Events; len(a) != 0 {
			k.Errorf("advisories = %+v, want none", a)
		}
	})
}

// An EventBridge target stops retrying after MaxAttempts retries and drops
// the event when it has no dead-letter queue.
func TestEventBridgeRetriesThenDrops(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return throttled("") })
		enqueue(k, o, toQueue("events-queue", delivery.EventBridgeTarget{MaxAge: 24 * time.Hour, MaxAttempts: 4}), source(k))
		settled(k)
		advance(k, time.Hour)
		if n := len(q.sent()); n != 5 {
			k.Errorf("%d attempts, want 1 + 4 retries", n)
		}
		events := deliveries(k)
		if d := detail[journal.Delivery](k, events[len(events)-1]); !isDropped(d.Outcome) {
			k.Errorf("last outcome = %#v, want Dropped", d.Outcome)
		}
	})
}

// A delivery the outbox cannot attempt is refused before anything is
// queued, naming the request member at fault. An ARN without an account
// keeps the parse error behind it.
func TestEnqueueRefusesMalformedRequests(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		lambda := arn("lambda", "function:f")
		noAccount := aws.ARN{Partition: "aws", Service: "sqs", Region: "us-east-1", Resource: "q"}
		bad := map[string]struct {
			req   delivery.Request
			field string
		}{
			"no target":        {delivery.Request{Source: topic(), Mechanism: delivery.SNSToSQS, Policy: delivery.None{}}, "Target"},
			"no policy":        {delivery.Request{Source: topic(), Mechanism: delivery.SNSToSQS, Target: delivery.SQSQueue{ARN: arn("sqs", "q")}}, "Policy"},
			"wrong service":    {delivery.Request{Source: topic(), Mechanism: delivery.SNSToSQS, Target: delivery.LambdaFunction{ARN: lambda, Invocation: delivery.InvocationEvent}, Policy: delivery.None{}}, "Target.ARN"},
			"no account":       {delivery.Request{Source: topic(), Mechanism: delivery.SNSToSQS, Target: delivery.SQSQueue{ARN: noAccount}, Policy: delivery.None{}}, "Target.ARN"},
			"no DLQ account":   {delivery.Request{Source: topic(), Mechanism: delivery.SNSToSQS, Target: delivery.SQSQueue{ARN: arn("sqs", "q")}, Policy: delivery.None{}, DLQ: &noAccount}, "DLQ"},
			"too many retries": {delivery.Request{Source: topic(), Mechanism: delivery.EventsToSQS, Target: delivery.SQSQueue{ARN: arn("sqs", "q")}, Policy: delivery.EventBridgeTarget{MaxAge: time.Hour, MaxAttempts: 186}}, "Policy"},
			"age under 60 s":   {delivery.Request{Source: topic(), Mechanism: delivery.EventsToSQS, Target: delivery.SQSQueue{ARN: arn("sqs", "q")}, Policy: delivery.EventBridgeTarget{MaxAge: 59 * time.Second, MaxAttempts: 3}}, "Policy"},
			"age over a day":   {delivery.Request{Source: topic(), Mechanism: delivery.EventsToSQS, Target: delivery.SQSQueue{ARN: arn("sqs", "q")}, Policy: delivery.EventBridgeTarget{MaxAge: 24*time.Hour + time.Second, MaxAttempts: 3}}, "Policy"},
		}
		for name, c := range bad {
			_, err := o.Enqueue(c.req, ref.Cause{}, k.Clock.Now())
			if rerr, ok := errors.AsType[*outbox.RequestError](err); !ok || rerr.Field != c.field {
				k.Errorf("%s: Enqueue = %v, want a *RequestError for %s", name, err, c.field)
			}
		}
		_, err := o.Enqueue(bad["no account"].req, ref.Cause{}, k.Clock.Now())
		if ae, ok := errors.AsType[*aws.AccountIDError](err); !ok || ae.Input != "" {
			k.Errorf("Enqueue to a queue with no account = %v, want it to wrap the *aws.AccountIDError for the empty account", err)
		}
		if r := o.Resources(k.Scope); len(r) != 0 {
			k.Errorf("Resources = %v, want nothing queued", r)
		}
	})
}

// toFIFO is an SNS FIFO delivery of body to group g of orders.fifo.
func toFIFO(group, body string) delivery.Request {
	return delivery.Request{
		Source:    arn("sns", "orders.fifo"),
		Mechanism: delivery.SNSToSQS,
		Target:    delivery.SQSQueue{ARN: arn("sqs", "orders.fifo"), Body: body, GroupID: group, DedupID: body},
		Policy:    delivery.SNSManaged{},
	}
}

// failFirst answers a SendMessage of body "g1" with throttling the first n
// times and accepts everything else.
func failFirst(n int) func(int, *sqsapi.SendMessageInput) *awserr.Error {
	var failed atomic.Int64
	return func(_ int, in *sqsapi.SendMessageInput) *awserr.Error {
		if in.MessageBody == "g1" && failed.Add(1) <= int64(n) {
			return throttled("")
		}
		return nil
	}
}

// fifoGroup delivers g1 and g2 to one FIFO group, g1 failing its first n
// attempts, and returns what the queue received and each Delivery event as
// "attempt outcome", in journal order.
func fifoGroup(t *testing.T, n int) (got []sent, t0 clock.Instant, journaled []string) {
	t.Helper()
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, failFirst(n))
		cause := source(k)
		t0 = k.Clock.Now()
		enqueue(k, o, toFIFO("g", "g1"), cause)
		enqueue(k, o, toFIFO("g", "g2"), cause)
		settled(k)
		advance(k, time.Minute)
		got = q.sent()
		events := deliveries(k)
		for i := range events {
			d := detail[journal.Delivery](k, events[i])
			journaled = append(journaled, fmt.Sprintf("%d %T", d.Attempt, d.Outcome))
		}
	})
	return got, t0, journaled
}

// Deliveries to one FIFO message group arrive in acceptance order (sns.md
// 10): a later message waits while an earlier one retries, and is stamped
// no earlier than the attempt that delivered the earlier one.
func TestFIFOGroupDeliversInOrder(t *testing.T) {
	// Four failures spend the three immediate retries, so g1 lands 1 s in.
	got, t0, _ := fifoGroup(t, 4)
	bodies := make([]string, len(got))
	for i, s := range got {
		bodies[i] = s.in.MessageBody
	}
	if want := []string{"g1", "g1", "g1", "g1", "g1", "g2"}; !slices.Equal(bodies, want) {
		t.Fatalf("SendMessage bodies = %v, want %v", bodies, want)
	}
	last := got[len(got)-1]
	if last.at != t0.Add(time.Second) || last.in.MessageGroupId == nil || *last.in.MessageGroupId != "g" {
		t.Errorf("g2 sent at %v in group %v, want 1s in group g, when g1 was delivered", last.at.Sub(t0), last.in.MessageGroupId)
	}
}

// The journal of one FIFO group is the same on every run.
func TestFIFOGroupJournalIsStable(t *testing.T) {
	_, _, first := fifoGroup(t, 2)
	want := []string{"1 journal.Retrying", "2 journal.Retrying", "3 journal.Delivered", "1 journal.Delivered"}
	if !slices.Equal(first, want) {
		t.Fatalf("journal = %v, want %v", first, want)
	}
	for range 5 {
		if _, _, again := fifoGroup(t, 2); !slices.Equal(again, first) {
			t.Fatalf("journal = %v, then %v", first, again)
		}
	}
}

// Another group of the same queue is not held up by a retrying one.
func TestFIFOGroupsAreIndependent(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, failFirst(4))
		cause := source(k)
		t0 := k.Clock.Now()
		enqueue(k, o, toFIFO("g", "g1"), cause)
		enqueue(k, o, toFIFO("h", "h1"), cause)
		settled(k)
		var h []sent
		for _, s := range q.sent() {
			if s.in.MessageBody == "h1" {
				h = append(h, s)
			}
		}
		if len(h) != 1 || h[0].at != t0 {
			k.Errorf("h1 sent %+v, want once at the start while g1 retries", h)
		}
	})
}

// A message group of a standard queue (a fair queue's tenant label)
// promises no order (sqs.md 8.5): a retrying message does not hold up the
// next one of its group.
func TestStandardQueueGroupIsNotOrdered(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, failFirst(4))
		cause := source(k)
		t0 := k.Clock.Now()
		for _, body := range []string{"g1", "g2"} {
			enqueue(k, o, delivery.Request{
				Source:    topic(),
				Mechanism: delivery.SNSToSQS,
				Target:    delivery.SQSQueue{ARN: arn("sqs", "orders"), Body: body, GroupID: "g"},
				Policy:    delivery.SNSManaged{},
			}, cause)
		}
		settled(k)
		var g2 []sent
		for _, s := range q.sent() {
			if s.in.MessageBody == "g2" {
				g2 = append(g2, s)
			}
		}
		if len(g2) != 1 || g2[0].at != t0 {
			k.Errorf("g2 sent %+v, want once at the start while g1 retries", g2)
		}
	})
}

// A pending FIFO group survives a snapshot in order: Rearm arms only its
// first delivery.
func TestFIFOGroupSurvivesRearm(t *testing.T) {
	var sections []store.Section
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return throttled("") })
		cause := source(k)
		enqueue(k, o, toFIFO("g", "g1"), cause)
		enqueue(k, o, toFIFO("g", "g2"), cause)
		settled(k)
		var err error
		if sections, err = o.Export(); err != nil {
			k.Fatal(err)
		}
	})
	// A snapshot load restores the id streams; this kernel does not, so
	// another seed keeps g3's delivery id clear of the loaded ones.
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, failFirst(1))
		if err := load(k, o, sections); err != nil {
			k.Fatal(err)
		}
		o.Rearm(k.Clock.Now())
		enqueue(k, o, toFIFO("g", "g3"), source(k))
		advance(k, time.Minute)
		bodies := make([]string, 0, 4)
		for _, s := range q.sent() {
			bodies = append(bodies, s.in.MessageBody)
		}
		if want := []string{"g1", "g1", "g2", "g3"}; !slices.Equal(bodies, want) {
			k.Errorf("SendMessage bodies = %v, want %v", bodies, want)
		}
	}, kerneltest.Seed(2))
}

// A load raises the Seq counter past the loaded entries', so a delivery
// accepted after it orders after them even at the same instant, as on a
// frozen clock: Resources lists the pending deliveries oldest first.
func TestADeliveryAcceptedAfterALoadOrdersAfterTheLoaded(t *testing.T) {
	var sections []store.Section
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return throttled("") })
		cause := source(k)
		enqueue(k, o, toQueue("loaded-1", delivery.SNSManaged{}), cause)
		enqueue(k, o, toQueue("loaded-2", delivery.SNSManaged{}), cause)
		settled(k)
		var err error
		if sections, err = o.Export(); err != nil {
			k.Fatal(err)
		}
	})
	// Another seed keeps the new delivery's id clear of the loaded ones, as
	// in TestFIFOGroupSurvivesRearm.
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return throttled("") })
		if err := load(k, o, sections); err != nil {
			k.Fatal(err)
		}
		enqueue(k, o, toQueue("accepted-after", delivery.SNSManaged{}), source(k))
		settled(k)
		pending := o.Resources(k.Scope)
		got := make([]string, len(pending))
		for i, r := range pending {
			got[i] = r.ARN.Resource
		}
		if want := []string{"loaded-1", "loaded-2", "accepted-after"}; !slices.Equal(got, want) {
			k.Errorf("pending deliveries, oldest first = %v, want %v", got, want)
		}
	}, kerneltest.Seed(2))
}

// A delivery committed earlier that arrives during the attempt of its
// lane's head goes next, whether that attempt retries or ends: the lane
// never waits on a delivery that is no longer its head.
func TestFIFOLaneMovesOnWhenItsHeadIsOvertakenDuringAnAttempt(t *testing.T) {
	for name, tt := range map[string]struct {
		answer *awserr.Error
		want   []string
	}{
		"the attempt retries":  {throttled(""), []string{"later", "earlier", "later"}},
		"the attempt delivers": {nil, []string{"later", "earlier"}},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(k *kerneltest.K, o *outbox.Outbox) {
				cause := source(k)
				deliver := func(body string, order uint64) {
					if err := o.Deliver(kernel.Delivery{Request: toFIFO("g", body), Order: order, Cause: cause, Accepted: k.Clock.Now()}); err != nil {
						k.Error(err)
					}
				}
				q := stubQueues(k, func(n int, _ *sqsapi.SendMessageInput) *awserr.Error {
					if n > 0 {
						return nil
					}
					deliver("earlier", 1)
					return tt.answer
				})
				deliver("later", 2)
				advance(k, time.Hour)
				bodies := make([]string, 0, len(tt.want))
				for _, s := range q.sent() {
					bodies = append(bodies, s.in.MessageBody)
				}
				if !slices.Equal(bodies, tt.want) {
					k.Errorf("SendMessage bodies = %v, want %v", bodies, tt.want)
				}
				if left := o.Resources(k.Scope); len(left) != 0 {
					k.Errorf("still pending: %+v, want none", left)
				}
			})
		})
	}
}

// An EventBridge dead letter carries the failure as String message
// attributes (eb-rule-dlq), naming the retry limit that ran out.
func TestEventBridgeDeadLetterAttributes(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		q := stubQueues(k, func(_ int, in *sqsapi.SendMessageInput) *awserr.Error {
			switch {
			case strings.HasSuffix(in.QueueUrl, "/events-dlq"):
				return nil
			case strings.HasSuffix(in.QueueUrl, "/gone"):
				return sqsapi.ErrQueueDoesNotExist("The specified queue does not exist.")
			}
			return throttled("")
		})
		rule := arn("events", "rule/nightly")
		dlq := arn("sqs", "events-dlq")
		toTarget := func(queue string, p delivery.EventBridgeTarget) delivery.Request {
			return delivery.Request{
				Source:    rule,
				Mechanism: delivery.EventsToSQS,
				Target:    delivery.SQSQueue{ARN: arn("sqs", queue), Body: `{"version":"0","detail":{}}`},
				Policy:    p,
				DLQ:       &dlq,
			}
		}
		cause := source(k)
		enqueue(k, o, toTarget("by-count", delivery.EventBridgeTarget{MaxAge: 24 * time.Hour, MaxAttempts: 2}), cause)
		enqueue(k, o, toTarget("by-age", delivery.EventBridgeTarget{MaxAge: time.Minute, MaxAttempts: 185}), cause)
		enqueue(k, o, toTarget("gone", delivery.EventBridgeTarget{MaxAge: time.Hour, MaxAttempts: 185}), cause)
		settled(k)
		advance(k, time.Hour)

		attempts := map[string]int{}
		letters := map[string]map[string]string{}
		for _, s := range q.sent() {
			if s.queue != "events-dlq" {
				attempts[s.queue]++
				continue
			}
			if s.in.MessageBody != `{"version":"0","detail":{}}` {
				k.Errorf("dead letter body = %q, want the event", s.in.MessageBody)
			}
			attrs := map[string]string{}
			for name, v := range s.in.MessageAttributes {
				if v.DataType != "String" || v.StringValue == nil {
					k.Errorf("attribute %s = %+v, want a String", name, v)
					continue
				}
				attrs[name] = *v.StringValue
			}
			letters[attrs["TARGET_ARN"]] = attrs
		}
		want := map[string]map[string]string{
			"by-count": {"ERROR_CODE": "THROTTLING", "ERROR_MESSAGE": "slow down", "EXHAUSTED_RETRY_CONDITION": "MaximumRetryAttempts", "RETRY_ATTEMPTS": "2"},
			"by-age":   {"ERROR_CODE": "THROTTLING", "ERROR_MESSAGE": "slow down", "EXHAUSTED_RETRY_CONDITION": "MaximumEventAgeInSeconds", "RETRY_ATTEMPTS": strconv.Itoa(attempts["by-age"] - 1)},
			"gone":     {"ERROR_CODE": "NO_RESOURCE", "ERROR_MESSAGE": "The specified queue does not exist.", "RETRY_ATTEMPTS": "0"},
		}
		if len(letters) != len(want) {
			k.Fatalf("dead letters for %v, want one per target", slices.Sorted(maps.Keys(letters)))
		}
		for queue, w := range want {
			w["RULE_ARN"] = rule.String()
			w["TARGET_ARN"] = arn("sqs", queue).String()
			if got := letters[w["TARGET_ARN"]]; !maps.Equal(got, w) {
				k.Errorf("%s dead letter attributes = %v, want %v", queue, got, w)
			}
		}
		if attempts["by-age"] < 2 {
			k.Errorf("by-age made %d attempts, want retries until the minute ran out", attempts["by-age"])
		}
	})
}

// The target call an attempt makes continues the source call's trace as a
// child of the source event, like its Delivery event, and not the trace the
// attempt timer's TimerFired event roots (ARCHITECTURE.md 10).
func TestTargetCallJoinsTheSourceTrace(t *testing.T) {
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
		cause := source(k)
		enqueue(k, o, toQueue("orders-queue", delivery.SNSManaged{}), cause)
		settled(k)
		sends := k.Journal.Query(journal.Filter{Operation: ref.OperationID{Service: "sqs", Name: "SendMessage"}, Limit: 10}).Events
		if len(sends) != 1 {
			k.Fatalf("%d SendMessage calls journaled, want 1", len(sends))
		}
		if sends[0].Cause != cause {
			k.Errorf("SendMessage caused by %+v, want the source call's cause %+v", sends[0].Cause, cause)
		}
		if events := deliveries(k); len(events) != 1 || events[0].Cause != cause {
			k.Errorf("delivery events = %+v, want one caused by %+v", events, cause)
		}
	})
}

func TestUnboundOutboxRefusesDeliveries(t *testing.T) {
	var unbound *outbox.UnboundError
	if err := outbox.New().Deliver(kernel.Delivery{Request: toQueue("q", delivery.None{})}); !errors.As(err, &unbound) {
		t.Errorf("Deliver = %v, want an *UnboundError", err)
	}
}
