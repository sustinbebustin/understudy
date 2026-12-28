package server_test

import (
	"encoding/xml"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/server"
)

// alarmTopic is the topic every alarm test here notifies.
const alarmTopic = "arn:aws:sns:us-east-1:000000000000:alerts"

// otherAccount is the root of an account that does not own the topic.
var otherAccount = signer{key: "111122223333", secret: "test"}

// notifyTopic runs the flow of the alarm recordings under mode
// (cloudwatch-alarms.md 13.1, 13.17): the topic alerts, with its policy
// replaced by policy unless that is "", a queue subscribed to it, an alarm
// of owner's account with the topic as its alarm action, and SetAlarmState
// ALARM. The topic and the queue are the default account's.
func notifyTopic(t *testing.T, mode server.IAMEnforce, owner signer, policy string) (client *admin.Client, endpoint string) {
	t.Helper()
	client, endpoint, _ = enforced(t, mode)
	if topic := element(t, mustSNS(t, endpoint, url.Values{"Action": {"CreateTopic"}, "Name": {"alerts"}}), "TopicArn"); topic != alarmTopic {
		t.Fatalf("CreateTopic = %s, want %s", topic, alarmTopic)
	}
	if policy != "" {
		mustSNS(t, endpoint, url.Values{"Action": {"SetTopicAttributes"}, "TopicArn": {alarmTopic}, "AttributeName": {"Policy"}, "AttributeValue": {policy}})
	}
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"inbox"}`)
	setQueuePolicy(t, endpoint, "inbox", accountPolicy("sns.amazonaws.com", "inbox", "000000000000"))
	mustSNS(t, endpoint, url.Values{
		"Action": {"Subscribe"}, "TopicArn": {alarmTopic}, "Protocol": {"sqs"}, "Endpoint": {"arn:aws:sqs:us-east-1:000000000000:inbox"},
		"Attributes.entry.1.key": {"RawMessageDelivery"}, "Attributes.entry.1.value": {"true"},
	})
	cloudwatch := func(form url.Values) {
		t.Helper()
		form.Set("Version", "2010-08-01")
		if w := queryCall(t, owner, endpoint, "monitoring", form); w.status != http.StatusOK {
			t.Fatalf("%s = %d %s", form.Get("Action"), w.status, w.body)
		}
	}
	cloudwatch(url.Values{
		"Action": {"PutMetricAlarm"}, "AlarmName": {"cpu"}, "Namespace": {"App"}, "MetricName": {"Load"},
		"Statistic": {"Sum"}, "Period": {"60"}, "EvaluationPeriods": {"1"}, "Threshold": {"10"},
		"ComparisonOperator": {"GreaterThanThreshold"}, "TreatMissingData": {"ignore"}, "AlarmActions.member.1": {alarmTopic},
	})
	cloudwatch(url.Values{"Action": {"SetAlarmState"}, "AlarmName": {"cpu"}, "StateValue": {"ALARM"}, "StateReason": {"test"}})
	return client, endpoint
}

// checkAlarmAction checks what the SNS action of owner's alarm left behind:
// the notification in the subscribed queue and the Action item AWS recorded
// for a delivered publish ("Successfully executed action", CWA-16,
// cloudwatch-alarms.md 8.3) when delivered; else one dropped attempt
// (cloudwatch.alarm.actions.denied dropped, cloudwatch-alarms.md 12.4 item
// 4) and the item AWS recorded for a refused one, "Failed to execute
// action" with CloudWatch's authorization text (CWA-23,
// cloudwatch-alarms.md 5.3).
func checkAlarmAction(t *testing.T, client *admin.Client, endpoint string, owner signer, delivered bool) {
	t.Helper()
	bodies := queueBodies(t, client, endpoint, "inbox")
	if got := len(bodies) == 1 && strings.Contains(bodies[0], `"NewStateValue":"ALARM"`); got != delivered {
		t.Errorf("queue holds %q; want the notification delivered = %v", bodies, delivered)
	}
	want := "delivered"
	summary, actionState, failure := "Successfully executed action "+alarmTopic, `"actionState":"Succeeded"`, `"error":null`
	if !delivered {
		want = "dropped"
		summary, actionState = "Failed to execute action "+alarmTopic, `"actionState":"Failed"`
		failure = `"error":"CloudWatch Alarms is not authorized to perform: SNS:Publish on resource:` + alarmTopic + `"`
	}
	if got := outcomesTo(t, client, alarmTopic); len(got) != 1 || got[0] != want {
		t.Errorf("delivery outcomes to the topic = %q, want one %s attempt", got, want)
	}
	actions := alarmHistory(t, owner, endpoint, "cpu", "Action")
	if len(actions) != 1 || actions[0].Summary != summary || !strings.Contains(actions[0].Data, actionState) || !strings.Contains(actions[0].Data, failure) {
		t.Errorf("Action items = %+v; want one %q with %s and %s", actions, summary, actionState, failure)
	}
}

// publishRefusals are the advisories of kind that say
// cloudwatch.amazonaws.com may not publish.
func publishRefusals(t *testing.T, client *admin.Client, kind string) []string {
	t.Helper()
	return slices.DeleteFunc(enforcementAdvisories(t, client, kind), func(text string) bool {
		return !strings.Contains(text, "cloudwatch.amazonaws.com") || !strings.Contains(text, "sns:Publish")
	})
}

// An alarm notification to a topic that still has the policy CreateTopic
// gave it is delivered under every mode, with no advisory that AWS would
// refuse it. AWS delivered through such a topic (CWA-16, CWA-11: the
// fixture of cloudwatch-alarms.md 13.1 is a bare create-topic), whose one
// statement admits only a call carrying AWS:SourceOwner, the owner's
// account (sns R05, iam-enforcement-surfaces.md 7.2), and refused a topic
// whose policy was replaced (CWA-23), so CloudWatch sends the key: switch
// cloudwatch.alarm.sns.source-owner present, inferred, as SNS documents
// CloudWatch among the services that set it (7.2).
func TestAlarmNotificationToATopicWithItsDefaultPolicy(t *testing.T) {
	for _, c := range []struct {
		name string
		mode server.IAMEnforce
	}{
		{"off", server.IAMEnforceOff},
		{"advise", server.IAMEnforceAdvise},
		{"enforce", server.IAMEnforceEnforce},
	} {
		t.Run(c.name, func(t *testing.T) {
			client, endpoint := notifyTopic(t, c.mode, dummy, "")
			attrs := html.UnescapeString(mustSNS(t, endpoint, url.Values{"Action": {"GetTopicAttributes"}, "TopicArn": {alarmTopic}}))
			if !strings.Contains(attrs, `"Principal":{"AWS":"*"}`) || !strings.Contains(attrs, `"Condition":{"StringEquals":{"AWS:SourceOwner":"000000000000"}}`) {
				t.Fatalf("GetTopicAttributes = %s, want the default policy: AWS \"*\" under AWS:SourceOwner alone", attrs)
			}
			checkAlarmAction(t, client, endpoint, dummy, true)
			for _, kind := range []string{"access-would-deny", "access-denied", "policy-would-deny"} {
				if got := publishRefusals(t, client, kind); len(got) != 0 {
					t.Errorf("%s advisories = %q, want none: AWS delivers", kind, got)
				}
			}
			if got := wiredSwitch(t, client, "cloudwatch.alarm.sns.source-owner"); got != "present" {
				t.Errorf("cloudwatch.alarm.sns.source-owner = %q, want present", got)
			}
		})
	}
}

// The aws:SourceOwner an alarm notification carries is the alarm's account,
// "the 12-digit AWS account ID on whose behalf the service is publishing
// data" (iam-enforcement-surfaces.md 7.2, aws-doc): the default statement
// written for another owner does not admit it, in any mode. Inferred, as
// the switch is; no recording has such a topic.
func TestAlarmNotificationToATopicOwnedForAnotherAccount(t *testing.T) {
	policy := `{"Version":"2008-10-17","Id":"__default_policy_ID","Statement":[{"Sid":"__default_statement_ID","Effect":"Allow","Principal":{"AWS":"*"},` +
		`"Action":"SNS:Publish","Resource":"` + alarmTopic + `","Condition":{"StringEquals":{"AWS:SourceOwner":"111122223333"}}}]}`
	refusedInEveryMode(t, dummy, policy)
}

// It is the alarm's account and not the topic's: a topic that still has its
// default policy, which admits its own account's alarms, does not admit an
// alarm of another account, in any mode. Inferred, as the switch is
// (iam-enforcement-surfaces.md 7.2); no recording has an alarm and its
// topic in two accounts.
func TestAnotherAccountsAlarmNotificationToATopicWithItsDefaultPolicy(t *testing.T) {
	refusedInEveryMode(t, otherAccount, "")
}

// An alarm notification to a topic whose policy grants only the account
// root, so cloudwatch.amazonaws.com has no SNS:Publish (CWA-23's topic,
// cloudwatch-alarms.md 13.24), is refused as refusedInEveryMode says.
func TestAlarmNotificationToATopicThatRefusesCloudWatch(t *testing.T) {
	rootOnly := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},` +
		`"Action":"SNS:Publish","Resource":"` + alarmTopic + `"}]}`
	refusedInEveryMode(t, dummy, rootOnly)
}

// refusedInEveryMode checks what each mode does with the notification of
// owner's alarm to a topic whose policy, the default one when policy is "",
// does not admit it: delivered under off with a policy-would-deny advisory
// naming the principal; delivered under advise with an access-would-deny
// one; and dropped after its one attempt under enforce
// (cloudwatch.alarm.actions.denied dropped, cloudwatch-alarms.md 12.4 item
// 4). The alarm's history then lists the Action item AWS recorded for it:
// "Failed to execute action" with CloudWatch's authorization text under
// enforce (CWA-23, cloudwatch-alarms.md 5.3), a success otherwise.
func refusedInEveryMode(t *testing.T, owner signer, policy string) {
	t.Helper()
	for _, c := range []struct {
		name      string
		mode      server.IAMEnforce
		delivered bool
		advisory  string
	}{
		{"off", server.IAMEnforceOff, true, "policy-would-deny"},
		{"advise", server.IAMEnforceAdvise, true, "access-would-deny"},
		{"enforce", server.IAMEnforceEnforce, false, "access-denied"},
	} {
		t.Run(c.name, func(t *testing.T) {
			client, endpoint := notifyTopic(t, c.mode, owner, policy)
			checkAlarmAction(t, client, endpoint, owner, c.delivered)
			checkPublishRefusal(t, client, c.advisory)
		})
	}
}

// checkPublishRefusal checks that the advisories saying
// cloudwatch.amazonaws.com may not publish are of kind want and of no other
// kind.
func checkPublishRefusal(t *testing.T, client *admin.Client, want string) {
	t.Helper()
	for _, kind := range []string{"policy-would-deny", "access-would-deny", "access-denied"} {
		if got := publishRefusals(t, client, kind); (len(got) != 0) != (kind == want) {
			t.Errorf("%s advisories naming cloudwatch.amazonaws.com and sns:Publish = %q; want any = %v", kind, got, kind == want)
		}
	}
}

// historyItem is one item of a DescribeAlarmHistory answer.
type historyItem struct {
	Summary string `xml:"HistorySummary"`
	Data    string `xml:"HistoryData"`
}

// alarmHistory is the history items of type typ of owner's alarm, over
// Query.
func alarmHistory(t *testing.T, owner signer, endpoint, alarm, typ string) []historyItem {
	t.Helper()
	w := queryCall(t, owner, endpoint, "monitoring", url.Values{
		"Action": {"DescribeAlarmHistory"}, "Version": {"2010-08-01"}, "AlarmName": {alarm}, "HistoryItemType": {typ},
	})
	if w.status != http.StatusOK {
		t.Fatalf("DescribeAlarmHistory = %d %s", w.status, w.body)
	}
	var out struct {
		Items []historyItem `xml:"DescribeAlarmHistoryResult>AlarmHistoryItems>member"`
	}
	if err := xml.Unmarshal([]byte(w.body), &out); err != nil {
		t.Fatalf("DescribeAlarmHistory = %s: %v", w.body, err)
	}
	return out.Items
}
