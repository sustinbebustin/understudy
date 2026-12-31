package alarm_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"
	"unicode/utf8"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/api/cloudwatchapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/service/cloudwatch/alarm"
)

// drawSubject is an alarm with arbitrary text wherever a caller sets it.
func drawSubject(t *rapid.T) alarm.Subject {
	text := rapid.String()
	opt := func(label string) *string {
		if rapid.Bool().Draw(t, label+"-set") {
			return new(text.Draw(t, label))
		}
		return nil
	}
	name := rapid.StringN(1, 255, -1).Draw(t, "name")
	cfg := &cloudwatchapi.PutMetricAlarmInput{
		AlarmName:          name,
		AlarmDescription:   opt("description"),
		AlarmActions:       rapid.SliceOfN(text, 0, 5).Draw(t, "actions"),
		MetricName:         opt("metric"),
		Namespace:          opt("namespace"),
		Statistic:          new(cloudwatchapi.StatisticAverage),
		Dimensions:         []cloudwatchapi.Dimension{{Name: text.Draw(t, "dim-name"), Value: text.Draw(t, "dim-value")}},
		Period:             new(int32(60)),
		EvaluationPeriods:  new(int32(3)),
		Threshold:          new(rapid.Float64Range(-1e12, 1e12).Draw(t, "threshold")),
		ComparisonOperator: new(cloudwatchapi.ComparisonOperatorLessThanThreshold),
		TreatMissingData:   opt("treat"),
	}
	return alarm.Subject{
		ARN:      aws.ARN{Partition: "aws", Service: "cloudwatch", Region: "eu-west-1", Account: "123456789012", Resource: "alarm:" + name},
		Config:   cfg,
		MetricID: text.Draw(t, "metric-id"),
	}
}

// drawQueries is a Metrics array with arbitrary text wherever a caller sets
// it: each entry a MetricStat or an Expression, every optional member set
// or not.
func drawQueries(t *rapid.T) []cloudwatchapi.MetricDataQuery {
	text := rapid.String()
	optText := func(label string) *string {
		if rapid.Bool().Draw(t, label+"-set") {
			return new(text.Draw(t, label))
		}
		return nil
	}
	period := rapid.SampledFrom([]int32{10, 60, 300, 3600})
	qs := make([]cloudwatchapi.MetricDataQuery, rapid.IntRange(1, 6).Draw(t, "queries"))
	for i := range qs {
		q := cloudwatchapi.MetricDataQuery{Id: text.Draw(t, "id"), Label: optText("label"), AccountId: optText("account")}
		if rapid.Bool().Draw(t, "return-data-set") {
			q.ReturnData = new(rapid.Bool().Draw(t, "return-data"))
		}
		if rapid.Bool().Draw(t, "expression") {
			q.Expression = new(text.Draw(t, "expression-text"))
			if rapid.Bool().Draw(t, "period-set") {
				q.Period = new(period.Draw(t, "period"))
			}
		} else {
			stat := &cloudwatchapi.MetricStat{
				Metric: cloudwatchapi.Metric{Namespace: new(text.Draw(t, "namespace")), MetricName: new(text.Draw(t, "metric"))},
				Period: period.Draw(t, "stat-period"), Stat: text.Draw(t, "stat"),
			}
			for range rapid.IntRange(0, 3).Draw(t, "dimensions") {
				stat.Metric.Dimensions = append(stat.Metric.Dimensions, cloudwatchapi.Dimension{Name: text.Draw(t, "dim-name"), Value: text.Draw(t, "dim-value")})
			}
			if rapid.Bool().Draw(t, "unit-set") {
				stat.Unit = new(cloudwatchapi.StandardUnitCount)
			}
			q.MetricStat = stat
		}
		qs[i] = q
	}
	return qs
}

// Whatever its queries hold, the notification of an alarm on Metrics is one
// JSON object whose Trigger has a Period that is a number or null, the
// alarm's queries as Metrics, one entry each in their order with their
// values kept, and none of the single-metric members
// (cloudwatch-alarms.md 5.1).
func TestSNSMessageOfAMetricsAlarmIsTheMetricsForm(t *testing.T) {
	type dimension struct{ Name, Value string }
	type entry struct {
		AccountID  *string `json:"AccountId"`
		Expression *string
		ID         string `json:"Id"`
		Label      *string
		MetricStat *struct {
			Metric struct {
				Dimensions            []dimension
				MetricName, Namespace string
			}
			Period int32
			Stat   string
			Unit   *string
		}
		Period     *int32
		ReturnData *bool
	}
	rapid.Check(t, func(t *rapid.T) {
		s, ch := drawSubject(t), drawChange(t)
		c := s.Config
		c.MetricName, c.Namespace, c.Statistic, c.Dimensions, c.Period = nil, nil, nil, nil, nil
		c.Metrics = drawQueries(t)

		var body struct{ Trigger map[string]json.RawMessage }
		if err := json.Unmarshal([]byte(alarm.SNSMessage(s, ch)), &body); err != nil {
			t.Fatalf("SNSMessage is not a JSON object: %v", err)
		}
		for _, member := range []string{"MetricName", "Namespace", "StatisticType", "Statistic", "ExtendedStatistic", "Unit", "Dimensions"} {
			if raw, ok := body.Trigger[member]; ok {
				t.Fatalf("Trigger has the single-metric member %s: %s", member, raw)
			}
		}
		var topPeriod *int32
		if err := json.Unmarshal(body.Trigger["Period"], &topPeriod); err != nil || body.Trigger["Period"] == nil {
			t.Fatalf("Trigger.Period = %s (%v), want a number or null", body.Trigger["Period"], err)
		}
		var got []entry
		if err := json.Unmarshal(body.Trigger["Metrics"], &got); err != nil || len(got) != len(c.Metrics) {
			t.Fatalf("Trigger.Metrics = %s (%v), want %d entries", body.Trigger["Metrics"], err, len(c.Metrics))
		}
		anyPeriod := false
		for i, q := range c.Metrics {
			g := got[i]
			same := func(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
			if g.ID != q.Id || !same(g.Expression, q.Expression) || !same(g.Label, q.Label) || !same(g.AccountID, q.AccountId) {
				t.Fatalf("Metrics[%d] = %+v, want the query %+v", i, g, q)
			}
			if g.ReturnData == nil || *g.ReturnData != (q.ReturnData == nil || *q.ReturnData) {
				t.Fatalf("Metrics[%d].ReturnData = %v, want the query's, true when unset", i, g.ReturnData)
			}
			if (g.Period == nil) != (q.Period == nil) || g.Period != nil && *g.Period != *q.Period {
				t.Fatalf("Metrics[%d].Period = %v, want the query's", i, g.Period)
			}
			anyPeriod = anyPeriod || q.Period != nil || q.MetricStat != nil
			if (g.MetricStat == nil) != (q.MetricStat == nil) {
				t.Fatalf("Metrics[%d].MetricStat = %+v, want the query's %+v", i, g.MetricStat, q.MetricStat)
			}
			if q.MetricStat == nil {
				continue
			}
			gs, qs := g.MetricStat, q.MetricStat
			if gs.Metric.Namespace != *qs.Metric.Namespace || gs.Metric.MetricName != *qs.Metric.MetricName || gs.Period != qs.Period ||
				gs.Stat != qs.Stat || (gs.Unit == nil) != (qs.Unit == nil) || len(gs.Metric.Dimensions) != len(qs.Metric.Dimensions) {
				t.Fatalf("Metrics[%d].MetricStat = %+v, want the query's %+v", i, gs, qs)
			}
			for _, d := range qs.Metric.Dimensions {
				if !slices.Contains(gs.Metric.Dimensions, dimension{Name: d.Name, Value: d.Value}) {
					t.Fatalf("Metrics[%d] dimensions = %+v, want %s = %s among them", i, gs.Metric.Dimensions, d.Name, d.Value)
				}
			}
		}
		if (topPeriod != nil) != anyPeriod {
			t.Fatalf("Trigger.Period = %v with queries %+v, want a number exactly when a query has a period", topPeriod, c.Metrics)
		}
	})
}

func drawChange(t *rapid.T) alarm.Change {
	at := time.Date(2026, 2, 26, 10, 0, 0, 0, time.UTC)
	rec := func(label string, v cloudwatchapi.StateValue) alarm.StateRecord {
		r := alarm.StateRecord{Value: v, Reason: rapid.String().Draw(t, label+"-reason"), Timestamp: at}
		if rapid.Bool().Draw(t, label+"-data") {
			r.ReasonData = new(`{"k":` + rapid.SampledFrom([]string{"1", `"v"`, "[]"}).Draw(t, label+"-value") + `}`)
		}
		return r
	}
	return alarm.Change{Old: rec("old", cloudwatchapi.StateValueOk), New: rec("new", cloudwatchapi.StateValueAlarm)}
}

// Whatever text an alarm carries, every payload is one JSON object, and the
// notification Subject is valid UTF-8 of at most 100 bytes
// (cloudwatch-alarms.md 5.1, 5.2, 6.1, 6.2).
func TestPayloadsAreJSONForAnyText(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s, ch := drawSubject(t), drawChange(t)
		prev := drawSubject(t)
		for what, b := range map[string][]byte{
			"SNSMessage":                []byte(alarm.SNSMessage(s, ch)),
			"LambdaEvent":               alarm.LambdaEvent(s, ch),
			"StateChangeDetail":         []byte(alarm.StateChangeDetail(s, ch)),
			"ConfigurationChangeDetail": []byte(alarm.ConfigurationChangeDetail(alarm.ConfigUpdate, s, &prev, ch.New)),
		} {
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatalf("%s is not a JSON object: %v: %s", what, err, b)
			}
		}
		subject := alarm.SNSSubject(s, ch.New.Value)
		if len(subject) > 100 || !utf8.ValidString(subject) && utf8.ValidString(s.Config.AlarmName) {
			t.Fatalf("SNSSubject = %q (%d bytes), want valid UTF-8 of at most 100", subject, len(subject))
		}
	})
}
