package lambda_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/access"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/edge"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/server"
	"github.com/sustinbebustin/understudy/internal/service/lambda"
	"github.com/sustinbebustin/understudy/internal/service/lambda/furl"
	"github.com/sustinbebustin/understudy/internal/service/lambda/pool/pooltest"
	"github.com/sustinbebustin/understudy/internal/service/lambda/runtimeapi"
)

// urlHarness is the Execution with its function URLs bound, behind the
// edge.
type urlHarness struct {
	*execHarness
	edge *edge.Handler
}

// runURLs runs fn against function URLs behind an edge that parses
// signatures without verifying them (sigv4 parse).
func runURLs(t *testing.T, handler pooltest.Handler, fn func(h *urlHarness)) {
	t.Helper()
	runURLsBehind(t, handler, func(*edge.Options) {}, fn)
}

// runVerifiedURLs is runURLs behind an edge that verifies signatures with
// the server's codecs, as serve --sigv4 verify does.
func runVerifiedURLs(t *testing.T, handler pooltest.Handler, fn func(h *urlHarness)) {
	t.Helper()
	runURLsBehind(t, handler, func(o *edge.Options) {
		o.Verify, o.Codecs = true, server.Codecs()
	}, fn)
}

// runURLsBehind runs fn against function URLs behind an edge whose
// options adjust sets, on a kernel with opts.
func runURLsBehind(t *testing.T, handler pooltest.Handler, adjust func(*edge.Options), fn func(h *urlHarness), opts ...kerneltest.Option) {
	t.Helper()
	runExecOn(t, handler, opts, func(h *execHarness) {
		h.x.BindFunctionURLs(h.Deps(lambdaapi.Service()), lambda.FunctionURLOptions{})
		// The admin API shares the /_understudy/ prefix with the path
		// fallback, which must never reach it.
		admin := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			t.Errorf("the admin API received %s %s", r.Method, r.URL)
		})
		opts := edge.Options{
			Kernel: h.Kernel, Registry: h.Kernel.Registry(), Identity: h.Identity, Regions: aws.KnownRegions(), Listener: ref.ListenerMain, Admin: admin,
		}
		adjust(&opts)
		e, err := edge.New(opts)
		if err != nil {
			t.Fatal(err)
		}
		fn(&urlHarness{execHarness: h, edge: e})
	})
}

// urlFunction is the function the URL tests serve.
const urlFunction = "fn"

// createURL creates urlFunction and its function URL with authType and
// returns the URL's host, port included.
func (h *urlHarness) createURL(authType lambdaapi.FunctionUrlAuthType) string {
	h.Helper()
	h.createFunction(urlFunction)
	out := call(h.harness, lambdaapi.OpCreateFunctionUrlConfig, &lambdaapi.CreateFunctionUrlConfigInput{FunctionName: urlFunction, AuthType: authType})
	host, ok := strings.CutPrefix(strings.TrimSuffix(out.FunctionUrl, "/"), "http://")
	if !ok {
		h.Fatalf("FunctionUrl = %q, want http://<host>/", out.FunctionUrl)
	}
	return host
}

// allowPublic adds the two statements that open urlFunction's AuthType
// NONE URL to everyone, as Terraform's aws_lambda_function_url does
// (lambda-api.md section 11).
func (h *urlHarness) allowPublic() {
	h.Helper()
	h.allowPublicURLAction()
	h.allowPublicInvokeViaURL()
}

// allowPublicURLAction adds the lambda:InvokeFunctionUrl statement, the
// only one AWS required before October 2025.
func (h *urlHarness) allowPublicURLAction() {
	h.Helper()
	call(h.harness, lambdaapi.OpAddPermission, &lambdaapi.AddPermissionInput{
		FunctionName: urlFunction, StatementId: "FunctionURLAllowPublicAccess", Action: "lambda:InvokeFunctionUrl", Principal: "*",
		FunctionUrlAuthType: new(lambdaapi.FunctionUrlAuthTypeNone),
	})
}

// allowPublicInvokeViaURL adds the lambda:InvokeFunction statement limited
// to invocations through a function URL.
func (h *urlHarness) allowPublicInvokeViaURL() {
	h.Helper()
	call(h.harness, lambdaapi.OpAddPermission, &lambdaapi.AddPermissionInput{
		FunctionName: urlFunction, StatementId: "FunctionURLAllowInvokeAction", Action: "lambda:InvokeFunction", Principal: "*",
		InvokedViaFunctionUrl: new(true),
	})
}

func (h *urlHarness) request(method, url, body string) *http.Request {
	h.Helper()
	return httptest.NewRequestWithContext(h.Context(), method, url, strings.NewReader(body))
}

// send runs r through the edge.
func (h *urlHarness) send(r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.edge.ServeHTTP(rec, r)
	return rec
}

// expect checks a response's status and body.
func expect(tb testing.TB, rec *httptest.ResponseRecorder, status int, body string) {
	tb.Helper()
	if rec.Code != status || rec.Body.String() != body {
		tb.Fatalf("response %d %s\nwant     %d %s", rec.Code, rec.Body, status, body)
	}
}

const forbidden = `{"Message":"Forbidden. For troubleshooting Function URL authorization issues, see: https://docs.aws.amazon.com/lambda/latest/dg/urls-auth.html"}`

// TestFunctionURLRequestEventGolden sends the Lambda guide's example
// request (lambda-events.md 7.3) through the edge to a function that
// echoes its event, which the URL answers as the JSON body. The request
// carries no trace, so x-amzn-trace-id is the Root of the trace the
// function ran under (R13 01-logged-events).
func TestFunctionURLRequestEventGolden(t *testing.T) {
	var mu sync.Mutex
	var trace string
	echo := func(ctx context.Context, inv runtimeapi.Invocation) (runtimeapi.Outcome, error) {
		mu.Lock()
		trace = inv.TraceID
		mu.Unlock()
		return pooltest.Echo(ctx, inv)
	}
	runURLs(t, echo, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.allowPublic()
		r := h.request(http.MethodPost, "http://"+host+"/my/path?parameter1=value1&parameter1=value2&parameter2=value", "Hello from client!")
		r.Header.Set("Content-Type", "text/plain")
		r.Header.Set("Header1", "value1")
		r.Header.Add("Header2", "value1")
		r.Header.Add("Header2", "value2")
		r.Header.Add("Cookie", "cookie1")
		r.Header.Add("Cookie", "cookie2")
		r.Header.Set("User-Agent", "agent")
		rec := h.send(r)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("response %d %q %s, want 200 application/json", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
		}
		raw, err := os.ReadFile("furl/testdata/request-edge.json")
		if err != nil {
			t.Fatal(err)
		}
		id, _, _ := strings.Cut(host, ".")
		requestID := rec.Header().Get("X-Amzn-Requestid")
		mu.Lock()
		ran := trace
		mu.Unlock()
		if ran == "" {
			t.Fatal("the function ran without a trace id")
		}
		eventTrace, _, _ := strings.Cut(ran, ";")
		want := strings.NewReplacer("{{URL_ID}}", id, "{{REQUEST_ID}}", requestID, "{{TRACE_ID}}", eventTrace).Replace(string(raw))
		var compact bytes.Buffer
		if err := json.Compact(&compact, []byte(want)); err != nil {
			t.Fatal(err)
		}
		if rec.Body.String() != compact.String() {
			t.Errorf("event\n%s\nwant\n%s", rec.Body, compact.String())
		}
		if inv := h.invocations(); len(inv) != 1 || requestID == "" {
			t.Errorf("Invocation events = %d with request id %q, want one invocation answering with its id", len(inv), requestID)
		}
	})
}

// A client's X-Amzn-Trace-Id is the trace the function runs under; the
// event reports its Root alone, as on AWS (R13 01-logged-events).
func TestFunctionURLRunsUnderTheClientsTrace(t *testing.T) {
	const clientTrace = "Root=1-67891233-abcdef012345678912345678;Parent=463ac35c9f6413ad;Sampled=1"
	var mu sync.Mutex
	var ran string
	echo := func(ctx context.Context, inv runtimeapi.Invocation) (runtimeapi.Outcome, error) {
		mu.Lock()
		ran = inv.TraceID
		mu.Unlock()
		return pooltest.Echo(ctx, inv)
	}
	runURLs(t, echo, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.allowPublic()
		r := h.request(http.MethodGet, "http://"+host+"/", "")
		r.Header.Set("X-Amzn-Trace-Id", clientTrace)
		rec := h.send(r)
		var ev struct {
			Headers map[string]string `json:"headers"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &ev); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("response %d %s, want 200 echoing the event", rec.Code, rec.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		const wantRoot = "Root=1-67891233-abcdef012345678912345678"
		if ev.Headers["x-amzn-trace-id"] != wantRoot || ran != clientTrace {
			t.Errorf("event x-amzn-trace-id %q, function trace %q; want %q and %q", ev.Headers["x-amzn-trace-id"], ran, wantRoot, clientTrace)
		}
	})
}

func TestFunctionURLWithAuthTypeNoneNeedsAPublicPolicyStatement(t *testing.T) {
	runURLs(t, pooltest.Echo, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		rec := h.send(h.request(http.MethodGet, "http://"+host+"/", ""))
		expect(t, rec, http.StatusForbidden, forbidden)
		if rec.Header().Get("X-Amzn-Errortype") != "AccessDeniedException" || rec.Header().Get("X-Amzn-Requestid") == "" {
			t.Errorf("headers %v, want x-amzn-ErrorType AccessDeniedException and a request id", rec.Header())
		}
		if n := len(h.started()); n != 0 {
			t.Errorf("a refused request started %d containers", n)
		}
		// Since October 2025 the lambda:InvokeFunctionUrl statement alone
		// no longer opens the URL.
		h.allowPublicURLAction()
		expect(t, h.send(h.request(http.MethodGet, "http://"+host+"/", "")), http.StatusForbidden, forbidden)
		h.allowPublicInvokeViaURL()
		rec = h.send(h.request(http.MethodGet, "http://"+host+"/", ""))
		var ev struct {
			RawPath string `json:"rawPath"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &ev); rec.Code != http.StatusOK || err != nil || ev.RawPath != "/" {
			t.Errorf("with the statement: %d %s, want 200 echoing the event", rec.Code, rec.Body)
		}
	})
}

func TestFunctionURLOfAnUnknownIDIsForbiddenWithANullMessage(t *testing.T) {
	runURLs(t, pooltest.Echo, func(h *urlHarness) {
		rec := h.send(h.request(http.MethodGet, "http://nosuchurl.lambda-url.us-east-1.localhost:4566/", ""))
		expect(t, rec, http.StatusForbidden, `{"Message":null}`)
		if rec.Header().Get("X-Amzn-Errortype") != "AccessDeniedException" || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("headers %v, want x-amzn-ErrorType AccessDeniedException, application/json", rec.Header())
		}
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.allowPublic()
		other := strings.Replace(host, "us-east-1", "eu-west-1", 1)
		expect(t, h.send(h.request(http.MethodGet, "http://"+other+"/", "")), http.StatusForbidden, `{"Message":null}`)
	})
}

// A deleted function URL, directly or with its alias or function, answers
// the Forbidden help message, unlike an id never minted
// (test_lambda_url_persists_after_alias_delete).
func TestFunctionURLOfADeletedConfigurationIsForbidden(t *testing.T) {
	runURLs(t, pooltest.Echo, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.allowPublic()
		call(h.harness, lambdaapi.OpPublishVersion, &lambdaapi.PublishVersionInput{FunctionName: urlFunction})
		call(h.harness, lambdaapi.OpCreateAlias, &lambdaapi.CreateAliasInput{FunctionName: urlFunction, Name: "live", FunctionVersion: "1"})
		aliased := call(h.harness, lambdaapi.OpCreateFunctionUrlConfig, &lambdaapi.CreateFunctionUrlConfigInput{FunctionName: urlFunction, Qualifier: new("live"), AuthType: lambdaapi.FunctionUrlAuthTypeNone}).FunctionUrl

		call(h.harness, lambdaapi.OpDeleteAlias, &lambdaapi.DeleteAliasInput{FunctionName: urlFunction, Name: "live"})
		expect(t, h.send(h.request(http.MethodGet, aliased, "")), http.StatusForbidden, forbidden)
		call(h.harness, lambdaapi.OpDeleteFunctionUrlConfig, &lambdaapi.DeleteFunctionUrlConfigInput{FunctionName: urlFunction})
		expect(t, h.send(h.request(http.MethodGet, "http://"+host+"/", "")), http.StatusForbidden, forbidden)

		host = strings.TrimSuffix(strings.TrimPrefix(call(h.harness, lambdaapi.OpCreateFunctionUrlConfig, &lambdaapi.CreateFunctionUrlConfigInput{FunctionName: urlFunction, AuthType: lambdaapi.FunctionUrlAuthTypeNone}).FunctionUrl, "http://"), "/")
		call(h.harness, lambdaapi.OpDeleteFunction, &lambdaapi.DeleteFunctionInput{FunctionName: urlFunction})
		expect(t, h.send(h.request(http.MethodGet, "http://"+host+"/", "")), http.StatusForbidden, forbidden)
		if n := len(h.started()); n != 0 {
			t.Errorf("requests to deleted URLs started %d containers", n)
		}
	})
}

// The path fallback and the host form reach the same function through the
// edge, with the same URL and path (ARCHITECTURE.md 4.1 rules 1 and 2).
func TestFunctionURLPathFallbackAndHostFormReachTheSameFunction(t *testing.T) {
	runURLs(t, pooltest.Echo, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.allowPublic()
		id, _, _ := strings.Cut(host, ".")
		viaHost := h.send(h.request(http.MethodGet, "http://"+host+"/a/b?x=1", ""))
		viaPath := h.send(h.request(http.MethodGet, "http://127.0.0.1:4566"+furl.PathPrefix+id+"/a/b?x=1", ""))
		type seen struct {
			RawPath        string `json:"rawPath"`
			RawQuery       string `json:"rawQueryString"`
			RequestContext struct {
				APIID      string `json:"apiId"`
				DomainName string `json:"domainName"`
			} `json:"requestContext"`
		}
		var a, b seen
		if err := json.Unmarshal(viaHost.Body.Bytes(), &a); err != nil {
			t.Fatalf("host form: %d %s", viaHost.Code, viaHost.Body)
		}
		if err := json.Unmarshal(viaPath.Body.Bytes(), &b); err != nil {
			t.Fatalf("path fallback: %d %s", viaPath.Code, viaPath.Body)
		}
		if a != b || a.RawPath != "/a/b" || a.RawQuery != "x=1" || a.RequestContext.APIID != id || a.RequestContext.DomainName != id+".lambda-url.us-east-1.localhost" {
			t.Errorf("host form saw %+v, path fallback %+v; want the same URL and path", a, b)
		}
		events := h.invocations()
		if len(events) != 2 || invocationOf(t, events[0]).Function != invocationOf(t, events[1]).Function {
			t.Errorf("invocations = %d, want both forms to run fn", len(events))
		}
	})
}

// failing ends each invocation as its event's rawPath asks: a function
// error, a timeout or a malformed response.
func failing(_ context.Context, inv runtimeapi.Invocation) (runtimeapi.Outcome, error) {
	var ev struct {
		RawPath string `json:"rawPath"`
	}
	if err := json.Unmarshal(inv.Payload, &ev); err != nil {
		return nil, err
	}
	switch ev.RawPath {
	case "/error":
		return runtimeapi.FunctionError{Type: "Runtime.Unknown", Payload: []byte(`{"errorMessage":"boom"}`)}, nil
	case "/timeout":
		return runtimeapi.Timeout{After: inv.Timeout}, nil
	}
	return runtimeapi.Success{Payload: []byte(`{"statusCode":"teapot"}`)}, nil
}

// Each answers 502 Internal Server Error as application/json
// (lambda/R13/02-resp-raise.json, 02-resp-timeout.json, 02-resp-sc99.json).
func TestFunctionURLAnswersFunctionErrorsAndMalformedResponsesWith502(t *testing.T) {
	runURLs(t, failing, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.allowPublic()
		for _, path := range []string{"/error", "/timeout", "/malformed"} {
			rec := h.send(h.request(http.MethodGet, "http://"+host+path, ""))
			expect(t, rec, http.StatusBadGateway, "Internal Server Error")
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("%s: Content-Type = %q, want application/json", path, ct)
			}
		}
	})
}

// The function's structured answer becomes the HTTP response.
func TestFunctionURLSendsTheFunctionsStructuredResponse(t *testing.T) {
	answer := func(context.Context, runtimeapi.Invocation) (runtimeapi.Outcome, error) {
		return runtimeapi.Success{Payload: []byte(`{"statusCode":418,"headers":{"X-Tea":"pot"},"cookies":["a=1"],"body":"i'm a teapot"}`)}, nil
	}
	runURLs(t, answer, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.allowPublic()
		rec := h.send(h.request(http.MethodGet, "http://"+host+"/", ""))
		expect(t, rec, http.StatusTeapot, "i'm a teapot")
		if rec.Header().Get("X-Tea") != "pot" || rec.Header().Get("Set-Cookie") != "a=1" || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("headers %v, want X-Tea, Set-Cookie and the default application/json", rec.Header())
		}
	})
}

// streamed answers every invocation with payload, the bytes a runtime
// posted to the Runtime API.
func streamed(payload string) pooltest.Handler {
	return func(context.Context, runtimeapi.Invocation) (runtimeapi.Outcome, error) {
		return runtimeapi.Success{Payload: []byte(payload)}, nil
	}
}

// setInvokeMode sets the InvokeMode of urlFunction's URL.
func (h *urlHarness) setInvokeMode(mode lambdaapi.InvokeMode) {
	h.Helper()
	call(h.harness, lambdaapi.OpUpdateFunctionUrlConfig, &lambdaapi.UpdateFunctionUrlConfigInput{FunctionName: urlFunction, InvokeMode: &mode})
}

// httpIntegration is a response in the HTTP integration streaming format
// as aws-lambda-go's lambdaurl posts it: a JSON prelude, eight NUL bytes
// and the body, here binary with NUL bytes of its own
// (lambda-events.md 7.5).
const httpIntegration = `{"statusCode":401,"headers":{"Content-Type":"application/octet-stream","X-Tea":"pot"},"cookies":["a=1","b=2"]}` +
	"\x00\x00\x00\x00\x00\x00\x00\x00" + httpIntegrationBody

const httpIntegrationBody = "\x00\xff{\"title\":\"Unauthorized\"}\x00\x00\x00\x00\x00\x00\x00\x00\x00end"

func TestFunctionURLWithResponseStreamAnswersTheStreamingFormat(t *testing.T) {
	runURLs(t, streamed(httpIntegration), func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.setInvokeMode(lambdaapi.InvokeModeResponseStream)
		h.allowPublic()
		a := h.sendOverTheWire(http.MethodGet, host)
		if a.status != http.StatusUnauthorized || string(a.body) != httpIntegrationBody || a.contentLength != int64(len(httpIntegrationBody)) {
			t.Errorf("response %d, Content-Length %d, body %q; want 401, %d, %q", a.status, a.contentLength, a.body, len(httpIntegrationBody), httpIntegrationBody)
		}
		if ct, tea, cookies := a.header.Get("Content-Type"), a.header.Get("X-Tea"), a.header.Values("Set-Cookie"); ct != "application/octet-stream" || tea != "pot" || !slices.Equal(cookies, []string{"a=1", "b=2"}) {
			t.Errorf("Content-Type %q, X-Tea %q, Set-Cookie %q; want the prelude's headers and cookies", ct, tea, cookies)
		}
	})
}

// The streaming format is decoded for a RESPONSE_STREAM URL only: AWS's
// answer to it on a BUFFERED one is unrecorded, so that URL finds the
// response malformed.
func TestFunctionURLWithBufferedAnswersTheStreamingFormatWith502(t *testing.T) {
	runURLs(t, streamed(httpIntegration), func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.allowPublic()
		expect(t, h.send(h.request(http.MethodGet, "http://"+host+"/", "")), http.StatusBadGateway, "Internal Server Error")
		h.setInvokeMode(lambdaapi.InvokeModeBuffered)
		expect(t, h.send(h.request(http.MethodGet, "http://"+host+"/", "")), http.StatusBadGateway, "Internal Server Error")
	})
}

func TestFunctionURLWithResponseStreamAnswersABufferedResponse(t *testing.T) {
	runURLs(t, streamed(`{"statusCode":418,"cookies":["a=1"],"body":"aGk=","isBase64Encoded":true}`), func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.setInvokeMode(lambdaapi.InvokeModeResponseStream)
		h.allowPublic()
		rec := h.send(h.request(http.MethodGet, "http://"+host+"/", ""))
		expect(t, rec, http.StatusTeapot, "hi")
		if rec.Header().Get("Set-Cookie") != "a=1" || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("headers %v, want Set-Cookie and the default application/json", rec.Header())
		}
	})
}

func TestFunctionURLLogsAMalformedStreamingPrelude(t *testing.T) {
	var logs bytes.Buffer
	runURLsBehind(t, streamed(`{"statusCode":"teapot"}`+"\x00\x00\x00\x00\x00\x00\x00\x00body"), func(*edge.Options) {}, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.setInvokeMode(lambdaapi.InvokeModeResponseStream)
		h.allowPublic()
		expect(t, h.send(h.request(http.MethodGet, "http://"+host+"/", "")), http.StatusBadGateway, "Internal Server Error")
	}, kerneltest.Log(slog.New(slog.NewJSONHandler(&logs, nil))))
	if got := logs.String(); !strings.Contains(got, `statusCode \"teapot\" is not an integer from 200 to 599`) {
		t.Errorf("logged %s, want a line naming the prelude's statusCode", got)
	}
}

// Invoke answers what the runtime posted, whatever the URL's InvokeMode.
func TestInvokeReturnsTheStreamingFormatAsPosted(t *testing.T) {
	runURLs(t, streamed(httpIntegration), func(h *urlHarness) {
		h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.setInvokeMode(lambdaapi.InvokeModeResponseStream)
		if out := h.invoke(invokeInput(urlFunction, `{}`)); string(out.Payload) != httpIntegration || out.FunctionError != nil {
			t.Errorf("Invoke = %q, FunctionError %v; want the posted bytes %q", out.Payload, out.FunctionError, httpIntegration)
		}
	})
}

// A stream is read as one only behind a RESPONSE_STREAM URL. The first two
// rows are documented, by the Lambda guide's tutorial and by aws-lambda-go,
// which posts its prelude without the response mode header; the third is
// inferred (lambda-events.md 7.5). What AWS answers for the last four is
// unrecorded: they pin the reading as a buffered response.
func TestFunctionURLReadsAStreamOnlyBehindAResponseStreamURL(t *testing.T) {
	const withPrelude = `{"statusCode":201,"headers":{"Content-Type":"text/plain"},"cookies":["a=1"]}` + "\x00\x00\x00\x00\x00\x00\x00\x00" + "Hello"
	const preludeType = "application/vnd.awslambda.http-integration-response"
	const streaming, buffered = lambdaapi.InvokeModeResponseStream, lambdaapi.InvokeModeBuffered
	for _, c := range []struct {
		name        string
		mode        lambdaapi.InvokeMode
		posted      runtimeapi.Success
		status      int
		contentType string
		body        string
	}{
		{"prelude", streaming, runtimeapi.Success{Payload: []byte(withPrelude), ContentType: preludeType, Mode: runtimeapi.ModeStreaming}, 201, "text/plain", "Hello"},
		{"prelude without the header", streaming, runtimeapi.Success{Payload: []byte(withPrelude), ContentType: preludeType}, 201, "text/plain", "Hello"},
		{"no prelude", streaming, runtimeapi.Success{Payload: []byte(`{"statusCode":418}`), ContentType: "text/html", Mode: runtimeapi.ModeStreaming}, 200, "text/html", `{"statusCode":418}`},
		{"a handler that does not stream", streaming, runtimeapi.Success{Payload: []byte(`{"statusCode":418,"body":"tea"}`), ContentType: "application/json"}, 418, "application/json", "tea"},
		{"bytes that are not JSON, not streamed", streaming, runtimeapi.Success{Payload: []byte("Hello"), ContentType: "application/octet-stream"}, 502, "application/json", "Internal Server Error"},
		{"prelude behind a BUFFERED URL", buffered, runtimeapi.Success{Payload: []byte(withPrelude), ContentType: preludeType, Mode: runtimeapi.ModeStreaming}, 502, "application/json", "Internal Server Error"},
		{"JSON streamed behind a BUFFERED URL", buffered, runtimeapi.Success{Payload: []byte(`{"statusCode":418,"body":"tea"}`), ContentType: "text/html", Mode: runtimeapi.ModeStreaming}, 418, "application/json", "tea"},
	} {
		t.Run(c.name, func(t *testing.T) {
			answer := func(context.Context, runtimeapi.Invocation) (runtimeapi.Outcome, error) { return c.posted, nil }
			runURLs(t, answer, func(h *urlHarness) {
				host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
				h.allowPublic()
				call(h.harness, lambdaapi.OpUpdateFunctionUrlConfig, &lambdaapi.UpdateFunctionUrlConfigInput{FunctionName: urlFunction, InvokeMode: new(c.mode)})
				rec := h.send(h.request(http.MethodGet, "http://"+host+"/", ""))
				expect(t, rec, c.status, c.body)
				if ct := rec.Header().Get("Content-Type"); ct != c.contentType {
					t.Errorf("Content-Type = %q, want %q", ct, c.contentType)
				}
			})
		})
	}
}

// The answer to a prelude is AWS's tutorial's; those no recording or
// document settles are labelled inferred. The values are furl.InferStream's
// (lambda-events.md 7.5).
func TestStreamingFunctionURLSwitchesNameTheirEvidence(t *testing.T) {
	type choice struct {
		value string
		label evidence.Label
	}
	want := map[string]choice{
		"lambda.url.stream-prelude":           {"status-headers-cookies-then-body", evidence.AWSDoc},
		"lambda.url.stream-without-prelude":   {"200-with-posted-content-type", evidence.Inferred},
		"lambda.url.stream-prelude-defaults":  {"200,application/octet-stream", evidence.Inferred},
		"lambda.url.stream-never-written":     {"200-without-metadata", evidence.Inferred},
		"lambda.url.stream-malformed-prelude": {"502", evidence.Inferred},
	}
	runURLs(t, pooltest.Echo, func(h *urlHarness) {
		got := map[string]choice{}
		for _, e := range h.svc.Switches() {
			if strings.HasPrefix(e.Name, "lambda.url.") {
				got[e.Name] = choice{e.Value, e.Label}
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("function URL switches = %v, want %v", got, want)
		}
	})
}

// wireAnswer is a response as a client read it off the connection.
type wireAnswer struct {
	status int
	header http.Header
	// contentLength is -1 when the response sent none.
	contentLength    int64
	transferEncoding []string
	body             []byte
}

// sendOverTheWire sends a method request to the URL host through the edge
// behind an http.Server, so the response is framed as a client receives
// it. The connection is an in-memory pipe: the harness runs in a synctest
// bubble, where a loopback socket stalls.
func (h *urlHarness) sendOverTheWire(method, host string) wireAnswer {
	h.Helper()
	client, serverEnd := net.Pipe()
	l := &oneConnListener{conn: pipeConn{serverEnd}, done: make(chan struct{})}
	srv := &http.Server{Handler: h.edge, ReadHeaderTimeout: time.Minute}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	defer func() {
		if err := srv.Close(); err != nil {
			h.Error(err)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			h.Errorf("Serve = %v, want http.ErrServerClosed", err)
		}
	}()
	r, err := http.NewRequestWithContext(h.Context(), method, "http://"+host+"/", http.NoBody)
	if err != nil {
		h.Fatal(err)
	}
	if err := r.Write(client); err != nil {
		h.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), r)
	if err != nil {
		h.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		h.Fatal(err)
	}
	return wireAnswer{status: resp.StatusCode, header: resp.Header, contentLength: resp.ContentLength, transferEncoding: resp.TransferEncoding, body: body}
}

// oneConnListener accepts conn once, then waits for Close.
type oneConnListener struct {
	conn             net.Conn
	accepted, closed sync.Once
	done             chan struct{}
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.accepted.Do(func() { c = l.conn })
	if c != nil {
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneConnListener) Close() error {
	l.closed.Do(func() { close(l.done) })
	return nil
}

func (*oneConnListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }

// pipeConn is a pipe end whose peer reads as a loopback client, as the
// edge expects of a request's remote address.
type pipeConn struct{ net.Conn }

func (pipeConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}
}

// A 6 MiB + 10 byte body goes with its Content-Length, not chunked
// (lambda/R13/02-resp-big.json).
func TestFunctionURLSendsLargeBodiesWithAContentLength(t *testing.T) {
	const size = 6<<20 + 10
	answer := func(context.Context, runtimeapi.Invocation) (runtimeapi.Outcome, error) {
		return runtimeapi.Success{Payload: []byte(`"` + strings.Repeat("x", size) + `"`)}, nil
	}
	runURLs(t, answer, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.allowPublic()
		a := h.sendOverTheWire(http.MethodGet, host)
		if a.status != http.StatusOK || a.contentLength != size || len(a.transferEncoding) != 0 || len(a.body) != size {
			t.Errorf("%d, Content-Length %d, Transfer-Encoding %q, %d bytes; want 200, %d, none, %d bytes", a.status, a.contentLength, a.transferEncoding, len(a.body), size, size)
		}
	})
}

// HEAD runs the function and answers 200 with Content-Length 0, not the
// length of the body it leaves out (lambda/R13/01-head.json).
func TestFunctionURLAnswersHEADWithContentLengthZero(t *testing.T) {
	runURLs(t, pooltest.Echo, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.allowPublic()
		a := h.sendOverTheWire(http.MethodHead, host)
		if a.status != http.StatusOK || a.header.Get("Content-Length") != "0" || len(a.body) != 0 {
			t.Errorf("HEAD: %d, Content-Length %q, %d bytes; want 200, 0, no body", a.status, a.header.Get("Content-Length"), len(a.body))
		}
		if n := len(h.invocations()); n != 1 {
			t.Errorf("HEAD ran the function %d times, want once", n)
		}
	})
}

func TestFunctionURLAnswersCORSPreflightsWithoutRunningTheFunction(t *testing.T) {
	runURLs(t, pooltest.Echo, func(h *urlHarness) {
		h.createFunction("fn")
		out := call(h.harness, lambdaapi.OpCreateFunctionUrlConfig, &lambdaapi.CreateFunctionUrlConfigInput{
			FunctionName: "fn", AuthType: lambdaapi.FunctionUrlAuthTypeNone,
			Cors: &lambdaapi.Cors{AllowOrigins: []string{"https://example.com"}, AllowMethods: []string{"POST"}, ExposeHeaders: []string{"x-id"}},
		})
		h.allowPublic()
		url := out.FunctionUrl
		pre := h.request(http.MethodOptions, url, "")
		pre.Header.Set("Origin", "https://example.com")
		pre.Header.Set("Access-Control-Request-Method", "POST")
		rec := h.send(pre)
		if rec.Code != http.StatusOK || rec.Header().Get("Access-Control-Allow-Origin") != "https://example.com" || rec.Header().Get("Access-Control-Allow-Methods") != "POST" {
			t.Errorf("preflight %d %v, want 200 with the configured CORS headers", rec.Code, rec.Header())
		}
		if n := len(h.invocations()); n != 0 {
			t.Errorf("the preflight ran the function %d times", n)
		}
		get := h.request(http.MethodGet, url, "")
		get.Header.Set("Origin", "https://example.com")
		rec = h.send(get)
		if rec.Code != http.StatusOK || rec.Header().Get("Access-Control-Allow-Origin") != "https://example.com" || rec.Header().Get("Access-Control-Expose-Headers") != "x-id" {
			t.Errorf("GET %d %v, want 200 with the CORS headers", rec.Code, rec.Header())
		}
	})
}

// Browsers never sign preflights, so an AWS_IAM URL answers an unsigned
// one; the request it precedes still needs a signature.
func TestFunctionURLWithAuthTypeAWSIAMAnswersUnsignedCORSPreflights(t *testing.T) {
	runURLs(t, pooltest.Echo, func(h *urlHarness) {
		h.createFunction(urlFunction)
		out := call(h.harness, lambdaapi.OpCreateFunctionUrlConfig, &lambdaapi.CreateFunctionUrlConfigInput{
			FunctionName: urlFunction, AuthType: lambdaapi.FunctionUrlAuthTypeAwsIam,
			Cors: &lambdaapi.Cors{AllowOrigins: []string{"https://example.com"}, AllowMethods: []string{"POST"}},
		})
		pre := h.request(http.MethodOptions, out.FunctionUrl, "")
		pre.Header.Set("Origin", "https://example.com")
		pre.Header.Set("Access-Control-Request-Method", "POST")
		rec := h.send(pre)
		if rec.Code != http.StatusOK || rec.Header().Get("Access-Control-Allow-Origin") != "https://example.com" {
			t.Errorf("unsigned preflight %d %v, want 200 with the configured CORS headers", rec.Code, rec.Header())
		}
		post := h.request(http.MethodPost, out.FunctionUrl, "{}")
		post.Header.Set("Origin", "https://example.com")
		expect(t, h.send(post), http.StatusForbidden, forbidden)
		if n := len(h.invocations()); n != 0 {
			t.Errorf("the preflight and the unsigned POST ran the function %d times", n)
		}
	})
}

// signedRequest is a GET of url signed for lambda in the default region
// with creds.
func (h *urlHarness) signedRequest(url string, creds identity.Credentials) *http.Request {
	h.Helper()
	return h.signedFor(url, creds, aws.DefaultRegion(), "lambda")
}

// signedFor is a GET of url signed with creds under the credential scope
// of region and service.
func (h *urlHarness) signedFor(url string, creds identity.Credentials, region aws.Region, service string) *http.Request {
	h.Helper()
	r := h.request(http.MethodGet, url, "")
	auth.Sign(r, nil, auth.Signer{
		AccessKeyID: string(creds.AccessKeyID), SecretAccessKey: string(creds.SecretAccessKey),
		Region: region, Service: service,
	}, h.Clock.Wall())
	return r
}

// presignedURL is url presigned for a GET under lambda in the default
// region with creds, valid for expires.
func (h *urlHarness) presignedURL(url string, creds identity.Credentials, expires time.Duration) string {
	h.Helper()
	r := h.request(http.MethodGet, url, "")
	auth.Presign(r, auth.Signer{
		AccessKeyID: string(creds.AccessKeyID), SecretAccessKey: string(creds.SecretAccessKey),
		Region: aws.DefaultRegion(), Service: "lambda",
	}, expires, h.Clock.Wall())
	return r.URL.String()
}

func TestFunctionURLWithAuthTypeAWSIAMNeedsASignature(t *testing.T) {
	runURLs(t, pooltest.Echo, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeAwsIam)
		expect(t, h.send(h.request(http.MethodGet, "http://"+host+"/", "")), http.StatusForbidden, forbidden)
		creds, err := h.Identity.MintLongTerm(identity.Root{Account: aws.DefaultAccount()})
		if err != nil {
			t.Fatal(err)
		}
		rec := h.send(h.signedRequest("http://"+host+"/", creds))
		var ev struct {
			RequestContext struct {
				AccountID  string `json:"accountId"`
				Authorizer struct {
					IAM struct {
						AccessKey string `json:"accessKey"`
						UserARN   string `json:"userArn"`
					} `json:"iam"`
				} `json:"authorizer"`
			} `json:"requestContext"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &ev); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("signed request: %d %s, want 200", rec.Code, rec.Body)
		}
		iam := ev.RequestContext.Authorizer.IAM
		if iam.AccessKey != string(creds.AccessKeyID) || iam.UserARN != "arn:aws:iam::000000000000:root" || ev.RequestContext.AccountID != "000000000000" {
			t.Errorf("requestContext = %+v, want the signer under authorizer.iam", ev.RequestContext)
		}
		used := h.Access.Usage(access.Filter{Service: "lambda"})
		if !strings.Contains(useActions(used), "lambda:InvokeFunctionUrl") {
			t.Errorf("access record %s, want lambda:InvokeFunctionUrl", useActions(used))
		}
		calls := h.Journal.Query(journal.Filter{Operation: ref.OperationID{Service: "lambda", Name: "InvokeFunctionUrl"}, Limit: 10}).Events
		if len(calls) != 2 {
			t.Errorf("journaled InvokeFunctionUrl calls = %d, want 2", len(calls))
		}
	})
}

// Under sigv4 verify the edge verifies a function URL's signature, and the
// URL refuses a verified credential scoped to another service or region.
func TestFunctionURLVerifiesSignaturesUnderSigV4Verify(t *testing.T) {
	runVerifiedURLs(t, pooltest.Echo, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeAwsIam)
		creds, err := h.Identity.MintLongTerm(identity.Root{Account: aws.DefaultAccount()})
		if err != nil {
			t.Fatal(err)
		}
		if rec := h.send(h.signedRequest("http://"+host+"/", creds)); rec.Code != http.StatusOK {
			t.Fatalf("a valid signature: %d %s, want 200", rec.Code, rec.Body)
		}
		forged := creds
		forged.SecretAccessKey = "wrong" + forged.SecretAccessKey[5:]
		rec := h.send(h.signedRequest("http://"+host+"/", forged))
		if rec.Code != http.StatusBadRequest || rec.Header().Get("X-Amzn-Errortype") != "InvalidSignatureException" {
			t.Errorf("a forged signature: %d %v %s, want the edge's 400 InvalidSignatureException", rec.Code, rec.Header(), rec.Body)
		}
		euWest1, err := aws.KnownRegions().Parse("eu-west-1")
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name, body string
			r          *http.Request
		}{
			{"signed for s3", `{"Message":"Credential should be scoped to correct service: 'lambda'. "}`, h.signedFor("http://"+host+"/", creds, aws.DefaultRegion(), "s3")},
			{"signed for eu-west-1", `{"Message":"Credential should be scoped to a valid region, not 'eu-west-1'. "}`, h.signedFor("http://"+host+"/", creds, euWest1, "lambda")},
		} {
			rec := h.send(tc.r)
			expect(t, rec, http.StatusForbidden, tc.body)
			if rec.Header().Get("X-Amzn-Errortype") != "InvalidSignatureException" {
				t.Errorf("%s: x-amzn-ErrorType %q, want InvalidSignatureException", tc.name, rec.Header().Get("X-Amzn-Errortype"))
			}
		}
		if n := len(h.invocations()); n != 1 {
			t.Errorf("invocations = %d, want only the valid signature's", n)
		}
	})
}

// Every key with a secret verifies: the dummy pair test/test and a
// 12-digit account key with the secret test, while an unknown key with no
// secret is refused.
func TestFunctionURLVerifiesEveryKeyWithASecret(t *testing.T) {
	runVerifiedURLs(t, pooltest.Echo, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeAwsIam)
		for _, key := range []ids.AccessKeyID{identity.DummyAccessKeyID, "111111111111"} {
			creds := identity.Credentials{AccessKeyID: key, SecretAccessKey: identity.DummySecret}
			if rec := h.send(h.signedRequest("http://"+host+"/", creds)); rec.Code != http.StatusOK {
				t.Errorf("signed with %s/test: %d %s, want 200", key, rec.Code, rec.Body)
			}
		}
		unknown := identity.Credentials{AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"} //nolint:gosec // G101: AWS's published example key, not a credential
		rec := h.send(h.signedRequest("http://"+host+"/", unknown))
		if rec.Code != http.StatusBadRequest || rec.Header().Get("X-Amzn-Errortype") != "UnrecognizedClientException" {
			t.Errorf("an unknown key: %d %v %s, want the edge's 400 UnrecognizedClientException", rec.Code, rec.Header(), rec.Body)
		}
	})
}

// A presigned URL runs the function until it expires on the emulator
// clock, placed on the edge's emulator timeline.
func TestFunctionURLVerifiesPresignedURLsUnderSigV4Verify(t *testing.T) {
	runVerifiedURLs(t, pooltest.Echo, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeAwsIam)
		creds, err := h.Identity.MintLongTerm(identity.Root{Account: aws.DefaultAccount()})
		if err != nil {
			t.Fatal(err)
		}
		url := h.presignedURL("http://"+host+"/", creds, time.Minute)
		if rec := h.send(h.request(http.MethodGet, url, "")); rec.Code != http.StatusOK {
			t.Fatalf("a valid presigned URL: %d %s, want 200", rec.Code, rec.Body)
		}
		if _, err := h.Clock.Advance(2 * time.Minute); err != nil {
			t.Fatal(err)
		}
		if rec := h.send(h.request(http.MethodGet, url, "")); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Request has expired") {
			t.Errorf("an expired presigned URL: %d %s, want the edge's 400 Request has expired", rec.Code, rec.Body)
		}
		if n := len(h.invocations()); n != 1 {
			t.Errorf("invocations = %d, want only the unexpired URL's", n)
		}
	})
}

func TestFunctionURLRefusesBodiesOverTheSynchronousLimit(t *testing.T) {
	runURLs(t, pooltest.Echo, func(h *urlHarness) {
		host := h.createURL(lambdaapi.FunctionUrlAuthTypeNone)
		h.allowPublic()
		r := httptest.NewRequestWithContext(h.Context(), http.MethodPost, "http://"+host+"/", io.LimitReader(zeros{}, 6_291_457))
		rec := h.send(r)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("a 6 MiB + 1 body: %d %s, want 413", rec.Code, rec.Body)
		}
		if n := len(h.invocations()); n != 0 {
			t.Errorf("the refused request ran the function %d times", n)
		}
	})
}

// zeros reads as an endless run of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func useActions(uses []access.Use) string {
	names := make([]string, len(uses))
	for i := range uses {
		names[i] = uses[i].Action.Prefix + ":" + uses[i].Action.Name
	}
	return strings.Join(names, ",")
}

// TestFunctionURLIDAndTimestampsLookLikeAWS: every recorded id is 32
// characters of [a-z2-7] with 0 at index 26, and CreationTime and
// LastModifiedTime carry nine fractional digits
// (testdata/parity/lambda/R13/00-create-url-1.json .. 00-create-url-10.json,
// 03-update-cors.json).
func TestFunctionURLIDAndTimestampsLookLikeAWS(t *testing.T) {
	id := regexp.MustCompile(`^http://[a-z2-7]{26}0[a-z2-7]{5}\.lambda-url\.`)
	stamp := regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{9}Z$`)
	run(t, lambda.Options{}, func(h *harness) {
		for i := range 200 {
			name := "fn" + strconv.Itoa(i)
			h.createFunction(name)
			out := call(h, lambdaapi.OpCreateFunctionUrlConfig, &lambdaapi.CreateFunctionUrlConfigInput{FunctionName: name, AuthType: lambdaapi.FunctionUrlAuthTypeNone})
			if !id.MatchString(out.FunctionUrl) {
				t.Fatalf("FunctionUrl = %q, want a 32-character id of [a-z2-7] with 0 at index 26", out.FunctionUrl)
			}
			if !stamp.MatchString(out.CreationTime) {
				t.Fatalf("CreationTime = %q, want nine fractional digits", out.CreationTime)
			}
			got := call(h, lambdaapi.OpGetFunctionUrlConfig, &lambdaapi.GetFunctionUrlConfigInput{FunctionName: name})
			if !stamp.MatchString(got.LastModifiedTime) {
				t.Fatalf("LastModifiedTime = %q, want nine fractional digits", got.LastModifiedTime)
			}
		}
	})
}
