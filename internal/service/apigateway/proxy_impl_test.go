package apigateway_test

import (
	"net/http"
	"slices"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/apigatewayapi"
	"github.com/sustinbebustin/understudy/internal/service/apigateway"
)

// An ANY method presents ANY as the method segment of its source ARN, and
// the root resource an empty last segment, as switch
// apigateway.lambda.permission describes (APIGW1-15, apigateway-rest.md
// 5.4): a permission naming the request's verb instead does not let a GET
// through an ANY method.
func TestSourceARNOfAnyMethodAndRoot(t *testing.T) {
	denial := apigateway.PermissionSwitch().Value.Denial
	run(t, func(h *harness) {
		fnARN := h.createFunction("fn")
		id, root := h.api("t")
		items := h.resource(id, root, "items")
		h.proxy(id, items, "ANY", fnARN)
		h.proxy(id, root, http.MethodGet, fnARN)
		h.deploy(id)

		h.allow("verb", apigateway.SourceARN(region, account, id, "s", http.MethodGet, "/items"))
		wantAnswer(t, h.get(id, "/s/items"), denial, "a GET permission for an ANY method")
		h.notInvoked("a GET permission for an ANY method")

		h.allow("any", apigateway.SourceARN(region, account, id, "s", "ANY", "/items"))
		if rec := h.get(id, "/s/items"); rec.Code != http.StatusOK {
			t.Errorf("GET /s/items with a permission for ANY /items = %d %s, want 200", rec.Code, rec.Body)
		}

		wantAnswer(t, h.get(id, "/s/"), denial, "the root without a permission")
		h.allow("root", h.executionARN(id)+"/s/GET/")
		if rec := h.get(id, "/s/"); rec.Code != http.StatusOK {
			t.Errorf("GET /s/ with a permission for s/GET/ = %d %s, want 200", rec.Code, rec.Body)
		}
	})
}

// A request that sends its own X-Amzn-Trace-Id sees that value in the
// event, as sent, in headers and multiValueHeaders. AWS documents that
// such a request gets no header added and its trace passed through
// (apigateway-rest.md 5.1); the value is understudy's choice, not AWS's
// recorded behavior: no recording sent the header (APIGW1-16), so whether
// API Gateway appends a part of its own is unknown (InvokeRestApi's
// coverage note says so).
//
// API Gateway adds its own only to a request without the header, so one
// sent empty counts as sent: the event reports the client's lines, an
// empty one included, and no added Root takes the place of a value that
// follows it.
func TestClientTraceHeaderReachesTheEventAsSent(t *testing.T) {
	const sent = "Root=1-5e5fe6fe-0123456789abcdef01234567;Sampled=1"
	for _, tc := range []struct {
		name   string
		lines  []string
		single string
	}{
		{"one value", []string{sent}, sent},
		{"an empty value", []string{""}, ""},
		{"an empty line, then a value", []string{"", sent}, sent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run(t, func(h *harness) {
				id, _ := h.proxyAPI()
				r := h.request(http.MethodGet, pathURL(id, "/s/"), "")
				r.Header["X-Amzn-Trace-Id"] = tc.lines
				if rec := h.send(r); rec.Code != http.StatusOK {
					t.Fatalf("GET /s/ = %d %s, want the function's 200", rec.Code, rec.Body)
				}
				ev := h.only().event(h)
				if got, ok := obj(h, ev, "headers")["X-Amzn-Trace-Id"]; !ok || got != tc.single {
					t.Errorf("headers.X-Amzn-Trace-Id = %#v, want the client's %q", got, tc.single)
				}
				if got := anyStrings(obj(h, ev, "multiValueHeaders")["X-Amzn-Trace-Id"]); !slices.Equal(got, tc.lines) {
					t.Errorf("multiValueHeaders.X-Amzn-Trace-Id = %q, want the client's %q", got, tc.lines)
				}
			})
		})
	}
}

// With several unserved integration settings, credentials answer first:
// AWS assumes the role instead of checking the function policy
// (apigateway-rest.md 3.4, 5.4), so the answer names the role whatever
// else is set, and the function never runs.
func TestCredentialsAnswerBeforeOtherSettings(t *testing.T) {
	run(t, func(h *harness) {
		id := h.proxyRoot(&apigatewayapi.CreateRestApiInput{Name: "t"}, func(in *apigatewayapi.PutIntegrationInput) {
			in.Credentials = new("arn:aws:iam::" + account + ":role/apigw")
			in.Uri = new("arn:aws:apigateway:" + region + ":lambda:path/2015-03-31/functions/arn:aws:lambda:" + region + ":" + account + ":function:${stageVariables.fn}/invocations")
			in.ContentHandling = new(apigatewayapi.ContentHandlingStrategyConvertToText)
		})
		h.deploy(id)
		want501(t, h.get(id, "/s/"), "credentials", "credentials with a stage-variable uri and contentHandling", "role/apigw")
		h.notInvoked("credentials with a stage-variable uri and contentHandling")
	})
}
