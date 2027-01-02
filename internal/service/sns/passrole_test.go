package sns_test

import (
	"slices"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/snsapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
)

const (
	feedbackRole = "arn:aws:iam::000000000000:role/feedback"
	firehoseRole = "arn:aws:iam::000000000000:role/firehose"
)

// CreateTopic and SetTopicAttributes ask at step 8 for iam:PassRole on
// each delivery-status role they pass, and Subscribe and
// SetSubscriptionAttributes on the SubscriptionRoleArn role, with
// iam:PassedToService sns.amazonaws.com, the value the Service
// Authorization Reference fixes for the four (iam-enforcement-surfaces.md
// 10.2); a call that passes no role asks for none (10.4).
func TestRolePassingCallsAskPassRoleOnThePassedRole(t *testing.T) {
	g := &kerneltest.PassGate{}
	runWith(t, harnessOptions{authorizer: g}, func(h *harness) {
		topic := h.topic("plain", map[string]string{"DisplayName": "x"})
		sub := h.subscribe(topic, "sqs", queueARN, nil)
		must(h, snsapi.OpSetTopicAttributes, &snsapi.SetTopicAttributesInput{TopicArn: topic, AttributeName: "DisplayName", AttributeValue: new("y")})
		must(h, snsapi.OpSetSubscriptionAttributes, &snsapi.SetSubscriptionAttributesInput{SubscriptionArn: sub, AttributeName: "RawMessageDelivery", AttributeValue: new("true")})
		if got := g.Take(); len(got) != 0 {
			t.Errorf("calls that pass no role asked for %v, want no iam:PassRole", got)
		}

		passes := func(what string, want ...string) {
			t.Helper()
			for i := range want {
				want[i] += " to sns.amazonaws.com"
			}
			if got := g.Take(); !slices.Equal(got, want) {
				t.Errorf("%s asked for %v, want %v", what, got, want)
			}
		}
		// Two attributes naming one role pass it once; the roles are asked
		// about in attribute-name order.
		h.topic("roled", map[string]string{
			"SQSSuccessFeedbackRoleArn": firehoseRole, "LambdaFailureFeedbackRoleArn": feedbackRole, "LambdaSuccessFeedbackRoleArn": feedbackRole,
		})
		passes("CreateTopic with delivery-status roles", feedbackRole, firehoseRole)
		must(h, snsapi.OpSetTopicAttributes, &snsapi.SetTopicAttributesInput{TopicArn: topic, AttributeName: "HTTPFailureFeedbackRoleArn", AttributeValue: new(feedbackRole)})
		passes("SetTopicAttributes with a delivery-status role", feedbackRole)
		h.subscribe(topic, "sqs", "arn:aws:sqs:us-east-1:000000000000:other", map[string]string{"SubscriptionRoleArn": firehoseRole})
		passes("Subscribe with a SubscriptionRoleArn", firehoseRole)
		must(h, snsapi.OpSetSubscriptionAttributes, &snsapi.SetSubscriptionAttributesInput{SubscriptionArn: sub, AttributeName: "SubscriptionRoleArn", AttributeValue: new(firehoseRole)})
		passes("SetSubscriptionAttributes with a SubscriptionRoleArn", firehoseRole)
	})
}

// A caller denied iam:PassRole is refused with SNS's denial identity,
// AuthorizationError at 403 (iam-enforcement-surfaces.md 12.3), and the
// role is not stored. That SNS answers a refused pass with it is inferred
// (switch sns.passrole.denied, 12.8).
func TestPassRoleDenialStoresNoRole(t *testing.T) {
	g := &kerneltest.PassGate{}
	runWith(t, harnessOptions{authorizer: g}, func(h *harness) {
		topic := h.topic("plain", nil)
		sub := h.subscribe(topic, "sqs", queueARN, nil)
		g.Deny = []string{"iam:PassRole"}
		wantDenied := func(what string, err *awserr.Error) {
			t.Helper()
			if err == nil || err.ID.Status != 403 || err.ID.QueryCode != "AuthorizationError" {
				t.Errorf("%s with a role the caller may not pass = %+v, want AuthorizationError at 403", what, err)
			}
		}
		_, err := call(h, snsapi.OpCreateTopic, &snsapi.CreateTopicInput{Name: "roled", Attributes: map[string]string{"LambdaFailureFeedbackRoleArn": feedbackRole}})
		wantDenied("CreateTopic", err)
		_, err = call(h, snsapi.OpSetTopicAttributes, &snsapi.SetTopicAttributesInput{TopicArn: topic, AttributeName: "SQSSuccessFeedbackRoleArn", AttributeValue: new(feedbackRole)})
		wantDenied("SetTopicAttributes", err)
		_, err = call(h, snsapi.OpSubscribe, &snsapi.SubscribeInput{
			TopicArn: topic, Protocol: "sqs", Endpoint: new("arn:aws:sqs:us-east-1:000000000000:other"), Attributes: map[string]string{"SubscriptionRoleArn": firehoseRole},
		})
		wantDenied("Subscribe", err)
		_, err = call(h, snsapi.OpSetSubscriptionAttributes, &snsapi.SetSubscriptionAttributesInput{SubscriptionArn: sub, AttributeName: "SubscriptionRoleArn", AttributeValue: new(firehoseRole)})
		wantDenied("SetSubscriptionAttributes", err)

		topics := must(h, snsapi.OpListTopics, &snsapi.ListTopicsInput{}).Topics
		if len(topics) != 1 {
			t.Errorf("topics after the refused CreateTopic = %+v, want only %s", topics, topic)
		}
		if got := must(h, snsapi.OpGetTopicAttributes, &snsapi.GetTopicAttributesInput{TopicArn: topic}).Attributes["SQSSuccessFeedbackRoleArn"]; got != "" {
			t.Errorf("SQSSuccessFeedbackRoleArn after the refused SetTopicAttributes = %q, want it unset", got)
		}
		if subs := must(h, snsapi.OpListSubscriptionsByTopic, &snsapi.ListSubscriptionsByTopicInput{TopicArn: topic}).Subscriptions; len(subs) != 1 {
			t.Errorf("subscriptions after the refused Subscribe = %+v, want only %s", subs, sub)
		}
		if got := h.subscriptionAttributes(sub)["SubscriptionRoleArn"]; got != "" {
			t.Errorf("SubscriptionRoleArn after the refused SetSubscriptionAttributes = %q, want it unset", got)
		}
	})
}
