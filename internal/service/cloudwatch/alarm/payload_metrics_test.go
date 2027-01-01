package alarm_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/cloudwatchapi"
	"github.com/sustinbebustin/understudy/internal/service/cloudwatch/alarm"
)

// metricsTriggerSwitch names the inferred points of the Trigger of an alarm
// on Metrics (cwa 5.1; CWA-28, not recorded).
const (
	metricsTriggerSwitch = "cloudwatch.alarm.sns.metrics-trigger"
	metricsTriggerValue  = "period-of-returned-query-else-first-else-null,datapoints-to-alarm-after-evaluation-periods,treat-missing-data-plain,queries-as-sent,dimensions-by-name,return-data-true-unset,label-unit-omitted-unset,threshold-metric-id-for-threshold"
)

// The Trigger objects of three public notifications of alarms on Metrics
// (cwa 5.1), compact as a message carries them. No recording covers such an
// alarm (CWA-28 is queued).
const (
	// An AWS SDK test fixture, sanitized by its authors:
	// https://github.com/aws/aws-lambda-go/blob/v1.55.1/events/testdata/cloudwatch-alarm-sns-payload-multiple-metrics.json
	// (the Trigger inside Sns.Message, verbatim).
	lambdaGoTrigger = `{"Period":60,"EvaluationPeriods":1,"ComparisonOperator":"GreaterThanThreshold","Threshold":0.0,` +
		`"TreatMissingData":"- TreatMissingData:                    missing","EvaluateLowSampleCountPercentile":"",` +
		`"Metrics":[{"Expression":"m1*1","Id":"e1","Label":"Expression1","ReturnData":true},` +
		`{"Id":"m1","MetricStat":{"Metric":{"Dimensions":[{"value":"TestInstance","name":"InstanceId"}],"MetricName":"NetworkOut","Namespace":"AWS/EC2"},` +
		`"Period":60,"Stat":"Average"},"ReturnData":false}]}`
	// A message of 2020, seven queries, Label on the MetricStat entries:
	// https://github.com/aws-samples/kinesis-auto-scaling/blob/main/golang/TestAlarmJsons/Alarm1.json
	// (pretty-printed there; compacted here, its members in its order).
	kinesisTrigger = `{"Period":60,"EvaluationPeriods":1,"ComparisonOperator":"GreaterThanOrEqualToThreshold","Threshold":0.4,` +
		`"TreatMissingData":"- TreatMissingData:                    ignore","EvaluateLowSampleCountPercentile":"",` +
		`"Metrics":[{"Id":"m1","Label":"IncomingBytes","MetricStat":{"Metric":{"Dimensions":[{"value":"auto-scaling-demo-stream","name":"StreamName"}],` +
		`"MetricName":"IncomingBytes","Namespace":"AWS/Kinesis"},"Period":60,"Stat":"Sum"},"ReturnData":false},` +
		`{"Id":"m2","Label":"IncomingRecords","MetricStat":{"Metric":{"Dimensions":[{"value":"auto-scaling-demo-stream","name":"StreamName"}],` +
		`"MetricName":"IncomingRecords","Namespace":"AWS/Kinesis"},"Period":60,"Stat":"Sum"},"ReturnData":false},` +
		`{"Expression":"FILL(m1,0)","Id":"e1","Label":"FillMissingDataPointsWithZeroForIncomingBytes","ReturnData":false},` +
		`{"Expression":"FILL(m2,0)","Id":"e2","Label":"FillMissingDataPointsWithZeroForIncomingRecords","ReturnData":false},` +
		`{"Expression":"e1/(1024*1024*60*1)","Id":"e3","Label":"IncomingBytesUsageFactor","ReturnData":false},` +
		`{"Expression":"e2/(1000*60*1)","Id":"e4","Label":"IncomingRecordsUsageFactor","ReturnData":false},` +
		`{"Expression":"MAX([e3,e4])","Id":"e5","Label":"ScalingTrigger","ReturnData":true}]}`
	// A message of 2021 of an anomaly detection alarm, ThresholdMetricId
	// where Threshold stands and a MetricStat entry without a Label:
	// https://github.com/jojoldu/blog-code/blob/master/aws/cloudwatch-alarm/test/message1.json
	// (pretty-printed there; compacted here, its members in its order).
	anomalyTrigger = `{"Period":60,"EvaluationPeriods":10,"ComparisonOperator":"GreaterThanUpperThreshold","ThresholdMetricId":"ad1",` +
		`"TreatMissingData":"- TreatMissingData:                    missing","EvaluateLowSampleCountPercentile":"",` +
		`"Metrics":[{"Id":"m1","MetricStat":{"Metric":{"Dimensions":[{"value":"test","name":"DBInstanceIdentifier"}],` +
		`"MetricName":"CPUUtilization","Namespace":"AWS/RDS"},"Period":60,"Stat":"Average"},"ReturnData":true},` +
		`{"Expression":"ANOMALY_DETECTION_BAND(m1, 3)","Id":"ad1","Label":"CPUUtilization (expected)","ReturnData":true}]}`
)

// plainTreatMissingData is a sample's Trigger with its TreatMissingData,
// the text "- TreatMissingData:                    <value>" in the messages
// of 2020 and 2021, replaced by the plain value AWS recorded in 2026
// (CWA-11; cwa 5.1).
func plainTreatMissingData(t *testing.T, trigger, value string) string {
	t.Helper()
	old := `"TreatMissingData":"- TreatMissingData:                    ` + value + `"`
	if !strings.Contains(trigger, old) {
		t.Fatalf("the sample has no %s", old)
	}
	return strings.Replace(trigger, old, `"TreatMissingData":"`+value+`"`, 1)
}

// statQuery is a Metrics entry reading one metric with one dimension.
func statQuery(id, namespace, metric, dimension, value, stat string, returned bool) cloudwatchapi.MetricDataQuery {
	return cloudwatchapi.MetricDataQuery{
		Id: id, ReturnData: new(returned),
		MetricStat: &cloudwatchapi.MetricStat{
			Metric: cloudwatchapi.Metric{Namespace: new(namespace), MetricName: new(metric), Dimensions: []cloudwatchapi.Dimension{{Name: dimension, Value: value}}},
			Period: 60, Stat: stat,
		},
	}
}

// exprQuery is a labelled Metrics entry computing an expression.
func exprQuery(id, expression, label string, returned bool) cloudwatchapi.MetricDataQuery {
	return cloudwatchapi.MetricDataQuery{Id: id, Expression: new(expression), Label: new(label), ReturnData: new(returned)}
}

// labelled is q with a Label.
func labelled(q cloudwatchapi.MetricDataQuery, label string) cloudwatchapi.MetricDataQuery {
	q.Label = new(label)
	return q
}

// metricsSubject is an alarm on Metrics.
func metricsSubject(t *testing.T, cfg cloudwatchapi.PutMetricAlarmInput) alarm.Subject {
	t.Helper()
	cfg.AlarmName = "error-rate"
	cfg.AlarmActions = []string{topicARN}
	s := recordedSubject(t)
	s.ARN = mustARN(t, "arn:aws:cloudwatch:us-east-1:123456789012:alarm:error-rate")
	s.Config = &cfg
	return s
}

// triggerOf is the Trigger object of a notification body, its bytes kept.
func triggerOf(t *testing.T, message string) string {
	t.Helper()
	var m struct{ Trigger json.RawMessage }
	if err := json.Unmarshal([]byte(message), &m); err != nil || m.Trigger == nil {
		t.Fatalf("the notification is not a JSON object with a Trigger: %v: %s", err, message)
	}
	return string(m.Trigger)
}

// The Trigger of an alarm on Metrics is the samples': a numeric Period,
// the evaluation members in the single-metric form's order, a Metrics
// array of the alarm's queries with PascalCase members in alphabetical
// order, and no MetricName, Namespace, StatisticType, Statistic, Unit or
// Dimensions member (cwa 5.1). An anomaly detection alarm names its band
// as ThresholdMetricId where Threshold stands.
//
// Two points of every case follow the switch: TreatMissingData is the
// plain value, as CWA-11 recorded it in 2026, where each sample holds a
// line of text; and two third-party messages of 2021 are the only source
// of the anomaly form.
func TestSNSMessageOfAMetricsAlarmMatchesTheSamples(t *testing.T) {
	followsSwitch(t, metricsTriggerSwitch, metricsTriggerValue)
	for _, tc := range []struct {
		name string
		cfg  cloudwatchapi.PutMetricAlarmInput
		want string
	}{
		{
			name: "aws-lambda-go fixture",
			cfg: cloudwatchapi.PutMetricAlarmInput{
				EvaluationPeriods: new(int32(1)), Threshold: new(0.0), TreatMissingData: new("missing"),
				ComparisonOperator: new(cloudwatchapi.ComparisonOperatorGreaterThanThreshold),
				Metrics: []cloudwatchapi.MetricDataQuery{
					exprQuery("e1", "m1*1", "Expression1", true),
					statQuery("m1", "AWS/EC2", "NetworkOut", "InstanceId", "TestInstance", "Average", false),
				},
			},
			want: plainTreatMissingData(t, lambdaGoTrigger, "missing"),
		},
		{
			name: "kinesis-auto-scaling Alarm1",
			cfg: cloudwatchapi.PutMetricAlarmInput{
				EvaluationPeriods: new(int32(1)), Threshold: new(0.4), TreatMissingData: new("ignore"),
				ComparisonOperator: new(cloudwatchapi.ComparisonOperatorGreaterThanOrEqualToThreshold),
				Metrics: []cloudwatchapi.MetricDataQuery{
					labelled(statQuery("m1", "AWS/Kinesis", "IncomingBytes", "StreamName", "auto-scaling-demo-stream", "Sum", false), "IncomingBytes"),
					labelled(statQuery("m2", "AWS/Kinesis", "IncomingRecords", "StreamName", "auto-scaling-demo-stream", "Sum", false), "IncomingRecords"),
					exprQuery("e1", "FILL(m1,0)", "FillMissingDataPointsWithZeroForIncomingBytes", false),
					exprQuery("e2", "FILL(m2,0)", "FillMissingDataPointsWithZeroForIncomingRecords", false),
					exprQuery("e3", "e1/(1024*1024*60*1)", "IncomingBytesUsageFactor", false),
					exprQuery("e4", "e2/(1000*60*1)", "IncomingRecordsUsageFactor", false),
					exprQuery("e5", "MAX([e3,e4])", "ScalingTrigger", true),
				},
			},
			want: plainTreatMissingData(t, kinesisTrigger, "ignore"),
		},
		{
			name: "jojoldu anomaly detection message1",
			cfg: cloudwatchapi.PutMetricAlarmInput{
				EvaluationPeriods: new(int32(10)), ThresholdMetricId: new("ad1"), TreatMissingData: new("missing"),
				ComparisonOperator: new(cloudwatchapi.ComparisonOperatorGreaterThanUpperThreshold),
				Metrics: []cloudwatchapi.MetricDataQuery{
					statQuery("m1", "AWS/RDS", "CPUUtilization", "DBInstanceIdentifier", "test", "Average", true),
					exprQuery("ad1", "ANOMALY_DETECTION_BAND(m1, 3)", "CPUUtilization (expected)", true),
				},
			},
			want: plainTreatMissingData(t, anomalyTrigger, "missing"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := triggerOf(t, alarm.SNSMessage(metricsSubject(t, tc.cfg), recordedChange())); got != tc.want {
				t.Errorf("Trigger =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// The period of the query an alarm on Metrics watches is one rule, read by
// PutMetricAlarm's bound on the evaluation range and by the notification:
// the period of the first query that returns data (ReturnData true or
// unset) and has one of its own, a MetricStat's or an expression's Period.
// When there is one the Trigger's Period is that number, so the two cannot
// drift apart when CWA-28 settles the rule (inferred; cwa 5.1).
func TestWatchedPeriodIsTheTriggerPeriod(t *testing.T) {
	followsSwitch(t, metricsTriggerSwitch, metricsTriggerValue)
	stat := func(period int32, returned *bool) cloudwatchapi.MetricDataQuery {
		return cloudwatchapi.MetricDataQuery{Id: "m", ReturnData: returned, MetricStat: &cloudwatchapi.MetricStat{Period: period, Stat: "Sum"}}
	}
	expr := func(period *int32, returned *bool) cloudwatchapi.MetricDataQuery {
		return cloudwatchapi.MetricDataQuery{Id: "e", Expression: new("m*1"), Period: period, ReturnData: returned}
	}
	for _, tc := range []struct {
		name    string
		metrics []cloudwatchapi.MetricDataQuery
		want    int32
		ok      bool
	}{
		{"a returned MetricStat", []cloudwatchapi.MetricDataQuery{stat(60, new(false)), stat(300, new(true))}, 300, true},
		{"ReturnData unset returns data", []cloudwatchapi.MetricDataQuery{stat(60, new(false)), stat(120, nil)}, 120, true},
		{"a returned expression with a Period", []cloudwatchapi.MetricDataQuery{stat(60, new(false)), expr(new(int32(3600)), new(true))}, 3600, true},
		{"a returned expression without one", []cloudwatchapi.MetricDataQuery{expr(nil, new(true)), stat(60, new(false))}, 0, false},
		{"nothing returned", []cloudwatchapi.MetricDataQuery{stat(60, new(false))}, 0, false},
		{"no queries", nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := alarm.WatchedPeriod(tc.metrics)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("WatchedPeriod = %d, %t, want %d, %t", got, ok, tc.want, tc.ok)
			}
			if !ok || len(tc.metrics) == 0 {
				return
			}
			cfg := cloudwatchapi.PutMetricAlarmInput{
				EvaluationPeriods: new(int32(3)), Threshold: new(5.0),
				ComparisonOperator: new(cloudwatchapi.ComparisonOperatorGreaterThanThreshold), Metrics: tc.metrics,
			}
			var trigger struct{ Period *int32 }
			if err := json.Unmarshal([]byte(triggerOf(t, alarm.SNSMessage(metricsSubject(t, cfg), recordedChange()))), &trigger); err != nil {
				t.Fatal(err)
			}
			if trigger.Period == nil || *trigger.Period != got {
				t.Errorf("Trigger.Period = %v, want the watched period %d", trigger.Period, got)
			}
		})
	}
}

// What no sample shows follows cloudwatch.alarm.sns.metrics-trigger
// (inferred; CWA-28, not recorded): the top-level Period is the period of
// the query the alarm watches when it has one of its own, else of the first
// query that has one, and null when none has; DatapointsToAlarm stands
// after EvaluationPeriods as in the single-metric form (CWA-11);
// TreatMissingData is the plain value, "" when unset, as CWA-11 recorded
// it, where every sample holds a line of text; the queries keep the order
// they were sent in; dimensions are sorted by name as the single-metric
// Trigger sorts them (CWA-11); ReturnData is always written, true when
// unset; Label and Unit only when set; and a query's AccountId and Period,
// and a MetricStat's Unit, stand where the alphabetical order of the
// samples' members puts them.
func TestSNSMessageOfAMetricsAlarmInferredMembers(t *testing.T) {
	followsSwitch(t, metricsTriggerSwitch, metricsTriggerValue)
	stat := func(id string, period int32, returned *bool) cloudwatchapi.MetricDataQuery {
		return cloudwatchapi.MetricDataQuery{
			Id: id, ReturnData: returned,
			MetricStat: &cloudwatchapi.MetricStat{Metric: cloudwatchapi.Metric{Namespace: new("AWS/Lambda"), MetricName: new("Errors")}, Period: period, Stat: "Sum"},
		}
	}
	expr := func(id string, returned *bool) cloudwatchapi.MetricDataQuery {
		return cloudwatchapi.MetricDataQuery{Id: id, Expression: new("m1/m2*100"), ReturnData: returned}
	}
	insights := cloudwatchapi.MetricDataQuery{
		Id: "q1", Expression: new("SELECT MAX(Errors) FROM \"AWS/Lambda\""), Label: new("worst"), Period: new(int32(120)), AccountId: new("111122223333"),
	}
	unit := stat("m1", 60, nil)
	unit.MetricStat.Unit = new(cloudwatchapi.StandardUnitCount)
	unit.MetricStat.Metric.Dimensions = []cloudwatchapi.Dimension{{Name: "Resource", Value: "orders:live"}, {Name: "FunctionName", Value: "orders"}}

	for _, tc := range []struct {
		name    string
		metrics []cloudwatchapi.MetricDataQuery
		change  func(*cloudwatchapi.PutMetricAlarmInput)
		want    []string
	}{
		{
			name:    "the watched expression has no period: the first query that has one",
			metrics: []cloudwatchapi.MetricDataQuery{expr("e1", new(true)), stat("m1", 60, new(false)), stat("m2", 300, new(false))},
			want:    []string{`{"Period":60,"EvaluationPeriods":3,`},
		},
		{
			name:    "the watched query has a period of its own",
			metrics: []cloudwatchapi.MetricDataQuery{stat("m1", 60, new(false)), stat("m2", 300, new(true))},
			want:    []string{`{"Period":300,"EvaluationPeriods":3,`},
		},
		{
			name:    "a lone expression with a Period",
			metrics: []cloudwatchapi.MetricDataQuery{insights},
			want: []string{
				`{"Period":120,"EvaluationPeriods":3,`,
				`"Metrics":[{"AccountId":"111122223333","Expression":"SELECT MAX(Errors) FROM \"AWS/Lambda\"","Id":"q1","Label":"worst","Period":120,"ReturnData":true}]}`,
			},
		},
		{
			name:    "no query has a period",
			metrics: []cloudwatchapi.MetricDataQuery{expr("e1", nil)},
			want:    []string{`{"Period":null,"EvaluationPeriods":3,`, `"Metrics":[{"Expression":"m1/m2*100","Id":"e1","ReturnData":true}]}`},
		},
		{
			name:    "DatapointsToAlarm",
			metrics: []cloudwatchapi.MetricDataQuery{stat("m1", 60, nil)},
			change:  func(c *cloudwatchapi.PutMetricAlarmInput) { c.DatapointsToAlarm = new(int32(2)) },
			want:    []string{`{"Period":60,"EvaluationPeriods":3,"DatapointsToAlarm":2,"ComparisonOperator":"GreaterThanThreshold","Threshold":5.0,`},
		},
		{
			name:    "a unit, two dimensions, no Label and no ReturnData",
			metrics: []cloudwatchapi.MetricDataQuery{unit},
			want: []string{
				`"Metrics":[{"Id":"m1","MetricStat":{"Metric":{"Dimensions":[{"value":"orders","name":"FunctionName"},{"value":"orders:live","name":"Resource"}],` +
					`"MetricName":"Errors","Namespace":"AWS/Lambda"},"Period":60,"Stat":"Sum","Unit":"Count"},"ReturnData":true}]}`,
			},
		},
		{
			name:    "the queries in the order sent",
			metrics: []cloudwatchapi.MetricDataQuery{stat("m2", 60, new(false)), expr("e1", new(true)), stat("m1", 60, new(false))},
			want:    []string{`"Metrics":[{"Id":"m2",`, `},{"Expression":"m1/m2*100","Id":"e1","ReturnData":true},{"Id":"m1",`},
		},
		{
			name:    "TreatMissingData set: the plain value, not the samples' text",
			metrics: []cloudwatchapi.MetricDataQuery{stat("m1", 60, nil)},
			want:    []string{`"Threshold":5.0,"TreatMissingData":"notBreaching","EvaluateLowSampleCountPercentile":"","Metrics":[`},
		},
		{
			name:    "TreatMissingData unset",
			metrics: []cloudwatchapi.MetricDataQuery{stat("m1", 60, nil)},
			change:  func(c *cloudwatchapi.PutMetricAlarmInput) { c.TreatMissingData = nil },
			want:    []string{`"Threshold":5.0,"TreatMissingData":"","EvaluateLowSampleCountPercentile":"","Metrics":[`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cloudwatchapi.PutMetricAlarmInput{
				EvaluationPeriods: new(int32(3)), Threshold: new(5.0), TreatMissingData: new("notBreaching"),
				ComparisonOperator: new(cloudwatchapi.ComparisonOperatorGreaterThanThreshold), Metrics: tc.metrics,
			}
			if tc.change != nil {
				tc.change(&cfg)
			}
			got := triggerOf(t, alarm.SNSMessage(metricsSubject(t, cfg), recordedChange()))
			for _, part := range tc.want {
				if !strings.Contains(got, part) {
					t.Errorf("Trigger lacks %s:\n%s", part, got)
				}
			}
		})
	}
}
