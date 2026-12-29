package sqs_test

import (
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// wantAge checks the age of queue's oldest message now.
func (h *harness) wantAge(when, queue string, want time.Duration) {
	h.Helper()
	got, ok := h.svc.OldestMessageAge(h.Scope, queue, h.Clock.Now())
	if !ok || got != want {
		h.Errorf("%s: age of %s = %s, %t, want %s", when, queue, got, ok, want)
	}
}

// receiveTimes receives url's one receivable message n times, leaving it
// receivable.
func (h *harness) receiveTimes(url string, n int) {
	h.Helper()
	for i := range n {
		if got := h.mustReceive(&sqsapi.ReceiveMessageInput{QueueUrl: url, VisibilityTimeout: new(int32(0))}); len(got) != 1 {
			h.Fatalf("receive %d returned %d messages, want one", i+1, len(got))
		}
	}
}

// sqs.md 9.4: a standard queue's age leaves out a message received three
// times and not deleted, and is the next oldest one's.
func TestOldestMessageAgeLeavesOutARepeatedlyReceivedMessage(t *testing.T) {
	run(t, func(h *harness) {
		url := h.queue("standard", nil)
		h.mustSend(url, "poison")
		h.advance(time.Minute)
		h.receiveTimes(url, 2)
		h.wantAge("received twice", "standard", time.Minute)
		h.receiveTimes(url, 1)
		h.wantAge("received three times", "standard", 0)
		h.mustSend(url, "younger")
		h.advance(time.Minute)
		h.wantAge("with a younger message", "standard", time.Minute)
	})
}

// sqs.md 9.4: delayed and in-flight messages count, deleted and expired
// ones do not, and a queue without messages has age 0; one that does not
// exist has none.
func TestOldestMessageAgeCoversEveryMessageHeld(t *testing.T) {
	run(t, func(h *harness) {
		url := h.queue("held", map[sqsapi.QueueAttributeName]string{"MessageRetentionPeriod": "300"})
		h.advance(time.Minute)
		h.wantAge("empty", "held", 0)
		if _, ok := h.svc.OldestMessageAge(h.Scope, "gone", h.Clock.Now()); ok {
			h.Error("a queue that does not exist has an age")
		}

		h.mustSend(url, "in flight")
		received := h.mustReceive(&sqsapi.ReceiveMessageInput{QueueUrl: url, VisibilityTimeout: new(int32(600))})
		h.advance(time.Minute)
		if _, err := h.send(&sqsapi.SendMessageInput{QueueUrl: url, MessageBody: "delayed", DelaySeconds: new(int32(600))}); err != nil {
			h.Fatal(err.Message)
		}
		h.advance(time.Minute)
		h.wantAge("in flight", "held", 2*time.Minute)
		h.mustDelete(url, &received[0])
		h.wantAge("delayed", "held", time.Minute)

		// The retention ends 5 minutes after the send: an evaluation at
		// that instant may run before the message's retention timer.
		end := h.Clock.Now().Add(4 * time.Minute)
		if age, _ := h.svc.OldestMessageAge(h.Scope, "held", end); age != 0 {
			h.Errorf("age when the retention ends = %s, want 0", age)
		}
	})
}

// sqs.md 9.4: a FIFO queue leaves no message out of its age, however often
// it was received.
func TestOldestMessageAgeOfAFIFOQueueCountsEveryMessage(t *testing.T) {
	run(t, func(h *harness) {
		url := h.fifoQueue("orders.fifo", nil)
		h.sendTo(url, "g1", "poison", new("d1"))
		h.receiveTimes(url, 3)
		h.advance(time.Minute)
		h.wantAge("received three times", "orders.fifo", time.Minute)
	})
}

// sqs.md 9.4: the three receives are of the queue the message is in. Those
// that led to its redrive, which ApproximateReceiveCount carries over, do
// not leave it out of the dead-letter queue's age.
func TestOldestMessageAgeCountsReceivesSinceTheRedrive(t *testing.T) {
	run(t, func(h *harness) {
		dlq := h.queue("dlq", nil)
		src := h.queue("src", map[sqsapi.QueueAttributeName]string{"RedrivePolicy": redrivePolicy("dlq", 5)})
		h.mustSend(src, "poison")
		h.receiveTimes(src, 5)
		if got := h.receiveBodies(src, 1); len(got) != 0 {
			h.Fatalf("the receive past maxReceiveCount = %q, want none: the message moved", got)
		}
		h.advance(time.Minute)
		h.wantAge("a minute after the redrive", "dlq", time.Minute)
		h.receiveTimes(dlq, 2)
		h.wantAge("received twice there", "dlq", time.Minute)
		h.receiveTimes(dlq, 1)
		h.wantAge("received three times there", "dlq", 0)
	})
}

// sqs.md 9.4: a message move task restarts the age of what it moves, which
// is a new message to the queue it goes to.
func TestOldestMessageAgeRestartsAtAMoveTask(t *testing.T) {
	run(t, func(h *harness) {
		dlq := h.queue("dlq", nil)
		src := h.queue("src", map[sqsapi.QueueAttributeName]string{"VisibilityTimeout": "0", "RedrivePolicy": redrivePolicy("dlq", 1)})
		h.deadLetterMessages(src, 1)
		h.advance(time.Minute)
		h.wantAge("before the move", "dlq", time.Minute)
		if _, err := h.startTask(&sqsapi.StartMessageMoveTaskInput{SourceArn: arnPrefix + "dlq"}); err != nil {
			h.Fatal(err.Message)
		}
		if n := h.count(dlq); n != "0" {
			h.Fatalf("dead-letter queue holds %s messages after the move, want 0", n)
		}
		h.wantAge("after the move", "dlq", 0)
		h.wantAge("at the move", "src", 0)
		h.advance(30 * time.Second)
		h.wantAge("30 seconds after the move", "src", 30*time.Second)
	})
}

// A snapshot saved before messages carried entered loads, and their age
// counts from the send, a dead-lettered one's included.
func TestOldestMessageAgeOfAnOlderSnapshot(t *testing.T) {
	entered := regexp.MustCompile(`,"entered":"[^"]*"`)
	run(t, func(h *harness) {
		h.queue("dlq", nil)
		src := h.queue("src", map[sqsapi.QueueAttributeName]string{"RedrivePolicy": redrivePolicy("dlq", 1)})
		h.mustSend(src, "poison")
		h.receiveTimes(src, 1)
		h.advance(time.Minute)
		if got := h.receiveBodies(src, 1); len(got) != 0 {
			h.Fatalf("the receive past maxReceiveCount = %q, want none: the message moved", got)
		}
		h.mustSend(src, "waiting")
		sections, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		if n := len(entered.FindAll(sections[0].Data, -1)); n != 2 {
			h.Fatalf("the snapshot holds %d entry instants, want 2: %s", n, sections[0].Data)
		}
		sections[0].Data = entered.ReplaceAll(sections[0].Data, nil)
		h.svc.Reset(kernel.ResetScope{})
		h.Kernel.Timers().Scheduler().Clear()
		if err := h.svc.Import(sections); err != nil {
			h.Fatal(err)
		}
		h.svc.Rearm(h.Clock.Now())
		h.advance(time.Minute)
		h.wantAge("after the load", "src", time.Minute)
		h.wantAge("after the load", "dlq", 2*time.Minute)
	})
}

// sqs.md 9.4: a redrive restarts the age, and on a standard dead-letter
// queue nothing else: the message keeps its SentTimestamp and leaves a
// retention period after the original send.
func TestOldestMessageAgeRestartsAtARedrive(t *testing.T) {
	run(t, func(h *harness) {
		dlq := h.queue("dlq", map[sqsapi.QueueAttributeName]string{"MessageRetentionPeriod": "600"})
		src := h.queue("src", map[sqsapi.QueueAttributeName]string{"RedrivePolicy": redrivePolicy("dlq", 1)})
		h.mustSend(src, "poison")
		sentAt := strconv.FormatInt(h.Clock.Now().Wire().UnixMilli(), 10)
		h.receiveTimes(src, 1)
		h.advance(5 * time.Minute)
		h.wantAge("before the redrive", "src", 5*time.Minute)
		if got := h.receiveBodies(src, 1); len(got) != 0 {
			h.Fatalf("the receive past maxReceiveCount = %q, want none: the message moved", got)
		}
		h.wantAge("after the redrive", "src", 0)
		h.wantAge("at the redrive", "dlq", 0)
		h.advance(2 * time.Minute)
		h.wantAge("two minutes after the redrive", "dlq", 2*time.Minute)

		moved := h.mustReceive(&sqsapi.ReceiveMessageInput{QueueUrl: dlq, MessageSystemAttributeNames: []sqsapi.MessageSystemAttributeName{"SentTimestamp"}})
		if len(moved) != 1 || moved[0].Attributes["SentTimestamp"] != sentAt {
			h.Fatalf("dead-lettered message = %+v, want SentTimestamp %s, the original send", moved, sentAt)
		}
		h.advance(3*time.Minute - time.Second)
		h.wantAge("just before the retention ends", "dlq", 5*time.Minute-time.Second)
		h.advance(time.Second)
		if n := h.count(dlq); n != "0" {
			h.Errorf("dead-letter queue holds %s messages a retention period after the send, want 0", n)
		}
	})
}
