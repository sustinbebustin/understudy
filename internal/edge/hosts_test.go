package edge_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/edge"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/server"
	s3svc "github.com/sustinbebustin/understudy/internal/service/s3"
)

// hostFront is an exposed listener with the default base domains, the
// one-route S3 of rest_test.go, S3's real codec and its own answer to an
// unmatched route, whose logs it keeps.
type hostFront struct {
	*front
	logs bytes.Buffer
	seen edge.SeenHosts
}

func newHostFront(t *testing.T, network ...string) *hostFront {
	t.Helper()
	f := &hostFront{}
	f.front = newFrontWith(t, server.Codecs(), func(o *edge.Options) {
		o.Hosts = edge.NetworkHosts{}
		o.S3BaseDomains = baseDomains([]string{"localhost", "s3.localhost"}, network)
		o.SeenHosts = &f.seen
		o.UnmatchedRoute = map[ref.ServiceID]func(*http.Request) (*awserr.Error, bool){"s3": s3svc.UnmatchedRoute}
		o.Log = slog.New(slog.NewJSONHandler(&f.logs, nil))
	}, s3())
	return f
}

// get sends an unsigned GET of target to host.
func (f *hostFront) get(t *testing.T, host, target string) *httptest.ResponseRecorder {
	t.Helper()
	r := request(t, http.MethodGet, target, nil, "", "")
	r.Host = host
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, r)
	return rec
}

// advice returns the text of each host-not-base-domain advisory, after
// checking that the log carries as many warnings of the same.
func (f *hostFront) advice(t *testing.T) []string {
	t.Helper()
	var texts []string
	events := f.journal.Query(journal.Filter{Kind: journal.KindAdvisory, Limit: 10_000}).Events
	for i := range events {
		if a, ok := events[i].Detail.(journal.Advisory); ok && a.Kind == journal.AdvisoryHostNotBaseDomain {
			texts = append(texts, a.Text)
		}
	}
	if warned := len(f.warnings()); warned != len(texts) {
		t.Errorf("%d warnings, want one for each of the %d advisories:\n%s", warned, len(texts), &f.logs)
	}
	return texts
}

// warnings returns the log's lines about requests that look virtual-hosted.
func (f *hostFront) warnings() []string {
	var out []string
	for line := range strings.Lines(f.logs.String()) {
		if strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, "looks virtual-hosted") {
			out = append(out, line)
		}
	}
	return out
}

// A path-style S3 request whose Host puts a label in front of a name the
// listener has been addressed by looks virtual-hosted under a name that is
// no base domain: it is served as sent, and said once per Host in the log
// and in the journal, naming both names and both fixes (ADR 0013, amendment
// 2026-12-29).
func TestVirtualHostLookalikeIsAdvisedOncePerHost(t *testing.T) {
	f := newHostFront(t)
	f.get(t, "understudy:4566", "/reports")
	if got := f.advice(t); len(got) != 0 {
		t.Fatalf("a path-style request to understudy:4566 is advised: %q", got)
	}
	for range 2 {
		if rec := f.get(t, "Reports.understudy:4566", "/hello.txt"); rec.Code != http.StatusNotImplemented {
			t.Fatalf("the lookalike answers %d %s, want the path-style ListObjects route's 501", rec.Code, rec.Body)
		}
	}
	got := f.advice(t)
	if len(got) != 1 {
		t.Fatalf("two requests to one Host journal %d advisories, want 1: %q", len(got), got)
	}
	for _, want := range []string{`"reports.understudy"`, `"understudy"`, "s3.baseDomains", "path-style"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("advisory %q does not name %s", got[0], want)
		}
	}
	for _, want := range []string{`"host":"reports.understudy"`, `"parent":"understudy"`, "s3.baseDomains", "path-style"} {
		if line := f.warnings()[0]; !strings.Contains(line, want) {
			t.Errorf("warning %s does not carry %s", line, want)
		}
	}
	f.get(t, "invoices.understudy:4566", "/hello.txt")
	if got := f.advice(t); len(got) != 2 {
		t.Errorf("another Host brings the advisories to %d, want 2: %q", len(got), got)
	}
}

// The advisory belongs to the call it is about: its cause is the call's
// event, whose trace shows both.
func TestVirtualHostLookalikeAdvisoryIsCausedByItsCall(t *testing.T) {
	f := newHostFront(t)
	f.get(t, "understudy:4566", "/reports")
	f.get(t, "reports.understudy:4566", "/hello.txt")
	calls := f.journal.Query(journal.Filter{Kind: journal.KindAPICall}).Events
	advisories := f.journal.Query(journal.Filter{Kind: journal.KindAdvisory}).Events
	if len(calls) != 2 || len(advisories) != 1 {
		t.Fatalf("journaled %d calls and %d advisories, want 2 and 1", len(calls), len(advisories))
	}
	if parent := advisories[0].Cause.Parent; parent != calls[1].ID {
		t.Errorf("the advisory's parent is event %d, want the call's, %d", parent, calls[1].ID)
	}
}

// Every condition must hold: a dotted name is a legitimate path-style
// endpoint until the name under it was a Host, and an address, a local name
// and a name under a base domain are never lookalikes.
func TestLegitimateHostsAreNotAdvised(t *testing.T) {
	cases := []struct {
		name        string
		baseDomains []string
		hosts       []string
	}{
		{"a dotted endpoint whose parent was never a Host", nil, []string{"understudy.internal:4566"}},
		{"the parent seen only afterwards", nil, []string{"reports.understudy:4566", "understudy:4566"}},
		{"an IPv4 literal", nil, []string{"0.0.1:4566", "127.0.0.1:4566"}},
		{"a name under localhost", nil, []string{"localhost:4566", "x.localhost:4566", "a.x.localhost:4566"}},
		{"a name under a base domain", []string{"understudy"}, []string{"understudy:4566", "reports.understudy:4566"}},
		{"a base domain itself", []string{"s3api.understudy"}, []string{"understudy:4566", "s3api.understudy:4566"}},
		{"a label no bucket can have", nil, []string{"understudy:4566", "s3.understudy:4566"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newHostFront(t, c.baseDomains...)
			for _, host := range c.hosts {
				f.get(t, host, "/reports")
				if rec := f.get(t, host, "/a/b/c"); strings.Contains(rec.Body.String(), "virtual-hosted") {
					t.Errorf("Host %s: the answer names addressing style: %s", host, rec.Body)
				}
			}
			if got := f.advice(t); len(got) != 0 {
				t.Errorf("Hosts %q are advised: %q", c.hosts, got)
			}
		})
	}
}

// Only a path-style S3 request is advised: another service's request has
// no bucket to put in front of the name.
func TestOtherServicesAreNotAdvised(t *testing.T) {
	f := newHostFront(t)
	f.get(t, "understudy:4566", "/reports")
	r := request(t, http.MethodPost, "/", jsonHeader("AmazonSQS.ListQueues", "application/x-amz-json-1.0"), `{}`, "sqs")
	r.Host = "sqs-main.understudy:4566"
	f.handler.ServeHTTP(httptest.NewRecorder(), r)
	if got := f.advice(t); len(got) != 0 {
		t.Errorf("an SQS call is advised about S3 addressing: %q", got)
	}
}

// A lookalike that matches no path-style operation, such as CreateBucket's
// PUT /, is told about addressing style each time, and the log does not
// blame the client's version. Any other unmatched request keeps its answer.
func TestUnmatchedVirtualHostLookalikeNamesAddressingStyle(t *testing.T) {
	f := newHostFront(t)
	put := func(host string) *httptest.ResponseRecorder {
		r := request(t, http.MethodPut, "/", nil, "", "s3")
		r.Host = host
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, r)
		return rec
	}
	if rec := put("understudy:4566"); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "virtual-hosted") {
		t.Errorf("PUT / on understudy = %d %s, want the plain unknown operation", rec.Code, rec.Body)
	}
	f.logs.Reset()
	for range 2 {
		rec := put("reports.understudy:4566")
		body := rec.Body.String()
		if rec.Code != http.StatusBadRequest || !strings.Contains(body, "UnknownOperationException") {
			t.Fatalf("PUT / on reports.understudy = %d %s, want 400 UnknownOperationException", rec.Code, body)
		}
		for _, want := range []string{"looks virtual-hosted", "reports.understudy", "s3.baseDomains", "path-style"} {
			if !strings.Contains(body, want) {
				t.Errorf("PUT / on reports.understudy = %s, want the message to say %q", body, want)
			}
		}
	}
	if got := f.advice(t); len(got) != 1 {
		t.Errorf("advisories = %q, want 1", got)
	}
	if strings.Contains(f.logs.String(), "vendored Smithy model") {
		t.Errorf("the log blames the client's version for its addressing style:\n%s", &f.logs)
	}
}

// S3's own answer to a method no object route takes keeps its identity and
// names addressing style under the same condition.
func TestUnmatchedRouteAnswerNamesAddressingStyle(t *testing.T) {
	f := newHostFront(t)
	if rec := f.get(t, "understudy:4566", "/a/b"); rec.Code != http.StatusMethodNotAllowed || !strings.Contains(rec.Body.String(), "not allowed") {
		t.Fatalf("GET /a/b on understudy = %d %s, want the service's own 405", rec.Code, rec.Body)
	}
	if rec := f.get(t, "reports.understudy:4566", "/a/b"); rec.Code != http.StatusMethodNotAllowed || !strings.Contains(rec.Body.String(), "looks virtual-hosted") {
		t.Errorf("GET /a/b on reports.understudy = %d %s, want 405 naming addressing style", rec.Code, rec.Body)
	}
}

// S3's 501 for a browser form upload, POST Object, is its own answer too:
// under the same condition it keeps its identity and names addressing
// style, and either way the call is journaled as s3.PostObject, the
// operation the request was read as.
func TestUnmatchedFormUploadNamesAddressingStyle(t *testing.T) {
	f := newHostFront(t)
	upload := func(host string) *httptest.ResponseRecorder {
		r := request(t, http.MethodPost, "/a", http.Header{"Content-Type": {"multipart/form-data; boundary=b"}}, "--b--\r\n", "")
		r.Host = host
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, r)
		return rec
	}
	if rec := upload("understudy:4566"); rec.Code != http.StatusNotImplemented || !strings.Contains(rec.Body.String(), "POST Object") {
		t.Fatalf("a form upload to /a on understudy = %d %s, want the service's own 501 naming POST Object", rec.Code, rec.Body)
	}
	rec := upload("reports.understudy:4566")
	if body := rec.Body.String(); rec.Code != http.StatusNotImplemented || !strings.Contains(body, "<Code>NotImplemented</Code>") || !strings.Contains(body, "looks virtual-hosted") {
		t.Errorf("a form upload to /a on reports.understudy = %d %s, want 501 NotImplemented naming addressing style", rec.Code, body)
	}
	calls := f.journal.Query(journal.Filter{Kind: journal.KindAPICall}).Events
	if len(calls) != 2 {
		t.Fatalf("journaled %d calls, want 2", len(calls))
	}
	for i := range calls {
		if call, ok := calls[i].Detail.(journal.APICall); !ok || call.Op != (ref.OperationID{Service: "s3", Name: "PostObject"}) {
			t.Errorf("call %d was journaled as %+v, want s3.PostObject", i, calls[i].Detail)
		}
	}
}

// The Hosts remembered are bounded, since clients choose them: past the
// bound a new Host is neither a parent nor advised about, rather than
// advised about every time, and an advised one stays quiet.
func TestSeenHostsAreBounded(t *testing.T) {
	f := newHostFront(t)
	f.get(t, "understudy:4566", "/reports")
	const hosts = 5000
	bucket := func(i int) string { return "bucket-" + strconv.Itoa(i) + ".understudy:4566" }
	for i := range hosts {
		f.get(t, bucket(i), "/hello.txt")
	}
	advised := len(f.advice(t))
	if advised == 0 || advised >= hosts {
		t.Fatalf("%d Hosts bring %d advisories, want some and a bound", hosts, advised)
	}
	f.get(t, bucket(0), "/hello.txt")
	f.get(t, bucket(hosts-1), "/hello.txt")
	f.get(t, "late:4566", "/reports")
	f.get(t, "reports.late:4566", "/hello.txt")
	if got := len(f.advice(t)); got != advised {
		t.Errorf("requests past the bound bring the advisories from %d to %d, want no more", advised, got)
	}
}

// Forget empties the memory, as a reset or a snapshot load does; a parent
// counts again once it is addressed again.
func TestSeenHostsForget(t *testing.T) {
	f := newHostFront(t)
	f.get(t, "understudy:4566", "/reports")
	f.seen.Forget()
	f.get(t, "reports.understudy:4566", "/hello.txt")
	if got := f.advice(t); len(got) != 0 {
		t.Errorf("a forgotten parent is still advised about: %q", got)
	}
	f.get(t, "understudy:4566", "/reports")
	f.get(t, "reports.understudy:4566", "/hello.txt")
	if got := f.advice(t); len(got) != 1 {
		t.Errorf("advisories once the parent is addressed again = %q, want 1", got)
	}
}
