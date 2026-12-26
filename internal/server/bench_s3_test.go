package server_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/sustinbebustin/understudy/internal/server"
)

// s3Op signs an S3 request for a path and query.
func s3Op(method, target string, body []byte) benchCall {
	return signCall(dummy, "s3", method, target, nil, body)
}

// benchObjects are the object sizes the S3 benchmarks repeat for.
var benchObjects = []struct {
	name string
	size int
}{{"1KiB", 1 << 10}, {"8MiB", 8 << 20}}

// BenchmarkS3Put is one PutObject that replaces an object with other bytes.
func BenchmarkS3Put(b *testing.B) {
	for _, o := range benchObjects {
		b.Run(o.name, func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			c.must(s3Op(http.MethodPut, "/bench", nil))
			puts := make([]benchCall, 4)
			for i := range puts {
				puts[i] = s3Op(http.MethodPut, "/bench/object", bytes.Repeat([]byte{byte('a' + i)}, o.size))
			}
			b.SetBytes(int64(o.size))
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				c.must(puts[i%len(puts)])
			}
		})
	}
}

// BenchmarkS3Get is one GetObject.
func BenchmarkS3Get(b *testing.B) {
	for _, o := range benchObjects {
		b.Run(o.name, func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			c.must(s3Op(http.MethodPut, "/bench", nil))
			c.must(s3Op(http.MethodPut, "/bench/object", []byte(benchText(o.size))))
			get := s3Op(http.MethodGet, "/bench/object", nil)
			b.SetBytes(int64(o.size))
			b.ReportAllocs()
			for b.Loop() {
				c.must(get)
			}
			if c.body.Len() != o.size {
				b.Fatalf("GetObject returned %d bytes, want %d", c.body.Len(), o.size)
			}
		})
	}
}

// fillBucket puts n small objects under ten prefixes.
func fillBucket(c *benchClient, n int) {
	c.must(s3Op(http.MethodPut, "/bench", nil))
	for i := range n {
		c.must(s3Op(http.MethodPut, fmt.Sprintf("/bench/dir-%d/object-%07d", i%10, i), []byte("x")))
	}
}

// BenchmarkS3List is one listing page of a bucket. ListObjectsV2: 1,000
// keys, ten keys, and the ten common prefixes a delimiter leaves.
// ListObjects and ListObjectVersions: ten keys after a marker halfway
// through the bucket.
func BenchmarkS3List(b *testing.B) {
	for _, keys := range sizes(1_000, 10_000, 100_000) {
		b.Run(fmt.Sprintf("keys=%d", keys), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			fillBucket(c, keys)
			for _, page := range []struct {
				name, query    string
				keys, prefixes int
			}{
				{"max-keys=1000", "list-type=2&max-keys=1000", 1_000, 0},
				{"max-keys=10", "list-type=2&max-keys=10", 10, 0},
				{"delimiter", "list-type=2&delimiter=%2F", 0, 10},
				{"marker", "max-keys=10&marker=dir-5%2F", 10, 0},
				{"versions", "versions&max-keys=10&key-marker=dir-5%2F", 10, 0},
			} {
				list := s3Op(http.MethodGet, "/bench?"+page.query, nil)
				b.Run(page.name, func(b *testing.B) {
					c := c.in(b)
					b.ReportAllocs()
					for b.Loop() {
						c.must(list)
					}
					c.wantCount("<Key>", page.keys)
					c.wantCount("<CommonPrefixes>", page.prefixes)
				})
			}
		})
	}
}

// BenchmarkS3Walk lists a whole bucket, as aws s3 sync and a paginator do,
// 1,000 keys a page.
func BenchmarkS3Walk(b *testing.B) {
	for _, keys := range sizes(1_000, 10_000, 100_000) {
		b.Run(fmt.Sprintf("keys=%d", keys), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			fillBucket(c, keys)
			b.ReportAllocs()
			for b.Loop() {
				seen, token := 0, ""
				for {
					target := "/bench?list-type=2"
					if token != "" {
						target += "&continuation-token=" + url.QueryEscape(token)
					}
					c.must(s3Op(http.MethodGet, target, nil))
					c.wantCount("<Key>", 1_000)
					seen += 1_000
					_, rest, more := bytes.Cut(c.body.Bytes(), []byte("<NextContinuationToken>"))
					if !more {
						break
					}
					next, _, _ := bytes.Cut(rest, []byte("<"))
					token = string(next)
				}
				if seen != keys {
					b.Fatalf("the walk saw %d keys, want %d", seen, keys)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(keys), "ns/key")
		})
	}
}

// BenchmarkS3PutInto is one PutObject of a new key into a bucket that holds
// many.
func BenchmarkS3PutInto(b *testing.B) {
	for _, keys := range sizes(0, 100_000) {
		b.Run("keys="+strconv.Itoa(keys), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			fillBucket(c, keys)
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				c.must(s3Op(http.MethodPut, "/bench/new-"+strconv.Itoa(i), []byte("x")))
			}
		})
	}
}
