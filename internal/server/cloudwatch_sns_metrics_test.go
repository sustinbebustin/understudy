package server_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/server"
)

// failedMetric counts the deliveries of a topic that failed
// (cloudwatch-alarms.md 3.9).
const failedMetric = "NumberOfNotificationsFailed"

// snsStatistics is a GetMetricStatistics of the per-minute Sums of a
// topic's AWS/SNS metric over the hour from the frozen start.
func snsStatistics(t *testing.T, endpoint, topic, metric string) string {
	t.Helper()
	return mustCloudWatch(t, endpoint, url.Values{
		"Action": {"GetMetricStatistics"}, "Namespace": {"AWS/SNS"}, "MetricName": {metric},
		"Dimensions.member.1.Name": {"TopicName"}, "Dimensions.member.1.Value": {topic},
		"StartTime": {"2026-10-09T12:00:00Z"}, "EndTime": {"2026-10-09T13:00:00Z"},
		"Period": {"60"}, "Statistics.member.1": {"Sum"}, "Unit": {"Count"},
	})
}

// wantFailures checks the per-minute Sums of the topic's
// NumberOfNotificationsFailed.
func wantFailures(t *testing.T, endpoint, topic string, want ...string) {
	t.Helper()
	body := snsStatistics(t, endpoint, topic, failedMetric)
	sums := regexp.MustCompile("<Sum>([^<]*)</Sum>").FindAllStringSubmatch(body, -1)
	got := make([]string, len(sums))
	for i, m := range sums {
		got[i] = m[1]
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s of %s = %q, want %q: %s", failedMetric, topic, got, want, body)
	}
}

// topicTo creates a topic with an SQS subscription to the default
// account's queue of the given attributes, and returns its ARN.
func topicTo(t *testing.T, endpoint, topic, queue string, attributes map[string]string) string {
	t.Helper()
	arn := element(t, mustSNS(t, endpoint, url.Values{"Action": {"CreateTopic"}, "Name": {topic}}), "TopicArn")
	form := url.Values{"Action": {"Subscribe"}, "TopicArn": {arn}, "Protocol": {"sqs"}, "Endpoint": {"arn:aws:sqs:us-east-1:000000000000:" + queue}}
	for name, value := range attributes {
		form.Set("Attributes.entry.1.key", name)
		form.Set("Attributes.entry.1.value", value)
	}
	mustSNS(t, endpoint, form)
	return arn
}

func publish(t *testing.T, endpoint, topicARN string) {
	t.Helper()
	mustSNS(t, endpoint, url.Values{"Action": {"Publish"}, "TopicArn": {topicARN}, "Message": {"hello"}})
}

// A delivery the queue's policy refuses counts 1 under the topic's name,
// whether it is discarded or lands in the subscription's dead-letter queue
// (IAM-ENF-18: Sum 1, Count, TopicName).
func TestRefusedNotificationCountsAsFailed(t *testing.T) {
	for _, c := range []struct {
		name       string
		attributes map[string]string
		dead       int
	}{
		{name: "discarded"},
		{name: "dead-lettered", attributes: map[string]string{"RedrivePolicy": `{"deadLetterTargetArn":"arn:aws:sqs:us-east-1:000000000000:failed"}`}, dead: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			client, endpoint, _ := enforced(t, server.IAMEnforceEnforce)
			mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"closed"}`)
			mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"failed"}`)
			setQueuePolicy(t, endpoint, "failed", accountPolicy("sns.amazonaws.com", "failed", "000000000000"))
			publish(t, endpoint, topicTo(t, endpoint, "orders", "closed", c.attributes))
			if dead := queueBodies(t, client, endpoint, "failed"); len(dead) != c.dead {
				t.Fatalf("dead letters = %q, want %d", dead, c.dead)
			}
			wantFailures(t, endpoint, "orders", "1")
		})
	}
}

// Every attempt at an HTTP endpoint that answers 503 counts, in the minute
// it was made: the default policy's four, 20 seconds apart, are three in
// the first minute and one in the next (SNSH-05; sns-http-delivery.md 6.3,
// 6.6).
func TestFailingHTTPEndpointCountsEveryAttempt(t *testing.T) {
	var notifications atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Sns-Message-Type") == "Notification" {
			notifications.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)
	c, endpoint := adminServer(t, server.Config{SNSHTTPDelivery: server.SNSHTTPDelivery{Allow: allowing(t, strings.TrimPrefix(srv.URL, "http://"))}})
	topic := element(t, mustSNS(t, endpoint, url.Values{"Action": {"CreateTopic"}, "Name": {"hooks"}}), "TopicArn")
	sub := element(t, mustSNS(t, endpoint, url.Values{
		"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"http"}, "Endpoint": {srv.URL + "/hook"}, "ReturnSubscriptionArn": {"true"},
	}), "SubscriptionArn")
	token, err := c.SubscriptionToken(t.Context(), sub)
	if err != nil {
		t.Fatal(err)
	}
	mustSNS(t, endpoint, url.Values{"Action": {"ConfirmSubscription"}, "TopicArn": {topic}, "Token": {token.Token}})
	publish(t, endpoint, topic)
	for range 6 {
		settleServer(t, c)
		advance(t, c, 20*time.Second)
	}
	if n := notifications.Load(); n != 4 {
		t.Errorf("the endpoint got %d attempts, want 1 + numRetries 3", n)
	}
	wantFailures(t, endpoint, "hooks", "3", "1")
}

// A delivery to a function that does not exist counts once.
func TestMissingFunctionCountsOnce(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	topic := element(t, mustSNS(t, endpoint, url.Values{"Action": {"CreateTopic"}, "Name": {"orders"}}), "TopicArn")
	mustSNS(t, endpoint, url.Values{
		"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"lambda"}, "Endpoint": {"arn:aws:lambda:us-east-1:000000000000:function:gone"},
	})
	publish(t, endpoint, topic)
	settleServer(t, c)
	advance(t, c, 10*time.Minute)
	wantFailures(t, endpoint, "orders", "1")
}

// An alarm on the metric fires at the evaluation after a failed delivery
// and recovers once the failure has left its evaluation range, which holds
// six one-minute periods for one evaluation period: the point of 12:01 is
// last read at 12:07 (cloudwatch-alarms.md 3.4, CWA-01).
func TestFailedNotificationAlarmFiresAndRecovers(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	topic := topicTo(t, endpoint, "orders", "gone", nil)
	mustCloudWatch(t, endpoint, url.Values{
		"Action": {"PutMetricAlarm"}, "AlarmName": {"orders-failed"}, "Namespace": {"AWS/SNS"}, "MetricName": {failedMetric},
		"Dimensions.member.1.Name": {"TopicName"}, "Dimensions.member.1.Value": {"orders"},
		"Statistic": {"Sum"}, "Period": {"60"}, "EvaluationPeriods": {"1"}, "Threshold": {"1"},
		"ComparisonOperator": {"GreaterThanOrEqualToThreshold"}, "TreatMissingData": {"notBreaching"},
	})
	advance(t, c, time.Minute)
	wantAlarm(t, endpoint, "orders-failed", "OK", "12:01:00")
	publish(t, endpoint, topic)
	settleServer(t, c)
	advance(t, c, time.Minute)
	wantAlarm(t, endpoint, "orders-failed", "ALARM", "12:02:00")
	advance(t, c, 10*time.Minute)
	wantAlarm(t, endpoint, "orders-failed", "OK", "12:08:00")
}

// The failed delivery of an alarm's own notification counts for the
// alarm's topic like any other.
func TestAlarmNotificationThatFailsCounts(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	alarm := queueAlarm("work", visibleMetric, 1)
	alarm.Set("AlarmActions.member.1", topicTo(t, endpoint, "alerts", "gone", nil))
	mustCloudWatch(t, endpoint, alarm)
	mustCloudWatch(t, endpoint, url.Values{"Action": {"SetAlarmState"}, "AlarmName": {"work"}, "StateValue": {"ALARM"}, "StateReason": {"test"}})
	settleServer(t, c)
	wantFailures(t, endpoint, "alerts", "1")
}

// A delivered message and one a filter policy leaves out store nothing. That
// is understudy's choice: whether AWS reports a 0 for a topic with no
// failure is UNVERIFIED (cloudwatch-alarms.md 3.9).
func TestDeliveredAndFilteredNotificationsStoreNothing(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"inbox"}`)
	publish(t, endpoint, topicTo(t, endpoint, "delivered", "inbox", nil))
	publish(t, endpoint, topicTo(t, endpoint, "filtered", "gone", map[string]string{"FilterPolicy": `{"kind":["order"]}`}))
	if bodies := queueBodies(t, c, endpoint, "inbox"); len(bodies) != 1 {
		t.Fatalf("inbox = %q, want the one message", bodies)
	}
	wantFailures(t, endpoint, "delivered")
	wantFailures(t, endpoint, "filtered")
	if body := mustCloudWatch(t, endpoint, url.Values{"Action": {"ListMetrics"}}); strings.Contains(body, "<Namespace>") {
		t.Errorf("ListMetrics lists a metric with no failed delivery: %s", body)
	}
}

// Failures count for a topic no alarm names, in the topic's account and
// Region rather than its endpoint's; a snapshot carries them and a reset
// clears them; and SNS's other metrics have no data.
func TestFailedNotificationsOfAnUnwatchedTopic(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	arn := element(t, mustSNS(t, endpoint, url.Values{"Action": {"CreateTopic"}, "Name": {"orders"}}), "TopicArn")
	mustSNS(t, endpoint, url.Values{"Action": {"Subscribe"}, "TopicArn": {arn}, "Protocol": {"sqs"}, "Endpoint": {"arn:aws:sqs:us-west-2:000000000000:gone"}})
	publish(t, endpoint, arn)
	publish(t, endpoint, arn)
	settleServer(t, c)

	data := mustCloudWatch(t, endpoint, url.Values{
		"Action": {"GetMetricData"}, "StartTime": {"2026-10-09T12:00:00Z"}, "EndTime": {"2026-10-09T13:00:00Z"},
		"MetricDataQueries.member.1.Id":                                          {"failed"},
		"MetricDataQueries.member.1.MetricStat.Metric.Namespace":                 {"AWS/SNS"},
		"MetricDataQueries.member.1.MetricStat.Metric.MetricName":                {failedMetric},
		"MetricDataQueries.member.1.MetricStat.Metric.Dimensions.member.1.Name":  {"TopicName"},
		"MetricDataQueries.member.1.MetricStat.Metric.Dimensions.member.1.Value": {"orders"},
		"MetricDataQueries.member.1.MetricStat.Period":                           {"60"},
		"MetricDataQueries.member.1.MetricStat.Stat":                             {"Sum"},
	})
	if !strings.Contains(data, "<Values><member>2</member></Values>") {
		t.Errorf("GetMetricData = %s, want one value of 2", data)
	}
	list := func() string {
		t.Helper()
		return mustCloudWatch(t, endpoint, url.Values{"Action": {"ListMetrics"}, "Namespace": {"AWS/SNS"}})
	}
	if body := list(); strings.Count(body, "<MetricName>") != 1 || element(t, body, "MetricName") != failedMetric || element(t, body, "Value") != "orders" {
		t.Errorf("ListMetrics = %s, want %s of orders alone", body, failedMetric)
	}
	for _, metric := range []string{"NumberOfMessagesPublished", "NumberOfNotificationsDelivered", "NumberOfNotificationsRedrivenToDlq"} {
		if body := snsStatistics(t, endpoint, "orders", metric); strings.Contains(body, "<Sum>") {
			t.Errorf("%s has data: %s", metric, body)
		}
	}

	var archive bytes.Buffer
	if _, err := c.SaveSnapshot(t.Context(), &archive, admin.SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reset(t.Context(), admin.ResetRequest{}); err != nil {
		t.Fatal(err)
	}
	if body := list(); strings.Contains(body, failedMetric) {
		t.Errorf("the series outlived a reset: %s", body)
	}
	if _, err := c.LoadSnapshot(t.Context(), &archive); err != nil {
		t.Fatal(err)
	}
	wantFailures(t, endpoint, "orders", "2")
}
