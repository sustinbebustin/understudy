package cloudwatch_test

import (
	"slices"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/cloudwatchapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/cloudwatch"
)

// sampler answers QueueCounts with a function of the queue and the instant,
// and an age of 0 for every queue that function finds.
type sampler func(scope aws.Scope, queue string, at clock.Instant) (cloudwatch.QueueCounts, bool)

func (f sampler) QueueCounts(scope aws.Scope, queue string, at clock.Instant) (cloudwatch.QueueCounts, bool) {
	return f(scope, queue, at)
}

func (f sampler) OldestMessageAge(scope aws.Scope, queue string, at clock.Instant) (time.Duration, bool) {
	_, ok := f(scope, queue, at)
	return 0, ok
}

// aging is a sampler of one queue, "orders", without messages but for one
// that entered it at the instant aging holds.
type aging struct{ entered clock.Instant }

func (a *aging) QueueCounts(_ aws.Scope, queue string, _ clock.Instant) (cloudwatch.QueueCounts, bool) {
	return cloudwatch.QueueCounts{Visible: 1}, queue == "orders"
}

func (a *aging) OldestMessageAge(_ aws.Scope, queue string, at clock.Instant) (time.Duration, bool) {
	return at.Sub(a.entered), queue == "orders"
}

// holding is a sampler of one queue, "orders", whose counts never change.
func holding(c cloudwatch.QueueCounts) sampler {
	return func(_ aws.Scope, queue string, _ clock.Instant) (cloudwatch.QueueCounts, bool) {
		return c, queue == "orders"
	}
}

// runQueues runs fn against CloudWatch with its queue metrics from q.
func runQueues(t *testing.T, q cloudwatch.QueueSampler, fn func(h *harness)) {
	t.Helper()
	kerneltest.Run(t, func(k *kerneltest.K) {
		svc := cloudwatch.New(k.Deps(cloudwatchapi.Service()), cloudwatch.Options{Queues: q})
		fn(&harness{K: k, svc: svc})
	}, kerneltest.Services(cloudwatchapi.Service()), kerneltest.Deliver(&sink{}))
}

// queueNamed is the dimension set of a queue's metrics.
func queueNamed(queue string) []cloudwatchapi.Dimension {
	return []cloudwatchapi.Dimension{{Name: "QueueName", Value: queue}}
}

// queueAlarm is an alarm on queue's AWS/SQS metric being above 0, the
// Maximum of one 60-second period.
func queueAlarm(name, metric, queue string) *cloudwatchapi.PutMetricAlarmInput {
	in := evalAlarm(name)
	in.Namespace, in.MetricName, in.Dimensions = new("AWS/SQS"), new(metric), queueNamed(queue)
	in.Statistic, in.Threshold = new(cloudwatchapi.StatisticMaximum), new(0.0)
	return in
}

// datapoint is one minute of a queue metric.
type datapoint struct {
	at       string
	max, cnt float64
}

// datapoints are the minutes of orders' metric over the past hour, all
// with unit Count.
func (h *harness) datapoints(metric string) []datapoint {
	h.Helper()
	return h.datapointsIn(metric, cloudwatchapi.StandardUnitCount)
}

// datapointsIn are the minutes of orders' metric over the past hour whose
// unit is unit.
func (h *harness) datapointsIn(metric string, unit cloudwatchapi.StandardUnit) []datapoint {
	h.Helper()
	out := h.stats(&cloudwatchapi.GetMetricStatisticsInput{
		Namespace: "AWS/SQS", MetricName: metric, Dimensions: queueNamed("orders"),
		StartTime: h.now().Add(-time.Hour), EndTime: h.now().Add(time.Hour), Period: 60, Unit: new(unit),
		Statistics: []cloudwatchapi.Statistic{cloudwatchapi.StatisticMaximum, cloudwatchapi.StatisticSampleCount},
	})
	got := make([]datapoint, len(out.Datapoints))
	for i, d := range out.Datapoints {
		got[i] = datapoint{at: d.Timestamp.Format("15:04:05"), max: *d.Maximum, cnt: *d.SampleCount}
	}
	return got
}

// since is now less d, as datapoint.at reads.
func (h *harness) since(d time.Duration) string { return h.now().Add(-d).Format("15:04:05") }

// listed are the names of the metrics ListMetrics lists.
func (h *harness) listed() []string {
	h.Helper()
	metrics := must(h, cloudwatchapi.OpListMetrics, &cloudwatchapi.ListMetricsInput{}).Metrics
	names := make([]string, len(metrics))
	for i, m := range metrics {
		names[i] = *m.Namespace + " " + *m.MetricName
	}
	return names
}

// Each evaluation stores the queue's count at its own due instant, stamped
// in the minute before it, since an evaluation at T0 reads up to and not
// including T0 (cloudwatch-alarms.md 3.2, 3.9).
func TestEvaluationSamplesTheQueueAtItsDueInstant(t *testing.T) {
	var t0 clock.Instant
	minutes := sampler(func(_ aws.Scope, _ string, at clock.Instant) (cloudwatch.QueueCounts, bool) {
		n := int(at.Sub(t0) / time.Minute)
		return cloudwatch.QueueCounts{Visible: n, NotVisible: 10 * n, Delayed: 100 * n}, true
	})
	for metric, unit := range map[string]float64{
		"ApproximateNumberOfMessagesVisible":    1,
		"ApproximateNumberOfMessagesNotVisible": 10,
		"ApproximateNumberOfMessagesDelayed":    100,
	} {
		t.Run(metric, func(t *testing.T) {
			runQueues(t, minutes, func(h *harness) {
				t0 = h.Clock.Now()
				must(h, cloudwatchapi.OpPutMetricAlarm, queueAlarm("depth", metric, "orders"))
				h.advance(3 * time.Minute)
				want := []datapoint{{h.since(3 * time.Minute), unit, 1}, {h.since(2 * time.Minute), 2 * unit, 1}, {h.since(time.Minute), 3 * unit, 1}}
				if got := h.datapoints(metric); !slices.Equal(got, want) {
					h.Errorf("datapoints = %+v, want %+v", got, want)
				}
			})
		})
	}
}

// The age of the oldest message is stored in whole Seconds, and read by an
// alarm that names that unit; a queue that does not exist has none
// (cloudwatch-alarms.md 3.9).
func TestEvaluationSamplesTheOldestMessageAge(t *testing.T) {
	const age = "ApproximateAgeOfOldestMessage"
	oldest := &aging{}
	runQueues(t, oldest, func(h *harness) {
		oldest.entered = h.Clock.Now().Add(-500 * time.Millisecond)
		for name, queue := range map[string]string{"old": "orders", "gone": "gone"} {
			in := queueAlarm(name, age, queue)
			in.Threshold, in.Unit = new(100.0), new(cloudwatchapi.StandardUnitSeconds)
			must(h, cloudwatchapi.OpPutMetricAlarm, in)
		}
		h.advance(2 * time.Minute)
		want := []datapoint{{h.since(2 * time.Minute), 60, 1}, {h.since(time.Minute), 120, 1}}
		if got := h.datapointsIn(age, cloudwatchapi.StandardUnitSeconds); !slices.Equal(got, want) {
			h.Errorf("datapoints = %+v, want %+v", got, want)
		}
		if got := h.datapoints(age); len(got) != 0 {
			h.Errorf("datapoints with unit Count = %+v, want none", got)
		}
		if got := *h.one("old").StateValue; got != cloudwatchapi.StateValueAlarm {
			h.Errorf("state = %s, want ALARM", got)
		}
		if got := *h.one("gone").StateValue; got != cloudwatchapi.StateValueInsufficientData {
			h.Errorf("state of the alarm on a missing queue = %s, want INSUFFICIENT_DATA", got)
		}
		if got := h.listed(); !slices.Equal(got, []string{"AWS/SQS " + age}) {
			h.Errorf("ListMetrics = %v, want the one series", got)
		}
	})
}

// Alarms on one series store one datapoint a minute between them, a
// sub-minute alarm's six evaluations included.
func TestAlarmsShareOneSamplePerMinute(t *testing.T) {
	runQueues(t, holding(cloudwatch.QueueCounts{Visible: 4}), func(h *harness) {
		const metric = "ApproximateNumberOfMessagesVisible"
		for name, period := range map[string]int32{"a": 60, "b": 60, "five": 300, "fast": 10} {
			in := queueAlarm(name, metric, "orders")
			in.Period = new(period)
			must(h, cloudwatchapi.OpPutMetricAlarm, in)
		}
		h.advance(2 * time.Minute)
		want := []datapoint{{h.since(2 * time.Minute), 4, 1}, {h.since(time.Minute), 4, 1}}
		if got := h.datapoints(metric); !slices.Equal(got, want) {
			h.Errorf("datapoints = %+v, want %+v", got, want)
		}
	})
}

// A queue that does not exist has no datapoint, so its alarm does what
// TreatMissingData says (cloudwatch-alarms.md 3.5).
func TestAlarmOnAMissingQueueReadsMissingData(t *testing.T) {
	for treatment, want := range map[string]cloudwatchapi.StateValue{
		"missing":      cloudwatchapi.StateValueInsufficientData,
		"ignore":       cloudwatchapi.StateValueInsufficientData,
		"breaching":    cloudwatchapi.StateValueAlarm,
		"notBreaching": cloudwatchapi.StateValueOk,
	} {
		t.Run(treatment, func(t *testing.T) {
			runQueues(t, holding(cloudwatch.QueueCounts{Visible: 1}), func(h *harness) {
				in := queueAlarm("depth", "ApproximateNumberOfMessagesVisible", "gone")
				in.TreatMissingData = new(treatment)
				must(h, cloudwatchapi.OpPutMetricAlarm, in)
				h.advance(2 * time.Minute)
				if got := *h.one("depth").StateValue; got != want {
					h.Errorf("state = %s, want %s", got, want)
				}
				if got := h.listed(); len(got) != 0 {
					h.Errorf("ListMetrics = %v, want none", got)
				}
			})
		})
	}
}

// Only the three queue counts and the oldest message's age under the one
// QueueName dimension are sampled: every other AWS/SQS metric and AWS/*
// namespace reads as missing (cloudwatch-alarms.md 12.7), and so do alarms
// that are never evaluated.
func TestOtherVendedMetricsStayMissing(t *testing.T) {
	const visible = "ApproximateNumberOfMessagesVisible"
	for name, change := range map[string]func(in *cloudwatchapi.PutMetricAlarmInput){
		"messages sent":     func(in *cloudwatchapi.PutMetricAlarmInput) { in.MetricName = new("NumberOfMessagesSent") },
		"messages received": func(in *cloudwatchapi.PutMetricAlarmInput) { in.MetricName = new("NumberOfMessagesReceived") },
		"messages deleted":  func(in *cloudwatchapi.PutMetricAlarmInput) { in.MetricName = new("NumberOfMessagesDeleted") },
		"empty receives":    func(in *cloudwatchapi.PutMetricAlarmInput) { in.MetricName = new("NumberOfEmptyReceives") },
		"another namespace": func(in *cloudwatchapi.PutMetricAlarmInput) { in.Namespace = new("AWS/Lambda") },
		"no dimension":      func(in *cloudwatchapi.PutMetricAlarmInput) { in.Dimensions = nil },
		"another dimension": func(in *cloudwatchapi.PutMetricAlarmInput) {
			in.Dimensions = []cloudwatchapi.Dimension{{Name: "Queue", Value: "orders"}}
		},
		"a second dimension": func(in *cloudwatchapi.PutMetricAlarmInput) {
			in.Dimensions = append(in.Dimensions, cloudwatchapi.Dimension{Name: "Region", Value: "us-east-1"})
		},
		"an extended statistic": func(in *cloudwatchapi.PutMetricAlarmInput) {
			in.Statistic, in.ExtendedStatistic = nil, new("p90")
		},
	} {
		t.Run(name, func(t *testing.T) {
			runQueues(t, holding(cloudwatch.QueueCounts{Visible: 1, NotVisible: 1, Delayed: 1}), func(h *harness) {
				in := queueAlarm("other", visible, "orders")
				change(in)
				must(h, cloudwatchapi.OpPutMetricAlarm, in)
				h.advance(2 * time.Minute)
				if got := h.listed(); len(got) != 0 {
					h.Errorf("ListMetrics = %v, want none", got)
				}
				if got := *h.one("other").StateValue; got != cloudwatchapi.StateValueInsufficientData {
					h.Errorf("state = %s, want INSUFFICIENT_DATA", got)
				}
			})
		})
	}
}

// Metric reads never sample: a queue no alarm names has no data, and
// reading a sampled series stores nothing.
func TestMetricReadsDoNotSample(t *testing.T) {
	const visible = "ApproximateNumberOfMessagesVisible"
	runQueues(t, holding(cloudwatch.QueueCounts{Visible: 2}), func(h *harness) {
		read := func() []float64 {
			q := stat("q", visible, "Maximum", 60)
			q.MetricStat.Metric.Namespace, q.MetricStat.Metric.Dimensions = new("AWS/SQS"), queueNamed("orders")
			return h.around(q).MetricDataResults[0].Values
		}
		h.advance(5 * time.Minute)
		if values, names := read(), h.listed(); len(values) != 0 || len(names) != 0 {
			h.Fatalf("without an alarm GetMetricData = %v and ListMetrics = %v, want nothing", values, names)
		}
		must(h, cloudwatchapi.OpPutMetricAlarm, queueAlarm("depth", visible, "orders"))
		if values := read(); len(values) != 0 {
			h.Fatalf("before the first evaluation GetMetricData = %v, want nothing", values)
		}
		h.advance(time.Minute)
		for range 2 {
			if values := read(); !slices.Equal(values, []float64{2}) {
				h.Errorf("GetMetricData = %v, want [2]", values)
			}
		}
		if names := h.listed(); !slices.Equal(names, []string{"AWS/SQS " + visible}) {
			h.Errorf("ListMetrics = %v", names)
		}
		if got := h.datapoints(visible); len(got) != 1 {
			h.Errorf("datapoints after the reads = %+v, want one", got)
		}
	})
}

// The queue is the alarm's account and region's.
func TestSampleIsOfTheAlarmsScope(t *testing.T) {
	var asked []aws.Scope
	record := sampler(func(scope aws.Scope, _ string, _ clock.Instant) (cloudwatch.QueueCounts, bool) {
		asked = append(asked, scope)
		return cloudwatch.QueueCounts{}, true
	})
	runQueues(t, record, func(h *harness) {
		must(h, cloudwatchapi.OpPutMetricAlarm, queueAlarm("depth", "ApproximateNumberOfMessagesVisible", "orders"))
		h.advance(time.Minute)
		if !slices.Equal(asked, []aws.Scope{h.Scope}) {
			h.Errorf("sampled in %v, want once in %v", asked, h.Scope)
		}
	})
}

// The queue is read with no CloudWatch cell held (ADR 0005), so the alarm
// can change meanwhile: the evaluation then stores nothing of the metric
// the alarm no longer watches.
func TestSampleOfAnAlarmChangedMeanwhileIsDropped(t *testing.T) {
	const visible = "ApproximateNumberOfMessagesVisible"
	var update func()
	racing := sampler(func(aws.Scope, string, clock.Instant) (cloudwatch.QueueCounts, bool) {
		update()
		return cloudwatch.QueueCounts{Visible: 9}, true
	})
	runQueues(t, racing, func(h *harness) {
		update = func() { must(h, cloudwatchapi.OpPutMetricAlarm, evalAlarm("depth")) }
		must(h, cloudwatchapi.OpPutMetricAlarm, queueAlarm("depth", visible, "orders"))
		h.advance(time.Minute)
		if names := h.listed(); len(names) != 0 {
			h.Errorf("ListMetrics = %v, want none", names)
		}
	})
}

// Samples are ordinary points: a snapshot carries them and Reset drops
// them.
func TestSamplesAreInSnapshotsAndReset(t *testing.T) {
	const visible = "ApproximateNumberOfMessagesVisible"
	runQueues(t, holding(cloudwatch.QueueCounts{Visible: 3}), func(h *harness) {
		must(h, cloudwatchapi.OpPutMetricAlarm, queueAlarm("depth", visible, "orders"))
		h.advance(2 * time.Minute)
		saved := h.datapoints(visible)
		if len(saved) != 2 {
			h.Fatalf("datapoints = %+v, want two", saved)
		}
		sections, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if got := h.datapoints(visible); len(got) != 0 {
			h.Errorf("datapoints after Reset = %+v", got)
		}
		if err := h.svc.Import(sections); err != nil {
			h.Fatal(err)
		}
		if got := h.datapoints(visible); !slices.Equal(got, saved) {
			h.Errorf("datapoints after Import = %+v, want %+v", got, saved)
		}
	})
}
