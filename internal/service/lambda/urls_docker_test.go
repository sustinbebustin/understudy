//go:build docker

package lambda_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/edge"
	"github.com/sustinbebustin/understudy/internal/ref"
)

// tutorialHandler is index.js of the Lambda guide's response streaming
// tutorial, verbatim
// (https://docs.aws.amazon.com/lambda/latest/dg/response-streaming-tutorial.html).
const tutorialHandler = `exports.handler = awslambda.streamifyResponse(
	async (event, responseStream, _context) => {
		// Metadata is a JSON serializable JS object. Its shape is not defined here.
		const metadata = {
		statusCode: 200,
		headers: {
			"Content-Type": "application/json",
			"CustomHeader": "outerspace"
		}
		};
		// Assign to the responseStream parameter to prevent accidental reuse of the non-wrapped stream.
		responseStream = awslambda.HttpResponseStream.from(responseStream, metadata);
		responseStream.write("Streaming with Helper \n");
		await new Promise(r => setTimeout(r, 1000));
		responseStream.write("Hello 0 \n");
		await new Promise(r => setTimeout(r, 1000));
		responseStream.write("Hello 1 \n");
		await new Promise(r => setTimeout(r, 1000));
		responseStream.write("Hello 2 \n");
		await new Promise(r => setTimeout(r, 1000));
		responseStream.end();
		await responseStream.finished();
	}
  );
`

// getStreamURL creates a nodejs22.x function of index.js with a public
// RESPONSE_STREAM URL and sends that URL a GET through the edge.
func (s *dockerStack) getStreamURL(t *testing.T, name, indexJS string) *httptest.ResponseRecorder {
	t.Helper()
	s.create(t, name, "nodejs22.x", "index.handler", 10, map[string]string{"index.js": indexJS})
	url := mustDispatch(t, s, lambdaapi.OpCreateFunctionUrlConfig, &lambdaapi.CreateFunctionUrlConfigInput{
		FunctionName: name, AuthType: lambdaapi.FunctionUrlAuthTypeNone, InvokeMode: new(lambdaapi.InvokeModeResponseStream),
	}).FunctionUrl
	mustDispatch(t, s, lambdaapi.OpAddPermission, &lambdaapi.AddPermissionInput{
		FunctionName: name, StatementId: "url", Action: "lambda:InvokeFunctionUrl", Principal: "*",
		FunctionUrlAuthType: new(lambdaapi.FunctionUrlAuthTypeNone),
	})
	mustDispatch(t, s, lambdaapi.OpAddPermission, &lambdaapi.AddPermissionInput{
		FunctionName: name, StatementId: "url-invoke", Action: "lambda:InvokeFunction", Principal: "*", InvokedViaFunctionUrl: new(true),
	})
	e, err := edge.New(edge.Options{
		Kernel: s.k, Registry: s.k.Registry(), Identity: s.k.Identity(), Regions: aws.KnownRegions(), Listener: ref.ListenerMain, Admin: http.NotFoundHandler(),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody))
	return rec
}

// The tutorial's own output: "You should see a response like this:
// Streaming with Helper / Hello 0 / Hello 1 / Hello 2", under the status
// and headers of its metadata, answered whole (lambda-events.md 7.5).
func TestDockerResponseStreamURLAnswersTheTutorialHandler(t *testing.T) {
	rec := newDockerStack(t).getStreamURL(t, "tutorial", tutorialHandler)
	expect(t, rec, http.StatusOK, "Streaming with Helper \nHello 0 \nHello 1 \nHello 2 \n")
	if ct, custom := rec.Header().Get("Content-Type"), rec.Header().Get("Customheader"); ct != "application/json" || custom != "outerspace" {
		t.Errorf("Content-Type %q, CustomHeader %q; want application/json and outerspace, as the handler's metadata sets them", ct, custom)
	}
}

// The handler that introduced response streaming
// (https://aws.amazon.com/blogs/compute/introducing-aws-lambda-response-streaming/)
// sets a content type and writes no prelude. The runtime's Content-Type is
// sent to the client; the 200 is inferred (lambda-events.md 7.5).
func TestDockerResponseStreamURLAnswersAStreamWithoutAPrelude(t *testing.T) {
	rec := newDockerStack(t).getStreamURL(t, "plain", `exports.handler = awslambda.streamifyResponse(
    async (event, responseStream, context) => {
        responseStream.setContentType("text/plain");
        responseStream.write("Hello, world!");
        responseStream.end();
    }
);
`)
	expect(t, rec, http.StatusOK, "Hello, world!")
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain" {
		t.Errorf("Content-Type = %q, want the text/plain the handler set", ct)
	}
}

// The Node.js runtime sends a prelude before the first write, and ending
// the stream is not one: a user of AWS's runtime client reports a 200
// without the metadata for end() and a 502 for end("Not Found")
// (lambda-events.md 7.5).
func TestDockerResponseStreamURLLosesTheMetadataOfAStreamNeverWritten(t *testing.T) {
	stack := newDockerStack(t)
	for _, c := range []struct {
		name   string
		end    string
		status int
		body   string
	}{
		{"end", `responseStream.end();`, http.StatusOK, ""},
		{"end-text", `responseStream.end("Not Found");`, http.StatusBadGateway, "Internal Server Error"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := stack.getStreamURL(t, c.name, `exports.handler = awslambda.streamifyResponse(
    async (event, responseStream, context) => {
        const metadata = { statusCode: 404, headers: { "Content-Type": "text/plain", "X-Foo": "Bar" } };
        responseStream = awslambda.HttpResponseStream.from(responseStream, metadata);
        `+c.end+`
    }
);
`)
			expect(t, rec, c.status, c.body)
			if foo := rec.Header().Get("X-Foo"); foo != "" {
				t.Errorf("X-Foo = %q, want none: the runtime never sent the metadata", foo)
			}
		})
	}
}
