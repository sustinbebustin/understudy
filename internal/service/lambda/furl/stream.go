package furl

import (
	"bytes"
	"mime"
	"net/http"

	"github.com/sustinbebustin/understudy/internal/httpevent"
)

// preludeType is the content type of a stream that opens with a prelude: a
// JSON object of statusCode, headers and cookies, then preludeEnd, then the
// body (lambda-events.md 7.5). awslambda.HttpResponseStream.from in Node.js
// and LambdaFunctionURLStreamingResponse in aws-lambda-go post it.
const preludeType = "application/vnd.awslambda.http-integration-response"

// preludeEnd ends a prelude. JSON holds no NUL byte, so its first
// occurrence is the end even when the body holds more.
const preludeEnd = "\x00\x00\x00\x00\x00\x00\x00\x00"

// streamType is the content type of a stream that names none: what the
// Node.js runtime posts a stream as, and what AWS's Rust runtime writes
// into a prelude without a Content-Type.
const streamType = "application/octet-stream"

// HasPrelude reports whether a runtime that posted contentType wrote a
// prelude.
func HasPrelude(contentType string) bool {
	t, _, err := mime.ParseMediaType(contentType)
	return err == nil && t == preludeType
}

// InferStream turns a whole stream, posted as contentType, into the
// response of a URL whose InvokeMode is RESPONSE_STREAM (lambda-events.md
// 7.5): the prelude's status, headers and cookies over the bytes after it,
// or, for a stream without a prelude, 200 with its bytes and contentType,
// which is inferred. The defaults of a prelude that leaves out statusCode
// (200) or Content-Type (streamType) are inferred too, and so is a stream
// whose prelude does not parse being a *MalformedError.
func InferStream(contentType string, stream []byte) (Response, error) {
	if !HasPrelude(contentType) {
		if contentType == "" {
			contentType = streamType
		}
		return Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: stream}, nil
	}
	prelude, body, ok := bytes.Cut(stream, []byte(preludeEnd))
	if !ok {
		return Response{}, &MalformedError{Problem: "it was posted as " + preludeType + " but no 8 NUL bytes end its prelude; " +
			"a handler that calls HttpResponseStream.from and never writes to the stream posts none"}
	}
	return httpevent.InferPrelude(prelude, body, streamType)
}
