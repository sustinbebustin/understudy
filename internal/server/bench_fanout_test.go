package server_test

import (
	"fmt"
	"net/url"
	"strconv"
	"testing"

	"github.com/sustinbebustin/understudy/internal/server"
)

// drainEvery is after how many publishes a fan-out benchmark empties its
// target queues. The deliveries would otherwise grow the queues, and the
// timers their messages arm, with the iteration count, and a publish to 100
// queues costs several times as much after 1,000 iterations as after 100.
const drainEvery = 16

// fanOut is a request that delivers to queues.
type fanOut struct {
	publish benchCall
	queues  []*benchQueue
	// each is how many messages one publish leaves in every queue.
	each int
	// settleEvery is how many publishes wait together for their deliveries,
	// a divisor of drainEvery.
	settleEvery int
}

// loop measures publishes and the deliveries they cause. It empties the
// queues off the clock.
func (f fanOut) loop(b *testing.B, c *benchClient) {
	b.Helper()
	b.ReportAllocs()
	pending := 0
	for b.Loop() {
		c.must(f.publish)
		pending++
		if pending%f.settleEvery == 0 {
			c.settle()
		}
		if pending == drainEvery {
			b.StopTimer()
			f.drain(b, c, pending)
			pending = 0
			b.StartTimer()
		}
	}
	// The last call of Loop stopped the clock before these deliveries.
	b.StartTimer()
	c.settle()
	b.StopTimer()
	f.drain(b, c, pending)
}

// drain fails the benchmark unless every queue holds exactly what publishes
// left in it, and replaces the queues with empty ones.
func (f fanOut) drain(b *testing.B, c *benchClient, publishes int) {
	b.Helper()
	for _, q := range f.queues {
		q.wantDepth(c, publishes*f.each)
		c.must(q.op("DeleteQueue", ""))
		newBenchQueue(b, c, q.name, nil)
	}
}

// snsOp signs an SNS request.
func snsOp(form url.Values) benchCall {
	form.Set("Version", "2010-03-31")
	return queryOp(dummy, "sns", form)
}

// subscribedTopic creates a topic with subs subscribed queues, each with the
// filter policy unless it is empty.
func subscribedTopic(b *testing.B, c *benchClient, subs int, policy string) (topic string, queues []*benchQueue) {
	b.Helper()
	c.must(snsOp(url.Values{"Action": {"CreateTopic"}, "Name": {"orders"}}))
	topic = "arn:aws:sns" + benchAccountARN + "orders"
	for i := range subs {
		q := newBenchQueue(b, c, "sub-"+strconv.Itoa(i), nil)
		queues = append(queues, q)
		form := url.Values{"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {queueARN(q.name)}}
		if policy != "" {
			form.Set("Attributes.entry.1.key", "FilterPolicy")
			form.Set("Attributes.entry.1.value", policy)
		}
		c.must(snsOp(form))
	}
	return topic, queues
}

// BenchmarkSettle is one Publish to 100 queues and one settle that waits for
// its deliveries, as a test does between acting and asserting, while an
// unrelated queue holds a backlog, each message of which has a timer armed.
// The subscribed queues arm at most 1,600 more.
func BenchmarkSettle(b *testing.B) {
	for _, backlog := range sizes(0, 10_000, 100_000) {
		b.Run(fmt.Sprintf("backlog=%d", backlog), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			newBenchQueue(b, c, "backlog", nil).fill(c, backlog, "x")
			topic, queues := subscribedTopic(b, c, 100, "")
			publish := snsOp(url.Values{"Action": {"Publish"}, "TopicArn": {topic}, "Message": {"m"}})
			fanOut{publish: publish, queues: queues, each: 1, settleEvery: 1}.loop(b, c)
		})
	}
}

// BenchmarkSNSPublish is one Publish to a topic with SQS subscriptions and
// the deliveries it makes: to every subscription without a filter policy or
// with one the message matches, to none when no policy matches.
func BenchmarkSNSPublish(b *testing.B) {
	filters := []struct {
		name, policy string
		each         int
	}{
		{"no-filter", "", 1},
		{"filter-match", `{"type":["order","refund"],"amount":[{"numeric":[">",10]}]}`, 1},
		{"filter-miss", `{"type":["shipment"],"amount":[{"numeric":[">",10]}]}`, 0},
	}
	for _, f := range filters {
		for _, subs := range []int{1, 10, 100} {
			b.Run(fmt.Sprintf("%s/subs=%d", f.name, subs), func(b *testing.B) {
				c := newBenchEnv(b, server.Config{}).client(b)
				topic, queues := subscribedTopic(b, c, subs, f.policy)
				publish := snsOp(url.Values{
					"Action": {"Publish"}, "TopicArn": {topic}, "Message": {benchText(1024)},
					"MessageAttributes.entry.1.Name":              {"type"},
					"MessageAttributes.entry.1.Value.DataType":    {"String"},
					"MessageAttributes.entry.1.Value.StringValue": {"order"},
					"MessageAttributes.entry.2.Name":              {"amount"},
					"MessageAttributes.entry.2.Value.DataType":    {"Number"},
					"MessageAttributes.entry.2.Value.StringValue": {"42"},
				})
				fanOut{publish: publish, queues: queues, each: f.each, settleEvery: drainEvery}.loop(b, c)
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
	for _, rules := range sizes(1, 100, 300, 1_000) {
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
			publish := events("PutEvents", map[string]any{"Entries": []map[string]string{{
				"Source": "app.orders", "DetailType": "type-0", "Detail": `{"state":"placed","amount":42,"note":"` + benchText(512) + `"}`,
			}}})
			fanOut{publish: publish, queues: []*benchQueue{q}, each: 1, settleEvery: drainEvery}.loop(b, c)
		})
	}
}
