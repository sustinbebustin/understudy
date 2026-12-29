//go:build docker

package server_test

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/server"
)

// callerFunction requests the URL its event names, as a function handed
// another service's URL as configuration does, and counts its invocations,
// so warm reuse is visible. Without a URL it answers the names under
// localhost its hosts file holds, sorted and joined by spaces.
const callerFunction = `import urllib.request

calls = 0


def handler(event, context):
    global calls
    calls += 1
    if "url" not in event:
        with open("/etc/hosts") as f:
            names = [n for line in f for n in line.split()[1:] if n.endswith(".localhost")]
        return {"calls": calls, "names": " ".join(sorted(names))}
    with urllib.request.urlopen(event["url"], timeout=30) as r:
        return {"calls": calls, "status": r.status, "body": r.read().decode()}
`

// calledFunction answers with the host the request named, which the
// function URL, HTTP API and REST API events all report.
const calledFunction = `def handler(event, context):
    return {"statusCode": 200, "body": "called at " + event["requestContext"]["domainName"]}
`

// pythonZip is handler.py as a base64 zip package.
func pythonZip(t *testing.T, code string) string {
	t.Helper()
	var pkg bytes.Buffer
	zw := zip.NewWriter(&pkg)
	f, err := zw.Create("handler.py")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(code)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(pkg.Bytes())
}

// A function calls a function URL, an HTTP API and a REST API by the URL
// understudy minted for each, though each was created after the function
// had run: the next invocation starts an environment that knows the name.
// While no URL or API is created or deleted, the environment stays warm,
// and an S3 bucket adds no name (ADR 0011, amendment 2026-12-29).
func TestAFunctionReachesTheEndpointsUnderstudyMinted(t *testing.T) {
	cfg := server.Config{Docker: dockerConfig(t)}
	cfg.Lambda.MaxEnvironments = 4
	r := launch(t, cfg)
	r.stopOnCleanup(t)
	client := &http.Client{Timeout: 3 * time.Minute}
	call := func(method, path, service, body string, want int, v any) {
		t.Helper()
		status, out := signedJSON(t, client, method, r.endpoint+path, service, body)
		if status != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, status, out, want)
		}
		if v == nil {
			return
		}
		if err := json.Unmarshal(out, v); err != nil {
			t.Fatalf("%s %s answered %s: %v", method, path, out, err)
		}
	}
	// invoke runs the caller with event, which names no URL when nil, and
	// returns what it answered.
	type answer struct {
		Calls, Status int
		Body, Names   string
		ErrorMessage  string
	}
	invoke := func(event map[string]string) answer {
		t.Helper()
		if event == nil {
			event = map[string]string{}
		}
		payload, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		var got answer
		call(http.MethodPost, "/2015-03-31/functions/caller/invocations", "lambda", string(payload), http.StatusOK, &got)
		return got
	}
	// reaches checks that the caller gets the called function's answer at
	// minted from a fresh environment, then that the environment is reused
	// and knows the names minted so far, no other.
	var names []string
	reaches := func(what, minted string) {
		t.Helper()
		u, err := url.Parse(minted)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := invoke(map[string]string{"url": minted}), (answer{Calls: 1, Status: http.StatusOK, Body: "called at " + u.Hostname()}); got != want {
			t.Errorf("calling the %s at %s = %+v, want %+v from a fresh environment", what, minted, got, want)
		}
		names = append(names, u.Hostname())
		slices.Sort(names)
		if got, want := invoke(nil), (answer{Calls: 2, Names: strings.Join(names, " ")}); got != want {
			t.Errorf("the invocation after calling the %s = %+v, want %+v from the warm environment", what, got, want)
		}
	}

	arns := map[string]string{}
	for name, code := range map[string]string{"caller": callerFunction, "called": calledFunction} {
		var fn struct{ FunctionArn string }
		call(http.MethodPost, "/2015-03-31/functions", "lambda", `{"FunctionName":"`+name+`","Runtime":"python3.13","Handler":"handler.handler","Timeout":60,`+
			`"Role":"arn:aws:iam::000000000000:role/r","Code":{"ZipFile":"`+pythonZip(t, code)+`"}}`, http.StatusCreated, &fn)
		arns[name] = fn.FunctionArn
	}
	permit := func(statement string) {
		t.Helper()
		call(http.MethodPost, "/2015-03-31/functions/called/policy", "lambda", statement, http.StatusCreated, nil)
	}
	permit(`{"StatementId":"url","Action":"lambda:InvokeFunctionUrl","Principal":"*","FunctionUrlAuthType":"NONE"}`)
	permit(`{"StatementId":"url-invoke","Action":"lambda:InvokeFunction","Principal":"*","InvokedViaFunctionUrl":true}`)
	permit(`{"StatementId":"apigateway","Action":"lambda:InvokeFunction","Principal":"apigateway.amazonaws.com"}`)
	if status, out := signedJSON(t, client, http.MethodPut, r.endpoint+"/my-bucket", "s3", ""); status != http.StatusOK {
		t.Fatalf("CreateBucket = %d %s, want 200", status, out)
	}
	if got, want := invoke(nil), (answer{Calls: 1}); got != want {
		t.Fatalf("the caller's first invocation = %+v, want %+v", got, want)
	}

	var config struct{ FunctionURL string }
	call(http.MethodPost, "/2021-10-31/functions/called/url", "lambda", `{"AuthType":"NONE"}`, http.StatusCreated, &config)
	reaches("function URL", config.FunctionURL)

	var api struct {
		APIID       string `json:"apiId"`
		APIEndpoint string `json:"apiEndpoint"`
	}
	call(http.MethodPost, "/v2/apis", "apigateway", `{"name":"http","protocolType":"HTTP"}`, http.StatusCreated, &api)
	var integration struct {
		IntegrationID string `json:"integrationId"`
	}
	call(http.MethodPost, "/v2/apis/"+api.APIID+"/integrations", "apigateway",
		`{"integrationType":"AWS_PROXY","integrationUri":"`+arns["called"]+`","payloadFormatVersion":"2.0"}`, http.StatusCreated, &integration)
	call(http.MethodPost, "/v2/apis/"+api.APIID+"/routes", "apigateway", `{"routeKey":"GET /hello","target":"integrations/`+integration.IntegrationID+`"}`, http.StatusCreated, nil)
	call(http.MethodPost, "/v2/apis/"+api.APIID+"/stages", "apigateway", `{"stageName":"$default","autoDeploy":true}`, http.StatusCreated, nil)
	reaches("HTTP API", api.APIEndpoint+"/hello")

	var rest struct {
		ID             string `json:"id"`
		RootResourceID string `json:"rootResourceId"`
	}
	call(http.MethodPost, "/restapis", "apigateway", `{"name":"rest"}`, http.StatusCreated, &rest)
	method := "/restapis/" + rest.ID + "/resources/" + rest.RootResourceID + "/methods/GET"
	call(http.MethodPut, method, "apigateway", `{"authorizationType":"NONE"}`, http.StatusCreated, nil)
	call(http.MethodPut, method+"/integration", "apigateway",
		`{"type":"AWS_PROXY","httpMethod":"POST","uri":"arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/`+arns["called"]+`/invocations"}`, http.StatusCreated, nil)
	call(http.MethodPost, "/restapis/"+rest.ID+"/deployments", "apigateway", `{"stageName":"s"}`, http.StatusCreated, nil)
	endpoint, err := url.Parse(r.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	// A REST API answers no endpoint; docs/guide/apigateway.md gives the form.
	reaches("REST API", "http://"+rest.ID+".execute-api.us-east-1.localhost:"+endpoint.Port()+"/s/")
}
