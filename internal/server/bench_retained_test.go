package server_test

import (
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/server"
)

// retainedIterations is from how many iterations on BenchmarkRetainedHeap
// holds a step to its ceiling. The live heap differs by some hundred KiB
// from one collection to the next, which fewer iterations do not average out.
const retainedIterations = 10_000

// BenchmarkRetainedHeap runs steps that leave the emulator's visible state
// as they found it and reports, as retained-B/op, how much the live heap
// grew per step. A step fails above its ceiling, which leaves out only the
// noise, except for two that leave a record by design: the access recorder
// keeps one per action and resource a principal used (package access), and
// the identity store keeps the credentials STS mints, so that an expired key
// is refused as expired. The journal is bounded to few events, so its ring
// does not hide a leak, and the clock passes every window a step opens, such
// as FIFO deduplication's five minutes (sqs.md 8.2), before the heap is
// read. The ceilings need a fixed count of at least retainedIterations:
//
//	go test -run '^$' -bench '^BenchmarkRetainedHeap$' -benchtime 20000x ./internal/server
func BenchmarkRetainedHeap(b *testing.B) {
	const leaksNothing = 100
	steps := []struct {
		name string
		// atMost is the ceiling on retained-B/op.
		atMost float64
		step   func(b *testing.B, c *benchClient) parallelOp
	}{
		{"sqs-cycle", leaksNothing, func(b *testing.B, c *benchClient) parallelOp {
			b.Helper()
			return queueCycle(c, newBenchQueue(b, c, "q", nil))
		}},
		{"sqs-fifo-cycle", leaksNothing, func(b *testing.B, c *benchClient) parallelOp {
			b.Helper()
			q := newKindQueue(b, c, queueKind{fifo: true, groups: 1})
			return func(int) bool { return q.cycle(c, q.send("m"), q.receive(1)) }
		}},
		// The records of sqs:CreateQueue and sqs:DeleteQueue on a new name.
		{"sqs-create-delete-queue", 1_800, func(b *testing.B, c *benchClient) parallelOp {
			b.Helper()
			return func(i int) bool {
				q := newBenchQueue(b, c, "q-"+strconv.Itoa(i), nil)
				return c.do(q.op("DeleteQueue", ""))
			}
		}},
		{"sns-publish-receive", leaksNothing, func(b *testing.B, c *benchClient) parallelOp {
			b.Helper()
			q := newBenchQueue(b, c, "sub", nil)
			c.must(snsOp(url.Values{"Action": {"CreateTopic"}, "Name": {"t"}}))
			topic := "arn:aws:sns" + benchAccountARN + "t"
			c.must(snsOp(url.Values{"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {queueARN("sub")}}))
			publish := snsOp(url.Values{"Action": {"Publish"}, "TopicArn": {topic}, "Message": {"m"}})
			receive := q.receive(1)
			return func(int) bool {
				if !c.do(publish) {
					return false
				}
				c.settle()
				return c.do(receive) && c.do(q.op("DeleteMessage", `,"ReceiptHandle":"`+c.member("ReceiptHandle")+`"`))
			}
		}},
		{"s3-put-delete", leaksNothing, func(b *testing.B, c *benchClient) parallelOp {
			b.Helper()
			c.must(s3Op(http.MethodPut, "/bench", nil))
			return func(i int) bool {
				key := "/bench/key-" + strconv.Itoa(i)
				return c.do(s3Op(http.MethodPut, key, []byte(key))) && c.do(s3Op(http.MethodDelete, key, nil))
			}
		}},
		// The credentials and the session attributes of one session.
		{"sts-assume-role", 1_200, func(b *testing.B, c *benchClient) parallelOp {
			b.Helper()
			trust := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"sts:AssumeRole"}]}`
			c.must(queryOp(dummy, "iam", url.Values{"Action": {"CreateRole"}, "Version": {"2010-05-08"}, "RoleName": {"r"}, "AssumeRolePolicyDocument": {trust}}))
			call := queryOp(dummy, "sts", url.Values{
				"Action": {"AssumeRole"}, "Version": {"2011-06-15"}, "RoleArn": {"arn:aws:iam::000000000000:role/r"}, "RoleSessionName": {"session"},
			})
			return func(int) bool { return c.do(call) }
		}},
	}
	for _, s := range steps {
		b.Run(s.name, func(b *testing.B) {
			c := newBenchEnv(b, server.Config{Journal: server.Journal{Capacity: 1000}}).client(b)
			step := s.step(b, c)
			taken := 0
			take := func() {
				if !step(taken) {
					b.FailNow()
				}
				taken++
			}
			// rest is the live heap once every window has ended; the step
			// after the advance drops what ended.
			rest := func() int64 {
				c.advance(time.Hour)
				take()
				c.settle()
				return liveHeap()
			}
			for range 1000 {
				take()
			}
			before := rest()
			for b.Loop() {
				take()
			}
			retained := float64(rest()-before) / float64(b.N)
			b.ReportMetric(retained, "retained-B/op")
			if b.N >= retainedIterations && retained > s.atMost {
				b.Errorf("each step retains %.0f bytes, want at most %.0f: compare heap profiles taken after different counts to see what holds them", retained, s.atMost)
			}
		})
	}
}

// advance moves the emulator clock forward by d.
func (c *benchClient) advance(d time.Duration) {
	c.b.Helper()
	u, err := url.Parse(benchHost + "/_understudy/v1/clock")
	if err != nil {
		c.b.Fatal(err)
	}
	c.must(benchCall{
		method: http.MethodPost, url: u, header: http.Header{"Content-Type": {"application/json"}},
		body: []byte(`{"op":"advance","by":"` + d.String() + `"}`),
	})
}

// liveHeap is the bytes the heap holds after a collection.
func liveHeap() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc) //nolint:gosec // G115: a heap is far below 2^63 bytes
}
