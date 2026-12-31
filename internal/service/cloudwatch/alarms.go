package cloudwatch

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/cloudwatchapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/service/cloudwatch/alarm"
	"github.com/sustinbebustin/understudy/internal/serviceevent"
	"github.com/sustinbebustin/understudy/internal/store"
)

// DescribeAlarms' page size when MaxRecords is absent. Inferred: the
// DescribeAlarms documentation gives MaxRecords a range of 1 to 100 and no
// default.
const defaultMaxRecords = 50

// The StateReason of a new alarm, and of a new alarm with a
// WarmUpConfiguration (AWS-recorded; CWA-22).
const (
	initialReason = "Unchecked: Initial alarm creation"
	warmUpReason  = "Alarm is in Warm-Up"
)

// bindAlarms binds the metric alarm operations.
func (s *Service) bindAlarms(b cloudwatchapi.Binder) {
	b.PutMetricAlarm(s.putMetricAlarm,
		registry.Partial{Note: "alarms on a Statistic with a sliding window are evaluated on the emulator clock; each evaluation of an alarm on AWS/SQS ApproximateNumberOfMessagesVisible, ApproximateNumberOfMessagesNotVisible, ApproximateNumberOfMessagesDelayed or ApproximateAgeOfOldestMessage by QueueName samples the queue; AWS/SNS NumberOfNotificationsFailed by TopicName counts each failed SNS delivery as it happens, alarm or no alarm: every attempt at an http or https endpoint, once at any other, and failed subscription and unsubscribe confirmations too (inferred), while a topic with no failure has no datapoint (whether AWS reports a 0 is unrecorded); any other AWS/* metric has no data; alarms on an ExtendedStatistic, Metrics, a ThresholdMetricId or EvaluationCriteria, or with a WallClockWindow, are stored and never evaluated; SNS and Lambda actions run, and EC2, Auto Scaling, Systems Manager and investigation actions are journaled and never run; EvaluationState is never reported"},
		kernel.WithCheck(checkPutMetricAlarm),
		alarmsNamed(func(in *cloudwatchapi.PutMetricAlarmInput) []string { return []string{in.AlarmName} }),
		// cloudwatch:TagResource only for an alarm created with tags: a tag
		// action on a create applies when tags are sent
		// (iam-enforcement-surfaces.md 10.2, 10.4).
		kernel.WithActions(func(_ *kernel.Call, in *cloudwatchapi.PutMetricAlarmInput) []registry.IAMAction {
			if len(in.Tags) == 0 {
				return nil
			}
			return []registry.IAMAction{{Prefix: "cloudwatch", Name: "TagResource"}}
		}))
	b.DescribeAlarms(s.describeAlarms,
		registry.Partial{Note: "metric alarms only: composite and log alarms are never stored, so ChildrenOfAlarmName and ParentsOfAlarmName select nothing"},
		kernel.WithCheck(checkDescribeAlarms),
		// A denial names alarm:* (iam-enforcement-surfaces.md 12.3, IAM-ENF-09).
		kernel.WithDenialResource(func(c *kernel.Call, _ *cloudwatchapi.DescribeAlarmsInput) string {
			return c.Scope().ARN("cloudwatch", "alarm:*").String()
		}))
	b.DescribeAlarmsForMetric(s.describeAlarmsForMetric, registry.Full{})
	b.DescribeAlarmHistory(s.describeAlarmHistory,
		registry.Partial{Note: "StateUpdate, ConfigurationUpdate and SNS actions' Action items, kept 30 days on the emulator clock and after the alarm is deleted; Lambda actions write no Action item, since no recording shows one, and AlarmContributorId selects nothing; inferred: EnableAlarmActions writes an update item as DisableAlarmActions does, the item's alarm object carries alarmDescription, unit, datapointsToAlarm, evaluateLowSampleCountPercentile and thresholdMetricId only when set and leaves out Metrics, EvaluationCriteria, EvaluationWindow, EvaluationInterval and WarmUpConfiguration, an Action item's email text shows a description, dimensions, a unit, an ExtendedStatistic and DatapointsToAlarm in unrecorded forms, and the Action item of an alarm on Metrics carries the unrecorded notification SetAlarmState describes and an email text with empty metric lines"})
	b.DeleteAlarms(s.deleteAlarms, registry.Full{},
		alarmsNamed(func(in *cloudwatchapi.DeleteAlarmsInput) []string { return in.AlarmNames }))
	b.EnableAlarmActions(s.enableAlarmActions, registry.Full{},
		alarmsNamed(func(in *cloudwatchapi.EnableAlarmActionsInput) []string { return in.AlarmNames }))
	b.DisableAlarmActions(s.disableAlarmActions, registry.Full{},
		alarmsNamed(func(in *cloudwatchapi.DisableAlarmActionsInput) []string { return in.AlarmNames }))
	b.SetAlarmState(s.setAlarmState,
		registry.Partial{Note: "the state is set and its actions run when it changes; the next evaluation re-derives it, except on alarms that are never evaluated (see PutMetricAlarm); the SNS notification of an alarm on Metrics, which only this operation sends, has the Trigger of public samples and no recording (a Period that is a number, or null when no query of the alarm has a period, Metrics, no single-metric member); inferred in it: the Period when the queries' periods differ or none has one, the place of DatapointsToAlarm, TreatMissingData as the plain value where the samples hold a line of text, the order of queries and dimensions, ReturnData, Label and Unit when unset, and ThresholdMetricId in place of Threshold for an anomaly detection alarm"},
		kernel.WithValidator(validateSetAlarmState),
		kernel.WithCheck(checkSetAlarmState),
		alarmsNamed(func(in *cloudwatchapi.SetAlarmStateInput) []string { return []string{in.AlarmName} }))
}

// alarmRef locates an alarm: its scope and name.
type alarmRef struct {
	scope aws.Scope
	name  string
}

// arn is the alarm's ARN, arn:aws:cloudwatch:<region>:<account>:alarm:<name>
// (AWS-recorded).
func (a alarmRef) arn() aws.ARN {
	return aws.ARN{
		Partition: a.scope.Partition.String(),
		Service:   "cloudwatch",
		Region:    a.scope.Region.String(),
		Account:   a.scope.Account.String(),
		Resource:  "alarm:" + a.name,
	}
}

// named is the alarm a name names, in the caller's scope.
func named(c *kernel.Call, name string) alarmRef { return alarmRef{scope: c.Scope(), name: name} }

// alarmsNamed names the alarms an input addresses as the call's resources,
// before fault rules run.
func alarmsNamed[In any](namesOf func(*In) []string) kernel.BindOption {
	return kernel.WithResources(func(c *kernel.Call, in *In) []aws.ARN {
		names := namesOf(in)
		out := make([]aws.ARN, len(names))
		for i, n := range names {
			out[i] = named(c, n).arn()
		}
		return out
	})
}

// putMetricAlarm creates an alarm in its initial state or replaces the
// configuration of an existing one, which keeps its state, creation
// instant and tags: AWS ignores Tags on an update. Either way the next
// evaluation is armed at the next boundary, with no evaluation now
// (cloudwatch-alarms.md 3.1), or, for an alarm understudy cannot evaluate,
// disarmed with an Advisory naming why (cloudwatch-alarms.md 12.7).
func (s *Service) putMetricAlarm(ctx context.Context, c *kernel.Call, in *cloudwatchapi.PutMetricAlarmInput) (*cloudwatchapi.PutMetricAlarmOutput, *awserr.Error) {
	cfg := *in
	cfg.Tags, cfg.ActionsEnabled = nil, nil
	enabled := in.ActionsEnabled == nil || *in.ActionsEnabled
	tags := tagMap(nil, in.Tags)
	initial := initialStateValue(in)
	eval, notEvaluable := alarm.ConfigOf(&cfg)
	ref := named(c, in.AlarmName)
	// Set in the write, as Write answers its zero result when an effect
	// fails after the commit, and the event and history item of a
	// committed change are written either way.
	var queued *serviceevent.Queued
	var history []historyEntry
	_, err := kernel.Write(c, s.cells, c.Scope(), func(st *State, now clock.Instant, tx *kernel.Tx) (struct{}, *awserr.Error) {
		a, ok := st.Alarms[in.AlarmName]
		var previous *Alarm
		if ok {
			previous = new(a)
		} else {
			reason := initialReason
			if in.WarmUpConfiguration != nil {
				reason = warmUpReason
			}
			a = Alarm{
				State:   AlarmState{Value: initial, Reason: reason, Updated: now, Transitioned: now},
				Tags:    tags,
				Created: now,
			}
		}
		// A new metric id per configuration (cloudwatch.alarm.events.metric-id).
		a.Config, a.ActionsEnabled, a.ConfigUpdated = cfg, enabled, now
		a.MetricID = alarm.MetricID(ref.arn().String(), now.Wire(), a.MetricID)
		st.Alarms[in.AlarmName] = a
		s.armEvaluation(tx, ref, &eval, notEvaluable, now)
		op := alarm.ConfigCreate
		if previous != nil {
			op = alarm.ConfigUpdate
		}
		history = []historyEntry{configUpdate(op, ref, &a, previous, now)}
		queued = s.events.Push(c, clock.Instant{}, configChangeEvent(op, ref, &a, previous))
		return struct{}{}, nil
	})
	s.appendConfigUpdates(ctx, c, history)
	s.events.Flush(ctx, queued)
	if err != nil {
		return nil, err
	}
	return &cloudwatchapi.PutMetricAlarmOutput{}, nil
}

// initialStateValue is a new alarm's state: OK for a PromQL alarm and
// INSUFFICIENT_DATA for the others, as AWS documents. Its reason is
// initialReason either way (inferred for a PromQL alarm: no recording
// shows one).
func initialStateValue(in *cloudwatchapi.PutMetricAlarmInput) cloudwatchapi.StateValue {
	if kind, err := alarmKindOf(in); err == nil && kind == promQLAlarm {
		return cloudwatchapi.StateValueOk
	}
	return cloudwatchapi.StateValueInsufficientData
}

// describeAlarms lists the scope's metric alarms by name, one page at a
// time. All three lists are always present, empty when nothing matches, as
// AWS records (testdata/parity/cloudwatch/R07/05-describe-alarms.json); a
// name that matches no alarm is not an error.
func (s *Service) describeAlarms(_ context.Context, c *kernel.Call, in *cloudwatchapi.DescribeAlarmsInput) (*cloudwatchapi.DescribeAlarmsOutput, *awserr.Error) {
	out := &cloudwatchapi.DescribeAlarmsOutput{MetricAlarms: []cloudwatchapi.MetricAlarm{}, CompositeAlarms: []cloudwatchapi.CompositeAlarm{}, LogAlarms: []cloudwatchapi.LogAlarm{}}
	metric := len(in.AlarmTypes) == 0 || slices.Contains(in.AlarmTypes, cloudwatchapi.AlarmTypeMetricAlarm)
	if !metric || in.ChildrenOfAlarmName != nil || in.ParentsOfAlarmName != nil {
		return out, nil
	}
	scope := c.Scope()
	var alarms []cloudwatchapi.MetricAlarm
	if cell, ok := s.cells.Lookup(scope); ok {
		alarms = store.Read(cell, func(st *State) []cloudwatchapi.MetricAlarm {
			var sel []cloudwatchapi.MetricAlarm
			for _, name := range slices.Sorted(maps.Keys(st.Alarms)) {
				a := st.Alarms[name]
				if describes(in, name, &a) {
					sel = append(sel, renderAlarm(alarmRef{scope: scope, name: name}, &a))
				}
			}
			return sel
		})
	}
	limit := defaultMaxRecords
	if in.MaxRecords != nil {
		limit = int(*in.MaxRecords)
	}
	page, next, ok := pageOf(alarms, func(a cloudwatchapi.MetricAlarm) string { return *a.AlarmName }, in.NextToken, limit)
	if !ok {
		return nil, errInvalidNextToken()
	}
	out.MetricAlarms = append(out.MetricAlarms, page...)
	out.NextToken = next
	return out, nil
}

// describes reports whether DescribeAlarms' filters select the alarm.
func describes(in *cloudwatchapi.DescribeAlarmsInput, name string, a *Alarm) bool {
	switch {
	case len(in.AlarmNames) > 0 && !slices.Contains(in.AlarmNames, name):
		return false
	case in.AlarmNamePrefix != nil && !strings.HasPrefix(name, *in.AlarmNamePrefix):
		return false
	case in.StateValue != nil && *in.StateValue != a.State.Value:
		return false
	case in.ActionPrefix != nil:
		return slices.ContainsFunc(slices.Concat(a.Config.OKActions, a.Config.AlarmActions, a.Config.InsufficientDataActions),
			func(action string) bool { return strings.HasPrefix(action, *in.ActionPrefix) })
	}
	return true
}

// describeAlarmsForMetric lists, by name, the scope's alarms on exactly the
// named metric, narrowed by the filters sent and rendered as DescribeAlarms
// renders them. MetricAlarms is always a list and CompositeAlarms is never
// sent (cloudwatch-alarms.md 9.4).
func (s *Service) describeAlarmsForMetric(_ context.Context, c *kernel.Call, in *cloudwatchapi.DescribeAlarmsForMetricInput) (*cloudwatchapi.DescribeAlarmsForMetricOutput, *awserr.Error) {
	out := &cloudwatchapi.DescribeAlarmsForMetricOutput{MetricAlarms: []cloudwatchapi.MetricAlarm{}}
	scope := c.Scope()
	cell, ok := s.cells.Lookup(scope)
	if !ok {
		return out, nil
	}
	out.MetricAlarms = append(out.MetricAlarms, store.Read(cell, func(st *State) []cloudwatchapi.MetricAlarm {
		var sel []cloudwatchapi.MetricAlarm
		for _, name := range slices.Sorted(maps.Keys(st.Alarms)) {
			a := st.Alarms[name]
			if onMetric(in, &a.Config) {
				sel = append(sel, renderAlarm(alarmRef{scope: scope, name: name}, &a))
			}
		}
		return sel
	})...)
	return out, nil
}

// onMetric reports whether an alarm is a standard alarm on exactly the
// input's namespace, metric name and dimension set, in any order, that each
// filter sent matches. Alarms on Metrics or EvaluationCriteria are never on
// a metric: AWS returns "only standard alarms that are based on the
// specified metric" (cloudwatch-alarms.md 9.4).
func onMetric(in *cloudwatchapi.DescribeAlarmsForMetricInput, cfg *cloudwatchapi.PutMetricAlarmInput) bool {
	switch {
	case len(cfg.Metrics) > 0 || cfg.EvaluationCriteria != nil:
		return false
	case cfg.Namespace == nil || *cfg.Namespace != in.Namespace || cfg.MetricName == nil || *cfg.MetricName != in.MetricName:
		return false
	case !slices.Equal(sortedDimensions(cfg.Dimensions), sortedDimensions(in.Dimensions)):
		return false
	}
	return filterMatches(in.Statistic, cfg.Statistic) && filterMatches(in.ExtendedStatistic, cfg.ExtendedStatistic) &&
		filterMatches(in.Period, cfg.Period) && filterMatches(in.Unit, cfg.Unit)
}

// filterMatches reports whether an optional filter is absent or equals the
// alarm's value, which must then be set.
func filterMatches[T comparable](filter, have *T) bool {
	return filter == nil || have != nil && *have == *filter
}

// renderAlarm is the MetricAlarm DescribeAlarms returns: the configuration
// as sent, the three action lists and Dimensions always present (empty
// when unset), and the synthesized ARN, state and timestamps (AWS-recorded
// minimal alarm, secrets-logs-events-alarms.md 5.1). Records are never
// written in place, so the output may share their values.
func renderAlarm(ref alarmRef, a *Alarm) cloudwatchapi.MetricAlarm {
	cfg := &a.Config
	return cloudwatchapi.MetricAlarm{
		AlarmName:                          new(ref.name),
		AlarmArn:                           new(ref.arn().String()),
		AlarmDescription:                   cfg.AlarmDescription,
		AlarmConfigurationUpdatedTimestamp: new(a.ConfigUpdated.Wire()),
		ActionsEnabled:                     new(a.ActionsEnabled),
		OKActions:                          orEmpty(cfg.OKActions),
		AlarmActions:                       orEmpty(cfg.AlarmActions),
		InsufficientDataActions:            orEmpty(cfg.InsufficientDataActions),
		StateValue:                         new(a.State.Value),
		StateReason:                        new(a.State.Reason),
		StateReasonData:                    a.State.ReasonData,
		StateUpdatedTimestamp:              new(a.State.Updated.Wire()),
		StateTransitionedTimestamp:         new(a.State.Transitioned.Wire()),
		MetricName:                         cfg.MetricName,
		Namespace:                          cfg.Namespace,
		Statistic:                          cfg.Statistic,
		ExtendedStatistic:                  cfg.ExtendedStatistic,
		Dimensions:                         orEmpty(cfg.Dimensions),
		Period:                             cfg.Period,
		Unit:                               cfg.Unit,
		EvaluationPeriods:                  cfg.EvaluationPeriods,
		DatapointsToAlarm:                  cfg.DatapointsToAlarm,
		Threshold:                          cfg.Threshold,
		ComparisonOperator:                 cfg.ComparisonOperator,
		TreatMissingData:                   cfg.TreatMissingData,
		EvaluateLowSampleCountPercentile:   cfg.EvaluateLowSampleCountPercentile,
		Metrics:                            echoQueries(cfg.Metrics),
		ThresholdMetricId:                  cfg.ThresholdMetricId,
		EvaluationWindow:                   cfg.EvaluationWindow,
		WarmUpConfiguration:                cfg.WarmUpConfiguration,
		EvaluationCriteria:                 cfg.EvaluationCriteria,
		EvaluationInterval:                 cfg.EvaluationInterval,
	}
}

// orEmpty is a list AWS always sends: empty, never absent.
func orEmpty[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// echoQueries is an alarm's Metrics as sent, with empty lists read as
// absent: a snapshot stores an absent list as an empty one, and an echo
// must not change across a save and load.
func echoQueries(qs []cloudwatchapi.MetricDataQuery) []cloudwatchapi.MetricDataQuery {
	if len(qs) == 0 {
		return nil
	}
	out := slices.Clone(qs)
	for i := range out {
		if st := out[i].MetricStat; st != nil && len(st.Metric.Dimensions) == 0 {
			ms := *st
			ms.Metric.Dimensions = nil
			out[i].MetricStat = &ms
		}
	}
	return out
}

// deleteAlarms deletes the named alarms with their tags and evaluation
// timers; their history stays, and gains a ConfigurationUpdate item for
// the delete (cloudwatch-alarms.md 8.1, 8.3). Names that match no alarm
// are skipped, as AWS documents, so deleting a missing alarm succeeds
// (wire-cbor.md 3.5).
func (s *Service) deleteAlarms(ctx context.Context, c *kernel.Call, in *cloudwatchapi.DeleteAlarmsInput) (*cloudwatchapi.DeleteAlarmsOutput, *awserr.Error) {
	var last *serviceevent.Queued
	var history []historyEntry
	err := s.eachAlarm(c, in.AlarmNames, func(st *State, name string, a Alarm, now clock.Instant, tx *kernel.Tx) {
		delete(st.Alarms, name)
		ref := named(c, name)
		tx.Disarm(s.evaluation, ref.arn().String())
		history = append(history, configUpdate(alarm.ConfigDelete, ref, &a, nil, now))
		last = s.events.Push(c, clock.Instant{}, configChangeEvent(alarm.ConfigDelete, ref, &a, nil))
	})
	s.appendConfigUpdates(ctx, c, history)
	s.events.Flush(ctx, last)
	if err != nil {
		return nil, err
	}
	return &cloudwatchapi.DeleteAlarmsOutput{}, nil
}

func (s *Service) enableAlarmActions(ctx context.Context, c *kernel.Call, in *cloudwatchapi.EnableAlarmActionsInput) (*cloudwatchapi.EnableAlarmActionsOutput, *awserr.Error) {
	if err := s.setActionsEnabled(ctx, c, in.AlarmNames, true); err != nil {
		return nil, err
	}
	return &cloudwatchapi.EnableAlarmActionsOutput{}, nil
}

func (s *Service) disableAlarmActions(ctx context.Context, c *kernel.Call, in *cloudwatchapi.DisableAlarmActionsInput) (*cloudwatchapi.DisableAlarmActionsOutput, *awserr.Error) {
	if err := s.setActionsEnabled(ctx, c, in.AlarmNames, false); err != nil {
		return nil, err
	}
	return &cloudwatchapi.DisableAlarmActionsOutput{}, nil
}

// setActionsEnabled sets ActionsEnabled on the named alarms as a
// configuration update: AlarmConfigurationUpdatedTimestamp moves, an
// "update" configuration change event is sent, with the metric id kept,
// and an "updated" ConfigurationUpdate item is written (CWA-14 recorded
// DisableAlarmActions; EnableAlarmActions is inferred to match, and
// whether setting the value an alarm already has is an update is
// unrecorded). Names that match no alarm are skipped, as DeleteAlarms
// skips them (inferred: the documentation is silent).
func (s *Service) setActionsEnabled(ctx context.Context, c *kernel.Call, names []string, enabled bool) *awserr.Error {
	var last *serviceevent.Queued
	var history []historyEntry
	err := s.eachAlarm(c, names, func(st *State, name string, a Alarm, now clock.Instant, _ *kernel.Tx) {
		previous := a
		a.ActionsEnabled, a.ConfigUpdated = enabled, now
		st.Alarms[name] = a
		ref := named(c, name)
		history = append(history, configUpdate(alarm.ConfigUpdate, ref, &a, &previous, now))
		last = s.events.Push(c, clock.Instant{}, configChangeEvent(alarm.ConfigUpdate, ref, &a, &previous))
	})
	s.appendConfigUpdates(ctx, c, history)
	s.events.Flush(ctx, last)
	return err
}

// eachAlarm runs fn on every named alarm that exists, under the scope's
// lock, at the write's instant now.
func (s *Service) eachAlarm(c *kernel.Call, names []string, fn func(st *State, name string, a Alarm, now clock.Instant, tx *kernel.Tx)) *awserr.Error {
	if _, ok := s.cells.Lookup(c.Scope()); !ok {
		return nil
	}
	_, err := kernel.Write(c, s.cells, c.Scope(), func(st *State, now clock.Instant, tx *kernel.Tx) (struct{}, *awserr.Error) {
		found := false
		for _, name := range names {
			if a, ok := st.Alarms[name]; ok {
				fn(st, name, a, now, tx)
				found = true
			}
		}
		if !found {
			tx.Unchanged()
		}
		return struct{}{}, nil
	})
	return err
}

// setAlarmState sets an alarm's state and reason; the timer is untouched,
// so the next evaluation re-derives the state (cloudwatch-alarms.md 2.3).
// A change of value is a transition: both timestamps move, and it journals
// the StateChange, writes a history item, runs actions and sends the event.
// To the same value nothing changes, the reason and data included
// (cloudwatch.alarm.set-same-state, CWA-17).
func (s *Service) setAlarmState(ctx context.Context, c *kernel.Call, in *cloudwatchapi.SetAlarmStateInput) (*cloudwatchapi.SetAlarmStateOutput, *awserr.Error) {
	if _, ok := s.cells.Lookup(c.Scope()); !ok {
		return nil, errAlarmNotFound()
	}
	ref := named(c, in.AlarmName)
	// Set in the write, as Write answers its zero result when an effect
	// fails after the commit, and a committed transition is finished
	// either way.
	var done *changed
	_, err := kernel.Write(c, s.cells, c.Scope(), func(st *State, now clock.Instant, tx *kernel.Tx) (struct{}, *awserr.Error) {
		a, ok := st.Alarms[in.AlarmName]
		if !ok {
			return struct{}{}, errAlarmNotFound()
		}
		if in.StateValue == a.State.Value {
			tx.Unchanged()
			return struct{}{}, nil
		}
		next := AlarmState{Value: in.StateValue, Reason: in.StateReason, ReasonData: in.StateReasonData, Updated: now, Transitioned: now}
		done = new(s.transition(tx, ref, &a, next, c, false))
		st.Alarms[in.AlarmName] = a
		return struct{}{}, nil
	})
	if done != nil {
		s.events.Flush(ctx, s.finishTransition(ctx, c, ref, done, clock.Instant{}))
	}
	if err != nil {
		return nil, err
	}
	return &cloudwatchapi.SetAlarmStateOutput{}, nil
}
