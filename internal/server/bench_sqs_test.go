package server_test

import (
	"fmt"
	"maps"
	"strconv"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/server"
)

// benchDepths are the backlogs the SQS benchmarks grow with; load tests
// against a stalled consumer reach the largest.
var benchDepths = []int{0, 1_000, 10_000, 100_000}

// benchQueue is a queue a benchmark uses.
type benchQueue struct {
	name, url string
	fifo      bool
	// groups is how many message groups a FIFO queue's sends spread over;
	// 0 gives each message its own.
	groups int
	// sent numbers the messages, for unique deduplication ids.
	sent int
}

// queueKind is a kind of queue the SQS benchmarks repeat for.
type queueKind struct {
	name   string
	fifo   bool
	groups int
}

func queueKinds() []queueKind {
	return []queueKind{
		{name: "standard"},
		{name: "fifo-1-group", fifo: true, groups: 1},
		{name: "fifo-100-groups", fifo: true, groups: 100},
		{name: "fifo-group-per-message", fifo: true},
	}
}

// newBenchQueue creates the queue name with attrs.
func newBenchQueue(tb testing.TB, c *benchClient, name string, attrs map[string]string) *benchQueue {
	tb.Helper()
	c.must(jsonOp(dummy, "sqs", "1.0", "AmazonSQS.CreateQueue", jsonBody(tb, map[string]any{"QueueName": name, "Attributes": attrs})))
	return &benchQueue{name: name, url: c.member("QueueUrl")}
}

// newKindQueue creates a queue of kind.
func newKindQueue(tb testing.TB, c *benchClient, kind queueKind) *benchQueue {
	tb.Helper()
	name, attrs := "work", map[string]string{"VisibilityTimeout": "300"}
	if kind.fifo {
		name = "work.fifo"
		maps.Copy(attrs, map[string]string{"FifoQueue": "true"})
	}
	q := newBenchQueue(tb, c, name, attrs)
	q.fifo, q.groups = kind.fifo, kind.groups
	return q
}

func queueARN(name string) string { return "arn:aws:sqs" + benchAccountARN + name }

func (q *benchQueue) op(op, members string) benchCall {
	return jsonOp(dummy, "sqs", "1.0", "AmazonSQS."+op, []byte(`{"QueueUrl":"`+q.url+`"`+members+`}`))
}

// fifoMembers are the members a FIFO send of the next message adds.
func (q *benchQueue) fifoMembers() string {
	q.sent++
	if !q.fifo {
		return ""
	}
	group := q.sent
	if q.groups > 0 {
		group %= q.groups
	}
	return `,"MessageGroupId":"g` + strconv.Itoa(group) + `","MessageDeduplicationId":"d` + strconv.Itoa(q.sent) + `"`
}

// send is a SendMessage of body. On a standard queue it may be repeated.
func (q *benchQueue) send(body string) benchCall {
	return q.op("SendMessage", `,"MessageBody":"`+body+`"`+q.fifoMembers())
}

// sendBatch is a SendMessageBatch of ten messages of body.
func (q *benchQueue) sendBatch(body string) benchCall {
	entries := make([]string, 10)
	for i := range entries {
		entries[i] = `{"Id":"` + strconv.Itoa(i) + `","MessageBody":"` + body + `"` + q.fifoMembers() + `}`
	}
	return q.op("SendMessageBatch", `,"Entries":[`+strings.Join(entries, ",")+`]`)
}

// wantDepth fails the benchmark unless the queue holds n messages that are
// neither delayed nor in flight. A SendMessageBatch that stores fewer
// messages than it was sent still answers 200, and so does a Publish.
func (q *benchQueue) wantDepth(c *benchClient, n int) {
	c.b.Helper()
	c.must(q.op("GetQueueAttributes", `,"AttributeNames":["ApproximateNumberOfMessages"]`))
	if got := c.member("ApproximateNumberOfMessages"); got != strconv.Itoa(n) {
		c.b.Fatalf("the queue %s holds %q messages, want %d", q.name, got, n)
	}
}

// fill sends n messages, a multiple of ten, to the empty queue.
func (q *benchQueue) fill(c *benchClient, n int, body string) {
	c.b.Helper()
	call := q.sendBatch(body)
	for i := 0; i < n; i += 10 {
		c.must(call)
		if q.fifo {
			call = q.sendBatch(body)
		}
	}
	q.wantDepth(c, n)
}

// receive is a ReceiveMessage of up to limit messages, as a consumer that
// reads every attribute sends it.
func (q *benchQueue) receive(limit int) benchCall {
	return q.op("ReceiveMessage", `,"MaxNumberOfMessages":`+strconv.Itoa(limit)+`,"MessageSystemAttributeNames":["All"],"MessageAttributeNames":["All"]`)
}

// deleteBatch is a DeleteMessageBatch of the messages handles name.
func (q *benchQueue) deleteBatch(handles []string) benchCall {
	entries := make([]string, len(handles))
	for i, h := range handles {
		entries[i] = `{"Id":"` + strconv.Itoa(i) + `","ReceiptHandle":"` + h + `"}`
	}
	return q.op("DeleteMessageBatch", `,"Entries":[`+strings.Join(entries, ",")+`]`)
}

// cycle sends a message, receives one with receive and deletes it. It
// reports false when a call failed or nothing was received.
func (q *benchQueue) cycle(c *benchClient, send, receive benchCall) bool {
	if !c.do(send) || !c.do(receive) {
		return false
	}
	handle := c.member("ReceiptHandle")
	if handle == "" {
		c.b.Errorf("ReceiveMessage returned no message: %s", c.body.Bytes())
		return false
	}
	return c.do(q.op("DeleteMessage", `,"ReceiptHandle":"`+handle+`"`))
}

// BenchmarkSQSSend is one SendMessage of a 1 KiB body.
func BenchmarkSQSSend(b *testing.B) {
	for _, kind := range queueKinds()[:2] {
		b.Run(kind.name, func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			q := newKindQueue(b, c, kind)
			body := benchText(1024)
			call := q.send(body)
			b.ReportAllocs()
			for b.Loop() {
				c.must(call)
				if kind.fifo {
					call = q.send(body)
				}
			}
			q.wantDepth(c, b.N)
		})
	}
}

// BenchmarkSQSSendBatch is one SendMessageBatch of ten 1 KiB bodies.
func BenchmarkSQSSendBatch(b *testing.B) {
	for _, kind := range queueKinds()[:2] {
		b.Run(kind.name, func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			q := newKindQueue(b, c, kind)
			body := benchText(1024)
			call := q.sendBatch(body)
			b.ReportAllocs()
			for b.Loop() {
				c.must(call)
				if kind.fifo {
					call = q.sendBatch(body)
				}
			}
			q.wantDepth(c, 10*b.N)
		})
	}
}

// BenchmarkSQSCycle is one SendMessage, ReceiveMessage and DeleteMessage on
// a queue that holds a backlog, which the cycle leaves at its depth.
func BenchmarkSQSCycle(b *testing.B) {
	for _, kind := range queueKinds() {
		for _, depth := range sizes(benchDepths...) {
			b.Run(fmt.Sprintf("%s/depth=%d", kind.name, depth), func(b *testing.B) {
				c := newBenchEnv(b, server.Config{}).client(b)
				q := newKindQueue(b, c, kind)
				body := benchText(256)
				q.fill(c, depth, body)
				send, receive := q.send(body), q.receive(1)
				b.ReportAllocs()
				for b.Loop() {
					if !q.cycle(c, send, receive) {
						b.FailNow()
					}
					if kind.fifo {
						send = q.send(body)
					}
				}
				q.wantDepth(c, depth)
			})
		}
	}
}

// BenchmarkSQSBatchCycle is one SendMessageBatch, ReceiveMessage and
// DeleteMessageBatch of ten messages on a queue that holds a backlog, as a
// Lambda event source mapping drains one.
func BenchmarkSQSBatchCycle(b *testing.B) {
	for _, kind := range queueKinds() {
		for _, depth := range sizes(benchDepths...) {
			b.Run(fmt.Sprintf("%s/depth=%d", kind.name, depth), func(b *testing.B) {
				c := newBenchEnv(b, server.Config{}).client(b)
				q := newKindQueue(b, c, kind)
				body := benchText(256)
				q.fill(c, depth, body)
				send, receive := q.sendBatch(body), q.receive(10)
				b.ReportAllocs()
				for b.Loop() {
					c.must(send)
					c.must(receive)
					handles := c.members("ReceiptHandle")
					if len(handles) != 10 {
						b.Fatalf("ReceiveMessage returned %d messages, want 10", len(handles))
					}
					c.must(q.deleteBatch(handles))
					if kind.fifo {
						send = q.sendBatch(body)
					}
				}
				q.wantDepth(c, depth)
			})
		}
	}
}

// BenchmarkSQSReceiveBlocked is an empty ReceiveMessage on a FIFO queue
// every message group of which has a message in flight ahead of the rest,
// as each poll of an idle consumer is while its workers hold every group.
func BenchmarkSQSReceiveBlocked(b *testing.B) {
	for _, kind := range queueKinds()[1:] {
		for _, depth := range sizes(1_000, 10_000, 50_000) {
			b.Run(fmt.Sprintf("%s/depth=%d", kind.name, depth), func(b *testing.B) {
				c := newBenchEnv(b, server.Config{}).client(b)
				q := newKindQueue(b, c, kind)
				q.fill(c, depth, benchText(256))
				receive := q.receive(10)
				for {
					c.must(receive)
					if c.member("ReceiptHandle") == "" {
						break
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					c.must(receive)
				}
				if h := c.member("ReceiptHandle"); h != "" {
					b.Fatalf("a receive found message %s, want every group blocked", h)
				}
			})
		}
	}
}

// BenchmarkSQSReceiveInFlight is an empty ReceiveMessage on a queue whose
// messages are all in flight, as each poll of an idle consumer is while its
// workers hold a backlog.
func BenchmarkSQSReceiveInFlight(b *testing.B) {
	for _, depth := range sizes(1_000, 10_000, 50_000) {
		b.Run(fmt.Sprintf("inflight=%d", depth), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			q := newBenchQueue(b, c, "work", map[string]string{"VisibilityTimeout": "43200"})
			q.fill(c, depth, benchText(256))
			receive := q.receive(10)
			for range depth / 10 {
				c.must(receive)
			}
			b.ReportAllocs()
			for b.Loop() {
				c.must(receive)
			}
			if h := c.member("ReceiptHandle"); h != "" {
				b.Fatalf("a receive found message %s, want every message in flight", h)
			}
		})
	}
}

// BenchmarkSQSQueues is one cycle on one of many queues of an account and
// region, taken in turn.
func BenchmarkSQSQueues(b *testing.B) {
	for _, n := range sizes(1, 100, 10_000) {
		b.Run(fmt.Sprintf("queues=%d", n), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			body := benchText(256)
			queues := make([]*benchQueue, n)
			sends, receives := make([]benchCall, n), make([]benchCall, n)
			for i := range queues {
				queues[i] = newBenchQueue(b, c, "work-"+strconv.Itoa(i), nil)
				sends[i], receives[i] = queues[i].send(body), queues[i].receive(1)
			}
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				if k := i % n; !queues[k].cycle(c, sends[k], receives[k]) {
					b.FailNow()
				}
			}
		})
	}
}

// BenchmarkSQSNeighbour is one cycle on an empty queue while another
// client cycles, without pause, on a queue of the same account and region
// that holds a backlog: what the backlog costs a queue that has none. It
// reports no allocations, and -benchmem's columns mean nothing here: they
// count the other client's too, which are fewer the slower it cycles.
func BenchmarkSQSNeighbour(b *testing.B) {
	for _, depth := range sizes(benchDepths...) {
		b.Run(fmt.Sprintf("neighbour-depth=%d", depth), func(b *testing.B) {
			env := newBenchEnv(b, server.Config{})
			c := env.client(b)
			body := benchText(256)
			busy, quiet := newBenchQueue(b, c, "busy", nil), newBenchQueue(b, c, "quiet", nil)
			busy.fill(c, depth, body)
			stop, stopped := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(stopped)
				other := env.client(b)
				send, receive := busy.send(body), busy.receive(1)
				for busy.cycle(other, send, receive) {
					select {
					case <-stop:
						return
					default:
					}
				}
			}()
			send, receive := quiet.send(body), quiet.receive(1)
			for b.Loop() {
				if !quiet.cycle(c, send, receive) {
					break
				}
			}
			b.StopTimer()
			close(stop)
			<-stopped
		})
	}
}
