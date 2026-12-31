package cloudwatch

import (
	"context"
	"log/slog"

	"github.com/sustinbebustin/understudy/internal/api/cloudwatchapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// The namespace, name and one dimension of the metric SNS publishes about
// deliveries that failed (cloudwatch-alarms.md 3.9).
const (
	snsNamespace              = "AWS/SNS"
	failedNotificationsMetric = "NumberOfNotificationsFailed"
	topicNameDimension        = "TopicName"
)

// NotificationFailed stores one failed delivery of topic at the instant at
// as a point of 1 in the topic's account and region, whether or not an
// alarm names the topic (cloudwatch-alarms.md 3.9; ADR 0015, second
// amendment of 2026-12-29). The outbox calls it from the attempt that
// failed.
//
// It is a write of its own after the outbox recorded the attempt, as
// ActionEnded is: a snapshot cut between the two loses the count. A failed
// write is logged, not returned: the delivery has failed either way. One
// refused because a reset or snapshot load dropped the delivery's state
// (kernel.Call.Withdrawn) is no failure and is not logged: the count goes
// with that state. A reset that names the outbox without CloudWatch leaves
// the metric, which then lacks it.
func (s *Service) NotificationFailed(ctx context.Context, c *kernel.Call, topic aws.ARN, at clock.Instant) {
	scope, err := aws.ScopeOf(topic)
	if err != nil {
		s.k.Log().LogAttrs(ctx, slog.LevelError, "the outbox reported a failed delivery of a topic whose ARN names no account and region; it is not counted in "+failedNotificationsMetric,
			slog.String("topic", topic.String()), slog.String("error", err.Error()))
		return
	}
	dims := []Dimension{{Name: topicNameDimension, Value: topic.Resource}}
	point := Point{
		At:    storedAt(at, nil),
		Unit:  string(cloudwatchapi.StandardUnitCount),
		Stats: Stats{SampleCount: 1, Sum: 1, Minimum: 1, Maximum: 1},
	}
	_, werr := kernel.Write(c, s.cells, scope, func(st *State, now clock.Instant, _ *kernel.Tx) (struct{}, *awserr.Error) {
		st.addPoint(snsNamespace, failedNotificationsMetric, dims, point, now)
		return struct{}{}, nil
	})
	if werr != nil && !c.Withdrawn() {
		s.k.Log().LogAttrs(ctx, slog.LevelError, "the metric write of a failed SNS delivery failed; the delivery has failed, and it is not counted in "+failedNotificationsMetric,
			slog.String("topic", topic.String()), slog.String("error", werr.Message))
	}
}
