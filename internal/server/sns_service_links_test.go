package server_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/server"
)

// servicePublisher makes one AWS service publish to a topic with no client
// call behind the publish.
type servicePublisher struct {
	name string
	// published is a part of the Message the service publishes.
	published string
	publish   func(t *testing.T, c *admin.Client, endpoint, topic string)
}

// eventsCall sends one EventBridge request as the default account's root.
func eventsCall(t *testing.T, endpoint, operation, body string) {
	t.Helper()
	if w := jsonCall(t, dummy, endpoint, "events", "1.1", "AWSEvents."+operation, body); w.status != http.StatusOK {
		t.Fatalf("%s = %d %s", operation, w.status, w.body)
	}
}

// publishFromEventBridge matches one event against a rule whose target is
// the topic.
func publishFromEventBridge(t *testing.T, _ *admin.Client, endpoint, topic string) {
	t.Helper()
	eventsCall(t, endpoint, "PutRule", `{"Name":"links","EventPattern":"{\"source\":[\"app\"]}"}`)
	eventsCall(t, endpoint, "PutTargets", `{"Rule":"links","Targets":[{"Id":"t","Arn":"`+topic+`"}]}`)
	eventsCall(t, endpoint, "PutEvents", `{"Entries":[{"Source":"app","DetailType":"tick","Detail":"{}"}]}`)
}

// publishFromS3 puts an object in a bucket that notifies the topic, which
// also gets the s3:TestEvent of the configuration.
func publishFromS3(t *testing.T, _ *admin.Client, endpoint, topic string) {
	t.Helper()
	for _, r := range []struct{ target, body string }{
		{"/links", ""}, {"/links?notification", topicNotification(topic)}, {"/links/a.txt", "abc"},
	} {
		if w := s3Call(t, dummy, http.MethodPut, endpoint+r.target, r.body); w.status != http.StatusOK {
			t.Fatalf("PUT %s = %d %s", r.target, w.status, w.body)
		}
	}
}

// publishFromAnAlarm sets an alarm whose action is the topic to ALARM.
func publishFromAnAlarm(t *testing.T, _ *admin.Client, endpoint, topic string) {
	t.Helper()
	for _, form := range []url.Values{
		{
			"Action": {"PutMetricAlarm"}, "AlarmName": {"cpu"}, "Namespace": {"App"}, "MetricName": {"Load"},
			"Statistic": {"Sum"}, "Period": {"60"}, "EvaluationPeriods": {"1"}, "Threshold": {"10"},
			"ComparisonOperator": {"GreaterThanThreshold"}, "TreatMissingData": {"ignore"}, "AlarmActions.member.1": {topic},
		},
		{"Action": {"SetAlarmState"}, "AlarmName": {"cpu"}, "StateValue": {"ALARM"}, "StateReason": {"test"}},
	} {
		form.Set("Version", "2010-08-01")
		if w := queryCall(t, dummy, endpoint, "monitoring", form); w.status != http.StatusOK {
			t.Fatalf("%s = %d %s", form.Get("Action"), w.status, w.body)
		}
	}
}

// publishFromScheduler advances the clock past one invocation of a schedule
// whose target is the topic.
func publishFromScheduler(t *testing.T, c *admin.Client, endpoint, topic string) {
	t.Helper()
	schRoleTrusting(t, endpoint, schTrust)
	start := strconv.FormatInt(frozenAt.Add(30*time.Minute).Unix(), 10)
	body := `{"ScheduleExpression":"rate(1 hour)","StartDate":` + start + `,"FlexibleTimeWindow":{"Mode":"OFF"},` +
		`"Target":{"Arn":"` + topic + `","RoleArn":"` + schRole + `","Input":"from the schedule"}}`
	if w := schCall(t, dummy, endpoint, http.MethodPost, "/schedules/links", body); w.status != http.StatusOK {
		t.Fatalf("CreateSchedule = %d %s", w.status, w.body)
	}
	schAdvance(t, c)
}

// linksTopic creates a topic that notifies the queue inbox and rcv, whose
// subscription it confirms with client.
func linksTopic(t *testing.T, c *admin.Client, endpoint string, rcv *receiver, client *http.Client) (topic string) {
	t.Helper()
	topic = element(t, mustSNS(t, endpoint, url.Values{"Action": {"CreateTopic"}, "Name": {"links"}}), "TopicArn")
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"inbox"}`)
	for protocol, target := range map[string]string{"sqs": "arn:aws:sqs:us-east-1:000000000000:inbox", "http": rcv.srv.URL + "/hook"} {
		mustSNS(t, endpoint, url.Values{"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {protocol}, "Endpoint": {target}})
	}
	settleServer(t, c)
	cs := rcv.ofType("SubscriptionConfirmation")
	if len(cs) != 1 {
		t.Fatalf("SubscriptionConfirmations = %d, want 1", len(cs))
	}
	if status, body := getWith(t, client, decodeMessage(t, cs[0]).SubscribeURL); status != http.StatusOK {
		t.Fatalf("SubscribeURL = %d %s, want 200", status, body)
	}
	return topic
}

// wantLinks checks that n's links are under base, that its SigningCertURL
// serves the certificate and that its UnsubscribeURL answers unsubscribed.
func wantLinks(t *testing.T, client *http.Client, what string, n snsMessage, base string, unsubscribed int) {
	t.Helper()
	for name, link := range map[string]string{"SigningCertURL": n.SigningCertURL, "UnsubscribeURL": n.UnsubscribeURL} {
		if !strings.HasPrefix(link, base+"/_understudy/sns/") {
			t.Fatalf("%s: %s = %q, want it on %s", what, name, link, base)
		}
	}
	if status, body := getWith(t, client, n.SigningCertURL); status != http.StatusOK || !strings.HasPrefix(body, "-----BEGIN CERTIFICATE-----") {
		t.Errorf("%s: GET %s = %d %.40q, want the PEM certificate", what, n.SigningCertURL, status, body)
	}
	if status, body := getWith(t, client, n.UnsubscribeURL); status != unsubscribed {
		t.Errorf("%s: GET %s = %d %s, want %d", what, n.UnsubscribeURL, status, body, unsubscribed)
	}
}

// notificationsIn are the envelopes the queue inbox holds.
func notificationsIn(t *testing.T, c *admin.Client, endpoint string) []snsMessage {
	t.Helper()
	bodies := queueBodies(t, c, endpoint, "inbox")
	out := make([]snsMessage, len(bodies))
	for i, b := range bodies {
		if err := json.Unmarshal([]byte(b), &out[i]); err != nil {
			t.Fatalf("envelope %s: %v", b, err)
		}
	}
	return out
}

// A notification another service publishes carries absolute links that work,
// as one a client publishes does. AWS recorded them absolute for a Lambda
// destination and dead letter (testdata/parity/sqs/LDL-05/02-receive.json,
// 04-sns-dlq.json), an alarm (testdata/parity/sqs/CWA-12/receive-1.json) and
// a schedule (testdata/parity/sqs/SCH/07-recv-sns-1.json); that they are
// understudy's own, at the address the main listener serves, is
// sns-http-delivery.md 8.3.3. The SQS subscription's link answers 403, since
// the queue's owner made it (2.4).
func TestSNSLinksOfServicePublishes(t *testing.T) {
	for _, p := range []servicePublisher{
		{"S3", `"eventName":"ObjectCreated:Put"`, publishFromS3},
		{"EventBridge", `"detail-type":"tick"`, publishFromEventBridge},
		{"CloudWatch alarm", `"NewStateValue":"ALARM"`, publishFromAnAlarm},
		{"Scheduler", "from the schedule", publishFromScheduler},
	} {
		t.Run(p.name, func(t *testing.T) {
			rcv := newReceiver(t, false)
			c, endpoint := adminServer(t, server.Config{SNSHTTPDelivery: server.SNSHTTPDelivery{Allow: allowing(t, rcv.hostPort(t))}})
			topic := linksTopic(t, c, endpoint, rcv, http.DefaultClient)
			p.publish(t, c, endpoint, topic)

			queued := notificationsIn(t, c, endpoint)
			posted := rcv.ofType("Notification")
			if len(queued) == 0 || len(posted) != len(queued) {
				t.Fatalf("the queue got %d notifications and the receiver %d, want as many and at least one", len(queued), len(posted))
			}
			found := false
			for _, n := range queued {
				found = found || strings.Contains(n.Message, p.published)
				wantLinks(t, http.DefaultClient, "SQS envelope", n, endpoint, http.StatusForbidden)
			}
			if !found {
				t.Errorf("queue holds %+v, want one whose Message holds %s", queued, p.published)
			}
			for _, post := range posted {
				wantLinks(t, http.DefaultClient, "HTTP notification", decodeMessage(t, post), endpoint, http.StatusOK)
			}
		})
	}
}

// While the TLS listener serves, a service's publish links an HTTP
// notification to it, as a client's does, and an SQS envelope to the main
// listener (sns-http-delivery.md 8.3.3).
func TestSNSLinksOfServicePublishesWithATLSListener(t *testing.T) {
	rcv := newReceiver(t, false)
	c, endpoint, tlsEndpoint := snsHTTPServer(t, server.SNSHTTPDelivery{Allow: allowing(t, rcv.hostPort(t))})
	client := trustingClient(t, tlsEndpoint)
	topic := linksTopic(t, c, endpoint, rcv, client)
	publishFromEventBridge(t, c, endpoint, topic)

	queued := notificationsIn(t, c, endpoint)
	posted := rcv.ofType("Notification")
	if len(queued) != 1 || len(posted) != 1 {
		t.Fatalf("the queue got %d notifications and the receiver %d, want one each", len(queued), len(posted))
	}
	wantLinks(t, client, "SQS envelope", queued[0], endpoint, http.StatusForbidden)
	tlsBase := "https://localhost" + tlsEndpoint[strings.LastIndex(tlsEndpoint, ":"):]
	wantLinks(t, client, "HTTP notification", decodeMessage(t, posted[0]), tlsBase, http.StatusOK)
}
