package server_test

import (
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/sustinbebustin/understudy/internal/server"
)

// parallelOp is one worker's step of a parallel benchmark; it reports false
// after a failure.
type parallelOp func(i int) bool

// BenchmarkParallel runs one kind of request from every worker at once, to
// show which lock the workers wait on; run it with -cpu 1,4,16 and
// -mutexprofile. "mixed" gives each worker, in turn, a queue cycle, an
// object written and read, a parameter read and a publish to two queues.
func BenchmarkParallel(b *testing.B) {
	workloads := []struct {
		name string
		// worker prepares worker n's step on c.
		worker func(c *benchClient, n int) parallelOp
	}{
		{"parameter-get", parameterReader},
		{"sqs-queue-per-worker", queueWorker},
		{"sqs-one-queue", oneQueueWorker},
		{"s3-get", objectReader},
		{"s3-put", objectWriter},
		{"sns-publish", publisher},
		{"mixed", mixedWorker},
	}
	for _, w := range workloads {
		b.Run(w.name, func(b *testing.B) {
			env := newBenchEnv(b, server.Config{})
			c := env.client(b)
			mixedResources(b, c)
			var workers atomic.Int64
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				step := w.worker(env.client(b), int(workers.Add(1)))
				for i := 0; pb.Next(); i++ {
					if !step(i) {
						return
					}
				}
			})
			b.StopTimer()
			c.settle()
		})
	}
}

// mixedResources creates what the parallel workloads share.
func mixedResources(b *testing.B, c *benchClient) {
	b.Helper()
	newBenchQueue(b, c, "shared", nil).fill(c, 1000, benchText(256))
	c.must(s3Op(http.MethodPut, "/bench", nil))
	c.must(s3Op(http.MethodPut, "/bench/object", []byte(benchText(1024))))
	c.must(jsonOp(dummy, "ssm", "1.1", "AmazonSSM.PutParameter", []byte(`{"Name":"/app/one","Value":"v","Type":"String"}`)))
	c.must(snsOp(url.Values{"Action": {"CreateTopic"}, "Name": {"orders"}}))
	for _, name := range []string{"sub-0", "sub-1"} {
		newBenchQueue(b, c, name, nil)
		c.must(snsOp(url.Values{
			"Action": {"Subscribe"}, "TopicArn": {"arn:aws:sns" + benchAccountARN + "orders"}, "Protocol": {"sqs"}, "Endpoint": {queueARN(name)},
		}))
	}
	// The Region's signing key is made on its first publish.
	if !publisher(c, 0)(0) {
		b.FailNow()
	}
}

func parameterReader(c *benchClient, _ int) parallelOp {
	get := jsonOp(dummy, "ssm", "1.1", "AmazonSSM.GetParameter", []byte(`{"Name":"/app/one"}`))
	return func(int) bool { return c.do(get) }
}

// queueCycle cycles on q.
func queueCycle(c *benchClient, q *benchQueue) parallelOp {
	send, receive := q.send(benchText(256)), q.receive(1)
	return func(int) bool { return q.cycle(c, send, receive) }
}

func queueWorker(c *benchClient, n int) parallelOp {
	name := "worker-" + strconv.Itoa(n)
	if !c.do(jsonOp(dummy, "sqs", "1.0", "AmazonSQS.CreateQueue", []byte(`{"QueueName":"`+name+`"}`))) {
		return func(int) bool { return false }
	}
	return queueCycle(c, &benchQueue{name: name, url: c.member("QueueUrl")})
}

func oneQueueWorker(c *benchClient, _ int) parallelOp {
	if !c.do(jsonOp(dummy, "sqs", "1.0", "AmazonSQS.GetQueueUrl", []byte(`{"QueueName":"shared"}`))) {
		return func(int) bool { return false }
	}
	return queueCycle(c, &benchQueue{name: "shared", url: c.member("QueueUrl")})
}

func objectReader(c *benchClient, _ int) parallelOp {
	get := s3Op(http.MethodGet, "/bench/object", nil)
	return func(int) bool { return c.do(get) }
}

func objectWriter(c *benchClient, n int) parallelOp {
	target := "/bench/worker-" + strconv.Itoa(n)
	puts := []benchCall{
		s3Op(http.MethodPut, target, []byte("a"+strconv.Itoa(n)+benchText(1024))),
		s3Op(http.MethodPut, target, []byte("b"+strconv.Itoa(n)+benchText(1024))),
	}
	return func(i int) bool { return c.do(puts[i%len(puts)]) }
}

func publisher(c *benchClient, _ int) parallelOp {
	publish := snsOp(url.Values{
		"Action": {"Publish"}, "TopicArn": {"arn:aws:sns" + benchAccountARN + "orders"}, "Message": {benchText(256)},
	})
	return func(int) bool { return c.do(publish) }
}

func mixedWorker(c *benchClient, n int) parallelOp {
	steps := []parallelOp{
		queueWorker(c, n), objectWriter(c, n), objectReader(c, n), parameterReader(c, n), publisher(c, n),
	}
	return func(i int) bool { return steps[i%len(steps)](i / len(steps)) }
}
