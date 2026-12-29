package server_test

import (
	"bytes"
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

// The AWS/SQS metrics an alarm evaluation samples (cloudwatch-alarms.md
// 3.9).
const (
	ageMetric        = "ApproximateAgeOfOldestMessage"
	visibleMetric    = "ApproximateNumberOfMessagesVisible"
	notVisibleMetric = "ApproximateNumberOfMessagesNotVisible"
	delayedMetric    = "ApproximateNumberOfMessagesDelayed"
)

// mustCloudWatch sends a CloudWatch request over Query that must succeed
// and returns its body.
func mustCloudWatch(t *testing.T, endpoint string, form url.Values) string {
	t.Helper()
	form.Set("Version", "2010-08-01")
	w := queryCall(t, dummy, endpoint, "monitoring", form)
	if w.status != http.StatusOK {
		t.Fatalf("%s = %d %s", form.Get("Action"), w.status, w.body)
	}
	return w.body
}

// queueAlarm is a PutMetricAlarm of an alarm named after queue on its
// metric being above 0 for periods one-minute periods, missing data not
// breaching.
func queueAlarm(queue, metric string, periods int) url.Values {
	return url.Values{
		"Action": {"PutMetricAlarm"}, "AlarmName": {queue}, "Namespace": {"AWS/SQS"}, "MetricName": {metric},
		"Dimensions.member.1.Name": {"QueueName"}, "Dimensions.member.1.Value": {queue},
		"Statistic": {"Maximum"}, "Period": {"60"}, "EvaluationPeriods": {strconv.Itoa(periods)}, "Threshold": {"0"},
		"ComparisonOperator": {"GreaterThanThreshold"}, "TreatMissingData": {"notBreaching"},
	}
}

// wantAlarm checks an alarm's state and the time of day it was entered.
func wantAlarm(t *testing.T, endpoint, alarm, state, at string) {
	t.Helper()
	body := mustCloudWatch(t, endpoint, url.Values{"Action": {"DescribeAlarms"}, "AlarmNames.member.1": {alarm}})
	got, since := element(t, body, "StateValue"), element(t, body, "StateTransitionedTimestamp")
	if want := "2026-10-09T" + at + "Z"; got != state || since != want {
		t.Errorf("alarm %s = %s since %s, want %s since %s", alarm, got, since, state, want)
	}
}

// advance moves the server's clock by d and settles it.
func advance(t *testing.T, c *admin.Client, d time.Duration) {
	t.Helper()
	if _, err := c.ChangeClock(t.Context(), admin.Advance{By: d}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Settle(t.Context(), 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

// receive receives one message of queueURL for visibility seconds and
// returns its receipt handle, "" when the queue has none to give.
func receive(t *testing.T, endpoint, queueURL string, visibility int) string {
	t.Helper()
	var out struct {
		Messages []struct{ ReceiptHandle string }
	}
	body := mustSQS(t, endpoint, "ReceiveMessage", `{"QueueUrl":"`+queueURL+`","VisibilityTimeout":`+strconv.Itoa(visibility)+`}`)
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) == 0 {
		return ""
	}
	return out.Messages[0].ReceiptHandle
}

// An alarm on a queue's depth goes to ALARM with a message in the queue
// and back to OK once it is deleted.
func TestQueueDepthAlarmFollowsTheQueue(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"orders-dlq"}`)
	mustCloudWatch(t, endpoint, queueAlarm("orders-dlq", visibleMetric, 1))
	queueURL := endpoint + "/000000000000/orders-dlq"
	mustSQS(t, endpoint, "SendMessage", `{"QueueUrl":"`+queueURL+`","MessageBody":"stuck"}`)
	advance(t, c, 10*time.Minute)
	wantAlarm(t, endpoint, "orders-dlq", "ALARM", "12:01:00")

	mustSQS(t, endpoint, "DeleteMessage", `{"QueueUrl":"`+queueURL+`","ReceiptHandle":"`+receive(t, endpoint, queueURL, 30)+`"}`)
	advance(t, c, 5*time.Minute)
	wantAlarm(t, endpoint, "orders-dlq", "OK", "12:11:00")
}

// Three evaluation periods breach at the third minute of one advance, and
// the state change is stamped then, not at the advance's target.
func TestQueueDepthAlarmFiresDuringAnAdvance(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"orders-dlq"}`)
	mustCloudWatch(t, endpoint, queueAlarm("orders-dlq", visibleMetric, 3))
	mustSQS(t, endpoint, "SendMessage", `{"QueueUrl":"`+endpoint+`/000000000000/orders-dlq","MessageBody":"stuck"}`)
	advance(t, c, 10*time.Minute)
	wantAlarm(t, endpoint, "orders-dlq", "ALARM", "12:03:00")
}

// In-flight and delayed messages move their own metrics: each alarm fires
// while its message is hidden and recovers, within the same advance, at
// the first evaluation after the message becomes visible at 12:01:30.
func TestInFlightAndDelayedAlarmsFollowTheirMessage(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	for _, name := range []string{"in-flight", "delayed"} {
		mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"`+name+`"}`)
	}
	mustCloudWatch(t, endpoint, queueAlarm("in-flight", notVisibleMetric, 1))
	mustCloudWatch(t, endpoint, queueAlarm("delayed", delayedMetric, 1))
	mustSQS(t, endpoint, "SendMessage", `{"QueueUrl":"`+endpoint+`/000000000000/in-flight","MessageBody":"m"}`)
	if receive(t, endpoint, endpoint+"/000000000000/in-flight", 90) == "" {
		t.Fatal("the message was not received")
	}
	mustSQS(t, endpoint, "SendMessage", `{"QueueUrl":"`+endpoint+`/000000000000/delayed","MessageBody":"m","DelaySeconds":90}`)

	advance(t, c, time.Minute)
	wantAlarm(t, endpoint, "in-flight", "ALARM", "12:01:00")
	wantAlarm(t, endpoint, "delayed", "ALARM", "12:01:00")
	advance(t, c, 5*time.Minute)
	wantAlarm(t, endpoint, "in-flight", "OK", "12:02:00")
	wantAlarm(t, endpoint, "delayed", "OK", "12:02:00")
}

// An alarm on the age of a queue's oldest message fires at the first
// evaluation past its threshold, during one advance, and recovers once the
// message is deleted: an empty queue's age is 0, not missing.
func TestOldestMessageAgeAlarmFollowsTheQueue(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"work"}`)
	alarm := queueAlarm("work", ageMetric, 1)
	alarm.Set("Threshold", "300")
	alarm.Set("TreatMissingData", "missing")
	mustCloudWatch(t, endpoint, alarm)
	queueURL := endpoint + "/000000000000/work"
	mustSQS(t, endpoint, "SendMessage", `{"QueueUrl":"`+queueURL+`","MessageBody":"stuck"}`)
	advance(t, c, 5*time.Minute)
	wantAlarm(t, endpoint, "work", "OK", "12:01:00")
	advance(t, c, 5*time.Minute)
	wantAlarm(t, endpoint, "work", "ALARM", "12:06:00")

	mustSQS(t, endpoint, "DeleteMessage", `{"QueueUrl":"`+queueURL+`","ReceiptHandle":"`+receive(t, endpoint, queueURL, 30)+`"}`)
	advance(t, c, 5*time.Minute)
	wantAlarm(t, endpoint, "work", "OK", "12:11:00")
}

// The alarm conformance/terraform/cloudwatch.tf creates: an age of 300
// seconds or more in 3 of 5 minutes. The ages 300, 360 and 420 breach, so
// it fires at the seventh minute.
func TestTerraformQueueBacklogAlarmFires(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"work"}`)
	alarm := queueAlarm("work", ageMetric, 5)
	for name, value := range map[string]string{
		"DatapointsToAlarm": "3", "Threshold": "300", "ComparisonOperator": "GreaterThanOrEqualToThreshold",
		"TreatMissingData": "missing", "Unit": "Seconds",
	} {
		alarm.Set(name, value)
	}
	mustCloudWatch(t, endpoint, alarm)
	mustSQS(t, endpoint, "SendMessage", `{"QueueUrl":"`+endpoint+`/000000000000/work","MessageBody":"stuck"}`)
	advance(t, c, 10*time.Minute)
	wantAlarm(t, endpoint, "work", "ALARM", "12:07:00")
}

// The last link of a failing pipeline: a message its consumer cannot
// process redrives to the dead-letter queue, whose alarm fires and
// notifies its topic.
func TestDeadLetterQueueAlarmNotifiesAfterRedrive(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	topic := element(t, mustSNS(t, endpoint, url.Values{"Action": {"CreateTopic"}, "Name": {"alerts"}}), "TopicArn")
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"inbox"}`)
	setQueuePolicy(t, endpoint, "inbox", accountPolicy("sns.amazonaws.com", "inbox", "000000000000"))
	mustSNS(t, endpoint, url.Values{
		"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {"arn:aws:sqs:us-east-1:000000000000:inbox"},
		"Attributes.entry.1.key": {"RawMessageDelivery"}, "Attributes.entry.1.value": {"true"},
	})
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"orders-dlq"}`)
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"orders","Attributes":{"RedrivePolicy":"{\"deadLetterTargetArn\":\"arn:aws:sqs:us-east-1:000000000000:orders-dlq\",\"maxReceiveCount\":\"1\"}"}}`)
	alarm := queueAlarm("orders-dlq", visibleMetric, 1)
	alarm.Set("AlarmActions.member.1", topic)
	mustCloudWatch(t, endpoint, alarm)

	orders := endpoint + "/000000000000/orders"
	mustSQS(t, endpoint, "SendMessage", `{"QueueUrl":"`+orders+`","MessageBody":"poison"}`)
	if receive(t, endpoint, orders, 30) == "" {
		t.Fatal("the message was not received")
	}
	advance(t, c, 2*time.Minute)
	wantAlarm(t, endpoint, "orders-dlq", "OK", "12:01:00")
	if receive(t, endpoint, orders, 30) != "" {
		t.Fatal("the second receive returned the message, want it moved to the dead-letter queue")
	}
	advance(t, c, 2*time.Minute)
	wantAlarm(t, endpoint, "orders-dlq", "ALARM", "12:03:00")
	if bodies := queueBodies(t, c, endpoint, "inbox"); len(bodies) != 1 || !strings.Contains(bodies[0], `"NewStateValue":"ALARM"`) {
		t.Errorf("notifications = %q, want one for ALARM", bodies)
	}
}

// A snapshot archive carries the sampled series, and a reset clears it.
func TestSampledSeriesInASnapshotArchive(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	listed := func() bool {
		t.Helper()
		return strings.Contains(mustCloudWatch(t, endpoint, url.Values{"Action": {"ListMetrics"}, "Namespace": {"AWS/SQS"}}), visibleMetric)
	}
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"orders-dlq"}`)
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"unwatched"}`)
	mustCloudWatch(t, endpoint, queueAlarm("orders-dlq", visibleMetric, 1))
	advance(t, c, time.Minute)
	if !listed() {
		t.Fatal("ListMetrics lists no sampled series")
	}
	var archive bytes.Buffer
	if _, err := c.SaveSnapshot(t.Context(), &archive, admin.SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reset(t.Context(), admin.ResetRequest{}); err != nil {
		t.Fatal(err)
	}
	if listed() {
		t.Error("the series outlived a reset")
	}
	if _, err := c.LoadSnapshot(t.Context(), &archive); err != nil {
		t.Fatal(err)
	}
	if !listed() {
		t.Error("the loaded snapshot has no sampled series")
	}
	if body := mustCloudWatch(t, endpoint, url.Values{"Action": {"ListMetrics"}, "Namespace": {"AWS/SQS"}}); strings.Contains(body, "unwatched") {
		t.Errorf("ListMetrics lists a queue no alarm names: %s", body)
	}
}
