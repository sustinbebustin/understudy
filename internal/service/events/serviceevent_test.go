package events_test

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/ref"
)

const alarmARN = "arn:aws:cloudwatch:us-east-1:000000000000:alarm:cpu"

// putServiceEvent calls PutServiceEventInternal as CloudWatch does: on its
// own behalf as cloudwatch.amazonaws.com, via the alarm.
func (h *harness) putServiceEvent(in *eventbridgeapi.PutServiceEventInternalInput) {
	h.Helper()
	parent := h.Call(eventbridgeapi.OpPutEvents.Descriptor())
	_, err := kernel.Invoke(h.Context(), h.Kernel, parent, eventbridgeapi.OpPutServiceEventInternal,
		kernel.Target{Scope: h.Scope, As: kernel.AsPlatform{Name: "cloudwatch.amazonaws.com"}, Via: ref.CloudWatchAlarm}, in)
	if err != nil {
		h.Fatalf("PutServiceEventInternal = %s: %s", err.ID.JSONType, err.Message)
	}
}

// An AWS service event goes to the default bus, "which automatically
// receives events from AWS services" (cloudwatch-alarms.md 12.4, aws-doc),
// in the envelope AWS documents for an alarm state change: version 0, a new
// id, the source, detail-type, resources and detail as sent, the account
// and region of the scope, and the time to the second with Z
// (cloudwatch-alarms.md 6.2). Rules match it as they match PutEvents
// events, and the reserved aws. prefix is not refused.
func TestPutServiceEventInternalGoesToTheDefaultBus(t *testing.T) {
	run(t, func(h *harness) {
		const pattern = `{"source": ["aws.cloudwatch"], "detail-type": ["CloudWatch Alarm State Change"]}`
		h.patternRule("alarms", pattern)
		h.target("alarms", eventbridgeapi.Target{Id: "q", Arn: queueARN})
		h.createBus("custom")
		h.putRuleOn("custom", "custom-alarms", pattern)
		h.targetOn("custom", "custom-alarms", eventbridgeapi.Target{Id: "q", Arn: "arn:aws:sqs:us-east-1:000000000000:custom"})
		h.advance(1500 * time.Millisecond)
		now := h.Clock.Now().Wire()

		detail := `{"alarmName":"cpu","state":{"value":"ALARM"}}`
		h.putServiceEvent(&eventbridgeapi.PutServiceEventInternalInput{
			Source: "aws.cloudwatch", DetailType: "CloudWatch Alarm State Change", Detail: &detail, Resources: []string{alarmARN},
		})
		h.putServiceEvent(&eventbridgeapi.PutServiceEventInternalInput{
			Source: "aws.cloudwatch", DetailType: "CloudWatch Alarm Configuration Change", Detail: new(`{"alarmName":"cpu","operation":"create"}`), Resources: []string{alarmARN},
		})
		got := h.sink.take()
		if want := []string{queueARN}; !slices.Equal(targetARNs(got), want) {
			t.Fatalf("delivered to %v, want %v: the default bus's matching rule only", targetARNs(got), want)
		}
		e := decode(t, got[0])
		var gotDetail, wantDetail any
		if err := json.Unmarshal(e.Detail, &gotDetail); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(detail), &wantDetail); err != nil {
			t.Fatal(err)
		}
		if e.Version != "0" || e.ID == "" || e.Source != "aws.cloudwatch" || e.DetailType != "CloudWatch Alarm State Change" ||
			e.Account != account || e.Region != "us-east-1" || !slices.Equal(e.Resources, []string{alarmARN}) ||
			e.Time != now.Truncate(time.Second).Format(time.RFC3339) || !jsonEqual(gotDetail, wantDetail) {
			t.Errorf("event = %+v", e)
		}
	})
}

// A service event comes with its detail in Detail or in SensitiveDetail: the
// default bus receives the same detail from either, and an event with
// neither or both is a bug of the sending service, answered as one.
func TestPutServiceEventInternalTakesOneDetail(t *testing.T) {
	run(t, func(h *harness) {
		h.patternRule("alarms", `{"source": ["aws.cloudwatch"]}`)
		h.target("alarms", eventbridgeapi.Target{Id: "q", Arn: queueARN})
		detail := `{"alarmName":"cpu"}`
		for _, in := range []eventbridgeapi.PutServiceEventInternalInput{{Detail: &detail}, {SensitiveDetail: &detail}} {
			in.Source, in.DetailType = "aws.cloudwatch", "CloudWatch Alarm State Change"
			h.putServiceEvent(&in)
			got := h.sink.take()
			if len(got) != 1 {
				t.Fatalf("delivered %d events, want one", len(got))
			}
			if e := decode(t, got[0]); string(e.Detail) != detail {
				t.Errorf("detail = %s, want %s", e.Detail, detail)
			}
		}
		for _, in := range []eventbridgeapi.PutServiceEventInternalInput{{}, {Detail: &detail, SensitiveDetail: &detail}} {
			in.Source, in.DetailType = "aws.cloudwatch", "CloudWatch Alarm State Change"
			_, err := kernel.Invoke(h.Context(), h.Kernel, h.Call(eventbridgeapi.OpPutEvents.Descriptor()), eventbridgeapi.OpPutServiceEventInternal,
				kernel.Target{Scope: h.Scope, As: kernel.AsPlatform{Name: "cloudwatch.amazonaws.com"}, Via: ref.CloudWatchAlarm}, &in)
			if err == nil || !strings.Contains(err.Message, "exactly one of Detail and SensitiveDetail") {
				t.Errorf("PutServiceEventInternal with Detail %t and SensitiveDetail %t = %v, want it refused", in.Detail != nil, in.SensitiveDetail != nil, err)
			}
			if got := h.sink.take(); len(got) != 0 {
				t.Errorf("delivered %v, want nothing", got)
			}
		}
	})
}

func jsonEqual(a, b any) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}
