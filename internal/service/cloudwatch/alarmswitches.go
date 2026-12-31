package cloudwatch

import (
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
)

// alarmResearch is the research note the alarm switches cite.
const alarmResearch = "docs/research/cloudwatch-alarms.md"

// alarmEvaluationOps are the operations whose observable alarm state an
// evaluation switch governs.
func alarmEvaluationOps() []string {
	return []string{"cloudwatch.PutMetricAlarm", "cloudwatch.DescribeAlarms"}
}

// alarmActionOps are the operations whose transitions run actions and send
// events: an evaluation (armed by PutMetricAlarm) or SetAlarmState.
func alarmActionOps() []string {
	return []string{"cloudwatch.PutMetricAlarm", "cloudwatch.SetAlarmState"}
}

// alarmSwitches are the rows of cloudwatch-alarms.md 12.2 that package
// alarm and the service implement: cadence, window, range, the
// missing-data algorithm, warm-up, the texts, the notification and event
// payloads, and what a refused action does (12.4); and the one the
// enforcer implements for them, the aws:SourceOwner of an SNS action's
// publish (5.3).
func alarmSwitches() []fidelity.Entry {
	// The alarm recordings are evidence only: their steps wait on AWS's
	// evaluations or read SQS queues the deliveries filled, which the
	// replayer cannot drive.
	unreplayed := func(recorded string) fidelity.NoScenario {
		return fidelity.NoScenario{Reason: recorded + " (testdata/parity); not replayed: the steps wait on evaluations or read the queues alarm deliveries filled"}
	}
	switches := []fidelity.Switch[string]{
		{
			Name: "cloudwatch.alarm.evaluation-cadence", Value: "minute,10s-for-high-resolution,hourly-past-one-day",
			Label: evidence.AWSDoc, Ref: alarmResearch + "#31-cadence-and-phase", Ops: alarmEvaluationOps(),
			Settles: fidelity.NoScenario{Reason: "AWS documents the cadence (alarm-evaluation); no recording observes the instant of an evaluation"},
		},
		{
			Name: "cloudwatch.alarm.evaluation-phase", Value: "minute-boundary",
			Label: evidence.Inferred, Ref: alarmResearch + "#31-cadence-and-phase", Ops: alarmEvaluationOps(),
			Settles: fidelity.NoScenario{Reason: "AWS evaluates at an arbitrary second, which does not change the data a minute's evaluation reads; no recording can pin it"},
		},
		{
			Name: "cloudwatch.alarm.first-evaluation", Value: "next-boundary",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#31-cadence-and-phase", Record: "CWA-03", Ops: alarmEvaluationOps(),
			Settles: unreplayed("CWA-03 recorded the first evaluation 32 s after the create"),
		},
		{
			// Recorded for 60 and 300 seconds (CWA-01, CWA-04); CWA-02
			// recorded sub-minute alarms reading one period behind the
			// 10-second division, which understudy does not do.
			Name: "cloudwatch.alarm.window-anchor", Value: "evaluation-minute",
			Label: evidence.AWSDoc, Ref: alarmResearch + "#32-the-window-bins-anchored-at-the-evaluation-minute", Record: "CWA-02", Ops: alarmEvaluationOps(),
			Settles: unreplayed("CWA-02 recorded sub-minute periods, which differ"),
		},
		{
			Name: "cloudwatch.alarm.mixed-units", Value: "first-unit-by-name",
			Label: evidence.Inferred, Ref: alarmResearch + "#33-which-series-and-which-statistic", Ops: alarmEvaluationOps(),
			Settles: fidelity.NoScenario{Reason: "AWS documents an alarm on a metric of several units without Unit as undefined, so no recording can settle it"},
		},
		{
			// N + 5 at 60 s and N + 2 at 300 s are recorded; other periods,
			// sub-minute ones among them, are inferred.
			Name: "cloudwatch.alarm.evaluation-range", Value: "n-plus-5-for-60s,n-plus-2-otherwise",
			Label: evidence.Inferred, Ref: alarmResearch + "#34-evaluation-range-n-and-m", Record: "CWA-01", Ops: alarmEvaluationOps(),
			Settles: unreplayed("CWA-01 recorded the 60 and 300 second ranges; other periods are unrecorded"),
		},
		{
			// AWS documents the metrics, their unit and dimension; it
			// publishes SQS's every minute for every active queue, where
			// understudy samples a queue as an alarm on it is evaluated.
			// What counts as a failed notification is the next switch's.
			Name: "cloudwatch.alarm.vended-metrics", Value: "sqs-queue-counts-and-oldest-message-age-sampled-by-evaluations,sns-failed-notifications-counted",
			Label: evidence.AWSDoc, Ref: alarmResearch + "#39-vended-metrics",
			Ops:     append(alarmEvaluationOps(), "cloudwatch.GetMetricData", "cloudwatch.GetMetricStatistics", "cloudwatch.ListMetrics"),
			Settles: fidelity.NoScenario{Reason: "unrecorded: no recording holds AWS/SQS metric data"},
		},
		{
			// Recorded for a refused SQS delivery (IAM-ENF-18) and for HTTP
			// attempts (SNSH-05); once for a function is documented only.
			Name: "cloudwatch.alarm.failed-notifications", Value: "every-attempt-over-http,once-elsewhere",
			Label: evidence.AWSDoc, Ref: alarmResearch + "#39-vended-metrics", Record: "IAM-ENF-18, SNSH-05",
			Ops:     append(alarmEvaluationOps(), "cloudwatch.GetMetricData", "cloudwatch.GetMetricStatistics", "cloudwatch.ListMetrics"),
			Settles: fidelity.NoScenario{Reason: "IAM-ENF-18 recorded an SQS endpoint and SNSH-05 HTTP ones (testdata/parity), and no recording holds a Lambda endpoint's count; not replayed: the counts are of deliveries between services, which the replay cannot send"},
		},
		{
			// What AWS's pages leave open about the age: its value with no
			// message to report, whether a message move task restarts it,
			// and whether receives before a redrive count (sqs.md 9.4).
			Name: "cloudwatch.alarm.oldest-message-age", Value: "zero-when-none,restarts-at-move-task,receives-of-its-queue",
			Label: evidence.Inferred, Ref: alarmResearch + "#39-vended-metrics",
			Ops:     append(alarmEvaluationOps(), "cloudwatch.GetMetricData", "cloudwatch.GetMetricStatistics"),
			Settles: fidelity.NoScenario{Reason: "unrecorded: no recording holds AWS/SQS metric data"},
		},
		{
			Name: "cloudwatch.alarm.unaged-breach", Value: "alarm-if-aged-in-range-else-retain",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#35-missing-data-the-algorithm", Record: "CWA-04", Ops: alarmEvaluationOps(),
			Settles: unreplayed("CWA-04 recorded"),
		},
		{
			Name: "cloudwatch.alarm.unchanged-state", Value: "no-update",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#38-what-a-transition-does-and-what-no-transition-does", Record: "CWA-05", Ops: alarmEvaluationOps(),
			Settles: unreplayed("CWA-05 recorded"),
		},
		{
			Name: "cloudwatch.alarm.set-same-state", Value: "no-change",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#23-updates-setalarmstate-and-the-next-evaluation", Record: "CWA-17",
			Ops:     []string{"cloudwatch.SetAlarmState", "cloudwatch.DescribeAlarms", "cloudwatch.DescribeAlarmHistory"},
			Settles: unreplayed("CWA-17 recorded"),
		},
		{
			Name: "cloudwatch.alarm.dynamodb-missing-data", Value: "as-configured",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#37-special-cases", Record: "CWA-21", Ops: alarmEvaluationOps(),
			Settles: unreplayed("CWA-21 recorded"),
		},
		{
			Name: "cloudwatch.alarm.warm-up-end", Value: "every-period-has-data",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#24-warm-up", Record: "CWA-22", Ops: alarmEvaluationOps(),
			Settles: unreplayed("CWA-22 recorded"),
		},
		{
			Name: "cloudwatch.alarm.reason-format", Value: "count-form-unless-datapoints-to-alarm",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#41-statereason-texts", Record: "CWA-06, CWA-07, CWA-08", Ops: alarmEvaluationOps(),
			Settles: unreplayed("CWA-06, CWA-07, CWA-08 recorded"),
		},
		{
			Name: "cloudwatch.alarm.number-format", Value: "java-double",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#43-formatting", Record: "CWA-09, CWA-15",
			Ops:     append(alarmEvaluationOps(), "cloudwatch.DescribeAlarmHistory"),
			Settles: unreplayed("CWA-09, CWA-15 recorded"),
		},
		{
			Name: "cloudwatch.alarm.sns.unset-fields", Value: "description-null,treat-missing-data-empty,unit-null,low-sample-empty,datapoints-to-alarm-omitted,mute-window-false",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#51-message-body", Record: "CWA-11", Ops: alarmActionOps(),
			Settles: unreplayed("CWA-11 recorded"),
		},
		{
			// The form itself, a numeric Period, Metrics and no
			// single-metric member in the samples' member order, is what an
			// AWS SDK fixture and two public samples show; the value names
			// what they leave open and the one member written unlike them,
			// TreatMissingData, which is the plain value CWA-11 recorded
			// and not the samples' line of text. Alarms on Metrics are
			// never evaluated, so only SetAlarmState sends this message,
			// and the Action item of DescribeAlarmHistory embeds it.
			Name:  "cloudwatch.alarm.sns.metrics-trigger",
			Value: "period-of-returned-query-else-first-else-null,datapoints-to-alarm-after-evaluation-periods,treat-missing-data-plain,queries-as-sent,dimensions-by-name,return-data-true-unset,label-unit-omitted-unset,threshold-metric-id-for-threshold",
			Label: evidence.Inferred, Ref: alarmResearch + "#51-message-body", Record: "CWA-28",
			Ops: []string{"cloudwatch.SetAlarmState", "cloudwatch.DescribeAlarmHistory"},
			Settles: fidelity.NoScenario{Reason: "unrecorded: no recording covers the notification of an alarm on Metrics (CWA-28 is queued). Its Trigger follows " +
				"the aws-lambda-go fixture cloudwatch-alarm-sns-payload-multiple-metrics.json and the messages in aws-samples/kinesis-auto-scaling and " +
				"jojoldu/blog-code, which all have queries of one period, one dimension each and no DatapointsToAlarm; the anomaly detection form rests " +
				"on the two jojoldu/blog-code messages of 2021 alone. Their TreatMissingData is a line of text, \"- TreatMissingData: missing\" with " +
				"padding after the colon, which understudy does not write: it writes the plain value, as the single-metric messages of 2026 have it (CWA-11)"},
		},
		{
			Name: "cloudwatch.alarm.sns.subject", Value: "state-quoted-name-in-region-long-name,100-chars",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#52-subject-and-region", Record: "CWA-12", Ops: alarmActionOps(),
			Settles: unreplayed("CWA-11, CWA-12 recorded"),
		},
		{
			Name: "cloudwatch.alarm.sns.fifo-group", Value: "sha256-hex-of-alarm-arn,uuid-dedup-id",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#53-delivery", Record: "CWA-13", Ops: alarmActionOps(),
			Settles: unreplayed("CWA-13 recorded"),
		},
		{
			// authz.SourceOwner supplies the key, to the enforcer when it
			// decides the publish and to the advice of iam.enforce off: a
			// topic's default policy is conditioned on it alone.
			Name: "cloudwatch.alarm.sns.source-owner", Value: "present",
			Label: evidence.Inferred, Ref: alarmResearch + "#53-delivery", Record: "CWA-25", Ops: alarmActionOps(),
			Settles: fidelity.NoScenario{Reason: "unrecorded: AWS delivered through a topic that had its default policy (CWA-11, CWA-16), which admits only a call carrying " +
				"AWS:SourceOwner, and SNS documents CloudWatch among the services that set aws:SourceOwner when publishing; no recording shows the key or its value " +
				"(iam-enforcement-surfaces.md 7.2)"},
		},
		{
			Name: "cloudwatch.alarm.events.actions-disabled", Value: "events-sent",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#62-eventbridge-events", Record: "CWA-14",
			Ops:     append(alarmActionOps(), "cloudwatch.EnableAlarmActions", "cloudwatch.DisableAlarmActions"),
			Settles: unreplayed("CWA-14 recorded"),
		},
		{
			Name: "cloudwatch.alarm.events.metric-id", Value: "one-per-configuration",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#62-eventbridge-events", Record: "CWA-15",
			Ops:     append(alarmActionOps(), "cloudwatch.DeleteAlarms", "cloudwatch.EnableAlarmActions", "cloudwatch.DisableAlarmActions"),
			Settles: unreplayed("CWA-14, CWA-15 recorded"),
		},
		{
			Name: "cloudwatch.alarm.actions.denied", Value: "dropped",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#124-actions-and-delivery", Record: "CWA-23", Ops: alarmActionOps(),
			Settles: unreplayed("CWA-23 recorded"),
		},
		{
			// A replay would need 60 SetAlarmState calls as setup; the
			// recorded page is evidence only.
			Name: "cloudwatch.alarm.history.page-size", Value: "50",
			Label: evidence.AWSRecorded, Ref: alarmResearch + "#81-describealarmhistory", Record: "CWA-18",
			Ops:     []string{"cloudwatch.DescribeAlarmHistory"},
			Settles: fidelity.NoScenario{Reason: "CWA-18 recorded (testdata/parity/cloudwatch/CWA-18/first-page.json); not replayed: it would take 60 SetAlarmState setup calls"},
		},
	}
	entries := make([]fidelity.Entry, len(switches))
	for i, s := range switches {
		entries[i] = s.Entry()
	}
	return entries
}
