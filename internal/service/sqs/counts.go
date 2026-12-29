package sqs

import (
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
)

// QueueCounts are the messages a queue holds at an instant, each counted
// once: the three count attributes of GetQueueAttributes (sqs.md 4).
type QueueCounts struct {
	// Visible is ApproximateNumberOfMessages: receivable now.
	Visible int
	// NotVisible is ApproximateNumberOfMessagesNotVisible: in flight.
	NotVisible int
	// Delayed is ApproximateNumberOfMessagesDelayed: hidden before a first
	// receive.
	Delayed int
}

// QueueCounts counts the messages of scope's queue at an instant; ok is
// false when there is no such queue. It takes the queue's cell lock and
// neither blocks nor invokes, so a timer handler may call it (ADR 0006).
func (s *Service) QueueCounts(scope aws.Scope, queue string, at clock.Instant) (counts QueueCounts, ok bool) {
	counts, err := readQueue(s, queueRef{scope: scope, name: queue}, func(_ *State, q *Queue) QueueCounts { return q.counts(at) })
	return counts, err == nil
}

// counts sorts the messages of q by what a receive at now could do.
func (q *Queue) counts(now clock.Instant) QueueCounts {
	var c QueueCounts
	for _, m := range q.Messages.all() {
		switch {
		case m.visible(now):
			c.Visible++
		case m.Receives != nil:
			c.NotVisible++
		default:
			c.Delayed++
		}
	}
	return c
}
