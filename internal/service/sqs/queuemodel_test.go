package sqs_test

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// referenceMessage is a message of a referenceQueue.
type referenceMessage struct {
	body, group string
	sent        clock.Instant
	// kept is when retention counts from.
	kept      clock.Instant
	visibleAt clock.Instant
	receives  int
	// handle is the latest receipt handle; empty before the first receive
	// and after a move to the dead-letter queue.
	handle string
	pinned bool
}

func (m *referenceMessage) visible(now clock.Instant) bool {
	return !m.pinned && m.visibleAt.Compare(now) <= 0
}

// referenceQueue is a queue as sqs.md describes it and nothing else: one
// slice in enqueue order, read from the start for every question.
type referenceQueue struct {
	name, url string
	fifo      bool
	delay     time.Duration
	retention time.Duration
	// maxReceives is the redrive policy's maxReceiveCount, 0 without one.
	maxReceives int
	messages    []referenceMessage
}

// expire drops the messages past retention, in flight or not (sqs.md 7.3).
func (q *referenceQueue) expire(now clock.Instant) {
	q.messages = slices.DeleteFunc(q.messages, func(m referenceMessage) bool { return m.kept.Add(q.retention).Compare(now) <= 0 })
}

// order lists the indices of the receivable messages in the order receives
// offer them. A standard queue goes oldest first, with the messages
// received three times after the others when maxReceiveCount is above
// three (sqs-dead-letter-queues.html). A FIFO queue goes group by group,
// each in send order up to its first hidden message (sqs.md 8.1). The
// groups go by their first message, which is understudy's choice: AWS
// specifies no order between them.
func (q *referenceQueue) order(now clock.Instant) []int {
	var out []int
	if q.fifo {
		var groups []string
		for i := range q.messages {
			if g := q.messages[i].group; !slices.Contains(groups, g) {
				groups = append(groups, g)
			}
		}
		for _, g := range groups {
			for i := range q.messages {
				if q.messages[i].group != g {
					continue
				}
				if !q.messages[i].visible(now) {
					break
				}
				out = append(out, i)
			}
		}
		return out
	}
	var back []int
	for i := range q.messages {
		switch m := &q.messages[i]; {
		case !m.visible(now):
		case q.maxReceives > 3 && m.receives >= 3:
			back = append(back, i)
		default:
			out = append(out, i)
		}
	}
	return append(out, back...)
}

// plan is what a receive of up to limit messages takes, in order, and what
// it moves to the dead-letter queue before it is full (sqs.md 9.2).
func (q *referenceQueue) plan(limit int, now clock.Instant) (take, move []int) {
	for _, i := range q.order(now) {
		if len(take) == limit {
			break
		}
		if q.maxReceives > 0 && q.messages[i].receives >= q.maxReceives {
			move = append(move, i)
		} else {
			take = append(take, i)
		}
	}
	return take, move
}

// remove takes the messages at the indices at out and returns them in
// queue order.
func (q *referenceQueue) remove(at ...int) []referenceMessage {
	var kept, out []referenceMessage
	for i := range q.messages {
		if slices.Contains(at, i) {
			out = append(out, q.messages[i])
		} else {
			kept = append(kept, q.messages[i])
		}
	}
	q.messages = kept
	return out
}

// counts are ApproximateNumberOfMessages, NotVisible and Delayed (sqs.md 4).
func (q *referenceQueue) counts(now clock.Instant) (n [3]int) {
	for i := range q.messages {
		switch m := &q.messages[i]; {
		case m.visible(now):
			n[0]++
		case m.receives > 0:
			n[1]++
		default:
			n[2]++
		}
	}
	return n
}

// queueMachine drives a queue and its dead-letter queue against their
// references.
type queueMachine struct {
	h *harness
	// main is the queue sends go to, dead its dead-letter queue.
	main, dead referenceQueue
	// groups is how many message groups the sends of a FIFO queue spread
	// over; 0 gives each message its own.
	groups int
	sent   int
	// purged is when each queue was last purged, by name.
	purged map[string]clock.Instant
}

func newQueueMachine(t *rapid.T, h *harness, n int) *queueMachine {
	m := &queueMachine{h: h, purged: map[string]clock.Instant{}}
	fifo := rapid.Bool().Draw(t, "fifo")
	m.dead = referenceQueue{name: fmt.Sprintf("model-%d-dead", n), fifo: fifo, retention: 2 * time.Minute}
	m.main = referenceQueue{name: fmt.Sprintf("model-%d", n), fifo: fifo, retention: 4 * 24 * time.Hour, maxReceives: rapid.IntRange(0, 5).Draw(t, "maxReceiveCount")}
	if fifo {
		m.main.name += ".fifo"
		m.dead.name += ".fifo"
		m.groups = rapid.SampledFrom([]int{0, 1, 3}).Draw(t, "groups")
	}
	m.create(t, &m.dead, map[sqsapi.QueueAttributeName]string{"MessageRetentionPeriod": "120"})
	attrs := map[sqsapi.QueueAttributeName]string{}
	if m.main.maxReceives > 0 {
		attrs["RedrivePolicy"] = redrivePolicy(m.dead.name, m.main.maxReceives)
	}
	m.create(t, &m.main, attrs)
	return m
}

func (m *queueMachine) create(t *rapid.T, q *referenceQueue, attrs map[sqsapi.QueueAttributeName]string) {
	if q.fifo {
		attrs["FifoQueue"] = "true"
	}
	out, err := m.h.create(&sqsapi.CreateQueueInput{QueueName: q.name, Attributes: attrs})
	if err != nil {
		t.Fatalf("CreateQueue(%s) = %s: %s", q.name, err.ID.QueryCode, err.Message)
	}
	q.url = val(out.QueueUrl)
}

// send sends up to 40 messages, more than a chunk of Messages holds.
func (m *queueMachine) send(t *rapid.T) {
	for range rapid.IntRange(1, 40).Draw(t, "messages") {
		m.sent++
		now, delay := m.h.Clock.Now(), m.main.delay
		in := &sqsapi.SendMessageInput{QueueUrl: m.main.url, MessageBody: "m" + strconv.Itoa(m.sent)}
		msg := referenceMessage{body: in.MessageBody, sent: now, kept: now}
		if m.main.fifo {
			msg.group = in.MessageBody
			if m.groups > 0 {
				msg.group = "g" + strconv.Itoa(rapid.IntRange(1, m.groups).Draw(t, "group"))
			}
			in.MessageGroupId, in.MessageDeduplicationId = &msg.group, &msg.body
		} else if d := rapid.Int32Range(-20, 20).Draw(t, "delay"); d >= 0 {
			in.DelaySeconds, delay = &d, time.Duration(d)*time.Second
		}
		if _, err := m.h.send(in); err != nil {
			t.Fatalf("SendMessage = %s: %s", err.ID.QueryCode, err.Message)
		}
		msg.visibleAt = now.Add(delay)
		m.main.messages = append(m.main.messages, msg)
	}
}

func (m *queueMachine) drawQueue(t *rapid.T) *referenceQueue {
	if rapid.IntRange(0, 3).Draw(t, "queue") == 0 {
		return &m.dead
	}
	return &m.main
}

// receive receives from either queue and compares every message returned
// with the one the reference takes.
func (m *queueMachine) receive(t *rapid.T) {
	q := m.drawQueue(t)
	limit, vt := rapid.Int32Range(1, 10).Draw(t, "maxNumberOfMessages"), rapid.Int32Range(0, 60).Draw(t, "visibilityTimeout")
	out, err := m.h.receive(&sqsapi.ReceiveMessageInput{
		QueueUrl: q.url, MaxNumberOfMessages: &limit, VisibilityTimeout: &vt, WaitTimeSeconds: new(int32(0)),
		MessageSystemAttributeNames: []sqsapi.MessageSystemAttributeName{"All"},
	})
	if err != nil {
		t.Fatalf("ReceiveMessage = %s: %s", err.ID.QueryCode, err.Message)
	}
	now := m.h.Clock.Now()
	take, move := q.plan(int(limit), now)
	describe := func(body, group, count, sent string) string {
		return body + " of group " + group + ", receive " + count + ", sent " + sent
	}
	got, want := make([]string, len(out.Messages)), make([]string, len(take))
	for k, msg := range out.Messages {
		a := msg.Attributes
		got[k] = describe(val(msg.Body), a["MessageGroupId"], a["ApproximateReceiveCount"], a["SentTimestamp"])
	}
	for k, i := range take {
		msg := &q.messages[i]
		msg.receives++
		msg.visibleAt = now.Add(time.Duration(vt) * time.Second)
		want[k] = describe(msg.body, msg.group, strconv.Itoa(msg.receives), strconv.FormatInt(msg.sent.Wire().UnixMilli(), 10))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ReceiveMessage(%s, max %d) at %s = %q\nwant %q", q.name, limit, now, got, want)
	}
	for k, i := range take {
		q.messages[i].handle = val(out.Messages[k].ReceiptHandle)
	}
	moved := q.remove(move...)
	for i := range moved {
		moved[i].visibleAt, moved[i].handle = now, ""
		if q.fifo {
			// A move to a FIFO dead-letter queue restarts retention
			// (sqs/R02 fifo-04-dlq-poll-0s).
			moved[i].kept = now
		}
	}
	m.dead.messages = append(m.dead.messages, moved...)
}

// drawReceived draws a message whose latest handle still acts on it: a
// FIFO message's expires with its visibility timeout (sqs.md 7.2).
func (m *queueMachine) drawReceived(t *rapid.T) (q *referenceQueue, i int) {
	q = m.drawQueue(t)
	now := m.h.Clock.Now()
	var held []int
	for i := range q.messages {
		if msg := &q.messages[i]; msg.handle != "" && (!q.fifo || !msg.visible(now)) {
			held = append(held, i)
		}
	}
	if len(held) == 0 {
		t.Skip("no message has a handle that acts")
	}
	return q, rapid.SampledFrom(held).Draw(t, "message")
}

func (m *queueMachine) remove(t *rapid.T) {
	q, i := m.drawReceived(t)
	if err := m.h.remove(&sqsapi.DeleteMessageInput{QueueUrl: q.url, ReceiptHandle: q.messages[i].handle}); err != nil {
		t.Fatalf("DeleteMessage(%s) = %s: %s", q.messages[i].body, err.ID.QueryCode, err.Message)
	}
	q.remove(i)
}

func (m *queueMachine) changeVisibility(t *rapid.T) {
	q, i := m.drawReceived(t)
	vt := rapid.Int32Range(0, 60).Draw(t, "visibilityTimeout")
	if _, err := m.h.Invoke(m.h.Context(), sqsapi.OpChangeMessageVisibility, &sqsapi.ChangeMessageVisibilityInput{QueueUrl: q.url, ReceiptHandle: q.messages[i].handle, VisibilityTimeout: vt}); err != nil {
		t.Fatalf("ChangeMessageVisibility(%s) = %s: %s", q.messages[i].body, err.ID.QueryCode, err.Message)
	}
	q.messages[i].visibleAt = m.h.Clock.Now().Add(time.Duration(vt) * time.Second)
}

// hold pins a message invisible or releases it, as a Lambda event source
// mapping does (ARCHITECTURE.md 9).
func (m *queueMachine) hold(t *rapid.T) {
	q, i := m.drawReceived(t)
	msg := &q.messages[i]
	mode := sqsapi.HoldVisibilityModePin
	if msg.pinned {
		mode = sqsapi.HoldVisibilityModeRelease
	}
	if _, err := m.h.Invoke(m.h.Context(), sqsapi.OpHoldVisibility, &sqsapi.HoldVisibilityInput{QueueUrl: q.url, ReceiptHandles: []string{msg.handle}, Mode: mode}); err != nil {
		t.Fatalf("HoldVisibility(%s) = %s: %s", msg.body, err.ID.QueryCode, err.Message)
	}
	msg.pinned = !msg.pinned
}

// purge empties a queue, at most once per 60 seconds (sqs.md 5.3).
func (m *queueMachine) purge(t *rapid.T) {
	q, now := m.drawQueue(t), m.h.Clock.Now()
	if at, ok := m.purged[q.name]; ok && now.Before(at.Add(time.Minute)) {
		t.Skip("purged less than a minute ago")
	}
	if _, err := m.h.Invoke(m.h.Context(), sqsapi.OpPurgeQueue, &sqsapi.PurgeQueueInput{QueueUrl: q.url}); err != nil {
		t.Fatalf("PurgeQueue = %s: %s", err.ID.QueryCode, err.Message)
	}
	q.messages, m.purged[q.name] = nil, now
}

// setAttributes changes the retention period, which applies to the
// messages queued, and the delay, which does on a FIFO queue only (sqs.md
// 4).
func (m *queueMachine) setAttributes(t *rapid.T) {
	q := &m.main
	retention, delay := rapid.IntRange(60, 300).Draw(t, "retention"), rapid.IntRange(0, 20).Draw(t, "delay")
	if err := m.h.setAttributes(q.url, map[sqsapi.QueueAttributeName]string{"MessageRetentionPeriod": strconv.Itoa(retention), "DelaySeconds": strconv.Itoa(delay)}); err != nil {
		t.Fatalf("SetQueueAttributes = %s: %s", err.ID.QueryCode, err.Message)
	}
	changed := q.delay != time.Duration(delay)*time.Second
	q.retention, q.delay = time.Duration(retention)*time.Second, time.Duration(delay)*time.Second
	for i := range q.messages {
		if msg := &q.messages[i]; q.fifo && changed && msg.receives == 0 {
			msg.visibleAt = msg.sent.Add(q.delay)
		}
	}
}

// moveBack runs a message move task that sends every dead letter back as a
// new message (sqs.md 9.3). It starts only while none is in flight, which
// the task would wait for.
func (m *queueMachine) moveBack(t *rapid.T) {
	now := m.h.Clock.Now()
	if n := m.dead.counts(now); n[0] == 0 || n[1]+n[2] > 0 {
		t.Skip("the dead-letter queue has nothing to move, or messages in flight")
	}
	if _, err := m.h.startTask(&sqsapi.StartMessageMoveTaskInput{SourceArn: arnPrefix + m.dead.name}); err != nil {
		t.Fatalf("StartMessageMoveTask = %s: %s", err.ID.QueryCode, err.Message)
	}
	for i := range m.dead.messages {
		msg := &m.dead.messages[i]
		m.main.messages = append(m.main.messages, referenceMessage{body: msg.body, group: msg.group, sent: now, kept: now, visibleAt: now.Add(m.main.delay)})
	}
	m.dead.messages = nil
}

// reload saves the state and loads it back, which releases the pins: they
// are the live poller's, not the queue's.
func (m *queueMachine) reload(t *rapid.T) {
	sections, err := m.h.svc.Export()
	if err != nil {
		t.Fatal(err)
	}
	m.h.svc.Reset(kernel.ResetScope{})
	m.h.Kernel.Timers().Scheduler().Clear()
	if err := m.h.svc.Import(sections); err != nil {
		t.Fatal(err)
	}
	m.h.svc.Rearm(m.h.Clock.Now())
	for _, q := range []*referenceQueue{&m.main, &m.dead} {
		for i := range q.messages {
			q.messages[i].pinned = false
		}
	}
}

func (m *queueMachine) advance(t *rapid.T) {
	if _, err := m.h.Clock.Advance(time.Duration(rapid.IntRange(1, 45).Draw(t, "seconds")) * time.Second); err != nil {
		t.Fatal(err)
	}
}

// check compares both queues' message counts with their references'.
func (m *queueMachine) check(t *rapid.T) {
	synctest.Wait()
	now := m.h.Clock.Now()
	for _, q := range []*referenceQueue{&m.main, &m.dead} {
		q.expire(now)
		want := map[sqsapi.QueueAttributeName]string{}
		for i, name := range []sqsapi.QueueAttributeName{"ApproximateNumberOfMessages", "ApproximateNumberOfMessagesNotVisible", "ApproximateNumberOfMessagesDelayed"} {
			want[name] = strconv.Itoa(q.counts(now)[i])
		}
		if got := m.h.attributes(q.url, slices.Collect(maps.Keys(want))...); !maps.Equal(got, want) {
			t.Fatalf("%s at %s holds %v, want %v", q.name, now, got, want)
		}
	}
}

// A queue answers as the plain reference of sqs.md 4, 7, 8.1 and 9 does,
// whatever it derives from its messages to avoid reading them all: through
// sends, receives, deletes, visibility changes, holds, purges, attribute
// changes, redrives, move tasks, saves and loads, expiries and the clock,
// each receive returns the reference's messages in its order with their
// receive counts and send times, and both queues report its counts.
func TestQueueFollowsTheModel(t *testing.T) {
	run(t, func(h *harness) {
		queues := 0
		rapid.Check(bubbleTB{h.T}, func(t *rapid.T) {
			queues++
			m := newQueueMachine(t, h, queues)
			receive := m.receive
			t.Repeat(map[string]func(*rapid.T){
				"send": m.send,
				// Three names draw receives three times as often.
				"receive":          receive,
				"receiveAgain":     receive,
				"receiveMore":      receive,
				"delete":           m.remove,
				"changeVisibility": m.changeVisibility,
				"hold":             m.hold,
				"purge":            m.purge,
				"setAttributes":    m.setAttributes,
				"moveBack":         m.moveBack,
				"reload":           m.reload,
				"advance":          m.advance,
				"":                 m.check,
			})
			for _, q := range []*referenceQueue{&m.main, &m.dead} {
				if err := h.deleteQueue(q.url); err != nil {
					t.Fatalf("DeleteQueue = %s: %s", err.ID.QueryCode, err.Message)
				}
			}
		})
	})
}
