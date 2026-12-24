package server_test

import (
	"fmt"
	"net/url"
	"strconv"
	"testing"

	"github.com/sustinbebustin/understudy/internal/server"
)

// settleEvery is how many publishes a fan-out benchmark sends before it
// waits for their deliveries, so the figures cover the deliveries and the
// outbox never holds more than that backlog.
const settleEvery = 16

// fanOutLoop sends call and counts the deliveries it causes in the figures.
func fanOutLoop(b *testing.B, c *benchClient, call benchCall) {
	b.Helper()
	b.ReportAllocs()
	for n := 1; b.Loop(); n++ {
		c.must(call)
		if n%settleEvery == 0 {
			c.settle()
		}
	}
	c.settle()
}

// queueDepth is the queue's ApproximateNumberOfMessages.
func (q *benchQueue) queueDepth(c *benchClient) string {
	c.must(q.op("GetQueueAttributes", `,"AttributeNames":["ApproximateNumberOfMessages"]`))
	return c.member("ApproximateNumberOfMessages")
}

// snsOp signs an SNS request.
func snsOp(form url.Values) benchCall {
	form.Set("Version", "2010-03-31")
	return queryOp(dummy, "sns", form)
}

// BenchmarkSettle is one Publish to 100 queues and one settle that waits for
// its deliveries, as a test does between acting and asserting, while an
// unrelated queue holds a backlog, each message of which has a timer armed.
func BenchmarkSettle(b *testing.B) {
	for _, timers := range []int{0, 10_000, 100_000} {
		b.Run(fmt.Sprintf("armed-timers=%d", timers), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			newBenchQueue(b, c, "backlog", nil).fill(c, timers, "x")
			c.must(snsOp(url.Values{"Action": {"CreateTopic"}, "Name": {"orders"}}))
			topic := "arn:aws:sns" + benchAccountARN + "orders"
			for i := range 100 {
				name := "sub-" + strconv.Itoa(i)
				newBenchQueue(b, c, name, nil)
				c.must(snsOp(url.Values{"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {queueARN(name)}}))
			}
			publish := snsOp(url.Values{"Action": {"Publish"}, "TopicArn": {topic}, "Message": {"m"}})
			b.ReportAllocs()
			for b.Loop() {
				c.must(publish)
				c.settle()
			}
		})
	}
}

// BenchmarkSNSPublish is one Publish to a topic with SQS subscriptions and
// the deliveries it makes: to every subscription without a filter policy or
// with one the message matches, to none when no policy matches.
func BenchmarkSNSPublish(b *testing.B) {
	filters := []struct {
		name, policy string
		delivers     bool
	}{
		{"no-filter", "", true},
		{"filter-match", `{"type":["order","refund"],"amount":[{"numeric":[">",10]}]}`, true},
		{"filter-miss", `{"type":["shipment"],"amount":[{"numeric":[">",10]}]}`, false},
	}
	for _, f := range filters {
		for _, subs := range []int{1, 10, 100} {
			b.Run(fmt.Sprintf("%s/subs=%d", f.name, subs), func(b *testing.B) {
				c := newBenchEnv(b, server.Config{}).client(b)
				c.must(snsOp(url.Values{"Action": {"CreateTopic"}, "Name": {"orders"}}))
				topic := "arn:aws:sns" + benchAccountARN + "orders"
				var last *benchQueue
				for i := range subs {
					name := "sub-" + strconv.Itoa(i)
					last = newBenchQueue(b, c, name, nil)
					form := url.Values{"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {queueARN(name)}}
					if f.policy != "" {
						form.Set("Attributes.entry.1.key", "FilterPolicy")
						form.Set("Attributes.entry.1.value", f.policy)
					}
					c.must(snsOp(form))
				}
				fanOutLoop(b, c, snsOp(url.Values{
					"Action": {"Publish"}, "TopicArn": {topic}, "Message": {benchText(1024)},
					"MessageAttributes.entry.1.Name":              {"type"},
					"MessageAttributes.entry.1.Value.DataType":    {"String"},
					"MessageAttributes.entry.1.Value.StringValue": {"order"},
					"MessageAttributes.entry.2.Name":              {"amount"},
					"MessageAttributes.entry.2.Value.DataType":    {"Number"},
					"MessageAttributes.entry.2.Value.StringValue": {"42"},
				}))
				if depth := last.queueDepth(c); (depth != "0") != f.delivers {
					b.Fatalf("the last queue holds %s messages, want deliveries: %v", depth, f.delivers)
				}
			})
		}
	}
}

// BenchmarkEventsPutEvents is one PutEvents of one event to a bus whose
// rules each match another detail-type, one of them the event's, with an
// SQS target. A bus holds at most 300 rules, so 1000 rules spread over
// four buses, the event's holding 300.
func BenchmarkEventsPutEvents(b *testing.B) {
	const perBus = 300
	for _, rules := range []int{1, 100, 300, 1000} {
		b.Run(fmt.Sprintf("rules=%d", rules), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			events := func(op string, in any) benchCall {
				return jsonOp(dummy, "events", "1.1", "AWSEvents."+op, jsonBody(b, in))
			}
			q := newBenchQueue(b, c, "target", nil)
			for i := range rules {
				bus := "default"
				if n := i / perBus; n > 0 {
					bus = "bus-" + strconv.Itoa(n)
					if i%perBus == 0 {
						c.must(events("CreateEventBus", map[string]any{"Name": bus}))
					}
				}
				name := "rule-" + strconv.Itoa(i)
				pattern := `{"source":["app.orders"],"detail-type":["type-` + strconv.Itoa(i) + `"],"detail":{"state":[{"prefix":"pla"}],"amount":[{"numeric":[">",10]}]}}`
				c.must(events("PutRule", map[string]any{"Name": name, "EventBusName": bus, "EventPattern": pattern}))
				c.must(events("PutTargets", map[string]any{"Rule": name, "EventBusName": bus, "Targets": []map[string]string{{"Id": "q", "Arn": queueARN("target")}}}))
			}
			fanOutLoop(b, c, events("PutEvents", map[string]any{"Entries": []map[string]string{{
				"Source": "app.orders", "DetailType": "type-0", "Detail": `{"state":"placed","amount":42,"note":"` + benchText(512) + `"}`,
			}}}))
			if q.queueDepth(c) == "0" {
				b.Fatal("the target queue holds no message, want one per event")
			}
		})
	}
}
