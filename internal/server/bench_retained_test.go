package server_test

import (
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"testing"

	"github.com/sustinbebustin/understudy/internal/server"
)

// BenchmarkRetainedHeap runs steps that leave the emulator's visible state
// as they found it and reports, as retained-B/op, how much the live heap
// grew per step. State AWS keeps after such a step, such as a FIFO queue's
// five-minute deduplication window, retains memory by design; anything else
// that does not fall towards zero with more iterations is a leak. The
// journal is bounded to few events, so its ring does not hide one. Run it
// with a fixed count, such as -benchtime 20000x.
func BenchmarkRetainedHeap(b *testing.B) {
	steps := []struct {
		name string
		step func(b *testing.B, c *benchClient) parallelOp
	}{
		{"sqs-cycle", func(b *testing.B, c *benchClient) parallelOp {
			b.Helper()
			return queueCycle(c, newBenchQueue(b, c, "q", nil))
		}},
		{"sqs-fifo-cycle", func(b *testing.B, c *benchClient) parallelOp {
			b.Helper()
			q := newKindQueue(b, c, queueKind{fifo: true, groups: 1})
			return func(int) bool { return q.cycle(c, q.send("m"), q.receive(1)) }
		}},
		{"sqs-create-delete-queue", func(b *testing.B, c *benchClient) parallelOp {
			b.Helper()
			return func(i int) bool {
				q := newBenchQueue(b, c, "q-"+strconv.Itoa(i), nil)
				return c.do(q.op("DeleteQueue", ""))
			}
		}},
		{"sns-publish-receive", func(b *testing.B, c *benchClient) parallelOp {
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
		{"s3-put-delete", func(b *testing.B, c *benchClient) parallelOp {
			b.Helper()
			c.must(s3Op(http.MethodPut, "/bench", nil))
			return func(i int) bool {
				key := "/bench/key-" + strconv.Itoa(i)
				return c.do(s3Op(http.MethodPut, key, []byte(key))) && c.do(s3Op(http.MethodDelete, key, nil))
			}
		}},
		{"sts-assume-role", func(b *testing.B, c *benchClient) parallelOp {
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
			const warm = 1000
			for i := range warm {
				if !step(i) {
					b.FailNow()
				}
			}
			before := liveHeap()
			n := 0
			for b.Loop() {
				if !step(warm + n) {
					b.FailNow()
				}
				n++
			}
			b.ReportMetric(float64(liveHeap()-before)/float64(n), "retained-B/op")
		})
	}
}

// liveHeap is the bytes the heap holds after a collection.
func liveHeap() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc) //nolint:gosec // G115: a heap is far below 2^63 bytes
}
