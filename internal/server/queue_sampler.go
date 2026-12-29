package server

import (
	"time"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/service/cloudwatch"
	"github.com/sustinbebustin/understudy/internal/service/sqs"
)

// queueSampler answers CloudWatch's alarm evaluations from the SQS service,
// as services do not import each other (ADR 0015 amendment of 2026-12-29).
type queueSampler struct{ svc *sqs.Service }

var _ cloudwatch.QueueSampler = queueSampler{}

func (q queueSampler) QueueCounts(scope aws.Scope, queue string, at clock.Instant) (cloudwatch.QueueCounts, bool) {
	counts, ok := q.svc.QueueCounts(scope, queue, at)
	return cloudwatch.QueueCounts(counts), ok
}

func (q queueSampler) OldestMessageAge(scope aws.Scope, queue string, at clock.Instant) (time.Duration, bool) {
	return q.svc.OldestMessageAge(scope, queue, at)
}
