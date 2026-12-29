package server_test

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/basedomain"
	"github.com/sustinbebustin/understudy/internal/server"
)

// exposedServer is a server whose main listener is beyond loopback, with
// the base domains more after the default ones. It is never served: ask
// sends it requests, so no test opens a port to the network.
func exposedServer(t *testing.T, cfg server.Config, more ...basedomain.Domain) *server.Server {
	t.Helper()
	cfg.Listen, cfg.AdminToken, cfg.AWSAPI = netip.MustParseAddrPort("0.0.0.0:0"), "s3cret", server.AWSAPIUnauthenticated{}
	cfg.S3BaseDomains = append([]basedomain.Domain{{Name: "localhost", Loopback: true}, {Name: "s3.localhost", Loopback: true}}, more...)
	if cfg.LogOutput == nil {
		cfg.LogOutput = io.Discard
	}
	return newServer(t, cfg)
}

// ask sends the main listener a request for http://<host><target>, signed
// for service as an SDK signs it.
func ask(t *testing.T, srv *server.Server, service, method, host, target, body string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, "http://"+host+target, strings.NewReader(body))
	maps.Copy(r.Header, header)
	auth.Sign(r, []byte(body), dummy.scoped(service), time.Now())
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, r)
	return rec
}

// With a Compose service name as a base domain on an exposed listener, the
// requests an SDK addresses to <bucket>.<name> act on that bucket, as they
// do under localhost (ADR 0013, amendment 2026-12-29).
func TestVirtualHostedS3UnderANetworkBaseDomain(t *testing.T) {
	srv := exposedServer(t, server.Config{}, basedomain.Domain{Name: "understudy"})
	const bucket = "reports.understudy:4566"
	steps := []struct {
		name, method, host, target, body string
		status                           int
		contains                         string
	}{
		{"CreateBucket", http.MethodPut, bucket, "/", "", http.StatusOK, ""},
		{"HeadBucket", http.MethodHead, bucket, "/", "", http.StatusOK, ""},
		{"PutObject", http.MethodPut, bucket, "/hello.txt", "hello", http.StatusOK, ""},
		{"GetObject", http.MethodGet, bucket, "/hello.txt", "", http.StatusOK, "hello"},
		{"ListObjectsV2", http.MethodGet, bucket, "/?list-type=2", "", http.StatusOK, "<Name>reports</Name>"},
		{"ListObjectsV2, regional host", http.MethodGet, "reports.s3.us-east-1.understudy:4566", "/?list-type=2", "", http.StatusOK, "<Key>hello.txt</Key>"},
		{"GetObject, path style", http.MethodGet, "understudy:4566", "/reports/hello.txt", "", http.StatusOK, "hello"},
		{"DeleteBucket while it holds an object", http.MethodDelete, bucket, "/", "", http.StatusConflict, "BucketNotEmpty"},
		{"DeleteObject", http.MethodDelete, bucket, "/hello.txt", "", http.StatusNoContent, ""},
		{"DeleteBucket", http.MethodDelete, bucket, "/", "", http.StatusNoContent, ""},
		{"HeadBucket once deleted", http.MethodHead, bucket, "/", "", http.StatusNotFound, ""},
	}
	for _, s := range steps {
		rec := ask(t, srv, "s3", s.method, s.host, s.target, s.body, nil)
		if rec.Code != s.status || !strings.Contains(rec.Body.String(), s.contains) {
			t.Fatalf("%s = %d %s, want %d containing %q", s.name, rec.Code, rec.Body, s.status, s.contains)
		}
	}
}

// The network base domain serves no browser, whichever header marks one
// (DNS rebinding, ADR 0013); a loopback base domain still does.
func TestNetworkBaseDomainRefusesBrowsers(t *testing.T) {
	srv := exposedServer(t, server.Config{}, basedomain.Domain{Name: "understudy"}, basedomain.Domain{Name: "localhost.localstack.cloud", Loopback: true})
	for _, header := range []http.Header{{"Origin": {"http://localhost:3000"}}, {"Sec-Fetch-Site": {"none"}}} {
		if rec := ask(t, srv, "s3", http.MethodPut, "reports.understudy:4566", "/", "", header); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "DNS rebinding") {
			t.Errorf("CreateBucket on reports.understudy with %v = %d %s, want 403 naming DNS rebinding", header, rec.Code, rec.Body)
		}
		for _, host := range []string{"reports.s3.localhost:4566", "reports.localhost.localstack.cloud:4566"} {
			if rec := ask(t, srv, "s3", http.MethodPut, host, "/", "", header); rec.Code != http.StatusOK {
				t.Errorf("CreateBucket on %s with %v = %d %s, want 200", host, header, rec.Code, rec.Body)
			}
		}
	}
	if rec := ask(t, srv, "s3", http.MethodHead, "understudy:4566", "/reports", "", nil); rec.Code != http.StatusOK {
		t.Errorf("HeadBucket reports = %d, want the bucket the loopback names created", rec.Code)
	}
}

// The names a listener has been addressed by belong to no state: a reset of
// everything and a snapshot load both forget them, so a lookalike is advised
// about only once its parent is addressed again. A reset of one service
// keeps them.
func TestResetAndSnapshotLoadForgetSeenHosts(t *testing.T) {
	adminCall := func(t *testing.T, srv *server.Server, method, path, contentType string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), method, "http://localhost:4566"+admin.Prefix+path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer s3cret")
		r.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d %s", method, path, rec.Code, rec.Body)
		}
		return rec
	}
	for _, tc := range []struct {
		name string
		do   func(t *testing.T, srv *server.Server)
		want int
	}{
		{"nothing between", func(*testing.T, *server.Server) {}, 1},
		{"reset of one service", func(t *testing.T, srv *server.Server) {
			t.Helper()
			adminCall(t, srv, http.MethodPost, "/reset", "application/json", []byte(`{"services":["sqs"]}`))
		}, 1},
		{"reset", func(t *testing.T, srv *server.Server) {
			t.Helper()
			adminCall(t, srv, http.MethodPost, "/reset", "application/json", []byte(`{}`))
		}, 0},
		{"snapshot load", func(t *testing.T, srv *server.Server) {
			t.Helper()
			saved := adminCall(t, srv, http.MethodPost, "/snapshots", "", nil)
			adminCall(t, srv, http.MethodPut, "/snapshots", "application/x-tar", saved.Body.Bytes())
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &lockedBuffer{}
			srv := exposedServer(t, server.Config{LogOutput: logs})
			warned := func() int { return strings.Count(logs.String(), "looks virtual-hosted") }
			ask(t, srv, "s3", http.MethodGet, "understudy:4566", "/", "", nil)
			tc.do(t, srv)
			ask(t, srv, "s3", http.MethodGet, "reports.understudy:4566", "/hello.txt", "", nil)
			if got := warned(); got != tc.want {
				t.Fatalf("%d warnings about reports.understudy, want %d:\n%s", got, tc.want, logs.String())
			}
			ask(t, srv, "s3", http.MethodGet, "understudy:4566", "/", "", nil)
			ask(t, srv, "s3", http.MethodGet, "reports.understudy:4566", "/hello.txt", "", nil)
			if got := warned(); got != 1 {
				t.Errorf("%d warnings once the parent is addressed again, want 1:\n%s", got, logs.String())
			}
		})
	}
}

// <api-id>.execute-api.<name> is the API's data plane under a network base
// domain: the API answers its own 404 for a route it does not have.
func TestExecuteAPIUnderANetworkBaseDomain(t *testing.T) {
	srv := exposedServer(t, server.Config{}, basedomain.Domain{Name: "understudy"})
	created := ask(t, srv, "apigateway", http.MethodPost, "understudy:4566", "/v2/apis", `{"name":"pets","protocolType":"HTTP"}`, http.Header{"Content-Type": {"application/json"}})
	var api struct {
		ID string `json:"apiId"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &api); err != nil || api.ID == "" {
		t.Fatalf("CreateApi = %d %s (%v)", created.Code, created.Body, err)
	}
	if rec := ask(t, srv, "apigateway", http.MethodPost, "understudy:4566", "/v2/apis/"+api.ID+"/stages", `{"stageName":"$default"}`, http.Header{"Content-Type": {"application/json"}}); rec.Code != http.StatusCreated {
		t.Fatalf("CreateStage = %d %s", rec.Code, rec.Body)
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+api.ID+".execute-api.understudy:4566/none", http.NoBody)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, r)
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusNotFound || got != `{"message":"Not Found"}` {
		t.Errorf("GET on the API's host = %d %s, want API Gateway's 404 {\"message\":\"Not Found\"}", rec.Code, got)
	}
}
