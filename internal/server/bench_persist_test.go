package server_test

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/server"
)

// The --persist benchmarks measure what keeping blobs on a disk costs, so
// they need one: on tmpfs a sync is free and they show nothing. TMPDIR picks
// the file system the data directory is on.

// persistConfig persists to a fresh directory, with no checkpoint before the
// one at shutdown.
func persistConfig(b *testing.B) server.Config {
	b.Helper()
	return server.Config{Persist: server.PersistDir{Path: b.TempDir(), SaveEvery: time.Hour}}
}

// distinctRecords is a PutRecords of n records of 1 KiB to the stream s, whose
// data no other batch holds.
func distinctRecords(batch, n int) benchCall {
	records, text := make([]string, n), benchText(1000)
	for i := range records {
		records[i] = `{"PartitionKey":"k` + strconv.Itoa(i) + `","Data":"` + b64(fmt.Sprintf("%012d%012d", batch, i)+text) + `"}`
	}
	return kinesisOp("PutRecords", `{"StreamName":"s","Records":[`+strings.Join(records, ",")+`]}`)
}

// BenchmarkPersistKinesisPutRecords is one PutRecords of records of distinct
// data, each stored as a blob. AWS takes up to 500 in a call (API_PutRecords).
func BenchmarkPersistKinesisPutRecords(b *testing.B) {
	for _, n := range []int{1, 10, 100, 500} {
		b.Run(fmt.Sprintf("records=%d", n), func(b *testing.B) {
			c := newBenchEnv(b, persistConfig(b)).client(b)
			c.must(kinesisOp("CreateStream", `{"StreamName":"s","ShardCount":4}`))
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				c.must(distinctRecords(i, n))
			}
			c.wantCount(`"SequenceNumber"`, n)
		})
	}
}

// BenchmarkPersistS3Put is one PutObject of 1 KiB to a new key, after the one
// before it: of distinct bytes, and of bytes the store already holds.
func BenchmarkPersistS3Put(b *testing.B) {
	text := benchText(1000)
	for _, v := range []struct {
		name string
		body func(i int) string
	}{
		{"distinct", func(i int) string { return fmt.Sprintf("%024d", i) + text }},
		{"same", func(int) string { return text }},
	} {
		b.Run(v.name, func(b *testing.B) {
			c := newBenchEnv(b, persistConfig(b)).client(b)
			c.must(s3Op(http.MethodPut, "/bench", nil))
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				c.must(s3Op(http.MethodPut, "/bench/object-"+strconv.Itoa(i), []byte(v.body(i))))
			}
		})
	}
}

// BenchmarkPersistS3PutParallel is one PutObject of 1 KiB of distinct bytes by
// one of a number of clients that all write at once. Past the blobs that may
// wait for the disk it shows what the disk sustains, which takes some thousand
// iterations: -benchtime 20000x.
func BenchmarkPersistS3PutParallel(b *testing.B) {
	text := benchText(1000)
	for _, clients := range []int{8, 64, 256} {
		b.Run(fmt.Sprintf("clients=%d", clients), func(b *testing.B) {
			env := newBenchEnv(b, persistConfig(b))
			env.client(b).must(s3Op(http.MethodPut, "/bench", nil))
			var next atomic.Int64
			var wg sync.WaitGroup
			b.ReportAllocs()
			b.ResetTimer()
			for range clients {
				c := env.client(b)
				wg.Go(func() {
					for i := next.Add(1); i <= int64(b.N); i = next.Add(1) {
						if !c.do(s3Op(http.MethodPut, fmt.Sprintf("/bench/object-%d", i), []byte(fmt.Sprintf("%024d", i)+text))) {
							return
						}
					}
				})
			}
			wg.Wait()
		})
	}
}

// BenchmarkPersistShutdown is a graceful shutdown, its checkpoint included,
// right after a client wrote distinct data as fast as it could: records of
// 1 KiB, or objects of 128 KiB. docker stop kills a server that takes over
// 10 s, and requests in flight may take 5 s of that.
func BenchmarkPersistShutdown(b *testing.B) {
	shutdown := func(name string, write func(c *benchClient)) {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				b.StopTimer()
				env := newBenchEnv(b, persistConfig(b))
				write(env.client(b))
				b.StartTimer()
				env.stop()
			}
		})
	}
	for _, records := range sizes(500, 5_000, 20_000) {
		shutdown(fmt.Sprintf("records=%d", records), func(c *benchClient) {
			c.must(kinesisOp("CreateStream", `{"StreamName":"s","ShardCount":4}`))
			for batch := range records / 500 {
				c.must(distinctRecords(batch, 500))
			}
		})
	}
	text := benchText(128<<10 - 24)
	for _, objects := range sizes(1_000, 5_000) {
		shutdown(fmt.Sprintf("objects=%d", objects), func(c *benchClient) {
			c.must(s3Op(http.MethodPut, "/bench", nil))
			for i := range objects {
				c.must(s3Op(http.MethodPut, "/bench/object-"+strconv.Itoa(i), []byte(fmt.Sprintf("%024d", i)+text)))
			}
		})
	}
}
