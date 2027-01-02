// Package fuzzseed is what fuzz, property and cost tests share: the request
// bodies of the Smithy protocol compliance corpus
// (third_party/smithy-protocol-tests), the requests recorded from AWS
// (testdata/parity), draws for the rapid properties run as fuzz targets, the
// repository root that fixtures are read from, and the bytes a call
// allocates. Only tests and their support packages import it.
package fuzzseed

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"flag"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/parity"
)

// Root is the repository root, the nearest parent directory of the test's
// package that holds go.mod.
func Root(tb testing.TB) string {
	tb.Helper()
	dir, err := os.Getwd()
	if err != nil {
		tb.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			tb.Fatal("no parent directory holds go.mod; run the test from its package directory")
		}
		dir = parent
	}
}

// CorpusRequest is the wire form of one request case of the protocol
// compliance corpus, malformed cases included.
type CorpusRequest struct {
	ID     string
	Method string
	// Target is the request URI with its query string.
	Target string
	Header http.Header
	// Body is the exact bytes; the corpus's base64 is decoded for CBOR.
	Body []byte
}

// corpusCase is a case as the httpRequestTests, httpResponseTests and
// httpMalformedRequestTests traits hold it: a malformed case nests its
// request.
type corpusCase struct {
	ID       string `json:"id"`
	Protocol string `json:"protocol"`
	corpusHTTP
	Request *corpusHTTP `json:"request"`
}

type corpusHTTP struct {
	Method      string            `json:"method"`
	URI         string            `json:"uri"`
	QueryParams []string          `json:"queryParams"`
	Headers     map[string]string `json:"headers"`
	Body        string            `json:"body"`
}

// CorpusRequests returns every request and malformed-request case of the
// named protocol ("rpcv2Cbor", "awsQuery", ...), in shape order so that a
// seed keeps its number from run to run.
func CorpusRequests(tb testing.TB, protocol string) []CorpusRequest {
	tb.Helper()
	return corpusCases(tb, protocol, "smithy.test#httpRequestTests", "smithy.test#httpMalformedRequestTests")
}

// CorpusBodies returns the body of every case of the named protocol that
// has one, responses included, in shape order.
func CorpusBodies(tb testing.TB, protocol string) [][]byte {
	tb.Helper()
	var out [][]byte
	for _, c := range corpusCases(tb, protocol, "smithy.test#httpRequestTests", "smithy.test#httpMalformedRequestTests", "smithy.test#httpResponseTests") {
		if len(c.Body) > 0 {
			out = append(out, c.Body)
		}
	}
	return out
}

func corpusCases(tb testing.TB, protocol string, traits ...string) []CorpusRequest {
	tb.Helper()
	raw, err := os.ReadFile(filepath.Join(Root(tb), "third_party", "smithy-protocol-tests", "model.json"))
	if err != nil {
		tb.Fatalf("reading the protocol corpus: %v", err)
	}
	var model struct {
		Shapes map[string]struct {
			Traits map[string]json.RawMessage `json:"traits"`
		} `json:"shapes"`
	}
	if err := json.Unmarshal(raw, &model); err != nil {
		tb.Fatalf("parsing the protocol corpus: %v", err)
	}
	var out []CorpusRequest
	for _, name := range slices.Sorted(maps.Keys(model.Shapes)) {
		for _, trait := range traits {
			text, ok := model.Shapes[name].Traits[trait]
			if !ok {
				continue
			}
			var cases []corpusCase
			if err := json.Unmarshal(text, &cases); err != nil {
				tb.Fatalf("parsing %s on %s: %v", trait, name, err)
			}
			for _, c := range cases {
				if _, p, _ := strings.Cut(c.Protocol, "#"); p == protocol {
					out = append(out, c.request(tb, protocol))
				}
			}
		}
	}
	if len(out) == 0 {
		tb.Fatalf("the protocol corpus holds no %s case; its layout changed", protocol)
	}
	return out
}

func (c corpusCase) request(tb testing.TB, protocol string) CorpusRequest {
	tb.Helper()
	h := c.corpusHTTP
	if c.Request != nil {
		h = *c.Request
	}
	target := h.URI
	if len(h.QueryParams) > 0 {
		target += "?" + strings.Join(h.QueryParams, "&")
	}
	body := []byte(h.Body)
	if protocol == "rpcv2Cbor" {
		b, err := base64.StdEncoding.DecodeString(h.Body)
		if err != nil {
			tb.Fatalf("case %s: body is not base64: %v", c.ID, err)
		}
		body = b
	}
	header := http.Header{}
	for k, v := range h.Headers {
		header.Set(k, v)
	}
	return CorpusRequest{ID: c.ID, Method: h.Method, Target: target, Header: header, Body: body}
}

// Recorded is one request of a recorded exchange.
type Recorded struct {
	// Path is the fixture's path under testdata/parity, such as
	// s3/R12/12-lifecycle-expiration-0.json.
	Path    string
	Request parity.Request
}

// RecordedRequests returns every request recorded from AWS for service, a
// directory of testdata/parity, whose body the capture kept.
func RecordedRequests(tb testing.TB, service string) []Recorded {
	tb.Helper()
	root := os.DirFS(filepath.Join(Root(tb), "testdata", "parity"))
	var out []Recorded
	err := fs.WalkDir(root, service, func(path string, d fs.DirEntry, err error) error {
		// A scenario.json beside the recordings says how to replay them.
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") || d.Name() == "scenario.json" {
			return err
		}
		f, err := parity.ReadFixture(root, path)
		if err != nil {
			return err
		}
		for _, x := range f.Exchanges {
			if x.Request == nil {
				continue
			}
			if _, ok := Bytes(x.Request.Body); ok {
				out = append(out, Recorded{Path: path, Request: *x.Request})
			}
		}
		return nil
	})
	if err != nil {
		tb.Fatalf("reading testdata/parity/%s: %v", service, err)
	}
	if len(out) == 0 {
		tb.Fatalf("testdata/parity/%s holds no recorded request", service)
	}
	return out
}

// Fuzzing reports whether go test runs with -fuzz. A target whose corpus and
// recorded seeds repeat what other tests replay adds them only then, after
// the seeds of every run, so that those keep their numbers.
func Fuzzing() bool {
	f := flag.Lookup("test.fuzz")
	return f != nil && f.Value.String() != ""
}

// Draws is a seed for a rapid.MakeFuzz target, which reads eight bytes for
// each value the property draws and skips an input that runs out: pseudo-random
// bytes, always the same for seed.
func Draws(tb testing.TB, seed uint64) []byte {
	tb.Helper()
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], seed)
	b := make([]byte, 16<<10)
	if _, err := rand.NewChaCha8(key).Read(b); err != nil {
		tb.Fatal(err)
	}
	return b
}

// Bytes is a recorded body, and false when the capture kept only its length.
func Bytes(b parity.Body) ([]byte, bool) {
	switch b := b.(type) {
	case parity.NoBody:
		return nil, true
	case parity.TextBody:
		return []byte(b.Text), true
	case parity.BinaryBody:
		return b.Bytes, true
	case parity.OmittedBody, parity.UnrecordedBody:
	}
	return nil, false
}

// Allocated runs f and returns the bytes the process allocated while it
// ran, freed or not, so a parser that trusts a length its input declares
// shows here even when nothing is retained. Do not call it from a parallel
// test: other tests' allocations would count.
func Allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}
