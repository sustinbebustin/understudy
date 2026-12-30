package alarm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sustinbebustin/understudy/internal/api/cloudwatchapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/protocol/jsonx"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
)

// The EventBridge source and detail types of alarm events
// (cloudwatch-alarms.md 6.2).
const (
	EventSource            = "aws.cloudwatch"
	DetailTypeStateChange  = "CloudWatch Alarm State Change"
	DetailTypeConfigChange = "CloudWatch Alarm Configuration Change"
)

// Subject is the alarm a payload describes.
type Subject struct {
	// ARN is arn:<partition>:cloudwatch:<region>:<account>:alarm:<name>;
	// payloads read the account and region from it.
	ARN aws.ARN
	// Config is the stored configuration (cloudwatch.Alarm.Config).
	Config         *cloudwatchapi.PutMetricAlarmInput
	ActionsEnabled bool
	ConfigUpdated  time.Time
	// MetricID is the generated id of the configuration's one metric in
	// Lambda and EventBridge payloads, new on each PutMetricAlarm
	// (cloudwatch.alarm.events.metric-id).
	MetricID string
}

// StateRecord is one side of a state change.
type StateRecord struct {
	Value      cloudwatchapi.StateValue
	Reason     string
	ReasonData *string
	Timestamp  time.Time
	// InWarmUp marks the old side of the transition that ends warm-up,
	// whose evaluation state was IN_WARM_UP (CWA-22).
	InWarmUp bool
}

// Change is one state change, from Old to New.
type Change struct {
	Old, New StateRecord
}

// SNSSubject is the notification's Subject: <NEW STATE>: "<name>" in
// <region long name>, at most 100 characters, the name cut and followed by
// "..." inside the quotes when longer (cloudwatch.alarm.sns.subject;
// cloudwatch-alarms.md 5.2).
func SNSSubject(s Subject, to cloudwatchapi.StateValue) string {
	const maxSubject = 100
	region := regionLabel(s.ARN.Region)
	name := s.Config.AlarmName
	subject := func(name string) string { return string(to) + `: "` + name + `" in ` + region }
	full := subject(name)
	if len(full) <= maxSubject {
		return full
	}
	return subject(cut(name, len(full)-maxSubject+len("...")) + "...")
}

// SNSMessage is the notification body JSON in the schema's field order
// (cloudwatch.alarm.sns.unset-fields; cloudwatch-alarms.md 5.1). It
// carries no reason data (cloudwatch-alarms.md 11). The Trigger of a
// single-metric alarm, on a Statistic or an ExtendedStatistic, is recorded
// (CWA-11); that of an alarm on Metrics follows public samples and is
// unrecorded (appendTrigger).
func SNSMessage(s Subject, ch Change) string {
	c := s.Config
	b := []byte(`{"AlarmName":`)
	b = jsonx.AppendString(b, c.AlarmName)
	b = append(b, `,"AlarmDescription":`...)
	b = appendOptString(b, c.AlarmDescription)
	b = append(b, `,"AWSAccountId":`...)
	b = jsonx.AppendString(b, s.ARN.Account)
	b = append(b, `,"AlarmConfigurationUpdatedTimestamp":`...)
	b = jsonx.AppendString(b, FormatTimestamp(s.ConfigUpdated))
	b = append(b, `,"NewStateValue":`...)
	b = jsonx.AppendString(b, string(ch.New.Value))
	b = append(b, `,"NewStateReason":`...)
	b = jsonx.AppendString(b, ch.New.Reason)
	b = append(b, `,"StateChangeTime":`...)
	b = jsonx.AppendString(b, FormatTimestamp(ch.New.Timestamp))
	b = append(b, `,"Region":`...)
	b = jsonx.AppendString(b, regionLabel(s.ARN.Region))
	b = append(b, `,"AlarmArn":`...)
	b = jsonx.AppendString(b, s.ARN.String())
	b = append(b, `,"OldStateValue":`...)
	b = jsonx.AppendString(b, string(ch.Old.Value))
	b = append(b, `,"ActionExecutedAfterMuteWindow":false,"OKActions":`...)
	b = appendStrings(b, c.OKActions)
	b = append(b, `,"AlarmActions":`...)
	b = appendStrings(b, c.AlarmActions)
	b = append(b, `,"InsufficientDataActions":`...)
	b = appendStrings(b, c.InsufficientDataActions)
	b = append(b, `,"Trigger":`...)
	b = appendTrigger(b, c)
	return string(append(b, '}'))
}

// appendTrigger appends the notification's Trigger object
// (cloudwatch-alarms.md 5.1), which has two forms.
//
// A single-metric alarm's is recorded (CWA-11): the metric members, then
// the evaluation members.
//
// An alarm on Metrics has none of the metric members: its Trigger is the
// evaluation members with a numeric Period (null only when no query has a
// period, see triggerPeriod), then Metrics, the alarm's queries. No
// recording covers one (CWA-28); that form and its member order are those
// of an AWS SDK fixture (aws-lambda-go,
// events/testdata/cloudwatch-alarm-sns-payload-multiple-metrics.json) and
// of messages published in aws-samples/kinesis-auto-scaling and
// jojoldu/blog-code. What those samples leave open, and the
// TreatMissingData written unlike theirs, is inferred and named by
// cloudwatch.alarm.sns.metrics-trigger.
func appendTrigger(b []byte, c *cloudwatchapi.PutMetricAlarmInput) []byte {
	if len(c.Metrics) > 0 {
		b = append(b, '{')
		b = appendTriggerEvaluation(b, c, triggerPeriod(c.Metrics))
		b = append(b, `,"Metrics":`...)
		b = appendTriggerQueries(b, c.Metrics)
		return append(b, '}')
	}
	b = appendTriggerMetric(b, c)
	b = append(b, ',')
	b = appendTriggerEvaluation(b, c, c.Period)
	return append(b, '}')
}

// appendTriggerMetric opens a single-metric alarm's Trigger with its metric
// members, MetricName to Dimensions: an ExtendedStatistic alarm's names
// its percentile and has no Statistic, and Dimensions are sorted by name
// (cloudwatch-alarms.md 5.1; CWA-11).
func appendTriggerMetric(b []byte, c *cloudwatchapi.PutMetricAlarmInput) []byte {
	b = append(b, `{"MetricName":`...)
	b = appendOptString(b, c.MetricName)
	b = append(b, `,"Namespace":`...)
	b = appendOptString(b, c.Namespace)
	switch {
	case c.ExtendedStatistic != nil:
		b = append(b, `,"StatisticType":"ExtendedStatistic","ExtendedStatistic":`...)
		b = jsonx.AppendString(b, *c.ExtendedStatistic)
	case c.Statistic != nil:
		b = append(b, `,"StatisticType":"Statistic","Statistic":`...)
		b = jsonx.AppendString(b, upperSnake(string(*c.Statistic)))
	default:
		b = append(b, `,"StatisticType":"Statistic","Statistic":null`...)
	}
	b = append(b, `,"Unit":`...)
	if c.Unit != nil {
		b = jsonx.AppendString(b, string(*c.Unit))
	} else {
		b = append(b, "null"...)
	}
	b = append(b, `,"Dimensions":`...)
	return appendTriggerDimensions(b, c.Dimensions)
}

// appendTriggerDimensions appends a Trigger's dimension list: sorted by
// name whatever order they were sent in, each entry value before name
// (cloudwatch-alarms.md 5.1; CWA-11). Inside the Metrics of an alarm on
// Metrics the entry form is the samples' and the sorting is inferred from
// the single-metric form: each sample has one dimension
// (cloudwatch.alarm.sns.metrics-trigger).
func appendTriggerDimensions(b []byte, dims []cloudwatchapi.Dimension) []byte {
	b = append(b, '[')
	sorted := slices.SortedStableFunc(slices.Values(dims), func(x, y cloudwatchapi.Dimension) int { return strings.Compare(x.Name, y.Name) })
	for i, d := range sorted {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, `{"value":`...)
		b = jsonx.AppendString(b, d.Value)
		b = append(b, `,"name":`...)
		b = jsonx.AppendString(b, d.Name)
		b = append(b, '}')
	}
	return append(b, ']')
}

// appendTriggerEvaluation appends the members both forms of the Trigger
// share, Period to EvaluateLowSampleCountPercentile, without braces
// (cloudwatch-alarms.md 5.1): DatapointsToAlarm after EvaluationPeriods
// when set, and TreatMissingData and EvaluateLowSampleCountPercentile ""
// when unset (CWA-11).
//
// For an alarm on Metrics the samples show these members in this order.
// Inferred (cloudwatch.alarm.sns.metrics-trigger): DatapointsToAlarm
// stands where the single-metric form has it, since no sample carries it;
// TreatMissingData is the plain value CWA-11 recorded in 2026, where the
// samples of 2020 and 2021 hold the text
// "- TreatMissingData:                    missing"; and an anomaly
// detection alarm, which has a ThresholdMetricId and no Threshold, names
// it where Threshold stands, as the two jojoldu/blog-code messages of 2021
// do.
func appendTriggerEvaluation(b []byte, c *cloudwatchapi.PutMetricAlarmInput, period *int32) []byte {
	b = append(b, `"Period":`...)
	b = appendOptInt(b, period)
	b = append(b, `,"EvaluationPeriods":`...)
	b = appendOptInt(b, c.EvaluationPeriods)
	if c.DatapointsToAlarm != nil {
		b = append(b, `,"DatapointsToAlarm":`...)
		b = appendOptInt(b, c.DatapointsToAlarm)
	}
	b = append(b, `,"ComparisonOperator":`...)
	if c.ComparisonOperator != nil {
		b = jsonx.AppendString(b, string(*c.ComparisonOperator))
	} else {
		b = append(b, "null"...)
	}
	switch {
	case c.Threshold != nil:
		b = append(b, `,"Threshold":`...)
		b = append(b, FormatNumber(*c.Threshold)...)
	case c.ThresholdMetricId != nil:
		b = append(b, `,"ThresholdMetricId":`...)
		b = jsonx.AppendString(b, *c.ThresholdMetricId)
	default:
		b = append(b, `,"Threshold":null`...)
	}
	b = append(b, `,"TreatMissingData":`...)
	b = jsonx.AppendString(b, smithy.Deref(c.TreatMissingData))
	b = append(b, `,"EvaluateLowSampleCountPercentile":`...)
	return jsonx.AppendString(b, smithy.Deref(c.EvaluateLowSampleCountPercentile))
}

// triggerPeriod is the top-level Period of the Trigger of an alarm on
// Metrics: the period of the query the alarm watches when it has one of
// its own (WatchedPeriod, which PutMetricAlarm's bound on the evaluation
// range reads too); else the period of the first query that has one. Every
// sample has queries of one period, 60, and prints 60 where the watched
// query is an expression without a period, so the rule beyond that is
// inferred (cloudwatch.alarm.sns.metrics-trigger; CWA-28). It is nil,
// printed null, when no query has a period: understudy stores such an
// alarm, AWS is not known to accept one, and no number is invented for it.
func triggerPeriod(qs []cloudwatchapi.MetricDataQuery) *int32 {
	if period, ok := WatchedPeriod(qs); ok {
		return &period
	}
	for i := range qs {
		switch q := &qs[i]; {
		case q.MetricStat != nil:
			return &q.MetricStat.Period
		case q.Period != nil:
			return q.Period
		}
	}
	return nil
}

// appendTriggerQueries appends the Metrics array of the Trigger of an alarm
// on Metrics (cloudwatch-alarms.md 5.1): one object per query, PascalCase
// members in alphabetical order as the samples have them, {Expression, Id,
// Label, ReturnData} and {Id, Label, MetricStat{Metric{Dimensions,
// MetricName, Namespace}, Period, Stat}, ReturnData}, with no Label on a
// query that sets none. The events' form of the same queries is
// appendQuery's, lower-case and with dimensions as an object.
//
// Inferred (cloudwatch.alarm.sns.metrics-trigger; CWA-28): the queries
// keep the order they were sent in; ReturnData is always written, true
// when unset, as every sample entry carries one; and a query's AccountId
// and Period and a MetricStat's Unit, which no sample has, are written
// when set where the alphabetical order puts them.
func appendTriggerQueries(b []byte, qs []cloudwatchapi.MetricDataQuery) []byte {
	b = append(b, '[')
	for i := range qs {
		q := &qs[i]
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, '{')
		if q.AccountId != nil {
			b = append(b, `"AccountId":`...)
			b = jsonx.AppendString(b, *q.AccountId)
			b = append(b, ',')
		}
		if q.Expression != nil {
			b = append(b, `"Expression":`...)
			b = jsonx.AppendString(b, *q.Expression)
			b = append(b, ',')
		}
		b = append(b, `"Id":`...)
		b = jsonx.AppendString(b, q.Id)
		if q.Label != nil {
			b = append(b, `,"Label":`...)
			b = jsonx.AppendString(b, *q.Label)
		}
		if m := q.MetricStat; m != nil {
			b = append(b, `,"MetricStat":{"Metric":{"Dimensions":`...)
			b = appendTriggerDimensions(b, m.Metric.Dimensions)
			b = append(b, `,"MetricName":`...)
			b = jsonx.AppendString(b, smithy.Deref(m.Metric.MetricName))
			b = append(b, `,"Namespace":`...)
			b = jsonx.AppendString(b, smithy.Deref(m.Metric.Namespace))
			b = append(b, `},"Period":`...)
			b = strconv.AppendInt(b, int64(m.Period), 10)
			b = append(b, `,"Stat":`...)
			b = jsonx.AppendString(b, m.Stat)
			if m.Unit != nil {
				b = append(b, `,"Unit":`...)
				b = jsonx.AppendString(b, string(*m.Unit))
			}
			b = append(b, '}')
		}
		if q.Period != nil {
			b = append(b, `,"Period":`...)
			b = appendOptInt(b, q.Period)
		}
		b = append(b, `,"ReturnData":`...)
		b = strconv.AppendBool(b, q.ReturnData == nil || *q.ReturnData)
		b = append(b, '}')
	}
	return append(b, ']')
}

// regionLabel is the region's long name, or the code when the table does
// not hold it (cloudwatch.alarm.sns.subject).
func regionLabel(code string) string {
	name, _ := RegionName(code)
	return name
}

// RegionName is a region code's long name as the notification Subject and
// Region carry it, such as "US East (N. Virginia)" for us-east-1; ok is
// false for a code the table does not hold (cloudwatch-alarms.md 5.2).
// The names are the General Reference's
// (https://docs.aws.amazon.com/general/latest/gr/rande.html).
func RegionName(code string) (name string, ok bool) {
	name, ok = map[string]string{
		"us-east-1":      "US East (N. Virginia)",
		"us-east-2":      "US East (Ohio)",
		"us-west-1":      "US West (N. California)",
		"us-west-2":      "US West (Oregon)",
		"af-south-1":     "Africa (Cape Town)",
		"ap-east-1":      "Asia Pacific (Hong Kong)",
		"ap-south-1":     "Asia Pacific (Mumbai)",
		"ap-south-2":     "Asia Pacific (Hyderabad)",
		"ap-southeast-1": "Asia Pacific (Singapore)",
		"ap-southeast-2": "Asia Pacific (Sydney)",
		"ap-southeast-3": "Asia Pacific (Jakarta)",
		"ap-southeast-4": "Asia Pacific (Melbourne)",
		"ap-northeast-1": "Asia Pacific (Tokyo)",
		"ap-northeast-2": "Asia Pacific (Seoul)",
		"ap-northeast-3": "Asia Pacific (Osaka)",
		"ca-central-1":   "Canada (Central)",
		"eu-central-1":   "Europe (Frankfurt)",
		"eu-central-2":   "Europe (Zurich)",
		"eu-west-1":      "Europe (Ireland)",
		"eu-west-2":      "Europe (London)",
		"eu-west-3":      "Europe (Paris)",
		"eu-south-1":     "Europe (Milan)",
		"eu-south-2":     "Europe (Spain)",
		"eu-north-1":     "Europe (Stockholm)",
		"il-central-1":   "Israel (Tel Aviv)",
		"me-south-1":     "Middle East (Bahrain)",
		"me-central-1":   "Middle East (UAE)",
		"sa-east-1":      "South America (São Paulo)",
	}[code]
	if !ok {
		return code, false
	}
	return name, true
}

// FIFOGroupID is the MessageGroupId of a notification to a FIFO topic:
// lower-case hex SHA-256 of the alarm ARN (cloudwatch.alarm.sns.fifo-group;
// cloudwatch-alarms.md 5.3).
func FIFOGroupID(alarmARN string) string {
	sum := sha256.Sum256([]byte(alarmARN))
	return hex.EncodeToString(sum[:])
}

// FIFODedupID is the MessageDeduplicationId of a notification to a FIFO
// topic: a v4 UUID, one per transition (cloudwatch.alarm.sns.fifo-group;
// cloudwatch-alarms.md 5.3; CWA-13). AWS's is random; understudy derives it
// from the alarm ARN and the transition, the id of the call or evaluation
// that made it, so it is reproducible without a seeded id stream and two
// transitions never share it.
func FIFODedupID(alarmARN, transition string) string {
	sum := sha256.Sum256([]byte(alarmARN + "\n" + transition))
	sum[6] = sum[6]&0x0f | 0x40 // version 4
	sum[8] = sum[8]&0x3f | 0x80 // RFC 4122 variant
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// MetricID is the generated id of the metric of an alarm configured at
// configured, replacing the configuration whose id was previous ("" for a
// new alarm): UUID-shaped, as AWS's examples show it, and new for each
// configuration (cloudwatch.alarm.events.metric-id; cloudwatch-alarms.md
// 6.2). AWS's derivation is unknown; understudy hashes the alarm ARN, the
// configuration instant and the previous id, so the id is reproducible
// without drawing from a seeded id stream and differs from the previous
// one even for two updates at one instant.
func MetricID(alarmARN string, configured time.Time, previous string) string {
	sum := sha256.Sum256([]byte(alarmARN + "\n" + configured.UTC().Format(time.RFC3339Nano) + "\n" + previous))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// LambdaEvent is the Lambda action's event JSON (cloudwatch-alarms.md 6.1).
func LambdaEvent(s Subject, ch Change) []byte {
	b := []byte(`{"source":`)
	b = jsonx.AppendString(b, EventSource)
	b = append(b, `,"alarmArn":`...)
	b = jsonx.AppendString(b, s.ARN.String())
	b = append(b, `,"accountId":`...)
	b = jsonx.AppendString(b, s.ARN.Account)
	b = append(b, `,"time":`...)
	b = jsonx.AppendString(b, FormatTimestamp(ch.New.Timestamp))
	b = append(b, `,"region":`...)
	b = jsonx.AppendString(b, s.ARN.Region)
	b = append(b, `,"alarmData":{"alarmName":`...)
	b = jsonx.AppendString(b, s.Config.AlarmName)
	b = append(b, `,"state":`...)
	b = appendState(b, ch.New)
	b = append(b, `,"previousState":`...)
	b = appendState(b, ch.Old)
	b = append(b, `,"configuration":`...)
	b = appendStateConfiguration(b, s)
	return append(b, "}}"...)
}

// StateChangeDetail is the detail JSON of a "CloudWatch Alarm State
// Change" event, its keys in AWS's order: alarmName, state, previousState,
// configuration (cloudwatch-alarms.md 6.2, CWA-15). It never carries
// muteDetail, since mute rules are unbound, nor alarmTags, since tag
// propagation is not emulated.
func StateChangeDetail(s Subject, ch Change) string {
	b := []byte(`{"alarmName":`)
	b = jsonx.AppendString(b, s.Config.AlarmName)
	b = append(b, `,"state":`...)
	b = appendState(b, ch.New)
	b = append(b, `,"previousState":`...)
	b = appendState(b, ch.Old)
	b = append(b, `,"configuration":`...)
	b = appendStateConfiguration(b, s)
	return string(append(b, '}'))
}

// appendState appends a state as the Lambda event and the state change
// detail carry it: reasonData is the StateReasonData string, present only
// with one (cloudwatch-alarms.md 6.1, 6.2).
func appendState(b []byte, r StateRecord) []byte {
	b = append(b, `{"value":`...)
	b = jsonx.AppendString(b, string(r.Value))
	b = append(b, `,"reason":`...)
	b = jsonx.AppendString(b, r.Reason)
	if r.ReasonData != nil {
		b = append(b, `,"reasonData":`...)
		b = jsonx.AppendString(b, *r.ReasonData)
	}
	b = append(b, `,"timestamp":`...)
	b = jsonx.AppendString(b, FormatTimestamp(r.Timestamp))
	return append(b, '}')
}

// appendStateConfiguration appends the {metrics, description?} object of
// the Lambda event and the state change detail; description is absent
// without an AlarmDescription (cloudwatch.alarm.events.metric-id, CWA-15).
// The order is the state change event's; the Lambda event's is unrecorded.
func appendStateConfiguration(b []byte, s Subject) []byte {
	b = append(b, `{"metrics":`...)
	b = appendMetrics(b, s)
	if s.Config.AlarmDescription != nil {
		b = append(b, `,"description":`...)
		b = jsonx.AppendString(b, *s.Config.AlarmDescription)
	}
	return append(b, '}')
}

// appendMetrics appends the configuration's metrics array: a single-metric
// alarm is one element with the generated MetricID (cloudwatch-alarms.md
// 6.1); an alarm on Metrics lists its queries by their own ids.
func appendMetrics(b []byte, s Subject) []byte {
	c := s.Config
	if len(c.Metrics) > 0 {
		b = append(b, '[')
		for i, q := range c.Metrics {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendQuery(b, q)
		}
		return append(b, ']')
	}
	b = append(b, `[{"id":`...)
	b = jsonx.AppendString(b, s.MetricID)
	b = append(b, `,"metricStat":`...)
	b = appendMetricStat(b, smithy.Deref(c.Namespace), smithy.Deref(c.MetricName), c.Dimensions, c.Period, statName(c), c.Unit)
	return append(b, `,"returnData":true}]`...)
}

// statName is the alarm's statistic as a metricStat's stat: the Statistic,
// else the ExtendedStatistic.
func statName(c *cloudwatchapi.PutMetricAlarmInput) string {
	if c.Statistic != nil {
		return string(*c.Statistic)
	}
	return smithy.Deref(c.ExtendedStatistic)
}

// appendQuery appends one MetricDataQuery of an alarm on Metrics.
func appendQuery(b []byte, q cloudwatchapi.MetricDataQuery) []byte {
	b = append(b, `{"id":`...)
	b = jsonx.AppendString(b, q.Id)
	if q.Expression != nil {
		b = append(b, `,"expression":`...)
		b = jsonx.AppendString(b, *q.Expression)
	}
	if q.Label != nil {
		b = append(b, `,"label":`...)
		b = jsonx.AppendString(b, *q.Label)
	}
	if m := q.MetricStat; m != nil {
		b = append(b, `,"metricStat":`...)
		b = appendMetricStat(b, smithy.Deref(m.Metric.Namespace), smithy.Deref(m.Metric.MetricName), m.Metric.Dimensions, &m.Period, m.Stat, m.Unit)
	}
	b = append(b, `,"returnData":`...)
	b = strconv.AppendBool(b, q.ReturnData == nil || *q.ReturnData)
	return append(b, '}')
}

// appendMetricStat appends {metric: {namespace, name, dimensions}, period,
// stat, unit?}, dimensions as a name-to-value object.
func appendMetricStat(b []byte, namespace, name string, dims []cloudwatchapi.Dimension, period *int32, stat string, unit *cloudwatchapi.StandardUnit) []byte {
	b = append(b, `{"metric":{"namespace":`...)
	b = jsonx.AppendString(b, namespace)
	b = append(b, `,"name":`...)
	b = jsonx.AppendString(b, name)
	b = append(b, `,"dimensions":{`...)
	for i, d := range dims {
		if i > 0 {
			b = append(b, ',')
		}
		b = jsonx.AppendString(b, d.Name)
		b = append(b, ':')
		b = jsonx.AppendString(b, d.Value)
	}
	b = append(b, `}},"period":`...)
	b = appendOptInt(b, period)
	b = append(b, `,"stat":`...)
	b = jsonx.AppendString(b, stat)
	if unit != nil {
		b = append(b, `,"unit":`...)
		b = jsonx.AppendString(b, string(*unit))
	}
	return append(b, '}')
}

// ConfigOp is the operation of a configuration change event.
type ConfigOp uint8

// ConfigOp values.
const (
	ConfigCreate ConfigOp = iota + 1
	ConfigUpdate
	ConfigDelete
)

// String is the detail's operation: "create", "update" or "delete".
func (op ConfigOp) String() string {
	switch op {
	case ConfigCreate:
		return "create"
	case ConfigUpdate:
		return "update"
	case ConfigDelete:
		return "delete"
	default:
		return ""
	}
}

// ConfigurationChangeDetail is the detail JSON of a "CloudWatch Alarm
// Configuration Change" event: previous is the replaced configuration on
// an update and nil otherwise; state is the alarm's state at the change,
// its reason carried by a delete only (cloudwatch.alarm.events.metric-id;
// cloudwatch-alarms.md 6.2; CWA-14, CWA-15).
func ConfigurationChangeDetail(op ConfigOp, s Subject, previous *Subject, state StateRecord) string {
	b := []byte(`{"alarmName":`)
	b = jsonx.AppendString(b, s.Config.AlarmName)
	b = append(b, `,"operation":`...)
	b = jsonx.AppendString(b, op.String())
	b = append(b, `,"state":{"value":`...)
	b = jsonx.AppendString(b, string(state.Value))
	if op == ConfigDelete {
		b = append(b, `,"reason":`...)
		b = jsonx.AppendString(b, state.Reason)
	}
	b = append(b, `,"timestamp":`...)
	b = jsonx.AppendString(b, FormatTimestamp(state.Timestamp))
	b = append(b, `},"configuration":`...)
	b = appendConfiguration(b, s)
	if op == ConfigUpdate && previous != nil {
		b = append(b, `,"previousConfiguration":`...)
		b = appendConfiguration(b, *previous)
	}
	return string(append(b, '}'))
}

// appendConfiguration appends a configuration object of a configuration
// change event, datapointsToAlarm when set and numbers printed by
// FormatNumber (cloudwatch.alarm.number-format; cloudwatch-alarms.md 6.2;
// CWA-15).
func appendConfiguration(b []byte, s Subject) []byte {
	c := s.Config
	b = append(b, `{"evaluationPeriods":`...)
	b = appendOptInt(b, c.EvaluationPeriods)
	if c.DatapointsToAlarm != nil {
		b = append(b, `,"datapointsToAlarm":`...)
		b = appendOptInt(b, c.DatapointsToAlarm)
	}
	if c.Threshold != nil {
		b = append(b, `,"threshold":`...)
		b = append(b, FormatNumber(*c.Threshold)...)
	}
	if c.ComparisonOperator != nil {
		b = append(b, `,"comparisonOperator":`...)
		b = jsonx.AppendString(b, string(*c.ComparisonOperator))
	}
	if c.TreatMissingData != nil {
		b = append(b, `,"treatMissingData":`...)
		b = jsonx.AppendString(b, *c.TreatMissingData)
	}
	b = append(b, `,"metrics":`...)
	b = appendMetrics(b, s)
	b = append(b, `,"alarmName":`...)
	b = jsonx.AppendString(b, c.AlarmName)
	if c.AlarmDescription != nil {
		b = append(b, `,"description":`...)
		b = jsonx.AppendString(b, *c.AlarmDescription)
	}
	b = append(b, `,"actionsEnabled":`...)
	b = strconv.AppendBool(b, s.ActionsEnabled)
	b = append(b, `,"timestamp":`...)
	b = jsonx.AppendString(b, FormatTimestamp(s.ConfigUpdated))
	b = append(b, `,"okActions":`...)
	b = appendStrings(b, c.OKActions)
	b = append(b, `,"alarmActions":`...)
	b = appendStrings(b, c.AlarmActions)
	b = append(b, `,"insufficientDataActions":`...)
	b = appendStrings(b, c.InsufficientDataActions)
	return append(b, '}')
}

// appendOptString appends s as a JSON string, or null when nil.
func appendOptString(b []byte, s *string) []byte {
	if s == nil {
		return append(b, "null"...)
	}
	return jsonx.AppendString(b, *s)
}

// appendOptInt appends n as a JSON number, or null when nil.
func appendOptInt(b []byte, n *int32) []byte {
	if n == nil {
		return append(b, "null"...)
	}
	return strconv.AppendInt(b, int64(*n), 10)
}

// appendStrings appends ss as a JSON array of strings, [] when empty.
func appendStrings(b []byte, ss []string) []byte {
	b = append(b, '[')
	for i, s := range ss {
		if i > 0 {
			b = append(b, ',')
		}
		b = jsonx.AppendString(b, s)
	}
	return append(b, ']')
}

// upperSnake is a statistic as the notification's Trigger prints it:
// SampleCount -> SAMPLE_COUNT (cloudwatch-alarms.md 5.1).
func upperSnake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && unicode.IsUpper(r) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToUpper(r))
	}
	return b.String()
}

// StateUpdate is the HistorySummary and HistoryData of a StateUpdate
// history item: "Alarm updated from <old> to <new>" and the
// {"version","oldState","newState"} JSON, stateReasonData nested as an
// object and absent without one (cloudwatch-alarms.md 8.2).
//
// The model caps HistoryData at MaxHistoryData characters
// (cloudwatch-alarms.md 12.5); how AWS fits a change whose two reasons and
// reason data exceed it is unrecorded (CWA-10). understudy drops the old
// state's stateReasonData, then the new state's, then shortens the longer
// reason, so the item stays one JSON object.
//
// The transition that ends warm-up adds ". State now evaluated with the
// full set of metrics matching the query" to the summary and
// "evaluationState":"IN_WARM_UP" to the old state (CWA-22).
func StateUpdate(ch Change) (summary, data string) {
	summary = "Alarm updated from " + string(ch.Old.Value) + " to " + string(ch.New.Value)
	if ch.Old.InWarmUp {
		summary += ". State now evaluated with the full set of metrics matching the query"
	}
	item := historyData{Version: "1.0", OldState: historyStateOf(ch.Old), NewState: historyStateOf(ch.New)}
	for {
		data = item.encode()
		if len(data) <= MaxHistoryData {
			return summary, data
		}
		excess := len(data) - MaxHistoryData
		switch {
		case item.OldState.StateReasonData != nil:
			item.OldState.StateReasonData = nil
		case item.NewState.StateReasonData != nil:
			item.NewState.StateReasonData = nil
		case len(item.OldState.StateReason) >= len(item.NewState.StateReason):
			item.OldState.StateReason = cut(item.OldState.StateReason, excess)
		default:
			item.NewState.StateReason = cut(item.NewState.StateReason, excess)
		}
	}
}

// MaxHistoryData is the longest HistoryData AWS stores (model
// com.amazonaws.cloudwatch#HistoryData).
const MaxHistoryData = 4095

// historyData is HistoryData's JSON (cloudwatch-alarms.md 8.2).
type historyData struct {
	Version            string
	OldState, NewState historyState
}

type historyState struct {
	StateValue  cloudwatchapi.StateValue
	StateReason string
	InWarmUp    bool
	// StateReasonData is the state's reason data, nested as an object with
	// its bytes kept; nil without one (cloudwatch-alarms.md 8.2).
	StateReasonData *string
}

// historyStateOf is one side of a change in HistoryData. Reason data that
// is not JSON, which SetAlarmState refuses and evaluation never writes,
// is left out rather than nested.
func historyStateOf(r StateRecord) historyState {
	s := historyState{StateValue: r.Value, StateReason: r.Reason, InWarmUp: r.InWarmUp}
	if r.ReasonData != nil && json.Valid([]byte(*r.ReasonData)) {
		s.StateReasonData = r.ReasonData
	}
	return s
}

// encode is the compact JSON of d, its keys in AWS's order.
func (d historyData) encode() string {
	b := []byte(`{"version":`)
	b = jsonx.AppendString(b, d.Version)
	b = append(b, `,"oldState":`...)
	b = d.OldState.append(b)
	b = append(b, `,"newState":`...)
	b = d.NewState.append(b)
	return string(append(b, '}'))
}

func (s historyState) append(b []byte) []byte {
	b = append(b, `{"stateValue":`...)
	b = jsonx.AppendString(b, string(s.StateValue))
	b = append(b, `,"stateReason":`...)
	b = jsonx.AppendString(b, s.StateReason)
	if s.InWarmUp {
		b = append(b, `,"evaluationState":"IN_WARM_UP"`...)
	}
	if s.StateReasonData != nil {
		b = append(b, `,"stateReasonData":`...)
		b = append(b, *s.StateReasonData...)
	}
	return append(b, '}')
}

// cut drops at least n bytes from the end of s, at a rune boundary.
func cut(s string, n int) string {
	end := max(len(s)-n, 0)
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
