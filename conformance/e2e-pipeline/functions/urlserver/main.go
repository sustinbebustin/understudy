// Command urlserver is an http.Handler behind a RESPONSE_STREAM function
// URL, through aws-lambda-go's lambdaurl: it answers every request in
// Lambda's HTTP integration streaming format, a JSON prelude, eight NUL
// bytes and the body (lambda-events.md 7.5). The body is the request's, so
// a caller can check its bytes.
//
// The binary is built by the suite (GOOS=linux, CGO_ENABLED=0, the tag
// lambda.norpc, which lambdaurl needs) and shipped as the bootstrap of a
// zip.
package main

import (
	"io"
	"net/http"

	"github.com/aws/aws-lambda-go/lambdaurl"
)

func main() {
	lambdaurl.Start(http.HandlerFunc(echo))
}

func echo(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "application/x-echo")
	h.Set("X-Echo-Path", r.URL.Path)
	h.Add("Set-Cookie", "a=1; Max-Age=60")
	h.Add("Set-Cookie", "b=2")
	w.WriteHeader(http.StatusUnauthorized)
	if _, err := io.Copy(w, r.Body); err != nil {
		panic(err)
	}
}
