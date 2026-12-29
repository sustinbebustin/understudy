package cloudwatch

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/cloudwatchapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/protocol/jsonx"
	"github.com/sustinbebustin/understudy/internal/store"
)

// stateVersion is the schema version of State and History in snapshots.
// Version 2 records each history item's type; a section of an older version
// is refused rather than read (ADR 0009).
const stateVersion = 2

// State is the CloudWatch state of one account and region: its metric
// alarms by name and its metric series by key. Records are values replaced
// on change, never written in place, so a value read out of a cell never
// aliases a later write.
type State struct {
	Alarms map[string]Alarm  `json:"alarms"`
	Series map[string]Series `json:"series"`
}

func newState(aws.Scope) State {
	return State{Alarms: map[string]Alarm{}, Series: map[string]Series{}}
}

// IsZero reports a scope without alarms or metrics, which snapshots skip.
func (s *State) IsZero() bool { return len(s.Alarms) == 0 && len(s.Series) == 0 }

// Partitioned finds IsZero by a type assertion; this keeps a rename from
// silently dropping the skip.
var _ store.Zeroer = (*State)(nil)

// Alarm is one metric alarm.
type Alarm struct {
	// Config is the PutMetricAlarm request that last set the alarm, without
	// its Tags and ActionsEnabled: an update ignores tags, and
	// EnableAlarmActions and DisableAlarmActions change ActionsEnabled
	// alone. DescribeAlarms echoes it.
	Config         cloudwatchapi.PutMetricAlarmInput `json:"config"`
	ActionsEnabled bool                              `json:"actionsEnabled"`
	ConfigUpdated  clock.Instant                     `json:"configUpdated"`
	State          AlarmState                        `json:"state"`
	Tags           map[string]string                 `json:"tags,omitempty"`
	// Created is when PutMetricAlarm created the alarm, from which warm-up
	// counts (cloudwatch-alarms.md 2.4); zero in a snapshot written before
	// evaluation existed.
	Created clock.Instant `json:"created,omitzero"`
	// WarmedUp is set once warm-up has ended, which it does only once
	// (cloudwatch-alarms.md 2.4).
	WarmedUp bool `json:"warmedUp,omitempty"`
	// MetricID is the generated id of the configuration's metric in Lambda
	// and EventBridge payloads, new on each PutMetricAlarm
	// (cloudwatch.alarm.events.metric-id).
	MetricID string `json:"metricId,omitempty"`
}

// History is the alarm history of one account and region by alarm name,
// kept apart from State because it outlives the alarm and is pruned at 30
// days on the emulator clock (cloudwatch-alarms.md 8.1, 12.3).
type History struct {
	Items map[string][]HistoryItem `json:"items"`
}

// HistoryItem is one history item: when it was written, its
// HistoryItemType, StateUpdate or ConfigurationUpdate, and its
// HistorySummary and HistoryData (cloudwatch-alarms.md 8.2, 8.3).
type HistoryItem struct {
	At      clock.Instant                 `json:"at"`
	Type    cloudwatchapi.HistoryItemType `json:"type"`
	Summary string                        `json:"summary"`
	Data    string                        `json:"data"`
}

// AlarmState is an alarm's state as PutMetricAlarm created it, or as the
// last evaluation transition or SetAlarmState set it.
type AlarmState struct {
	Value      cloudwatchapi.StateValue `json:"value"`
	Reason     string                   `json:"reason"`
	ReasonData *string                  `json:"reasonData,omitempty"`
	// Updated and Transitioned are both the last change of Value; they are
	// kept apart because AWS documents Updated as also moving with
	// EvaluationState, which understudy never reports (cloudwatch-alarms.md
	// 2.2).
	Updated      clock.Instant `json:"updated"`
	Transitioned clock.Instant `json:"transitioned"`
}

// Series is one metric: a namespace, a name and a dimension set, with its
// data points in the order they were stored, by PutMetricData or, for a
// vended metric, by alarm evaluations (sampleFor) or failed SNS deliveries
// (Service.NotificationFailed).
type Series struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Dimensions are sorted by name, so a dimension set names one series
	// whatever order a request lists it in.
	Dimensions []Dimension `json:"dimensions,omitempty"`
	Points     []Point     `json:"points,omitempty"`
	// LastPut is when a point was last stored, which ListMetrics reads for
	// its two-week span and RecentlyActive.
	LastPut clock.Instant `json:"lastPut"`
}

// addPoint stores p at now in the series a namespace, name and sorted
// dimension set name, starting the series with its first point.
func (s *State) addPoint(namespace, name string, dims []Dimension, p Point, now clock.Instant) {
	key := seriesKey(namespace, name, dims)
	series, ok := s.Series[key]
	if !ok {
		series = Series{Namespace: namespace, Name: name, Dimensions: dims}
	}
	// Appending never writes an element an earlier slice header of the
	// series can read, so a value read before stays intact.
	series.Points = append(series.Points, p)
	series.LastPut = now
	s.Series[key] = series
}

// Dimension is one name and value of a series.
type Dimension struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Point is one stored datum: its timestamp at its storage resolution, its
// unit and the statistic set it carries. A Value v is the set with
// SampleCount 1 and v as its Sum, Minimum and Maximum; Values and Counts
// fold into one set.
type Point struct {
	At    clock.Instant `json:"at"`
	Unit  string        `json:"unit"`
	Stats Stats         `json:"stats"`
}

// Stats is a statistic set; points of one period combine into one.
type Stats struct {
	SampleCount float64 `json:"sampleCount"`
	Sum         float64 `json:"sum"`
	Minimum     float64 `json:"minimum"`
	Maximum     float64 `json:"maximum"`
}

// add combines two statistic sets.
func (s Stats) add(o Stats) Stats {
	return Stats{
		SampleCount: s.SampleCount + o.SampleCount,
		Sum:         s.Sum + o.Sum,
		Minimum:     min(s.Minimum, o.Minimum),
		Maximum:     max(s.Maximum, o.Maximum),
	}
}

// seriesKey is the key of the series a namespace, name and sorted
// dimension set name: each part quoted, so no name can forge a separator.
func seriesKey(namespace, name string, dims []Dimension) string {
	var b strings.Builder
	b.WriteString(strconv.Quote(namespace))
	b.WriteString(strconv.Quote(name))
	for _, d := range dims {
		b.WriteString(strconv.Quote(d.Name))
		b.WriteString(strconv.Quote(d.Value))
	}
	return b.String()
}

// sortedDimensions is a request's dimension list as a series holds it.
func sortedDimensions(in []cloudwatchapi.Dimension) []Dimension {
	if len(in) == 0 {
		return nil
	}
	out := make([]Dimension, len(in))
	for i, d := range in {
		out[i] = Dimension{Name: d.Name, Value: d.Value}
	}
	slices.SortFunc(out, func(a, b Dimension) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.Value, b.Value)
	})
	return out
}

// wireDimensions is a series' dimension list on the wire: always a list,
// empty when the series has none.
func wireDimensions(dims []Dimension) []cloudwatchapi.Dimension {
	out := make([]cloudwatchapi.Dimension, len(dims))
	for i, d := range dims {
		out[i] = cloudwatchapi.Dimension{Name: d.Name, Value: d.Value}
	}
	return out
}

// stateCodec returns the state codec, with the two unions an alarm's
// configuration may carry in the tagged-union convention. The tables are
// static, so an error is a bug in them, reported by every Export and Import.
func stateCodec() store.Codec {
	window, err := jsonx.NewUnion("cloudwatch.EvaluationWindow",
		jsonx.Variant[cloudwatchapi.EvaluationWindow, cloudwatchapi.EvaluationWindowMemberWallClockWindow]("wall-clock"),
		jsonx.Variant[cloudwatchapi.EvaluationWindow, cloudwatchapi.EvaluationWindowMemberSlidingWindow]("sliding"),
	)
	if err != nil {
		return failingCodec(err)
	}
	criteria, err := jsonx.NewUnion("cloudwatch.EvaluationCriteria",
		jsonx.Variant[cloudwatchapi.EvaluationCriteria, cloudwatchapi.EvaluationCriteriaMemberPromQLCriteria]("promql"),
	)
	if err != nil {
		return failingCodec(err)
	}
	c := jsonx.NewCodec(window, criteria)
	return store.Codec{Marshal: c.Marshal, Unmarshal: c.Unmarshal}
}

func failingCodec(err error) store.Codec {
	return store.Codec{
		Marshal:   func(any) ([]byte, error) { return nil, err },
		Unmarshal: func([]byte, any) error { return err },
	}
}
