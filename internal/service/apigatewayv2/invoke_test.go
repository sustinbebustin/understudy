package apigatewayv2_test

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/apigatewayv2api"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/service/apigatewayv2"
	"github.com/sustinbebustin/understudy/internal/service/apigatewayv2/route"
)

// invokeAPI is the raw data-plane operation.
var invokeAPI = ref.OperationID{Service: "apigatewayv2", Name: "InvokeApi"}

// obj reads the JSON object at key of an event.
func obj(tb testing.TB, ev map[string]any, key string) map[string]any {
	tb.Helper()
	m, ok := ev[key].(map[string]any)
	if !ok {
		tb.Fatalf("event %s = %#v, want an object", key, ev[key])
	}
	return m
}

// strs reads a JSON object of strings.
func strs(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := map[string]string{}
	for k, x := range m {
		if s, ok := x.(string); ok {
			out[k] = s
		}
	}
	return out
}

// The tracer bullet: a GET through the path fallback to a Lambda proxy
// route of the $default stage reaches the function with a payload 2.0
// event, and the function's structured response is the client's: its
// status, headers, body and each cookie as a set-cookie header
// (apigateway-http.md 5.1, 5.3). The answer carries apigw-requestid
// (finding 12) and, on the path form, Content-Security-Policy: sandbox
// (ADR 0020). API Gateway invokes synchronously as apigateway.amazonaws.com
// with the request's execute-api source ARN (5.5).
func TestTracerBullet(t *testing.T) {
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /hello")
		h.fn.answer(`{"statusCode":201,"headers":{"content-type":"text/plain","x-custom":"v"},"body":"hi","cookies":["a=1","b=2"]}`)
		rec := h.get(id, "/hello")
		if rec.Code != http.StatusCreated || rec.Body.String() != "hi" || rec.Header().Get("X-Custom") != "v" || rec.Header().Get("Content-Type") != "text/plain" {
			t.Errorf("response %d %v %q, want 201 text/plain x-custom: v, hi", rec.Code, rec.Header(), rec.Body)
		}
		if got := rec.Header().Values("Set-Cookie"); !slices.Equal(got, []string{"a=1", "b=2"}) {
			t.Errorf("Set-Cookie = %q, want one per cookie", got)
		}
		if rec.Header().Get("Apigw-Requestid") == "" {
			t.Error("no apigw-requestid header")
		}
		if got := rec.Header().Values("Content-Security-Policy"); !slices.Equal(got, []string{"sandbox"}) {
			t.Errorf("Content-Security-Policy = %q, want sandbox on the path form", got)
		}
		call := h.only()
		ev := call.event(h)
		if ev["version"] != "2.0" || ev["routeKey"] != "GET /hello" || ev["rawPath"] != "/hello" {
			t.Errorf("event version %v, routeKey %v, rawPath %v; want 2.0, GET /hello, /hello", ev["version"], ev["routeKey"], ev["rawPath"])
		}
		rc := obj(h, ev, "requestContext")
		if rc["accountId"] != account || rc["apiId"] != id || rc["stage"] != "$default" || rc["routeKey"] != "GET /hello" {
			t.Errorf("requestContext = %v, want account %s, api %s, stage $default, route GET /hello", rc, account, id)
		}
		if httpCtx := obj(h, rc, "http"); httpCtx["method"] != http.MethodGet || httpCtx["path"] != "/hello" {
			t.Errorf("requestContext.http = %v, want GET /hello", httpCtx)
		}
		if it := call.in.InvocationType; it != nil && *it != lambdaapi.InvocationTypeRequestResponse {
			t.Errorf("InvocationType = %v, want a synchronous invocation", *it)
		}
		if !strings.Contains(call.in.FunctionName, "function:fn") {
			t.Errorf("FunctionName = %q, want function fn", call.in.FunctionName)
		}
		as, ok := call.mode.(kernel.AsService)
		if !ok || as.Name != "apigateway.amazonaws.com" || !strings.HasPrefix(as.Source.String(), h.executionARN(id)+"/") {
			t.Errorf("invoked as %#v, want apigateway.amazonaws.com with a source ARN under %s/", call.mode, h.executionARN(id))
		}
		if call.origin != (ref.Internal{Via: ref.ViaAPIGateway}) {
			t.Errorf("origin = %#v, want an internal call via the API Gateway integration", call.origin)
		}
	})
}

// A Lambda integration's URI may be the function ARN or API Gateway's
// invoke URI wrapping it (Terraform's invoke_arn, apigateway-http.md 3.3,
// 9.7): either way the named function runs, and its own resource policy is
// the one checked (5.5).
func TestInvokeURINamesTheFunction(t *testing.T) {
	run(t, func(h *harness) {
		h.createFunction("fn")
		other := h.createFunction("other")
		id := h.apiID("t")
		integration := deref(must(h, apigatewayv2api.OpCreateIntegration, &apigatewayv2api.CreateIntegrationInput{
			ApiId: id, IntegrationType: apigatewayv2api.IntegrationTypeAwsProxy, IntegrationUri: new(invokeURI(other)), PayloadFormatVersion: new("2.0"),
		}).IntegrationId)
		h.createRoute(id, "GET /other", integration)
		h.autoStage(id)
		h.allow("fn", "apigateway", h.executionARN(id)+"/*/*")
		wantAnswer(t, h.get(id, "/other"), apigatewayv2.PermissionSwitch().Value.Denial, "a permission on another function only")
		h.notInvoked("a permission on another function only")
		h.allow("other", "apigateway", h.executionARN(id)+"/*/*")
		if rec := h.get(id, "/other"); rec.Code != http.StatusOK {
			t.Fatalf("GET /other = %d %s, want the function's 200", rec.Code, rec.Body)
		}
		if name := h.only().in.FunctionName; !strings.Contains(name, "function:other") {
			t.Errorf("FunctionName = %q, want function other", name)
		}
	})
}

// The InvokeApi call is journaled, and the function's invocation is its
// child, an internal call as apigateway.amazonaws.com (ARCHITECTURE.md 9;
// apigateway-http.md 5.5).
func TestInvocationIsJournaledAsTheCallsChild(t *testing.T) {
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /hello")
		h.get(id, "/hello")
		var front, invoke *journal.Event
		events := h.Journal.Query(journal.Filter{Kind: journal.KindAPICall, Limit: 1000}).Events
		for i := range events {
			call, ok := events[i].Detail.(journal.APICall)
			if !ok {
				continue
			}
			switch call.Op {
			case invokeAPI:
				front = &events[i]
			case lambdaapi.OpInvoke.Descriptor().ID:
				invoke = &events[i]
			}
		}
		if front == nil || invoke == nil {
			t.Fatalf("journal holds InvokeApi %v and Invoke %v, want both", front, invoke)
		}
		if invoke.Cause.Parent != front.ID {
			t.Errorf("Invoke's parent = %v, want the InvokeApi call %v", invoke.Cause.Parent, front.ID)
		}
		if call, ok := invoke.Detail.(journal.APICall); !ok || call.Mode != "service:apigateway.amazonaws.com" || call.Origin != (ref.Internal{Via: ref.ViaAPIGateway}) {
			t.Errorf("Invoke mode %q, origin %#v; want service:apigateway.amazonaws.com via apigateway-integration", call.Mode, call.Origin)
		}
	})
}

// The 2.0 event's request members (apigateway-http.md 5.1, the guide's
// example): rawQueryString as sent, repeated query values and headers
// joined with commas, header names lowercased, cookies out of the
// headers, a text body as sent with isBase64Encoded false.
// requestContext.requestId equals the apigw-requestid header as the
// apigatewayv2.payload.unrecorded switch says (recorded, APIGW2-07).
func TestEventV2Request(t *testing.T) {
	choices := apigatewayv2.PayloadSwitch().Value
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "POST /hello")
		r := h.request(http.MethodPost, pathURL(id, "/hello?a=1&a=2"), "payload")
		r.Header.Add("X-Multi", "1")
		r.Header.Add("X-Multi", "2")
		r.Header.Set("Content-Type", "text/plain")
		r.Header.Set("Cookie", "c1=v1")
		rec := h.send(r)
		ev := h.only().event(h)
		if ev["rawQueryString"] != "a=1&a=2" || strs(ev["queryStringParameters"])["a"] != "1,2" {
			t.Errorf("rawQueryString %v, queryStringParameters %v; want a=1&a=2 and a: 1,2", ev["rawQueryString"], ev["queryStringParameters"])
		}
		headers := strs(ev["headers"])
		if headers["x-multi"] != "1,2" || headers["content-type"] != "text/plain" {
			t.Errorf("headers = %v, want x-multi: 1,2 and content-type: text/plain", headers)
		}
		if _, ok := headers["cookie"]; ok {
			t.Errorf("headers carry cookie %q, want it in cookies", headers["cookie"])
		}
		if cookies, ok := ev["cookies"].([]any); !ok || !slices.Contains(cookies, any("c1=v1")) {
			t.Errorf("cookies = %v, want c1=v1", ev["cookies"])
		}
		if ev["body"] != "payload" || ev["isBase64Encoded"] != false {
			t.Errorf("body %v, isBase64Encoded %v; want the text body and false", ev["body"], ev["isBase64Encoded"])
		}
		requestID := obj(h, ev, "requestContext")["requestId"]
		if header := rec.Header().Get("Apigw-Requestid"); choices.RequestIDIsHeader != (requestID == header) {
			t.Errorf("requestContext.requestId %v, apigw-requestid %q; RequestIDIsHeader is %v", requestID, header, choices.RequestIDIsHeader)
		}
	})
}

// A request without a body has no body member (AWS's sample,
// apigateway-http.md 5.1), and its isBase64Encoded is the
// apigatewayv2.payload.unrecorded switch's BodylessBase64: AWS's sample
// and aws-lambda-go's fixture disagree (12 item 3, APIGW2-07).
func TestEventV2BodylessRequest(t *testing.T) {
	choices := apigatewayv2.PayloadSwitch().Value
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /hello")
		h.get(id, "/hello")
		ev := h.only().event(h)
		if _, ok := ev["body"]; ok {
			t.Errorf("body = %v, want no body member", ev["body"])
		}
		if ev["isBase64Encoded"] != choices.BodylessBase64 {
			t.Errorf("isBase64Encoded = %v, want BodylessBase64 %v", ev["isBase64Encoded"], choices.BodylessBase64)
		}
	})
}

// Route variables reach the function decoded ("API Gateway decodes
// URL-encoded request parameters", apigateway-http.md 4.4), a greedy
// variable under its name with the rest of the path, and a route without
// variables has no pathParameters member (5.1).
func TestEventV2PathParameters(t *testing.T) {
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /pets/{id}", "GET /files/{proxy+}", "GET /plain")
		h.get(id, "/pets/rex%20dog")
		h.get(id, "/files/a/b.txt")
		h.get(id, "/plain")
		calls := h.fn.invocations()
		if len(calls) != 3 {
			t.Fatalf("%d invocations, want 3", len(calls))
		}
		if got := strs(calls[0].event(h)["pathParameters"]); !maps.Equal(got, map[string]string{"id": "rex dog"}) {
			t.Errorf("GET /pets/rex%%20dog pathParameters = %v, want id: rex dog", got)
		}
		if got := strs(calls[1].event(h)["pathParameters"]); !maps.Equal(got, map[string]string{"proxy": "a/b.txt"}) {
			t.Errorf("GET /files/a/b.txt pathParameters = %v, want proxy: a/b.txt", got)
		}
		if v, ok := calls[2].event(h)["pathParameters"]; ok {
			t.Errorf("GET /plain pathParameters = %v, want none", v)
		}
	})
}

// A named stage is selected by the first path segment and serves its own
// deployment; the function sees the stage segment in rawPath but not in
// routeKey (AWS's sample, apigateway-http.md finding 8), the stage name in
// requestContext.stage and the stage's variables (5.1). Without a
// $default stage, a path that names no stage is Not Found (4.2), the
// switch's NoStage answer.
func TestNamedStage(t *testing.T) {
	run(t, func(h *harness) {
		fnARN := h.createFunction("fn")
		id := h.apiID("t")
		h.createRoute(id, "GET /hello", h.lambdaIntegration(id, fnARN, "2.0"))
		must(h, apigatewayv2api.OpCreateStage, &apigatewayv2api.CreateStageInput{ApiId: id, StageName: "prod", StageVariables: map[string]string{"color": "blue"}})
		must(h, apigatewayv2api.OpCreateDeployment, &apigatewayv2api.CreateDeploymentInput{ApiId: id, StageName: new("prod")})
		h.allow("fn", "apigateway", h.executionARN(id)+"/*/*")
		if rec := h.get(id, "/prod/hello"); rec.Code != http.StatusOK {
			t.Errorf("GET /prod/hello = %d %s, want the function's 200", rec.Code, rec.Body)
		}
		ev := h.only().event(h)
		if ev["routeKey"] != "GET /hello" || ev["rawPath"] != "/prod/hello" || obj(h, ev, "requestContext")["stage"] != "prod" {
			t.Errorf("routeKey %v, rawPath %v, stage %v; want GET /hello, /prod/hello, prod", ev["routeKey"], ev["rawPath"], obj(h, ev, "requestContext")["stage"])
		}
		if got := strs(ev["stageVariables"]); !maps.Equal(got, map[string]string{"color": "blue"}) {
			t.Errorf("stageVariables = %v, want color: blue", got)
		}
		wantAnswer(t, h.get(id, "/hello"), apigatewayv2.FrontAnswersSwitch().Value.NoStage, "GET /hello with no $default stage")
		if n := len(h.fn.invocations()); n != 1 {
			t.Errorf("%d invocations, want only the staged one", n)
		}
	})
}

// "If the request explicitly matches a stage, API Gateway sends the request
// to that stage" (the routes page, apigateway-http.md 4.2), which shadows
// a $default route starting with the stage's name (recorded, APIGW2-06):
// the stage /prod/x reaches follows the switch's StageSegmentWins.
func TestStageSegmentFollowsTheSwitch(t *testing.T) {
	wins := apigatewayv2.FrontAnswersSwitch().Value.StageSegmentWins
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /prod/x", "GET /x")
		must(h, apigatewayv2api.OpCreateStage, &apigatewayv2api.CreateStageInput{ApiId: id, StageName: "prod"})
		must(h, apigatewayv2api.OpCreateDeployment, &apigatewayv2api.CreateDeploymentInput{ApiId: id, StageName: new("prod")})
		h.get(id, "/prod/x")
		ev := h.only().event(h)
		stage, key := obj(h, ev, "requestContext")["stage"], ev["routeKey"]
		switch {
		case wins && (stage != "prod" || key != "GET /x"):
			t.Errorf("stage %v, routeKey %v; StageSegmentWins wants prod and GET /x", stage, key)
		case !wins && (stage != "$default" || key != "GET /prod/x"):
			t.Errorf("stage %v, routeKey %v; without StageSegmentWins want $default and GET /prod/x", stage, key)
		}
	})
}

// A payload format 1.0 integration gets the 1.0 event (apigateway-http.md
// 5.2) and answers with the documented 1.0 response format (5.4); which
// repeated header and query value the single-value maps keep is the
// apigatewayv2.payload.unrecorded switch's V1Header and V1Query
// (recorded, APIGW2-08), and a response without Content-Type gets the
// switch's DefaultContentType (recorded, APIGW2-09).
func TestPayloadV1(t *testing.T) {
	choices := apigatewayv2.PayloadSwitch().Value
	pick := func(p apigatewayv2.Pick, first, last string) string {
		if p == apigatewayv2.First {
			return first
		}
		return last
	}
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("1.0", "GET /one")
		h.fn.answer(`{"statusCode":202,"headers":{"x-one":"1"},"multiValueHeaders":{"x-many":["a","b"]},"body":"one","isBase64Encoded":false}`)
		r := h.request(http.MethodGet, pathURL(id, "/one?q=1&q=2"), "")
		r.Header.Add("X-H", "first")
		r.Header.Add("X-H", "last")
		rec := h.send(r)
		if rec.Code != http.StatusAccepted || rec.Body.String() != "one" || rec.Header().Get("X-One") != "1" || !slices.Equal(rec.Header().Values("X-Many"), []string{"a", "b"}) {
			t.Errorf("response %d %v %q, want 202 x-one: 1, x-many: a and b, one", rec.Code, rec.Header(), rec.Body)
		}
		if ct := rec.Header().Get("Content-Type"); ct != choices.DefaultContentType {
			t.Errorf("Content-Type = %q, want DefaultContentType %q", ct, choices.DefaultContentType)
		}
		ev := h.only().event(h)
		if ev["version"] != "1.0" || ev["httpMethod"] != http.MethodGet {
			t.Errorf("version %v, httpMethod %v; want 1.0 and GET", ev["version"], ev["httpMethod"])
		}
		if got := strs(ev["queryStringParameters"])["q"]; got != pick(choices.V1Query, "1", "2") {
			t.Errorf("queryStringParameters.q = %q, want V1Query %v of 1, 2", got, choices.V1Query)
		}
		// The header name keeps the case it was sent in (APIGW2-08).
		if got := strs(ev["headers"])["X-H"]; got != pick(choices.V1Header, "first", "last") {
			t.Errorf("headers.X-H = %q, want V1Header %v of first, last", got, choices.V1Header)
		}
		if mv, ok := obj(h, ev, "multiValueQueryStringParameters")["q"].([]any); !ok || !slices.Equal(mv, []any{"1", "2"}) {
			t.Errorf("multiValueQueryStringParameters.q = %v, want [1 2]", mv)
		}
		if rc := obj(h, ev, "requestContext"); rc["accountId"] != account || rc["apiId"] != id || rc["stage"] != "$default" {
			t.Errorf("requestContext = %v, want account %s, api %s, stage $default", rc, account, id)
		}
	})
}

// addedTrace is the x-amzn-trace-id API Gateway adds to a request: the
// Root= part alone, Root=1-<8 hex>-<24 hex>, in all 59 recorded HTTP API
// events (APIGW2-04 to -08 and -11 to -13, recorded 2026-11-03;
// apigateway-http.md 5.1, 5.2).
var addedTrace = regexp.MustCompile(`^Root=1-([0-9a-f]{8})-[0-9a-f]{24}$`)

// API Gateway adds x-amzn-trace-id to a request whose client sent none
// (recorded 2026-11-03: curl sent Host, User-Agent and Accept;
// apigateway-http.md 5.1, 5.2). The event's header names are the recorded
// ones: lower case in a 2.0 event (APIGW2-07 01-get, "x-amzn-trace-id":
// "Root=1-6ae957ad-3b5aa80601c649de385758fa"), X-Amzn-Trace-Id in a 1.0
// event's headers and multiValueHeaders (APIGW2-08 01-get,
// "Root=1-6ae957b1-04e2cd734698c4f569a95d02"). Its 8 hex digits are the
// request time in epoch seconds: 6ae957ad beside timeEpoch 1793677229885,
// as in every recorded event. Each request gets its own.
func TestEventCarriesTheTraceHeaderAPIGatewayAdds(t *testing.T) {
	for _, tc := range []struct {
		version, name, timeMember string
		names                     []string
	}{
		{"2.0", "x-amzn-trace-id", "timeEpoch", []string{
			"accept", "content-length", "host", "user-agent", "x-amzn-trace-id", "x-forwarded-for", "x-forwarded-port", "x-forwarded-proto",
		}},
		{"1.0", "X-Amzn-Trace-Id", "requestTimeEpoch", []string{
			"Content-Length", "Host", "User-Agent", "X-Amzn-Trace-Id", "X-Forwarded-For", "X-Forwarded-Port", "X-Forwarded-Proto", "accept",
		}},
	} {
		t.Run("payload "+tc.version, func(t *testing.T) {
			run(t, func(h *harness) {
				id, _ := h.lambdaAPI(tc.version, "GET /hello")
				traces := map[string]bool{}
				for range 2 {
					r := h.request(http.MethodGet, pathURL(id, "/hello"), "")
					r.Header.Set("User-Agent", "curl/8.23.0")
					r.Header.Set("Accept", "*/*")
					if rec := h.send(r); rec.Code != http.StatusOK {
						t.Fatalf("GET /hello = %d %s, want the function's 200", rec.Code, rec.Body)
					}
					calls := h.fn.invocations()
					ev := calls[len(calls)-1].event(h)
					headers := strs(ev["headers"])
					if got := slices.Sorted(maps.Keys(headers)); !slices.Equal(got, tc.names) {
						t.Fatalf("headers names = %v, want the recorded %v", got, tc.names)
					}
					trace := headers[tc.name]
					m := addedTrace.FindStringSubmatch(trace)
					if len(m) != 2 {
						t.Fatalf("headers.%s = %q, want Root=1-<8 hex>-<24 hex>", tc.name, trace)
					}
					ms, ok := obj(h, ev, "requestContext")[tc.timeMember].(float64)
					if want := fmt.Sprintf("%08x", int64(ms)/1000); !ok || m[1] != want {
						t.Errorf("%s %q carries time %s, want %s: %s %d in seconds", tc.name, trace, m[1], want, tc.timeMember, int64(ms))
					}
					if tc.version == "1.0" {
						if mv, ok := obj(h, ev, "multiValueHeaders")[tc.name].([]any); !ok || !slices.Equal(mv, []any{trace}) {
							t.Errorf("multiValueHeaders.%s = %v, want [%s]", tc.name, obj(h, ev, "multiValueHeaders")[tc.name], trace)
						}
					}
					traces[trace] = true
				}
				if len(traces) != 2 {
					t.Errorf("two requests carry %d trace ids %v, want one each", len(traces), slices.Collect(maps.Keys(traces)))
				}
			})
		})
	}
}

// How a 2.0 response is read (apigateway-http.md 5.3): output without a
// statusCode is a 200 application/json body, a bare string the string
// itself; a structured response without a
// Content-Type gets the apigatewayv2.payload.unrecorded switch's
// DefaultContentType (recorded, APIGW2-09).
func TestResponseV2(t *testing.T) {
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /hello")
		h.fn.answer(`"Hello from Lambda!"`)
		if rec := h.get(id, "/hello"); rec.Code != http.StatusOK || rec.Body.String() != "Hello from Lambda!" || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("bare string = %d %q %q, want 200 application/json Hello from Lambda!", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
		}
		h.fn.answer(`{"message":"hi"}`)
		if rec := h.get(id, "/hello"); rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("object without statusCode = %d %q, want 200 application/json", rec.Code, rec.Header().Get("Content-Type"))
		}
		h.fn.answer(`{"statusCode":418,"body":"teapot"}`)
		rec := h.get(id, "/hello")
		if rec.Code != http.StatusTeapot || rec.Body.String() != "teapot" || rec.Header().Get("Content-Type") != apigatewayv2.PayloadSwitch().Value.DefaultContentType {
			t.Errorf("structured response = %d %q %q, want 418 teapot with DefaultContentType %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body, apigatewayv2.PayloadSwitch().Value.DefaultContentType)
		}
	})
}

// What APIGW2-09 recorded of 2.0 responses (2026-11-03,
// apigateway-http.md 5.3): output without a statusCode is relayed as the
// function wrote it, a statusCode may be a string of digits, a number
// header value is its JSON text, and cookies are sent before a set-cookie
// header.
func TestResponseV2AsRecorded(t *testing.T) {
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /hello")
		h.fn.answer(`{"body": "x", "headers": {"x-a": "b"}}`)
		if rec := h.get(id, "/hello"); rec.Code != http.StatusOK || rec.Body.String() != `{"body": "x", "headers": {"x-a": "b"}}` || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("object without statusCode = %d %q %q, want 200 application/json and the output as written", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
		}
		h.fn.answer(`{"statusCode":"201","body":"x"}`)
		if rec := h.get(id, "/hello"); rec.Code != http.StatusCreated || rec.Body.String() != "x" {
			t.Errorf("statusCode \"201\" = %d %q, want 201 x", rec.Code, rec.Body)
		}
		h.fn.answer(`{"statusCode":200,"headers":{"x-n":1},"body":"x"}`)
		if rec := h.get(id, "/hello"); rec.Code != http.StatusOK || rec.Header().Get("X-N") != "1" {
			t.Errorf("number header = %d %v, want 200 with x-n: 1", rec.Code, rec.Header())
		}
		h.fn.answer(`{"statusCode":200,"cookies":["a=1; Path=/","b=2"],"headers":{"set-cookie":"c=3"},"body":"x"}`)
		if got := h.get(id, "/hello").Header().Values("Set-Cookie"); !slices.Equal(got, []string{"a=1; Path=/", "b=2", "c=3"}) {
			t.Errorf("set-cookie = %q, want [a=1; Path=/ b=2 c=3]", got)
		}
	})
}

// The answers API Gateway gives before any integration runs, each the
// apigatewayv2.front.answers switch's (apigateway-http.md 4.5). Recorded
// on 2026-11-03: no route (APIGW2-06 step 04), no stage (step 07), a stage
// without a deployment (APIGW2-04 step 02), and that a route without a
// target takes no part in routing (APIGW2-05 step 17). An unknown API id
// has no answer on AWS, where its host does not resolve (APIGW2-06 step
// 08); understudy's is its own.
func TestGatewayAnswers(t *testing.T) {
	front := apigatewayv2.FrontAnswersSwitch().Value
	run(t, func(h *harness) {
		wantAnswer(t, h.get("zzzzzzzzzz", "/hello"), front.UnknownAPI, "unknown API id")
		id, _ := h.lambdaAPI("2.0", "GET /hello")
		h.createRoute(id, "GET /bare", "")
		wantAnswer(t, h.get(id, "/nothing"), front.NoRoute, "no route")
		wantAnswer(t, h.get(id, "/bare"), front.NoRoute, "only a route without a target")

		noStage := h.apiID("no-stage")
		h.createRoute(noStage, "GET /hello", "")
		wantAnswer(t, h.get(noStage, "/hello"), front.NoStage, "no stage")

		undeployed := h.apiID("undeployed")
		h.createRoute(undeployed, "GET /hello", "")
		must(h, apigatewayv2api.OpCreateStage, stageInput(undeployed, "$default"))
		wantAnswer(t, h.get(undeployed, "/hello"), front.NoDeployment, "a stage without a deployment")
		h.notInvoked("gateway answers")
	})
}

// A route without a target takes no part in routing: GET /noint reaches
// ANY /{proxy+} (APIGW2-05, recorded 2026-11-03: step 17;
// apigateway-http.md 3.2). A disabled default endpoint answers 404
// {"message":"Not Found"} (APIGW2-06 step 09).
func TestFrontAsRecorded(t *testing.T) {
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "ANY /{proxy+}")
		h.createRoute(id, "GET /noint", "")
		if rec := h.get(id, "/noint"); rec.Code != http.StatusOK {
			t.Fatalf("GET /noint = %d %s, want the function's 200", rec.Code, rec.Body)
		}
		if got := h.only().event(h)["routeKey"]; got != "ANY /{proxy+}" {
			t.Errorf("routeKey = %v, want ANY /{proxy+}", got)
		}
		must(h, apigatewayv2api.OpUpdateApi, &apigatewayv2api.UpdateApiInput{ApiId: id, DisableExecuteApiEndpoint: new(true)})
		wantAnswer(t, h.get(id, "/noint"), apigatewayv2.GatewayAnswer{Status: http.StatusNotFound, Message: "Not Found"}, "a disabled endpoint")
	})
}

// The request path is percent-decoded and its slash runs collapsed before
// routing, and the 2.0 event's rawPath is that decoded path (APIGW2-05,
// recorded 2026-11-03: steps 13 to 15; APIGW2-07 steps 11 and 12;
// apigateway-http.md 4.4).
func TestRequestPathAsRecorded(t *testing.T) {
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /pets/dog/1", "GET /enc/{p}", "ANY /{proxy+}")
		for _, c := range []struct{ path, routeKey, rawPath string }{
			{"//pets/dog/1", "GET /pets/dog/1", "/pets/dog/1"},
			{"/enc/a%2Fb", "ANY /{proxy+}", "/enc/a/b"},
			{"/enc/a%20b", "GET /enc/{p}", "/enc/a b"},
			{"/pets/dog/%31", "GET /pets/dog/1", "/pets/dog/1"},
		} {
			before := len(h.fn.invocations())
			if rec := h.get(id, c.path); rec.Code != http.StatusOK {
				t.Errorf("GET %s = %d %s, want the function's 200", c.path, rec.Code, rec.Body)
				continue
			}
			ev := h.fn.invocations()[before].event(h)
			if ev["routeKey"] != c.routeKey || ev["rawPath"] != c.rawPath {
				t.Errorf("GET %s: routeKey %v, rawPath %v; want %s and %s", c.path, ev["routeKey"], ev["rawPath"], c.routeKey, c.rawPath)
			}
		}
	})
}

// A greedy route serves the path that ends at the slash before its
// variable, and the event carries the variable as "" (recorded with
// payload format 2.0, APIGW2-05 steps 18 and 16; apigateway-http.md 4.3).
// That a 1.0 event carries it the same way is inferred.
func TestGreedyRouteServesAnEmptyRest(t *testing.T) {
	for _, version := range []string{"2.0", "1.0"} {
		t.Run("payload "+version, func(t *testing.T) {
			run(t, func(h *harness) {
				id, _ := h.lambdaAPI(version, "GET /pets/dog/1", "GET /pets/{proxy+}", "ANY /{proxy+}")
				for _, c := range []struct{ path, resource, routeKey string }{
					{"/", "/{proxy+}", "ANY /{proxy+}"},
					{"/pets/", "/pets/{proxy+}", "GET /pets/{proxy+}"},
				} {
					before := len(h.fn.invocations())
					if rec := h.get(id, c.path); rec.Code != http.StatusOK {
						t.Errorf("GET %s = %d %s, want the function's 200", c.path, rec.Code, rec.Body)
						continue
					}
					ev := h.fn.invocations()[before].event(h)
					reached, want := ev["routeKey"], c.routeKey
					if version == "1.0" {
						reached, want = ev["resource"], c.resource
					}
					if reached != want {
						t.Errorf("GET %s reached %v, want %s", c.path, reached, want)
					}
					if got, ok := obj(h, ev, "pathParameters")["proxy"]; !ok || got != "" {
						t.Errorf("GET %s pathParameters = %v, want proxy: \"\"", c.path, ev["pathParameters"])
					}
				}
			})
		})
	}
}

// A named stage's /<stage>/ is its root, so a greedy route serves it as it
// serves / (inferred from two recordings: the stage segment is consumed,
// APIGW2-06, and / reaches a greedy route, APIGW2-05 step 18;
// apigateway-http.md 4.2). Whether a bare /<stage> is the root too is the
// apigatewayv2.front.answers switch's BareStageIsRoot (inferred, 4.2).
func TestBareStageRoutesAsItsRoot(t *testing.T) {
	front := apigatewayv2.FrontAnswersSwitch().Value
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "ANY /{proxy+}")
		must(h, apigatewayv2api.OpCreateStage, stageInput(id, "prod"))
		must(h, apigatewayv2api.OpCreateDeployment, &apigatewayv2api.CreateDeploymentInput{ApiId: id, StageName: new("prod")})
		for _, c := range []struct {
			path   string
			served bool
		}{{"/prod/", true}, {"/prod", front.BareStageIsRoot}} {
			before := len(h.fn.invocations())
			rec := h.get(id, c.path)
			if !c.served {
				wantAnswer(t, rec, front.NoRoute, "GET "+c.path)
				continue
			}
			if rec.Code != http.StatusOK {
				t.Errorf("GET %s = %d %s, want the function's 200", c.path, rec.Code, rec.Body)
				continue
			}
			ev := h.fn.invocations()[before].event(h)
			if stage := obj(h, ev, "requestContext")["stage"]; stage != "prod" || !maps.Equal(strs(ev["pathParameters"]), map[string]string{"proxy": ""}) {
				t.Errorf("GET %s: stage %v, pathParameters %v; want prod and proxy: \"\"", c.path, stage, ev["pathParameters"])
			}
		}
	})
}

// Each value of FrontAnswers' BareStageIsRoot, since the switch holds only
// one: a bare /<stage> selects the stage under both, and routes as / or,
// when false, as no route, $default included. /<stage>/ is the root under
// both (apigateway-http.md 4.2).
func TestBareStageIsRootValues(t *testing.T) {
	api := &apigatewayv2.API{Stages: []apigatewayv2.Stage{{Name: "$default"}, {Name: "prod"}}}
	table := route.Table{{ID: "default", Key: route.Default{}}}
	for _, c := range []struct {
		isRoot     bool
		path, want string
		served     bool
	}{
		{true, "/prod", "/", true},
		{true, "/prod/", "/", true},
		{false, "/prod", "", false},
		{false, "/prod/", "/", true},
	} {
		front := apigatewayv2.FrontAnswersSwitch().Value
		front.BareStageIsRoot = c.isRoot
		stage, path, ok := apigatewayv2.SelectStage(api, &front, c.path, http.MethodGet)
		if !ok || stage.Name != "prod" || path != c.want {
			t.Errorf("BareStageIsRoot %v: %s selects stage %q, path %q, %v; want prod, %q", c.isRoot, c.path, stage.Name, path, ok, c.want)
		}
		if _, served := table.Match(http.MethodGet, path, apigatewayv2.RouteMatchingSwitch().Value.Matching); served != c.served {
			t.Errorf("BareStageIsRoot %v: %s reaches a $default route: %v, want %v", c.isRoot, c.path, served, c.served)
		}
	}
}

// disableExecuteApiEndpoint stops the default endpoint answering (the
// model's documentation, apigateway-http.md 3.1); its answer is the
// switch's DisabledEndpoint (recorded 60 s after the update, APIGW2-06
// step 09). It takes effect at once here, which is UNVERIFIED, and
// re-enabling serves again.
func TestDisabledEndpoint(t *testing.T) {
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /hello")
		must(h, apigatewayv2api.OpUpdateApi, &apigatewayv2api.UpdateApiInput{ApiId: id, DisableExecuteApiEndpoint: new(true)})
		wantAnswer(t, h.get(id, "/hello"), apigatewayv2.FrontAnswersSwitch().Value.DisabledEndpoint, "disabled endpoint")
		h.notInvoked("a disabled endpoint")
		must(h, apigatewayv2api.OpUpdateApi, &apigatewayv2api.UpdateApiInput{ApiId: id, DisableExecuteApiEndpoint: new(false)})
		if rec := h.get(id, "/hello"); rec.Code != http.StatusOK {
			t.Errorf("after re-enabling: %d %s, want the function's 200", rec.Code, rec.Body)
		}
	})
}

// HEAD, letter case and a trailing slash match as the
// apigatewayv2.route.matching switch says (apigateway-http.md 4.4): letter
// case and the trailing slash are recorded (APIGW2-05 steps 09, 21 and
// 12), HEAD is UNVERIFIED (step 07's answer does not show its route). A
// request matching nothing is the front.answers switch's NoRoute.
func TestRouteMatchingFollowsTheSwitch(t *testing.T) {
	m := apigatewayv2.RouteMatchingSwitch().Value
	noRoute := apigatewayv2.FrontAnswersSwitch().Value.NoRoute
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /hello")
		for _, c := range []struct {
			what    string
			r       *http.Request
			matches bool
		}{
			{"HEAD /hello", h.request(http.MethodHead, pathURL(id, "/hello"), ""), m.HeadMatchesGet},
			{"GET /HELLO", h.request(http.MethodGet, pathURL(id, "/HELLO"), ""), !m.CaseSensitive},
			{"GET /hello/", h.request(http.MethodGet, pathURL(id, "/hello/"), ""), !m.TrailingSlashDistinct},
		} {
			before := len(h.fn.invocations())
			rec := h.send(c.r)
			invoked := len(h.fn.invocations()) > before
			if invoked != c.matches {
				t.Errorf("%s invoked the function: %v, want %v (switch apigatewayv2.route.matching %+v)", c.what, invoked, c.matches, m)
			}
			if !c.matches && rec.Code != noRoute.Status {
				t.Errorf("%s = %d, want NoRoute's %d", c.what, rec.Code, noRoute.Status)
			}
		}
	})
}

// "You must deploy an API for changes to take effect" (the stages page,
// apigateway-http.md finding 7): a stage without autoDeploy serves only
// its deployment, so a route added later is Not Found there until the
// next deployment.
func TestStageServesOnlyItsDeployment(t *testing.T) {
	noRoute := apigatewayv2.FrontAnswersSwitch().Value.NoRoute
	run(t, func(h *harness) {
		fnARN := h.createFunction("fn")
		id := h.apiID("t")
		integration := h.lambdaIntegration(id, fnARN, "2.0")
		h.createRoute(id, "GET /a", integration)
		must(h, apigatewayv2api.OpCreateStage, stageInput(id, "s"))
		must(h, apigatewayv2api.OpCreateDeployment, &apigatewayv2api.CreateDeploymentInput{ApiId: id, StageName: new("s")})
		h.allow("fn", "apigateway", h.executionARN(id)+"/*/*")
		h.createRoute(id, "GET /b", integration)
		wantAnswer(t, h.get(id, "/s/b"), noRoute, "a route added after the deployment")
		if rec := h.get(id, "/s/a"); rec.Code != http.StatusOK {
			t.Errorf("GET /s/a = %d %s, want the deployed route's 200", rec.Code, rec.Body)
		}
		must(h, apigatewayv2api.OpCreateDeployment, &apigatewayv2api.CreateDeploymentInput{ApiId: id, StageName: new("s")})
		if rec := h.get(id, "/s/b"); rec.Code != http.StatusOK {
			t.Errorf("GET /s/b after redeploying = %d %s, want 200", rec.Code, rec.Body)
		}
		if n := len(h.fn.invocations()); n != 2 {
			t.Errorf("%d invocations, want 2", n)
		}
	})
}

// "If you enable automatic deployments, changes to an API are
// automatically released for you" (the stages page, apigateway-http.md
// finding 7): with autoDeploy a new route serves as soon as CreateRoute
// returns, and a deleted one stops as soon as DeleteRoute returns (on AWS
// a stage was recorded serving a second later, APIGW2-04).
func TestAutoDeployServesChangesAtOnce(t *testing.T) {
	run(t, func(h *harness) {
		id, integration := h.lambdaAPI("2.0", "GET /a")
		rid := h.createRoute(id, "GET /new", integration)
		if rec := h.get(id, "/new"); rec.Code != http.StatusOK {
			t.Errorf("GET /new right after CreateRoute = %d %s, want 200", rec.Code, rec.Body)
		}
		must(h, apigatewayv2api.OpDeleteRoute, &apigatewayv2api.DeleteRouteInput{ApiId: id, RouteId: rid})
		wantAnswer(t, h.get(id, "/new"), apigatewayv2.FrontAnswersSwitch().Value.NoRoute, "a route deleted on an autoDeploy stage")
	})
}

// enforceModes are the iam.enforce settings the permission check must
// hold under: off has no step-8 Authorizer;
// advise and enforce as Root both let every call through step 8. Until
// the evaluator lands they are the step-8 seam with an Authorizer that
// allows every call.
var enforceModes = map[string][]kerneltest.Option{
	"off":     nil,
	"advise":  {kerneltest.Authorizer(allowAll{})},
	"enforce": {kerneltest.Authorizer(allowAll{})},
}

// A Lambda proxy integration needs a resource-policy statement letting
// apigateway.amazonaws.com invoke the function (apigateway-http.md 5.5,
// finding 9): without one the client gets the switch's Denial (body
// documented, status inferred, APIGW2-11) and the function never runs,
// whatever iam.enforce says; with "${execution_arn}/*/*" it runs.
func TestMissingPermissionAnswersTheDenial(t *testing.T) {
	denial := apigatewayv2.PermissionSwitch().Value.Denial
	for mode, opts := range enforceModes {
		t.Run(mode, func(t *testing.T) {
			run(t, func(h *harness) {
				fnARN := h.createFunction("fn")
				id := h.apiID("t")
				h.createRoute(id, "GET /hello", h.lambdaIntegration(id, fnARN, "2.0"))
				h.autoStage(id)
				wantAnswer(t, h.get(id, "/hello"), denial, "no permission")
				h.notInvoked("no permission")
				h.allow("fn", "apigateway", h.executionARN(id)+"/*/*")
				if rec := h.get(id, "/hello"); rec.Code != http.StatusOK {
					t.Errorf("with the permission: %d %s, want the function's 200", rec.Code, rec.Body)
				}
			}, opts...)
		})
	}
}

// The source ARN API Gateway presents: the documented ones are
// <api-id>/$default/$default for the $default stage and route and
// <api-id>/prod/*/test for the prod stage's test route (the HTTP API
// Lambda troubleshooting page, apigateway-http.md 5.5), and
// <api-id>/*/$default for the $default route on any stage (the ARN
// reference, 2.5). A permission for another API, or with another
// aws:SourceAccount (5.5), lets nothing through.
func TestSourceARN(t *testing.T) {
	denial := apigatewayv2.PermissionSwitch().Value.Denial
	run(t, func(h *harness) {
		fnARN := h.createFunction("fn")
		id := h.apiID("t")
		integration := h.lambdaIntegration(id, fnARN, "2.0")
		h.createRoute(id, "$default", integration)
		h.createRoute(id, "GET /test", integration)
		h.autoStage(id)
		must(h, apigatewayv2api.OpCreateStage, stageInput(id, "prod"))
		must(h, apigatewayv2api.OpCreateDeployment, &apigatewayv2api.CreateDeploymentInput{ApiId: id, StageName: new("prod")})
		exec := h.executionARN(id)

		h.allow("fn", "other-api", h.executionARN("zzzzzzzzzz")+"/*/*")
		must(h, lambdaapi.OpAddPermission, &lambdaapi.AddPermissionInput{
			FunctionName: "fn", StatementId: "other-account", Action: "lambda:InvokeFunction", Principal: "apigateway.amazonaws.com",
			SourceArn: new(exec + "/*/*"), SourceAccount: new("111111111111"),
		})
		wantAnswer(t, h.get(id, "/anything"), denial, "permissions for another API and another account only")
		h.notInvoked("permissions for another API and another account only")

		h.allow("fn", "default-default", exec+"/$default/$default")
		if rec := h.get(id, "/anything"); rec.Code != http.StatusOK {
			t.Errorf("$default route on $default stage with <api-id>/$default/$default = %d %s, want 200", rec.Code, rec.Body)
		}
		call := h.only()
		if as, ok := call.mode.(kernel.AsService); !ok || as.Source.String() != exec+"/$default/$default" {
			t.Errorf("invoked as %#v, want source ARN %s/$default/$default", call.mode, exec)
		}
		// The $default route catches the unmatched path (apigateway-http.md
		// 4.3) and the event names it (5.1).
		if ev := call.event(h); ev["routeKey"] != "$default" {
			t.Errorf("routeKey = %v, want $default", ev["routeKey"])
		}
		wantAnswer(t, h.get(id, "/prod/test"), denial, "GET /prod/test before its permission")
		h.allow("fn", "prod-test", exec+"/prod/*/test")
		if rec := h.get(id, "/prod/test"); rec.Code != http.StatusOK {
			t.Errorf("GET /prod/test with <api-id>/prod/*/test = %d %s, want 200", rec.Code, rec.Body)
		}
		wantAnswer(t, h.get(id, "/prod/other"), denial, "the $default route on prod before its permission")
		h.allow("fn", "any-default", exec+"/*/$default")
		if rec := h.get(id, "/prod/other"); rec.Code != http.StatusOK {
			t.Errorf("the $default route on prod with <api-id>/*/$default = %d %s, want 200", rec.Code, rec.Body)
		}
	})
}

// A function error, malformed output and any other Lambda refusal answer
// the switch's FunctionError (500 {"message":"Internal Server Error"},
// recorded for a function error, APIGW2-10 steps 01 and 02;
// apigateway-http.md 4.5, 5.6); Lambda's payload limit answers TooLarge;
// Lambda without Docker answers 501 naming Docker, never an AWS-shaped
// error.
func TestFunctionFailures(t *testing.T) {
	fa := apigatewayv2.FailureAnswersSwitch().Value
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /hello")
		h.fn.answerWith(&lambdaapi.InvokeOutput{StatusCode: 200, FunctionError: new("Unhandled"), Payload: []byte(`{"errorMessage":"boom","errorType":"Error"}`)}, nil)
		wantAnswer(t, h.get(id, "/hello"), fa.FunctionError, "a function error")
		h.fn.answer(`{"statusCode":"teapot"}`)
		wantAnswer(t, h.get(id, "/hello"), fa.FunctionError, "a malformed 2.0 response")
		h.fn.answer(`not json`)
		wantAnswer(t, h.get(id, "/hello"), fa.FunctionError, "output that is not JSON")
		h.fn.answerWith(nil, lambdaapi.ErrServiceException("the service failed"))
		wantAnswer(t, h.get(id, "/hello"), fa.FunctionError, "a Lambda service error")
		h.fn.answerWith(nil, lambdaapi.ErrRequestEntityTooLargeException("the response is too large"))
		wantAnswer(t, h.get(id, "/hello"), fa.TooLarge, "Lambda's payload limit")
		h.fn.answerWith(nil, lambdaapi.ErrNotImplemented("understudy cannot run Lambda functions: Docker is unavailable; nothing was changed. Start Docker"))
		rec := h.get(id, "/hello")
		want501(t, rec, "Lambda without Docker")
		if !strings.Contains(rec.Body.String(), "Docker") {
			t.Errorf("Lambda without Docker = %s, want the message to name Docker", rec.Body)
		}
	})
}

// A 1.0 response has no inference, so output that is not the documented
// format is a function failure (apigateway-http.md 5.4), the switch's
// FunctionError.
func TestMalformedV1Response(t *testing.T) {
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("1.0", "GET /hello")
		h.fn.answer(`"bare"`)
		wantAnswer(t, h.get(id, "/hello"), apigatewayv2.FailureAnswersSwitch().Value.FunctionError, "a bare string under 1.0")
	})
}

// An invocation that runs past the integration's TimeoutInMillis answers
// the switch's Timeout (recorded, APIGW2-10 step 03; apigateway-http.md
// 5.6).
func TestIntegrationTimeout(t *testing.T) {
	run(t, func(h *harness) {
		id, integration := h.lambdaAPI("2.0", "GET /slow")
		must(h, apigatewayv2api.OpUpdateIntegration, &apigatewayv2api.UpdateIntegrationInput{ApiId: id, IntegrationId: integration, TimeoutInMillis: new(int32(50))})
		h.fn.hang()
		wantAnswer(t, h.get(id, "/slow"), apigatewayv2.FailureAnswersSwitch().Value.Timeout, "an invocation past its timeout")
		h.fn.releaseAll()
	})
}

// A request body over the payload quota answers the switch's TooLarge
// before anything else, an unknown API id included, and an event over
// Lambda's synchronous limit answers TooLarge without invoking
// (apigateway-http.md 4.7; the sizes are the switch's MaxBody and
// MaxEvent, the answers recorded, APIGW2-10 steps 04 and 06).
func TestSizeLimits(t *testing.T) {
	fa := apigatewayv2.FailureAnswersSwitch().Value
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "POST /upload")
		huge := strings.Repeat("x", fa.MaxBody+1)
		wantAnswer(t, h.send(h.request(http.MethodPost, pathURL("zzzzzzzzzz", "/upload"), huge)), fa.TooLarge, "a body over MaxBody to an unknown API")
		wantAnswer(t, h.send(h.request(http.MethodPost, pathURL(id, "/upload"), huge)), fa.TooLarge, "a body over MaxBody")
		if fa.MaxEvent < fa.MaxBody {
			r := h.request(http.MethodPost, pathURL(id, "/upload"), strings.Repeat("x", fa.MaxEvent))
			r.Header.Set("Content-Type", "text/plain")
			wantAnswer(t, h.send(r), fa.TooLarge, "an event over MaxEvent")
		}
		h.notInvoked("oversized requests")
		if rec := h.send(h.request(http.MethodPost, pathURL(id, "/upload"), strings.Repeat("x", 1<<20))); rec.Code != http.StatusOK {
			t.Errorf("a 1 MiB body = %d %s, want the function's 200", rec.Code, rec.Body)
		}
	})
}

// The layer in front of the gateway answers a request line plus headers
// over 10,240 bytes, the documented quota, with 431 and a body over 10 MiB
// with 413, each with apigw-requestid and no Content-Type (APIGW2-10 steps
// 07 and 05). A body over the gateway's cap but not over 10 MiB, or over
// Lambda's 6 MB event limit, keeps the gateway's 413 with Content-Type
// (step 06).
func TestFrontLayerLimits(t *testing.T) {
	fa := apigatewayv2.FailureAnswersSwitch().Value
	run(t, func(h *harness) {
		id, _ := h.lambdaAPI("2.0", "GET /e", "POST /e")
		host := id + ".execute-api." + region + ".localhost"
		// withHeaders is a GET whose request line and header lines, each
		// with its CRLF, add up to n bytes.
		withHeaders := func(n int) *http.Request {
			r := h.request(http.MethodGet, hostURL(host, "/e"), "")
			fixed := len("GET /e HTTP/1.1\r\n") + len("Host: "+host+":4566\r\n") + len("X-Big: \r\n")
			r.Header.Set("X-Big", strings.Repeat("a", n-fixed))
			return r
		}
		if rec := h.send(withHeaders(10_240)); rec.Code != http.StatusOK {
			t.Errorf("a request line plus headers of 10,240 bytes = %d %s, want the function's 200", rec.Code, rec.Body)
		}
		wantFrontAnswer(t, h.send(withHeaders(10_241)), http.StatusRequestHeaderFieldsTooLarge, "Request Header Fields Too Large", "a request line plus headers of 10,241 bytes")
		post := func(size int) *http.Request {
			r := h.request(http.MethodPost, hostURL(host, "/e"), strings.Repeat("x", size))
			r.Header.Set("Content-Type", "text/plain")
			return r
		}
		wantFrontAnswer(t, h.send(post(10_485_761)), http.StatusRequestEntityTooLarge, "Request Entity Too Large", "a body of 10,485,761 bytes")
		wantAnswer(t, h.send(post(10_485_760)), fa.TooLarge, "a body of 10,485,760 bytes")
		wantAnswer(t, h.send(post(7_000_000)), fa.TooLarge, "a body of 7,000,000 bytes")
	})
}

// wantFrontAnswer checks an answer of the layer in front of the gateway as
// APIGW2-10 steps 05 and 07 recorded it: status, the body
// {"message":"<message>"}, and the headers apigw-requestid and Date, with
// no Content-Type (the server adds Content-Length and Connection).
func wantFrontAnswer(tb testing.TB, rec *httptest.ResponseRecorder, status int, message, what string) {
	tb.Helper()
	body := `{"message":"` + message + `"}`
	if rec.Code != status || rec.Body.String() != body {
		tb.Errorf("%s: response %d %s, want %d %s", what, rec.Code, rec.Body, status, body)
	}
	var names []string
	for name, values := range rec.Header() {
		if len(values) > 0 {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"Apigw-Requestid", "Date"}) {
		tb.Errorf("%s: headers %v, want only Apigw-Requestid and Date (no Content-Type)", what, rec.Header())
	}
}

// What understudy stores but does not run answers 501 when a request
// reaches it, and the function never runs: an AWS_IAM route, HTTP_PROXY
// and service integrations, and a Lambda integration with credentials,
// parameter mapping or a stage variable in its URI.
func TestUnemulatedRequestsAnswer501(t *testing.T) {
	run(t, func(h *harness) {
		fnARN := h.createFunction("fn")
		id := h.apiID("t")
		h.allow("fn", "apigateway", h.executionARN(id)+"/*/*")
		lambdaIn := func() *apigatewayv2api.CreateIntegrationInput {
			return &apigatewayv2api.CreateIntegrationInput{ApiId: id, IntegrationType: apigatewayv2api.IntegrationTypeAwsProxy, IntegrationUri: new(fnARN), PayloadFormatVersion: new("2.0")}
		}
		integrationOf := func(in *apigatewayv2api.CreateIntegrationInput) string {
			return deref(must(h, apigatewayv2api.OpCreateIntegration, in).IntegrationId)
		}
		plain := integrationOf(lambdaIn())
		iam := apigatewayv2api.AuthorizationTypeAwsIam
		must(h, apigatewayv2api.OpCreateRoute, &apigatewayv2api.CreateRouteInput{ApiId: id, RouteKey: "GET /iam", AuthorizationType: &iam, Target: new("integrations/" + plain)})
		h.createRoute(id, "GET /http", integrationOf(&apigatewayv2api.CreateIntegrationInput{
			ApiId: id, IntegrationType: apigatewayv2api.IntegrationTypeHttpProxy, IntegrationUri: new("http://127.0.0.1:9/x"), IntegrationMethod: new("ANY"), PayloadFormatVersion: new("1.0"),
		}))
		h.createRoute(id, "POST /sqs", integrationOf(&apigatewayv2api.CreateIntegrationInput{
			ApiId: id, IntegrationType: apigatewayv2api.IntegrationTypeAwsProxy, IntegrationSubtype: new("SQS-SendMessage"), PayloadFormatVersion: new("1.0"),
			CredentialsArn: new("arn:aws:iam::000000000000:role/apigw"), RequestParameters: map[string]string{"QueueUrl": "http://localhost:4566/000000000000/q", "MessageBody": "$request.body"},
		}))
		creds := lambdaIn()
		creds.CredentialsArn = new("arn:aws:iam::000000000000:role/apigw")
		h.createRoute(id, "GET /creds", integrationOf(creds))
		mapped := lambdaIn()
		mapped.RequestParameters = map[string]string{"overwrite:header.x-extra": "1"}
		h.createRoute(id, "GET /mapped", integrationOf(mapped))
		respMapped := lambdaIn()
		respMapped.ResponseParameters = map[string]map[string]string{"200": {"overwrite:header.x-extra": "1"}}
		h.createRoute(id, "GET /respmapped", integrationOf(respMapped))
		staged := lambdaIn()
		staged.IntegrationUri = new("arn:aws:lambda:us-east-1:000000000000:function:${stageVariables.fn}")
		h.createRoute(id, "GET /staged", integrationOf(staged))
		h.autoStage(id)

		for _, path := range []string{"/iam", "/http", "/creds", "/mapped", "/respmapped", "/staged"} {
			want501(t, h.get(id, path), "GET "+path)
		}
		want501(t, h.send(h.request(http.MethodPost, pathURL(id, "/sqs"), "m")), "POST /sqs")
		h.notInvoked("unemulated integrations")
	})
}

// An API of another account is reached by its id alone, as on AWS, and the
// event's accountId is the API owner's (the logging variables page,
// apigateway-http.md 5.1).
func TestAnotherAccountsAPI(t *testing.T) {
	run(t, func(h *harness) {
		owner, err := aws.ParseAccountID("111111111111")
		if err != nil {
			t.Fatal(err)
		}
		h.Scope.Account = owner
		id, _ := h.lambdaAPI("2.0", "GET /hello")
		if rec := h.get(id, "/hello"); rec.Code != http.StatusOK {
			t.Fatalf("GET /hello = %d %s, want the function's 200", rec.Code, rec.Body)
		}
		if got := obj(h, h.only().event(h), "requestContext")["accountId"]; got != "111111111111" {
			t.Errorf("requestContext.accountId = %v, want the owner 111111111111", got)
		}
	})
}
