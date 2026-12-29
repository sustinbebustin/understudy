package cloudwatch

import (
	"time"

	"github.com/sustinbebustin/understudy/internal/api/cloudwatchapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/service/cloudwatch/alarm"
	"github.com/sustinbebustin/understudy/internal/store"
)

// QueueCounts are the messages one SQS queue holds at an instant, by what
// a receive could do with them, as GetQueueAttributes counts them.
type QueueCounts struct {
	// Visible messages can be received now.
	Visible int
	// NotVisible messages are in flight: received and not yet deleted or
	// visible again.
	NotVisible int
	// Delayed messages wait out their delay before a first receive.
	Delayed int
}

// QueueSampler reads a queue for the AWS/SQS metrics an alarm evaluation
// samples (cloudwatch-alarms.md 3.9). It is called on the timer goroutine
// with no cell held, so it must neither block nor invoke an operation (ADR
// 0006); the server binds it to SQS (ADR 0015 amendment of 2026-12-29). In
// each method ok is false when scope has no such queue.
type QueueSampler interface {
	// QueueCounts counts the queue's messages at an instant.
	QueueCounts(scope aws.Scope, queue string, at clock.Instant) (counts QueueCounts, ok bool)
	// OldestMessageAge is how long before an instant the oldest message
	// the age metric covers entered the queue, 0 when it covers none.
	OldestMessageAge(scope aws.Scope, queue string, at clock.Instant) (age time.Duration, ok bool)
}

// The namespace and the one dimension of the metrics SQS publishes
// (cloudwatch-alarms.md 3.9).
const (
	sqsNamespace       = "AWS/SQS"
	queueNameDimension = "QueueName"
)

// queueMetric is a vended metric understudy samples: one value of one
// queue.
type queueMetric struct {
	name, queue string
	unit        cloudwatchapi.StandardUnit
	// read reads the metric's value of a queue, as QueueSampler does.
	read func(q QueueSampler, scope aws.Scope, queue string, at clock.Instant) (v float64, ok bool)
}

// readCount reads the count pick takes of a queue's counts.
func readCount(pick func(QueueCounts) int) func(QueueSampler, aws.Scope, string, clock.Instant) (float64, bool) {
	return func(q QueueSampler, scope aws.Scope, queue string, at clock.Instant) (float64, bool) {
		counts, ok := q.QueueCounts(scope, queue, at)
		return float64(pick(counts)), ok
	}
}

// readAge reads a queue's oldest message age in whole seconds.
func readAge(q QueueSampler, scope aws.Scope, queue string, at clock.Instant) (float64, bool) {
	age, ok := q.OldestMessageAge(scope, queue, at)
	return float64(age / time.Second), ok
}

// queueMetricOf is the queue metric an alarm watches; ok is false for any
// other metric, which nothing but PutMetricData adds points to.
func queueMetricOf(in *cloudwatchapi.PutMetricAlarmInput) (m queueMetric, ok bool) {
	if in.Namespace == nil || *in.Namespace != sqsNamespace || in.MetricName == nil ||
		len(in.Dimensions) != 1 || in.Dimensions[0].Name != queueNameDimension {
		return queueMetric{}, false
	}
	m = queueMetric{name: *in.MetricName, queue: in.Dimensions[0].Value, unit: cloudwatchapi.StandardUnitCount}
	switch m.name {
	case "ApproximateNumberOfMessagesVisible":
		m.read = readCount(func(c QueueCounts) int { return c.Visible })
	case "ApproximateNumberOfMessagesNotVisible":
		m.read = readCount(func(c QueueCounts) int { return c.NotVisible })
	case "ApproximateNumberOfMessagesDelayed":
		m.read = readCount(func(c QueueCounts) int { return c.Delayed })
	case "ApproximateAgeOfOldestMessage":
		m.unit, m.read = cloudwatchapi.StandardUnitSeconds, readAge
	default:
		return queueMetric{}, false
	}
	return m, true
}

// sample is one datapoint of a queue metric, read and not stored yet.
type sample struct {
	metric queueMetric
	point  Point
}

// sampleFor reads the datapoint an evaluation of the alarm ref at due adds
// to the alarm's metric: nil when the alarm is not evaluated, watches no
// queue metric, or names a queue that does not exist, whose datapoint is
// then missing. It holds the alarm's cell only to read the alarm, never
// while it reads SQS (ADR 0005).
func (s *Service) sampleFor(ref alarmRef, due clock.Instant) *sample {
	cell, ok := s.cells.Lookup(ref.scope)
	if !ok || s.queues == nil {
		return nil
	}
	type watched struct {
		metric queueMetric
		ok     bool
	}
	w := store.Read(cell, func(st *State) watched {
		a, ok := st.Alarms[ref.name]
		if !ok {
			return watched{}
		}
		if _, notEvaluable := alarm.ConfigOf(&a.Config); notEvaluable != nil {
			return watched{}
		}
		m, ok := queueMetricOf(&a.Config)
		return watched{metric: m, ok: ok}
	})
	if !w.ok {
		return nil
	}
	v, ok := w.metric.read(s.queues, ref.scope, w.metric.queue, due)
	if !ok {
		return nil
	}
	return &sample{metric: w.metric, point: Point{
		At:    sampledMinute(due),
		Unit:  string(w.metric.unit),
		Stats: Stats{SampleCount: 1, Sum: v, Minimum: v, Maximum: v},
	}}
}

// sampledMinute is the minute a sample at due is stamped with: the one
// that ends at or holds due, since an evaluation at T0 reads up to and not
// including T0 (cloudwatch-alarms.md 3.2).
func sampledMinute(due clock.Instant) clock.Instant {
	return clock.FromWire(due.Wire().Add(-time.Nanosecond).Truncate(time.Minute))
}

// add stores the sample at now for an alarm of configuration in and
// reports whether it did. A minute another evaluation already sampled
// takes no second point, a sample read for a metric the alarm has since
// stopped watching is dropped, and a nil sample stores nothing.
func (p *sample) add(st *State, in *cloudwatchapi.PutMetricAlarmInput, now clock.Instant) bool {
	if p == nil {
		return false
	}
	m, ok := queueMetricOf(in)
	if !ok || m.name != p.metric.name || m.queue != p.metric.queue {
		return false
	}
	if len(seriesPoints(st, sqsNamespace, m.name, in.Dimensions, nil, p.point.At, p.point.At.Add(time.Minute))) > 0 {
		return false
	}
	st.addPoint(sqsNamespace, m.name, sortedDimensions(in.Dimensions), p.point, now)
	return true
}
