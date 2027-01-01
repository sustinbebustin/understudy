package sqs_test

import (
	"iter"
	"maps"
	"math/rand/v2"
	"runtime"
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
// stay fast under -race; CONTRIBUTING.md (Test layers) has the command that
// repeats them to look for rare schedules.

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
		func() {
			// Deferred so a failed read of the attributes still ends the
			// receivers before the bubble does.
			defer wg.Wait()
			defer stop.Store(true)
			for range 600 {
				if len(seen.snapshot()) == total && empty() {
					return
				}
				time.Sleep(time.Second)
			}
			h.Errorf("the source queue still held messages after 600 s: %v", h.attributes(url, "All"))
		}()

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

// contendWaiters keeps n goroutines taking the lock of the kernel's waiter
// registry until the returned func is called, which waits for them to end.
// Subscribing to a queue and waking it take that lock, so a receive about
// to subscribe is held up there for as long as a racing send needs to
// commit and wake. Without the contention the window between a receive's
// look at its queue and its subscription is a few instructions wide, and a
// receive that did the two in the wrong order would almost never be caught.
// The goroutines never block, so the bubble's clock stands still until
// they end.
func (h *harness) contendWaiters(n int) (release func()) {
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			for !stop.Load() {
				h.Kernel.Waiters().Len("stress:nobody-waits-here")
				runtime.Gosched()
			}
		})
	}
	return func() {
		stop.Store(true)
		wg.Wait()
	}
}

// Every send wakes the parked receives, and a woken receive that loses the
// message to another parks again without missing the next send: on each
// queue as many one-message long polls as messages all return a message,
// with no time passing. A receive that looked at its queue before it
// subscribed would miss a send landing in between and wait out its 20 s.
// Only the last send to a queue can be missed for good, since a later one
// wakes the receive again, so the race has one trial per queue and round:
// the test runs many short rounds, not one long one, each under
// contendWaiters.
func TestStressSendsWakeEveryParkedReceive(t *testing.T) {
	const rounds, queues, pollers = 24, 4, 8
	run(t, func(h *harness) {
		urls := make([]string, queues)
		for q := range urls {
			urls[q] = h.queue("wake-"+strconv.Itoa(q), nil)
		}
		for round := range rounds {
			start := time.Now()
			got := make([]chan string, queues)
			var polling, sending sync.WaitGroup
			for q := range queues {
				got[q] = make(chan string, pollers)
				for range pollers {
					polling.Go(func() {
						out, err := h.receive(&sqsapi.ReceiveMessageInput{QueueUrl: urls[q], WaitTimeSeconds: new(int32(20))})
						if err != nil {
							h.Errorf("ReceiveMessage = %s: %s", err.ID.QueryCode, err.Message)
							return
						}
						for i := range out.Messages {
							got[q] <- val(out.Messages[i].Body)
						}
					})
				}
			}
			synctest.Wait()
			release := h.contendWaiters(4)
			for q := range queues {
				sending.Go(func() { h.sendAll(urls[q], strconv.Itoa(round)+"/"+strconv.Itoa(q), pollers) })
			}
			sending.Wait()
			release()
			polling.Wait()
			for q := range queues {
				close(got[q])
				bodies := slices.Sorted(chanSeq(got[q]))
				if n := len(slices.Compact(slices.Clone(bodies))); len(bodies) != pollers || n != pollers {
					h.Errorf("round %d: the %d receives of queue %d returned %d messages, %d distinct; want one each", round, pollers, q, len(bodies), n)
				}
			}
			if waited := time.Since(start); waited != 0 {
				h.Errorf("round %d: the receives took %s; a send should wake a parked receive at once", round, waited)
			}
			if h.Failed() {
				// The messages a missed wake left behind would be taken for
				// the next round's.
				return
			}
		}
	})
}

// chanSeq iterates over what a closed channel still holds.
func chanSeq[T any](ch <-chan T) iter.Seq[T] {
	return func(yield func(T) bool) {
		for v := range ch {
			if !yield(v) {
				return
			}
		}
	}
}

// sqs.md 8.1: a FIFO group with a message in flight is closed, and deleting
// that message opens it for the parked receives. With every message sent
// beforehand and as many one-message long polls as messages, each deleting
// what it received, every group is delivered in the order it was sent and
// no time passes: only the delete of a group's message in flight can wake
// the receive that takes the next one, so a delete that woke nobody would
// leave the polls to wait out their 20 s.
func TestStressDeletesOpenFIFOGroupsForParkedReceives(t *testing.T) {
	const groups, perGroup = 8, 12
	run(t, func(h *harness) {
		url := h.fifoQueue("opens.fifo", nil)
		for g := range groups {
			for i := range perGroup {
				body := strconv.Itoa(g) + "/" + strconv.Itoa(i)
				h.sendTo(url, strconv.Itoa(g), body, &body)
			}
		}
		start := time.Now()
		var (
			mu        sync.Mutex
			delivered = map[string][]string{}
			wg        sync.WaitGroup
		)
		for range groups * perGroup {
			wg.Go(func() {
				out, err := h.receive(&sqsapi.ReceiveMessageInput{
					QueueUrl: url, WaitTimeSeconds: new(int32(20)),
					MessageSystemAttributeNames: []sqsapi.MessageSystemAttributeName{"MessageGroupId"},
				})
				if err != nil {
					h.Errorf("ReceiveMessage = %s: %s", err.ID.QueryCode, err.Message)
					return
				}
				for i := range out.Messages {
					// The group stays closed until the delete below, so its
					// deliveries are recorded in the order they happened.
					group := out.Messages[i].Attributes["MessageGroupId"]
					mu.Lock()
					delivered[group] = append(delivered[group], val(out.Messages[i].Body))
					mu.Unlock()
					if err := h.remove(&sqsapi.DeleteMessageInput{QueueUrl: url, ReceiptHandle: val(out.Messages[i].ReceiptHandle)}); err != nil {
						h.Errorf("DeleteMessage(%s) = %s: %s", val(out.Messages[i].Body), err.ID.QueryCode, err.Message)
					}
				}
			})
		}
		wg.Wait()
		for g := range groups {
			group := strconv.Itoa(g)
			want := make([]string, perGroup)
			for i := range want {
				want[i] = group + "/" + strconv.Itoa(i)
			}
			if !slices.Equal(delivered[group], want) {
				h.Errorf("group %s was delivered as %v, want %v", group, delivered[group], want)
			}
		}
		if waited := time.Since(start); waited != 0 {
			h.Errorf("the receives took %s; the delete of a group's message in flight should wake a parked receive at once", waited)
		}
	})
}

// A long poll returns as soon as a message is available (sqs.md 7.1), so a
// delay or a visibility timeout that ends wakes the parked receives at that
// instant (sqs.md 7.3). Under receivers that long-poll and abandon whatever
// they receive, each message is delivered when its delay ends and again at
// every visibility timeout after that, to the instant, until its
// maxReceiveCount is used up and the next receive moves it to the
// dead-letter queue (sqs.md 9.2). A timer that woke nobody would leave the
// message to the next poll, up to 20 s late.
func TestStressTimersWakeParkedReceivesOnTime(t *testing.T) {
	const messages, receivers, maxReceives, delays = 48, 6, 3, 4
	const visibility = 2 * time.Second
	runRunning(t, func(h *harness) {
		dlq := h.queue("late", nil)
		url := h.queue("timed", map[sqsapi.QueueAttributeName]string{"VisibilityTimeout": "2", "RedrivePolicy": redrivePolicy("late", maxReceives)})
		start := time.Now()
		var (
			mu        sync.Mutex
			delivered = map[string][]time.Duration{}
			stop      atomic.Bool
			wg        sync.WaitGroup
		)
		for r := range receivers {
			wg.Go(func() {
				for !stop.Load() {
					out, err := h.receive(&sqsapi.ReceiveMessageInput{QueueUrl: url, MaxNumberOfMessages: new(int32(1 + r%10)), WaitTimeSeconds: new(int32(20))})
					if err != nil {
						h.Errorf("ReceiveMessage = %s: %s", err.ID.QueryCode, err.Message)
						return
					}
					at := time.Since(start)
					mu.Lock()
					for i := range out.Messages {
						delivered[val(out.Messages[i].Body)] = append(delivered[val(out.Messages[i].Body)], at)
					}
					mu.Unlock()
				}
			})
		}
		synctest.Wait()
		for i := range messages {
			if _, err := h.send(&sqsapi.SendMessageInput{QueueUrl: url, MessageBody: strconv.Itoa(i), DelaySeconds: new(int32(i % delays))}); err != nil {
				h.Fatalf("SendMessage = %s: %s", err.ID.QueryCode, err.Message)
			}
		}
		// Past the last message's last delivery and its move.
		time.Sleep(delays*time.Second + maxReceives*visibility)
		stop.Store(true)
		wg.Wait()
		for i := range messages {
			want := make([]time.Duration, maxReceives)
			for n := range want {
				want[n] = time.Duration(i%delays)*time.Second + time.Duration(n)*visibility
			}
			if got := delivered[strconv.Itoa(i)]; !slices.Equal(got, want) {
				h.Errorf("message %d was delivered at %v, want %v: when its delay and each visibility timeout ended", i, got, want)
			}
		}
		if n := h.count(dlq); n != strconv.Itoa(messages) {
			h.Errorf("the dead-letter queue holds %s messages, want all %d", n, messages)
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
// NonExistentQueue, the delete ends the receives parked on the queue at
// once, not when their 20 s run out, and nothing of the queue is left: no
// timer and no parked receive.
func TestStressPurgeAndDeleteQueueUnderTraffic(t *testing.T) {
	const workers = 4
	runRunning(t, func(h *harness) {
		url := h.queue("doomed", map[sqsapi.QueueAttributeName]string{"VisibilityTimeout": "1"})
		gone := func(err *awserr.Error) bool {
			return err != nil && err.ID.QueryCode == "AWS.SimpleQueueService.NonExistentQueue"
		}
		var afterDelete atomic.Int64
		var wg sync.WaitGroup
		// receiverEnded is when each receiver's last call returned.
		var receiverEnded [workers]time.Time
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
				// The senders take turns, 300 ms apart, every two seconds:
				// each fake instant with work costs a pass of the bubble.
				time.Sleep(time.Duration(w) * 300 * time.Millisecond)
				for i := 0; ; i++ {
					_, err := h.send(&sqsapi.SendMessageInput{QueueUrl: url, MessageBody: strconv.Itoa(w) + "-" + strconv.Itoa(i), DelaySeconds: new(int32(i % 2))})
					if !check("SendMessage", err) {
						return
					}
					time.Sleep(2 * time.Second)
				}
			})
			wg.Go(func() {
				rng := stressRand(w)
				defer func() { receiverEnded[w] = time.Now() }()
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
		// Purges 60 s apart succeed; one sooner is refused (sqs.md 5.3).
		purge := func() *awserr.Error {
			_, err := h.Invoke(h.Context(), sqsapi.OpPurgeQueue, &sqsapi.PurgeQueueInput{QueueUrl: url})
			return err
		}
		for range 2 {
			time.Sleep(61 * time.Second)
			if err := purge(); err != nil {
				h.Errorf("PurgeQueue = %s: %s", err.ID.QueryCode, err.Message)
			}
		}
		if err := purge(); err == nil || err.ID.QueryCode != "AWS.SimpleQueueService.PurgeQueueInProgress" {
			h.Errorf("PurgeQueue right after another = %v, want PurgeQueueInProgress", err)
		}
		// At an instant when no sender sends and no timer is due, so the
		// bubble's clock reached it with every receiver parked in its long
		// poll and only the delete can end them.
		time.Sleep(5250 * time.Millisecond)
		if err := h.deleteQueue(url); err != nil {
			h.Fatalf("DeleteQueue = %s: %s", err.ID.QueryCode, err.Message)
		}
		deleted := time.Now()
		wg.Wait()
		if n := afterDelete.Load(); n != 2*workers {
			h.Errorf("%d workers ended on NonExistentQueue, want all %d", n, 2*workers)
		}
		for w, ended := range receiverEnded {
			if !ended.Equal(deleted) {
				h.Errorf("receiver %d ended %s after DeleteQueue returned; the delete should wake the receives parked on its queue", w, ended.Sub(deleted))
			}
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
