package sqs

import (
	"time"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
)

// OldestMessageAge is the ApproximateAgeOfOldestMessage of scope's queue at
// an instant (sqs.md 9.4), 0 for a queue that holds no message it covers;
// ok is false when there is no such queue. It locks and calls as
// QueueCounts does.
func (s *Service) OldestMessageAge(scope aws.Scope, queue string, at clock.Instant) (age time.Duration, ok bool) {
	age, err := readQueue(s, queueRef{scope: scope, name: queue}, func(_ *State, q *Queue) time.Duration { return q.oldestAge(at) })
	return age, err == nil
}

// poisonReceives is how many receives without a delete leave a message out
// of a standard queue's age (sqs.md 9.4).
const poisonReceives = 3

// oldestAge is how long before now the oldest message the age covers
// entered q. The messages are in entry order except those saved before
// Entered was, so it looks at each.
func (q *Queue) oldestAge(now clock.Instant) time.Duration {
	retention := seconds(q.Attributes.MessageRetentionPeriod)
	var oldest time.Duration
	for _, m := range q.Messages.all() {
		poison := q.FIFO == nil && m.receivesHere() >= poisonReceives
		// The retention timer due at now may not have fired yet.
		if poison || m.expired(retention, now) {
			continue
		}
		oldest = max(oldest, now.Sub(m.enteredAt()))
	}
	return oldest
}
