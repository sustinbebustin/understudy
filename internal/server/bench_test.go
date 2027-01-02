package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/server"
)

// The end-to-end benchmarks. Each sends SigV4-signed requests, as an SDK
// encodes them, to the main listener's handler of a wired, serving emulator:
// the edge, the codec, the kernel pipeline, the journal and the service run
// as they do in serve, and so do timers and deliveries. The handler is
// called in process, so a profile shows the emulator rather than net/http
// and the loopback socket; BenchmarkLoopback measures what those add.
//
// They run only under -bench:
//
//	go test -run '^$' -bench '^BenchmarkSQSCycle$' ./internal/server
//
// Under -short each leaves out its largest sizes, whose setup takes most of
// a run; just bench-check runs every benchmark once that way.
//
// A benchmark signs a request it repeats once, before the clock starts, and
// a request that changes per operation inside it; auth.Sign is the client's
// work, which a profile leaves out with pprof -ignore 'auth\.Sign$'.

// benchHost is where the in-process requests claim to be sent.
const benchHost = "http://localhost:4566"

// benchAccountARN is the account and region part of the ARNs the benchmarks
// name, between the service and the resource.
const benchAccountARN = ":us-east-1:000000000000:"

// shortSize is the largest size a benchmark repeats for under -short.
const shortSize = 1_000

// sizes are the sizes a benchmark repeats for: all of them, or under -short
// those up to shortSize.
func sizes(all ...int) []int {
	if !testing.Short() {
		return all
	}
	return slices.DeleteFunc(slices.Clone(all), func(n int) bool { return n > shortSize })
}

// benchEnv is a serving emulator a benchmark drives.
type benchEnv struct {
	handler  http.Handler
	endpoint string
	// stop shuts the emulator down and waits until it has; the benchmark's
	// end calls it when the benchmark did not.
	stop func()
}

// newBenchEnv serves cfg on an ephemeral loopback port until the benchmark
// ends, without Docker and DynamoDB and with random ids.
func newBenchEnv(b *testing.B, cfg server.Config) *benchEnv {
	b.Helper()
	ready := make(chan server.Endpoints, 1)
	cfg.Docker, cfg.DynamoDB, cfg.LogOutput = server.DockerDisabled{}, server.DynamoDBDisabled{}, io.Discard
	cfg.OnReady = func(e server.Endpoints) { ready <- e }
	srv, err := server.New(cfg)
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	select {
	case e := <-ready:
		stop := sync.OnceFunc(func() {
			cancel()
			if err := <-served; err != nil {
				b.Errorf("Serve = %v, want a clean shutdown", err)
			}
		})
		b.Cleanup(stop)
		return &benchEnv{handler: srv.Handler(), endpoint: e.Main, stop: stop}
	case err := <-served:
		cancel()
		b.Fatalf("Serve returned %v before it was ready", err)
	}
	return nil
}

// benchCall is one signed request, ready to be sent any number of times.
type benchCall struct {
	method string
	url    *url.URL
	header http.Header
	body   []byte
}

// signCall signs a request of service for target, a path and query, as s.
func signCall(s signer, service, method, target string, header http.Header, body []byte) benchCall {
	req := httptest.NewRequestWithContext(context.Background(), method, benchHost+target, bytes.NewReader(body))
	maps.Copy(req.Header, header)
	auth.Sign(req, body, s.scoped(service), time.Now())
	return benchCall{method: method, url: req.URL, header: req.Header, body: body}
}

// jsonOp signs an awsJson request; target is the X-Amz-Target value.
func jsonOp(s signer, service, version, target string, body []byte) benchCall {
	return signCall(s, service, http.MethodPost, "/", http.Header{
		"Content-Type": {"application/x-amz-json-" + version},
		"X-Amz-Target": {target},
	}, body)
}

// queryOp signs an awsQuery request.
func queryOp(s signer, service string, form url.Values) benchCall {
	return signCall(s, service, http.MethodPost, "/", http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}, []byte(form.Encode()))
}

// benchClient sends calls to a benchEnv's handler and keeps the last
// answer, reusing its buffers. A parallel benchmark gives each goroutine its
// own.
type benchClient struct {
	b       testing.TB
	handler http.Handler
	header  http.Header
	status  int
	body    bytes.Buffer
}

func (e *benchEnv) client(b *testing.B) *benchClient {
	b.Helper()
	return &benchClient{b: b, handler: e.handler, header: http.Header{}}
}

// Header, WriteHeader and Write make the client the http.ResponseWriter of
// its own calls.
func (c *benchClient) Header() http.Header { return c.header }

func (c *benchClient) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *benchClient) Write(p []byte) (int, error) {
	c.WriteHeader(http.StatusOK)
	return c.body.Write(p)
}

// in is a client of the same emulator that reports its failures on b, for a
// sub-benchmark of the one that set the emulator up.
func (c *benchClient) in(b *testing.B) *benchClient {
	b.Helper()
	return &benchClient{b: b, handler: c.handler, header: http.Header{}}
}

// try sends call and returns the answer's status; the body stays in c.body
// until the next call.
func (c *benchClient) try(call benchCall) int {
	clear(c.header)
	c.status = 0
	c.body.Reset()
	req := &http.Request{
		Method: call.method, URL: call.url, Host: call.url.Host, RequestURI: call.url.RequestURI(),
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: call.header.Clone(), Body: io.NopCloser(bytes.NewReader(call.body)), ContentLength: int64(len(call.body)),
		RemoteAddr: "127.0.0.1:50000",
	}
	c.handler.ServeHTTP(c, req)
	return c.status
}

// do is try for a call that must succeed. It reports a failure with Errorf
// and false, which a RunParallel goroutine may use where Fatalf is not
// allowed.
func (c *benchClient) do(call benchCall) bool {
	if status := c.try(call); status/100 != 2 {
		c.b.Errorf("%s %s %s = %d %s", call.method, call.url, call.header.Get("X-Amz-Target"), status, c.body.Bytes())
		return false
	}
	return true
}

// must is do on the benchmark's own goroutine.
func (c *benchClient) must(call benchCall) {
	c.b.Helper()
	if !c.do(call) {
		c.b.FailNow()
	}
}

// member is the string after "name":" in the last answer's JSON body, up to
// the next quote; empty when the answer has none. Handles, ids and tokens
// hold no escape, and a scan keeps the client's decoding out of the figures.
func (c *benchClient) member(name string) string {
	v, _, _ := cutMember(c.body.Bytes(), name)
	return v
}

// members is every string member would find in the last answer, in order.
func (c *benchClient) members(name string) []string {
	var out []string
	rest := c.body.Bytes()
	for {
		v, after, ok := cutMember(rest, name)
		if !ok {
			return out
		}
		out, rest = append(out, v), after
	}
}

// cutMember is the first string member name of body and what follows it.
func cutMember(body []byte, name string) (value string, after []byte, ok bool) {
	_, rest, ok := bytes.Cut(body, []byte(`"`+name+`":"`))
	if !ok {
		return "", nil, false
	}
	v, after, ok := bytes.Cut(rest, []byte(`"`))
	return string(v), after, ok
}

// wantCount fails the benchmark unless the last answer holds text want
// times, which shows that the requests did the work they are named for.
func (c *benchClient) wantCount(text string, want int) {
	c.b.Helper()
	if got := bytes.Count(c.body.Bytes(), []byte(text)); got != want {
		c.b.Fatalf("the last answer holds %s %d times, want %d: %.500s", text, got, want, c.body.Bytes())
	}
}

// settle waits until the emulator has no tracked work left: every delivery
// the earlier calls caused was made.
func (c *benchClient) settle() {
	c.b.Helper()
	u, err := url.Parse(benchHost + "/_understudy/v1/settle?timeout=60s")
	if err != nil {
		c.b.Fatal(err)
	}
	c.must(benchCall{method: http.MethodGet, url: u, header: http.Header{}})
}

// jsonBody encodes v as a request body.
func jsonBody(tb testing.TB, v any) []byte {
	tb.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		tb.Fatal(err)
	}
	return out
}

// benchText is n bytes of text that JSON and XML carry unescaped.
func benchText(n int) string {
	return strings.Repeat("0123456789abcdef", n/16+1)[:n]
}

// BenchmarkLoopback is one SendMessage and one GetParameter through a real
// HTTP client and the loopback listener, the figures to hold against
// BenchmarkSQSSend and BenchmarkSSMGetParameter for what net/http and the
// socket add.
func BenchmarkLoopback(b *testing.B) {
	env := newBenchEnv(b, server.Config{})
	c := env.client(b)
	q := newBenchQueue(b, c, "loopback", nil)
	c.must(jsonOp(dummy, "ssm", "1.1", "AmazonSSM.PutParameter", []byte(`{"Name":"/app/one","Value":"v","Type":"String"}`)))
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	b.Cleanup(client.CloseIdleConnections)
	for _, op := range []struct {
		name string
		call benchCall
	}{
		{"SendMessage", q.send(benchText(1024))},
		{"GetParameter", jsonOp(dummy, "ssm", "1.1", "AmazonSSM.GetParameter", []byte(`{"Name":"/app/one"}`))},
	} {
		b.Run(op.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				req, err := http.NewRequestWithContext(b.Context(), op.call.method, env.endpoint+"/", bytes.NewReader(op.call.body))
				if err != nil {
					b.Fatal(err)
				}
				req.Header, req.Host = op.call.header.Clone(), op.call.url.Host
				res, err := client.Do(req)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := io.Copy(io.Discard, res.Body); err != nil {
					b.Fatal(err)
				}
				if err := res.Body.Close(); err != nil || res.StatusCode != http.StatusOK {
					b.Fatalf("%s = %d, %v", op.name, res.StatusCode, err)
				}
			}
		})
	}
}

// BenchmarkSigV4 is one small request under each sigv4 mode, so their
// difference is what verifying a signature costs.
func BenchmarkSigV4(b *testing.B) {
	for _, m := range []struct {
		name string
		mode server.SigV4Mode
	}{{"parse-only", server.SigV4ParseOnly}, {"verify", server.SigV4Verify}} {
		b.Run(m.name, func(b *testing.B) {
			c := newBenchEnv(b, server.Config{SigV4: m.mode}).client(b)
			call := queryOp(dummy, "sts", url.Values{"Action": {"GetCallerIdentity"}, "Version": {"2011-06-15"}})
			b.ReportAllocs()
			for b.Loop() {
				c.must(call)
			}
		})
	}
}

// b64 is data as a JSON blob member.
func b64(data string) string { return base64.StdEncoding.EncodeToString([]byte(data)) }
