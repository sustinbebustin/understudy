package sqs_test

import (
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/sqs"
	"github.com/sustinbebustin/understudy/internal/store"
)

// The stress tests drive one kernel from many goroutines inside a synctest
// bubble, so the race detector sees every interleaving the scheduler picks
// while waits still run on fake time, and the bubble itself fails a test
// that leaves a goroutine behind or deadlocks. Each checks a conservation
// law over what the clients saw, not one fixed schedule. They are sized to
// stay fast under -race; run them with -count to look for rare schedules.

// runRunning is run on a running clock, so visibility timeouts and delays
// end as the bubble's time passes.
func runRunning(t *testing.T, fn func(h *harness)) {
	t.Helper()
	kerneltest.Run(t, func(k *kerneltest.K) {
		svc := sqs.New(k.Deps(sqsapi.Service()), sqs.Options{})
		fn(&harness{K: k, svc: svc})
	}, kerneltest.Services(sqsapi.Service()), kerneltest.Mode(clock.Running{}))
}

// stressRand is a deterministic source for worker n of a stress test.
func stressRand(n int) *rand.Rand {
	return rand.New(rand.NewPCG(uint64(n)+1, 0x5eed)) //nolint:gosec // G404, G115: a reproducible test schedule, not a secret
}

// ledger is what the clients of a stress test saw of each message, by body.
type ledger struct {
	mu       sync.Mutex
	clock    int64
	receives map[string]int
	// deleted is the ledger time at which a DeleteMessage of the message
	// first returned success.
	deleted map[string]int64
}

func newLedger() *ledger {
	return &ledger{receives: map[string]int{}, deleted: map[string]int64{}}
}

// now returns a new ledger time, later than every one returned before.
func (l *ledger) now() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.clock++
	return l.clock
}

// received counts a receive of body that began at the ledger time began,
// and reports whether a delete of it had succeeded before that.
func (l *ledger) received(body string, began int64) (afterDelete bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.receives[body]++
	at, ok := l.deleted[body]
	return ok && at < began
}

// wasDeleted records that a delete of body returned success.
func (l *ledger) wasDeleted(body string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.clock++
	if _, ok := l.deleted[body]; !ok {
		l.deleted[body] = l.clock
	}
}

// deleteBatch deletes msgs in one DeleteMessageBatch and returns the bodies
// whose entries succeeded.
func (h *harness) deleteBatch(url string, msgs []sqsapi.Message) []string {
	entries := make([]sqsapi.DeleteMessageBatchRequestEntry, len(msgs))
	for i := range msgs {
		entries[i] = sqsapi.DeleteMessageBatchRequestEntry{Id: strconv.Itoa(i), ReceiptHandle: val(msgs[i].ReceiptHandle)}
	}
	out, err := h.Invoke(h.Context(), sqsapi.OpDeleteMessageBatch, &sqsapi.DeleteMessageBatchInput{QueueUrl: url, Entries: entries})
	if err != nil {
		h.Errorf("DeleteMessageBatch = %s: %s", err.ID.QueryCode, err.Message)
		return nil
	}
	for _, f := range out.Failed {
		h.Errorf("DeleteMessageBatch entry failed: %s", failure(f))
	}
	done := make([]string, 0, len(out.Successful))
	for _, s := range out.Successful {
		i, convErr := strconv.Atoi(s.Id)
		if convErr != nil || i < 0 || i >= len(msgs) {
			h.Errorf("DeleteMessageBatch answered the unknown entry id %q", s.Id)
			continue
		}
		done = append(done, val(msgs[i].Body))
	}
	return done
}

// sendAll sends count messages named prefix-0.. to url, every other ten of
// them as one SendMessageBatch.
func (h *harness) sendAll(url, prefix string, count int) {
	for i := 0; i < count; {
		if i%20 == 0 && count-i >= 10 {
			entries := make([]sqsapi.SendMessageBatchRequestEntry, 10)
			for k := range entries {
				entries[k] = entry(strconv.Itoa(k), prefix+"-"+strconv.Itoa(i+k))
			}
			out, err := h.sendBatch(url, entries...)
			if err != nil || len(out.Failed) > 0 || len(out.Successful) != len(entries) {
				h.Errorf("SendMessageBatch = %+v, %v", out, err)
			}
			i += len(entries)
			continue
		}
		if _, err := h.send(&sqsapi.SendMessageInput{QueueUrl: url, MessageBody: prefix + "-" + strconv.Itoa(i)}); err != nil {
			h.Errorf("SendMessage = %s: %s", err.ID.QueryCode, err.Message)
		}
		i++
	}
}

// With no visibility timeout running out (a frozen clock), a standard
// queue under concurrent senders, long-polling receivers and deleters hands
// every message to exactly one receiver, once, and ends empty with no
// timer armed and no waiter registered.
func TestStressStandardQueueDeliversEachMessageOnce(t *testing.T) {
	const senders, perSender, receivers = 8, 60, 8
	const total = senders * perSender
	run(t, func(h *harness) {
		url := h.queue("stress", nil)
		seen := newLedger()
		var deleted atomic.Int64
		var wg sync.WaitGroup
		for s := range senders {
			wg.Go(func() { h.sendAll(url, "s"+strconv.Itoa(s), perSender) })
		}
		for r := range receivers {
			wg.Go(func() {
				for deleted.Load() < total {
					began := seen.now()
					out, err := h.receive(&sqsapi.ReceiveMessageInput{QueueUrl: url, MaxNumberOfMessages: new(int32(1 + r%10)), WaitTimeSeconds: new(int32(1))})
					if err != nil {
						h.Errorf("ReceiveMessage = %s: %s", err.ID.QueryCode, err.Message)
						return
					}
					for i := range out.Messages {
						if seen.received(val(out.Messages[i].Body), began) {
							h.Errorf("%s was received after its delete succeeded", val(out.Messages[i].Body))
						}
					}
					if r%2 == 0 && len(out.Messages) > 0 {
						for _, body := range h.deleteBatch(url, out.Messages) {
							seen.wasDeleted(body)
							deleted.Add(1)
						}
						continue
					}
					for i := range out.Messages {
						if err := h.remove(&sqsapi.DeleteMessageInput{QueueUrl: url, ReceiptHandle: val(out.Messages[i].ReceiptHandle)}); err != nil {
							h.Errorf("DeleteMessage = %s: %s", err.ID.QueryCode, err.Message)
							continue
						}
						seen.wasDeleted(val(out.Messages[i].Body))
						deleted.Add(1)
					}
				}
			})
		}
		wg.Wait()
		if len(seen.receives) != total {
			h.Errorf("%d distinct messages were received, want the %d sent", len(seen.receives), total)
		}
		for body, n := range seen.receives {
			if n != 1 {
				h.Errorf("%s was received %d times, want once: nothing made it visible again", body, n)
			}
		}
		attrs := h.attributes(url, "ApproximateNumberOfMessages", "ApproximateNumberOfMessagesNotVisible", "ApproximateNumberOfMessagesDelayed")
		for name, v := range attrs {
			if v != "0" {
				h.Errorf("%s = %s after every message was deleted, want 0", name, v)
			}
		}
		if n := visibilityTimers(h); n != 0 {
			h.Errorf("%d visibility timers are armed for deleted messages", n)
		}
		synctest.Wait()
		if n := h.Kernel.Waiters().Len(store.WaitKey("sqs:" + arnPrefix + "stress")); n != 0 {
			h.Errorf("%d long-poll registrations outlived their receives", n)
		}
	})
}

// sqs.md 9.2: with maxReceiveCount N a message is delivered N times and the
// receive that would be the next moves it to the dead-letter queue. Under
// receivers that delete at once, delete late with a handle whose timeout
// ran out, return a message early (ChangeMessageVisibility 0), extend it,
// or abandon it, every message ends in exactly one place: deleted, or in
// the dead-letter queue once after exactly N deliveries; and none is
// received again once a delete of it succeeded.
func TestStressVisibilityRacesDeleteAndRedrive(t *testing.T) {
	const senders, perSender, receivers, maxReceives = 4, 40, 8, 3
	const total = senders * perSender
	runRunning(t, func(h *harness) {
		dlq := h.queue("dlq", nil)
		url := h.queue("src", map[sqsapi.QueueAttributeName]string{"VisibilityTimeout": "2", "RedrivePolicy": redrivePolicy("dlq", maxReceives)})
		seen := newLedger()
		var stop atomic.Bool
		var wg sync.WaitGroup
		for s := range senders {
			wg.Go(func() { h.sendAll(url, "s"+strconv.Itoa(s), perSender) })
		}
		// act is what a receiver does with one message it received.
		act := func(rng *rand.Rand, m *sqsapi.Message) {
			handle, body := val(m.ReceiptHandle), val(m.Body)
			remove := func() {
				if err := h.remove(&sqsapi.DeleteMessageInput{QueueUrl: url, ReceiptHandle: handle}); err != nil {
					h.Errorf("DeleteMessage(%s) = %s: %s", body, err.ID.QueryCode, err.Message)
					return
				}
				seen.wasDeleted(body)
			}
			change := func(vt int32) {
				// A message another receiver deleted, or that moved to the
				// dead-letter queue, is no longer available.
				_, err := h.Invoke(h.Context(), sqsapi.OpChangeMessageVisibility, &sqsapi.ChangeMessageVisibilityInput{QueueUrl: url, ReceiptHandle: handle, VisibilityTimeout: vt})
				if err != nil && err.ID.QueryCode != "InvalidParameterValue" {
					h.Errorf("ChangeMessageVisibility(%s) = %s: %s", body, err.ID.QueryCode, err.Message)
				}
			}
			switch n := rng.IntN(10); {
			case n < 2:
				remove()
			case n < 4:
				// Past the visibility timeout: the delete races the expiry,
				// the next receive and the redrive.
				time.Sleep(time.Duration(1500+rng.IntN(1500)) * time.Millisecond)
				remove()
			case n < 6:
				change(0)
			case n < 7:
				change(3)
			default:
				// Abandoned: the visibility timeout returns it.
			}
		}
		for r := range receivers {
			wg.Go(func() {
				rng := stressRand(r)
				for !stop.Load() {
					began := seen.now()
					out, err := h.receive(&sqsapi.ReceiveMessageInput{QueueUrl: url, MaxNumberOfMessages: new(int32(1 + r%10)), WaitTimeSeconds: new(int32(1))})
					if err != nil {
						h.Errorf("ReceiveMessage = %s: %s", err.ID.QueryCode, err.Message)
						return
					}
					for i := range out.Messages {
						if seen.received(val(out.Messages[i].Body), began) {
							h.Errorf("%s was received after its delete succeeded", val(out.Messages[i].Body))
						}
					}
					for i := range out.Messages {
						act(rng, &out.Messages[i])
					}
				}
			})
		}
		// The source drains: each message is deleted or dead-lettered.
		empty := func() bool {
			for _, v := range h.attributes(url, "ApproximateNumberOfMessages", "ApproximateNumberOfMessagesNotVisible", "ApproximateNumberOfMessagesDelayed") {
				if v != "0" {
					return false
				}
			}
			return true
		}
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			for range 600 {
				if len(seen.snapshot()) == total && empty() {
					return
				}
				time.Sleep(time.Second)
			}
			h.Errorf("the source queue still held messages after 600 s: %v", h.attributes(url, "All"))
		}()
		<-sent
		stop.Store(true)
		wg.Wait()

		// What is left sits in the dead-letter queue, once each.
		dead := map[string]int{}
		for {
			msgs := h.mustReceive(&sqsapi.ReceiveMessageInput{QueueUrl: dlq, MaxNumberOfMessages: new(int32(10)), VisibilityTimeout: new(int32(3600)), MessageSystemAttributeNames: []sqsapi.MessageSystemAttributeName{"ApproximateReceiveCount"}})
			if len(msgs) == 0 {
				break
			}
			for i := range msgs {
				dead[val(msgs[i].Body)]++
				// The count carries over, and this receive adds one.
				if got := msgs[i].Attributes["ApproximateReceiveCount"]; got != strconv.Itoa(maxReceives+1) {
					h.Errorf("dead-lettered %s has ApproximateReceiveCount %s on its first receive there, want %d", val(msgs[i].Body), got, maxReceives+1)
				}
			}
		}
		receives := seen.snapshot()
		deadLettered := 0
		for s := range senders {
			for i := range perSender {
				body := "s" + strconv.Itoa(s) + "-" + strconv.Itoa(i)
				n, inDLQ := receives[body], dead[body]
				_, removed := seen.deleted[body]
				switch {
				case inDLQ > 1:
					h.Errorf("%s is in the dead-letter queue %d times", body, inDLQ)
				case inDLQ == 1 && n != maxReceives:
					h.Errorf("%s was dead-lettered after %d deliveries, want exactly maxReceiveCount %d", body, n, maxReceives)
				case inDLQ == 0 && !removed:
					h.Errorf("%s was lost: received %d times, never deleted and not in the dead-letter queue", body, n)
				case inDLQ == 0 && (n < 1 || n > maxReceives):
					h.Errorf("%s was delivered %d times before its delete, want 1 to %d", body, n, maxReceives)
				}
				deadLettered += inDLQ
			}
		}
		if len(dead) != deadLettered {
			h.Errorf("the dead-letter queue holds %d distinct bodies, %d of them sent: it holds messages nobody sent", len(dead), deadLettered)
		}
		if deadLettered == 0 || deadLettered == total {
			h.Errorf("%d of %d messages were dead-lettered; the schedule should exercise both ends", deadLettered, total)
		}
		if n := visibilityTimers(h); n != deadLettered {
			h.Errorf("%d visibility timers are armed, want %d: one for each dead-letter message in flight", n, deadLettered)
		}
	})
}

// snapshot returns a copy of the receive counts.
func (l *ledger) snapshot() map[string]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]int, len(l.receives))
	maps.Copy(out, l.receives)
	return out
}

// Every send wakes the parked receives, and a woken receive that loses the
// message to another parks again without missing the next send: as many
// one-message long polls as messages all return a message, with no time
// passing.
func TestStressSendsWakeEveryParkedReceive(t *testing.T) {
	const pollers, senders = 64, 8
	run(t, func(h *harness) {
		url := h.queue("wake", nil)
		start := time.Now()
		got := make(chan string, pollers)
		var wg sync.WaitGroup
		for range pollers {
			wg.Go(func() {
				out, err := h.receive(&sqsapi.ReceiveMessageInput{QueueUrl: url, WaitTimeSeconds: new(int32(20))})
				if err != nil {
					h.Errorf("ReceiveMessage = %s: %s", err.ID.QueryCode, err.Message)
					return
				}
				for i := range out.Messages {
					got <- val(out.Messages[i].Body)
				}
			})
		}
		synctest.Wait()
		for s := range senders {
			wg.Go(func() { h.sendAll(url, "s"+strconv.Itoa(s), pollers/senders) })
		}
		wg.Wait()
		close(got)
		var bodies []string
		for b := range got {
			bodies = append(bodies, b)
		}
		slices.Sort(bodies)
		if n := len(slices.Compact(slices.Clone(bodies))); len(bodies) != pollers || n != pollers {
			h.Errorf("%d receives returned %d messages, %d distinct; want one each", pollers, len(bodies), n)
		}
		if waited := time.Since(start); waited != 0 {
			h.Errorf("the receives took %s; a send should wake a parked receive at once", waited)
		}
	})
}

// groupOrder is what the receivers of a FIFO stress test saw of each
// message group: which receiver holds its in-flight messages, and its
// messages in the order they were delivered.
type groupOrder struct {
	mu        sync.Mutex
	holder    map[string]int
	delivered map[string][]sqsapi.Message
}

func newGroupOrder() *groupOrder {
	return &groupOrder{holder: map[string]int{}, delivered: map[string][]sqsapi.Message{}}
}

// take records that receiver r received msgs, all of one group, and
// reports the receiver that still holds messages of that group in flight,
// or -1.
func (g *groupOrder) take(group string, r int, msgs []sqsapi.Message) (other int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.delivered[group] = append(g.delivered[group], msgs...)
	if by, held := g.holder[group]; held {
		return by
	}
	g.holder[group] = r
	return -1
}

// release records that r is about to delete its last message of group.
func (g *groupOrder) release(group string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.holder, group)
}

// drainFIFO receives from url as receiver r until done reports true,
// deleting each message in the order received. It checks that no other
// receiver holds messages of a group this one is handed (sqs.md 8.1): a
// receiver gives a group up just before it deletes its last message of it,
// which is before the group can open for anyone else.
func (h *harness) drainFIFO(url string, r int, order *groupOrder, done func() bool, deleted *atomic.Int64) {
	for !done() {
		out, err := h.receive(&sqsapi.ReceiveMessageInput{
			QueueUrl: url, MaxNumberOfMessages: new(int32(1 + r%10)), WaitTimeSeconds: new(int32(1)),
			MessageSystemAttributeNames: []sqsapi.MessageSystemAttributeName{"MessageGroupId", "SequenceNumber"},
		})
		if err != nil {
			h.Errorf("ReceiveMessage = %s: %s", err.ID.QueryCode, err.Message)
			return
		}
		// A receive returns each group's messages together (sqs.md 8.1).
		var groups []string
		byGroup := map[string][]sqsapi.Message{}
		for i := range out.Messages {
			g := out.Messages[i].Attributes["MessageGroupId"]
			if _, ok := byGroup[g]; !ok {
				groups = append(groups, g)
			}
			byGroup[g] = append(byGroup[g], out.Messages[i])
		}
		for _, g := range groups {
			if by := order.take(g, r, byGroup[g]); by >= 0 {
				h.Errorf("receiver %d was handed %d messages of group %s while receiver %d held its messages in flight", r, len(byGroup[g]), g, by)
			}
		}
		for _, g := range groups {
			for i := range byGroup[g] {
				if i == len(byGroup[g])-1 {
					order.release(g)
				}
				if err := h.remove(&sqsapi.DeleteMessageInput{QueueUrl: url, ReceiptHandle: val(byGroup[g][i].ReceiptHandle)}); err != nil {
					h.Errorf("DeleteMessage(%s) = %s: %s", val(byGroup[g][i].Body), err.ID.QueryCode, err.Message)
				}
				deleted.Add(1)
			}
		}
	}
}

// sqs.md 8.1 and 8.2: under concurrent senders, each resending every
// message with its deduplication id as a client retry does, and concurrent
// receivers, a FIFO queue delivers each message once, each group's messages
// in the order of their sequence numbers, each sender's in the order it
// sent them, and never hands a group to a second receiver while the first
// holds its messages in flight.
func TestStressFIFOKeepsGroupOrderAndDeduplicates(t *testing.T) {
	const groups, sendersPerGroup, perSender, receivers = 6, 3, 30, 6
	const total = groups * sendersPerGroup * perSender
	run(t, func(h *harness) {
		url := h.fifoQueue("stress.fifo", nil)
		order := newGroupOrder()
		var deleted atomic.Int64
		var wg sync.WaitGroup
		for g := range groups {
			for s := range sendersPerGroup {
				wg.Go(func() {
					group := "g" + strconv.Itoa(g)
					for i := range perSender {
						body := group + "/" + strconv.Itoa(s) + "/" + strconv.Itoa(i)
						in := &sqsapi.SendMessageInput{QueueUrl: url, MessageBody: body, MessageGroupId: &group, MessageDeduplicationId: &body}
						first, err := h.send(in)
						if err != nil {
							h.Errorf("SendMessage(%s) = %s: %s", body, err.ID.QueryCode, err.Message)
							continue
						}
						again, err := h.send(in)
						if err != nil {
							h.Errorf("SendMessage(%s) again = %s: %s", body, err.ID.QueryCode, err.Message)
							continue
						}
						if val(again.MessageId) != val(first.MessageId) || val(again.SequenceNumber) != val(first.SequenceNumber) {
							h.Errorf("the retry of %s answered %s/%s, want the original %s/%s", body, val(again.MessageId), val(again.SequenceNumber), val(first.MessageId), val(first.SequenceNumber))
						}
					}
				})
			}
		}
		for r := range receivers {
			wg.Go(func() { h.drainFIFO(url, r, order, func() bool { return deleted.Load() >= total }, &deleted) })
		}
		wg.Wait()
		for g := range groups {
			group := "g" + strconv.Itoa(g)
			got := order.delivered[group]
			if len(got) != sendersPerGroup*perSender {
				h.Errorf("group %s delivered %d messages, want %d", group, len(got), sendersPerGroup*perSender)
			}
			next := make([]int, sendersPerGroup)
			lastSeq := ""
			for i := range got {
				seq := got[i].Attributes["SequenceNumber"]
				// Sequence numbers are 20 digits, so they compare as text.
				if len(seq) != 20 || seq <= lastSeq {
					h.Errorf("group %s delivered %s with SequenceNumber %s after %s", group, val(got[i].Body), seq, lastSeq)
				}
				lastSeq = seq
				parts := strings.Split(val(got[i].Body), "/")
				if len(parts) != 3 || parts[0] != group {
					h.Errorf("group %s delivered %q", group, val(got[i].Body))
					continue
				}
				s, errS := strconv.Atoi(parts[1])
				n, errN := strconv.Atoi(parts[2])
				if errS != nil || errN != nil || s < 0 || s >= sendersPerGroup {
					h.Errorf("group %s delivered %q", group, val(got[i].Body))
					continue
				}
				if n != next[s] {
					h.Errorf("group %s delivered %s, want message %d of sender %d next", group, val(got[i].Body), next[s], s)
				}
				next[s] = n + 1
			}
		}
		for _, v := range h.attributes(url, "ApproximateNumberOfMessages", "ApproximateNumberOfMessagesNotVisible") {
			if v != "0" {
				h.Errorf("the queue still counts %s messages after every one was deleted", v)
			}
		}
	})
}

// sqs.md 8.2: with content-based deduplication, senders racing to send the
// same bodies in the same order enqueue each body once, in that order.
func TestStressFIFOContentDeduplicationUnderRacingSenders(t *testing.T) {
	const senders, messages, receivers = 8, 150, 4
	run(t, func(h *harness) {
		url := h.fifoQueue("content.fifo", map[sqsapi.QueueAttributeName]string{"ContentBasedDeduplication": "true"})
		order := newGroupOrder()
		var deleted atomic.Int64
		var wg sync.WaitGroup
		group := "g"
		ids := make([]sync.Map, senders)
		for s := range senders {
			wg.Go(func() {
				for i := range messages {
					out, err := h.send(&sqsapi.SendMessageInput{QueueUrl: url, MessageBody: "m" + strconv.Itoa(i), MessageGroupId: &group})
					if err != nil {
						h.Errorf("SendMessage = %s: %s", err.ID.QueryCode, err.Message)
						continue
					}
					ids[s].Store(i, val(out.MessageId))
				}
			})
		}
		for r := range receivers {
			wg.Go(func() { h.drainFIFO(url, r, order, func() bool { return deleted.Load() >= messages }, &deleted) })
		}
		wg.Wait()
		got := order.delivered[group]
		if len(got) != messages {
			h.Fatalf("%d messages were delivered, want %d: one for each distinct body", len(got), messages)
		}
		for i := range got {
			if want := "m" + strconv.Itoa(i); val(got[i].Body) != want {
				h.Fatalf("delivery %d is %s, want %s", i, val(got[i].Body), want)
			}
			// Every sender was answered with the id of the one message
			// enqueued for the body.
			for s := range senders {
				if id, _ := ids[s].Load(i); id != val(got[i].MessageId) {
					h.Errorf("sender %d was answered MessageId %v for m%d, want the delivered %s", s, id, i, val(got[i].MessageId))
				}
			}
		}
	})
}

// PurgeQueue and DeleteQueue under traffic: senders, long-polling receivers
// and visibility changes keep running while the queue is purged and then
// deleted. Every call ends, the calls after the delete answer
// NonExistentQueue, and nothing of the queue is left: no timer and no
// parked receive.
func TestStressPurgeAndDeleteQueueUnderTraffic(t *testing.T) {
	const workers = 6
	runRunning(t, func(h *harness) {
		url := h.queue("doomed", map[sqsapi.QueueAttributeName]string{"VisibilityTimeout": "1"})
		gone := func(err *awserr.Error) bool {
			return err != nil && err.ID.QueryCode == "AWS.SimpleQueueService.NonExistentQueue"
		}
		var afterDelete atomic.Int64
		var wg sync.WaitGroup
		// check fails on any error but the queue being gone, and reports
		// whether the worker goes on.
		check := func(what string, err *awserr.Error) bool {
			switch {
			case err == nil:
				return true
			case gone(err):
				afterDelete.Add(1)
				return false
			}
			h.Errorf("%s = %s: %s", what, err.ID.QueryCode, err.Message)
			return false
		}
		for w := range workers {
			wg.Go(func() {
				for i := 0; ; i++ {
					_, err := h.send(&sqsapi.SendMessageInput{QueueUrl: url, MessageBody: strconv.Itoa(w) + "-" + strconv.Itoa(i), DelaySeconds: new(int32(i % 2))})
					if !check("SendMessage", err) {
						return
					}
					time.Sleep(500 * time.Millisecond)
				}
			})
			wg.Go(func() {
				rng := stressRand(w)
				for {
					out, err := h.receive(&sqsapi.ReceiveMessageInput{QueueUrl: url, MaxNumberOfMessages: new(int32(10)), WaitTimeSeconds: new(int32(20))})
					if !check("ReceiveMessage", err) {
						return
					}
					for i := range out.Messages {
						handle := val(out.Messages[i].ReceiptHandle)
						switch rng.IntN(3) {
						case 0:
							err = h.remove(&sqsapi.DeleteMessageInput{QueueUrl: url, ReceiptHandle: handle})
						case 1:
							_, err = h.Invoke(h.Context(), sqsapi.OpChangeMessageVisibility, &sqsapi.ChangeMessageVisibilityInput{QueueUrl: url, ReceiptHandle: handle, VisibilityTimeout: int32(rng.IntN(3))}) //nolint:gosec // G115: 0 to 2
							if err != nil && err.ID.QueryCode == "InvalidParameterValue" {
								// Purged, or deleted by another receiver.
								err = nil
							}
						}
						if !check("DeleteMessage or ChangeMessageVisibility", err) {
							return
						}
					}
				}
			})
		}
		// Purges 60 s apart succeed; one sooner is refused (sqs.md 5.2).
		for range 3 {
			time.Sleep(61 * time.Second)
			if _, err := h.Invoke(h.Context(), sqsapi.OpPurgeQueue, &sqsapi.PurgeQueueInput{QueueUrl: url}); err != nil {
				h.Errorf("PurgeQueue = %s: %s", err.ID.QueryCode, err.Message)
			}
		}
		time.Sleep(5 * time.Second)
		if err := h.deleteQueue(url); err != nil {
			h.Fatalf("DeleteQueue = %s: %s", err.ID.QueryCode, err.Message)
		}
		wg.Wait()
		if n := afterDelete.Load(); n != 2*workers {
			h.Errorf("%d workers ended on NonExistentQueue, want all %d", n, 2*workers)
		}
		if left := armed(h); len(left) != 0 {
			h.Errorf("timers outlived the deleted queue: %v", left)
		}
		synctest.Wait()
		if n := h.Kernel.Waiters().Len(store.WaitKey("sqs:" + arnPrefix + "doomed")); n != 0 {
			h.Errorf("%d long-poll registrations outlived the deleted queue", n)
		}
	})
}
