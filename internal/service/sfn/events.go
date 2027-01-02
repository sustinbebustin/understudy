package sfn

import (
	"context"
	"log/slog"
	"strconv"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/sfnapi"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/protocol/jsonx"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy/document"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl"
	"github.com/sustinbebustin/understudy/internal/serviceevent"
)

// The Step Functions Execution Status Change envelope (stepfunctions-api.md
// 6.7). A Standard execution puts the event at RUNNING and at its terminal
// status; an Express one puts none.
const (
	eventSource     = "aws.states"
	eventDetailType = "Step Functions Execution Status Change"
)

// maxEventData is the most escaped input and output a status change event
// carries, in bytes, 248 KiB (stepfunctions-api.md 6.7; aws-doc
// dg/eventbridge-integration).
const maxEventData = 248 * 1024

// statusChangeEvent is the event of the execution exec, as rec now records
// it: AWS's member order, with an explicit null for a member without a
// value (stepfunctions-api.md 6.7). The nulls are written because an event
// pattern tells null from an absent member (matching-engines.md 4). What
// the event says of an execution that did not succeed is documentation
// only, and differs from DescribeExecution for an aborted and a timed-out
// one (eventSwitches).
func statusChangeEvent(exec executionRef, rec *Execution) serviceevent.Event {
	status := string(statusOf(rec.Engine))
	redriveStatus := sfnapi.ExecutionRedriveStatusNotRedrivable
	redriveReason := "Execution is " + status + " and cannot be redriven"
	redrivable := func() {
		redriveStatus = sfnapi.ExecutionRedriveStatusRedrivable
		redriveReason = "Execution is " + status + " and is redrivable"
	}
	var output, failure, cause document.Value = document.Null{}, document.Null{}, document.Null{}
	outcome, _ := rec.Engine.Outcome()
	switch o := outcome.(type) {
	case asl.Succeeded:
		output = document.String(docText(o.Output))
	case asl.Failed:
		failure, cause = textOrNull(o.Error), textOrNull(o.Cause)
		if o.Cause == asl.HistoryLimitCause {
			redriveReason = historyLimitRedriveReason
		} else {
			redrivable()
		}
	case asl.TimedOut:
		// The engine keeps no error or cause, as DescribeExecution answers
		// none; the documented event has States.Timeout. Its null cause is
		// inferred (stepfunctions-api.md 6.7).
		failure, cause = document.String("States.Timeout"), textOrNull(o.Cause)
		redrivable()
	case asl.Aborted:
		failure, cause = textOrNull(o.Error), textOrNull(o.Cause)
	}
	data := eventDataOf(rec.Input, output)
	arn := exec.arn().String()
	return serviceevent.Event{
		Scope: exec.machine.scope, Principal: statesPrincipal, Via: ref.SFNExecution,
		Source: eventSource, DetailType: eventDetailType, Resources: []string{arn},
		// The model marks input, output, error and cause sensitive.
		Sensitive: true,
		Detail: docText(document.Map{
			{Key: "executionArn", Value: document.String(arn)},
			{Key: "stateMachineArn", Value: document.String(exec.machine.arn().String())},
			{Key: "name", Value: document.String(rec.Name)},
			{Key: "status", Value: document.String(status)},
			{Key: "startDate", Value: millisOrNull(rec.Started)},
			{Key: "stopDate", Value: millisOrNull(rec.Stopped)},
			{Key: "input", Value: data.input},
			{Key: "output", Value: data.output},
			// understudy has no state machine versions or aliases.
			{Key: "stateMachineVersionArn", Value: document.Null{}},
			{Key: "stateMachineAliasArn", Value: document.Null{}},
			{Key: "redriveCount", Value: document.Number("0")},
			{Key: "redriveDate", Value: document.Null{}},
			{Key: "redriveStatus", Value: document.String(redriveStatus)},
			{Key: "redriveStatusReason", Value: document.String(redriveReason)},
			{Key: "inputDetails", Value: data.inputDetails},
			{Key: "outputDetails", Value: data.outputDetails},
			{Key: "error", Value: failure},
			{Key: "cause", Value: cause},
		}),
	}
}

// eventData is the input and output of a status change event, each with
// its *Details member.
type eventData struct {
	input, inputDetails, output, outputDetails document.Value
}

// eventDataOf fits input and output, Null when the execution has none, in
// maxEventData: input and output that together exceed it leave the input
// out, and an output that exceeds it alone is left out too. What is left
// out is null beside included false (inferred, SFN-17); an execution
// without output has null for both members.
func eventDataOf(input string, output document.Value) eventData {
	included := func(yes bool) document.Value {
		return document.Map{{Key: "included", Value: document.Bool(yes)}}
	}
	data := eventData{input: document.String(input), inputDetails: included(true), output: output, outputDetails: document.Null{}}
	size := 0
	if text, ok := output.(document.String); ok {
		size = escapedLen(string(text))
		data.outputDetails = included(true)
	}
	if size+escapedLen(input) > maxEventData {
		data.input, data.inputDetails = document.Null{}, included(false)
	}
	if size > maxEventData {
		data.output, data.outputDetails = document.Null{}, included(false)
	}
	return data
}

// escapedLen is the length of s escaped inside a JSON string, without the
// quotes around it.
func escapedLen(s string) int { return len(jsonx.AppendString(nil, s)) - len(`""`) }

// textOrNull is s, or Null when it is empty.
func textOrNull(s string) document.Value {
	if s == "" {
		return document.Null{}
	}
	return document.String(s)
}

// millisOrNull is t in epoch milliseconds, or Null when it is zero.
func millisOrNull(t clock.Instant) document.Value {
	if t.IsZero() {
		return document.Null{}
	}
	return document.Number(strconv.FormatInt(t.Wire().UnixMilli(), 10))
}

// lostEvent warns of a status change event that did not reach the default
// bus, for a kernel without EventBridge or a failed send; it is not
// retried. It leaves out the detail, which holds the execution's input and
// output.
func (s *Service) lostEvent(ctx context.Context, e *serviceevent.Event, why string) {
	s.k.Log().LogAttrs(ctx, slog.LevelWarn, "a "+eventDetailType+" event did not reach the default event bus and is not sent again; the execution keeps the status it reports",
		slog.String("execution", strings.Join(e.Resources, ",")), slog.String("error", why))
}
