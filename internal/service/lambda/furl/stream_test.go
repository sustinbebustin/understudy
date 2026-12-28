package furl_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"testing"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/service/lambda/furl"
)

// integrationResponse is the content type awslambda.HttpResponseStream.from
// posts a stream with a prelude as.
const integrationResponse = "application/vnd.awslambda.http-integration-response"

// nul8 ends a prelude.
const nul8 = "\x00\x00\x00\x00\x00\x00\x00\x00"

// TestInferStreamMatrix is lambda-events.md 7.5. The first row is what the
// Node.js runtime posts for the Lambda guide's tutorial handler; the rows
// named inferred are lambda.url.stream switches.
func TestInferStreamMatrix(t *testing.T) {
	for _, c := range []struct {
		name        string
		contentType string
		stream      string
		status      int
		header      map[string]string
		cookies     []string
		body        string
	}{
		{
			name:        "tutorial",
			contentType: integrationResponse,
			stream:      `{"statusCode":200,"headers":{"Content-Type":"application/json","CustomHeader":"outerspace"}}` + nul8 + "Streaming with Helper \nHello 0 \n",
			status:      200,
			header:      map[string]string{"Content-Type": "application/json", "Customheader": "outerspace"},
			body:        "Streaming with Helper \nHello 0 \n",
		},
		{
			name:        "status, lower-case content type and cookies, one Set-Cookie each",
			contentType: integrationResponse,
			stream:      `{"statusCode":418,"headers":{"content-type":"text/plain"},"cookies":["a=1; Path=/","b=2"]}` + nul8 + "tea",
			status:      418,
			header:      map[string]string{"Content-Type": "text/plain"},
			cookies:     []string{"a=1; Path=/", "b=2"},
			body:        "tea",
		},
		{
			name:        "the first 8 NUL bytes end the prelude, the rest are the body's",
			contentType: integrationResponse,
			stream:      `{"statusCode":200,"headers":{"Content-Type":"image/x-icon"}}` + nul8 + "\x00\x01" + nul8 + "\xff",
			status:      200,
			header:      map[string]string{"Content-Type": "image/x-icon"},
			body:        "\x00\x01" + nul8 + "\xff",
		},
		{
			name:        "empty body",
			contentType: integrationResponse,
			stream:      `{"statusCode":302,"headers":{"Content-Type":"text/plain","Location":"/next"}}` + nul8,
			status:      302,
			header:      map[string]string{"Content-Type": "text/plain", "Location": "/next"},
		},
		{
			name:        "content type in another case, with a parameter",
			contentType: "Application/Vnd.awslambda.http-integration-response; charset=utf-8",
			stream:      `{"statusCode":201,"headers":{"Content-Type":"text/plain"}}` + nul8 + "x",
			status:      201,
			header:      map[string]string{"Content-Type": "text/plain"},
			body:        "x",
		},
		{
			name:        "a body member of the prelude is not the body",
			contentType: integrationResponse,
			stream:      `{"statusCode":200,"headers":{"Content-Type":"text/plain"},"body":{},"isBase64Encoded":1}` + nul8 + "real",
			status:      200,
			header:      map[string]string{"Content-Type": "text/plain"},
			body:        "real",
		},
		{
			name:        "framing headers are dropped",
			contentType: integrationResponse,
			stream:      `{"statusCode":200,"headers":{"Content-Type":"text/plain","Transfer-Encoding":"chunked","content-length":"1"}}` + nul8 + "real",
			status:      200,
			header:      map[string]string{"Content-Type": "text/plain"},
			body:        "real",
		},
		{
			name:        "inferred: prelude defaults",
			contentType: integrationResponse,
			stream:      `{}` + nul8 + "x",
			status:      200,
			header:      map[string]string{"Content-Type": "application/octet-stream"},
			body:        "x",
		},
		{
			name:        "inferred: no prelude",
			contentType: "text/plain",
			stream:      "Hello, world!",
			status:      200,
			header:      map[string]string{"Content-Type": "text/plain"},
			body:        "Hello, world!",
		},
		{
			name:        "inferred: no prelude, the content type decides and not the bytes",
			contentType: "application/octet-stream",
			stream:      `{"statusCode":418}` + nul8 + "tea",
			status:      200,
			header:      map[string]string{"Content-Type": "application/octet-stream"},
			body:        `{"statusCode":418}` + nul8 + "tea",
		},
		{
			name:   "inferred: no prelude and no content type",
			stream: "<html>",
			status: 200,
			header: map[string]string{"Content-Type": "application/octet-stream"},
			body:   "<html>",
		},
		{
			name:        "inferred: HttpResponseStream.from, then end without a write",
			contentType: integrationResponse,
			status:      200,
			header:      map[string]string{"Content-Type": "application/octet-stream"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := furl.InferStream(c.contentType, []byte(c.stream))
			if err != nil {
				t.Fatalf("InferStream: %v", err)
			}
			got := map[string]string{}
			for name := range r.Header {
				got[name] = r.Header.Get(name)
			}
			if r.Status != c.status || !maps.Equal(got, c.header) || !slices.Equal(r.Cookies, c.cookies) || string(r.Body) != c.body {
				t.Errorf("InferStream = %d %v cookies %q %q\nwant          %d %v cookies %q %q", r.Status, got, r.Cookies, r.Body, c.status, c.header, c.cookies, c.body)
			}
		})
	}
}

// A stream posted with the prelude's content type whose prelude does not
// parse is malformed, inferred (lambda.url.stream-malformed-prelude).
func TestInferStreamRefusesMalformedPreludes(t *testing.T) {
	for _, stream := range []string{
		`Not Found`, // HttpResponseStream.from, then end("Not Found") without a write
		`{"statusCode":200}`,
		`{"statusCode":200}` + nul8[:7] + "x",
		nul8 + "x",
		`null` + nul8,
		`[200]` + nul8,
		`{"statusCode":` + nul8,
		`{"statusCode":"200"}` + nul8,
		`{"statusCode":99}` + nul8,
		`{"statusCode":200,"headers":[]}` + nul8,
		`{"statusCode":200,"headers":{"X":["a"]}}` + nul8,
		`{"statusCode":200,"cookies":"a=1"}` + nul8,
	} {
		r, err := furl.InferStream(integrationResponse, []byte(stream))
		if _, ok := errors.AsType[*furl.MalformedError](err); !ok {
			t.Errorf("InferStream(%q) = %+v, %v; want a *MalformedError", stream, r, err)
		}
	}
}

// Whatever a handler puts in its metadata and writes after it comes back
// as it was: no body byte is read as the prelude's or lost to it.
func TestPropertyInferStreamSplitsWhatFromJoins(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		status := rapid.IntRange(200, 599).Draw(t, "status")
		value := rapid.String().Draw(t, "value")
		cookies := rapid.SliceOf(rapid.String()).Draw(t, "cookies")
		body := rapid.SliceOf(rapid.SampledFrom([]byte{0, 0, 0, '{', '}', 'a', 0xff})).Draw(t, "body")
		prelude, err := json.Marshal(map[string]any{"statusCode": status, "headers": map[string]string{"X-Value": value}, "cookies": cookies})
		if err != nil {
			t.Fatal(err)
		}
		r, err := furl.InferStream(integrationResponse, slices.Concat(prelude, []byte(nul8), body))
		if err != nil {
			t.Fatalf("InferStream: %v", err)
		}
		want := http.Header{"X-Value": {value}, "Content-Type": {"application/octet-stream"}}
		if r.Status != status || !maps.EqualFunc(r.Header, want, slices.Equal) || !slices.Equal(r.Cookies, cookies) || !bytes.Equal(r.Body, body) {
			t.Fatalf("InferStream = %+v, want status %d, value %q, cookies %q, body %q", r, status, value, cookies, body)
		}
	})
}
