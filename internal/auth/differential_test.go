package auth_test

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
)

const specStamp = "20060102T150405Z"

// signedWire is a request signed by the specification's signer, as the
// bytes a client puts on the connection.
type signedWire struct {
	raw         []byte
	key, secret string
	now         time.Time
}

// drawEncodedText encodes s for a query string the way some client would:
// %XY in either case, '+' or %20 for a space, unreserved bytes sometimes
// escaped too.
func drawEncodedText(t *rapid.T, s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		plain := specEncode(string(c)) == string(c)
		switch {
		case plain && rapid.IntRange(0, 9).Draw(t, "escape unreserved") > 0:
			b.WriteByte(c)
		case c == ' ' && rapid.Bool().Draw(t, "plus"):
			b.WriteByte('+')
		case rapid.Bool().Draw(t, "lower hex"):
			fmt.Fprintf(&b, "%%%02x", c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// drawPath draws an escaped path with empty, "." and ".." segments, which
// S3 keeps and the other services normalize.
func drawPath(t *rapid.T) string {
	segment := rapid.OneOf(rapid.SampledFrom([]string{"", ".", "..", "%2F", "%2e%2E"}), rapid.Map(rapid.String(), specEncode), rapid.StringMatching(`[a-z!$&'()*+,;=:@]{1,8}`))
	return "/" + strings.Join(rapid.SliceOfN(segment, 0, 4).Draw(t, "path"), "/")
}

// drawHeaders draws x-amz-meta-* headers, repeated, empty, and padded with
// spaces inside and around their values.
func drawHeaders(t *rapid.T) []specParam {
	value := rapid.StringMatching(`[ \t]{0,2}([!-~]{1,4}([ ]{1,3}|\t)?){0,3}[ \t]{0,2}`)
	out := make([]specParam, rapid.IntRange(0, 4).Draw(t, "headers"))
	for i := range out {
		name := "X-Amz-Meta-" + rapid.SampledFrom([]string{"a", "b", "B", "long-name"}).Draw(t, "header")
		out[i] = specParam{name, value.Draw(t, "header value")}
	}
	return out
}

func drawSignedWire(t *rapid.T) signedWire {
	c := specCredential{
		key: rapid.StringMatching(`[A-Z0-9]{4,20}`).Draw(t, "key"), secret: rapid.StringMatching(`[A-Za-z0-9/+]{40}`).Draw(t, "secret"),
		region:  rapid.SampledFrom([]string{"us-east-1", "eu-west-1"}).Draw(t, "region"),
		service: rapid.SampledFrom([]string{"s3", "sqs", "lambda"}).Draw(t, "service"),
	}
	now := time.Unix(rapid.Int64Range(946684800, 4102444800).Draw(t, "now"), 0).UTC()
	stamp := now.Format(specStamp)
	c.date = stamp[:8]
	path := drawPath(t)
	params := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) specParam {
		return specParam{rapid.StringN(1, 6, 12).Draw(t, "name"), rapid.StringN(0, 6, 12).Draw(t, "value")}
	}), 0, 4).Draw(t, "query")
	body := rapid.SliceOfN(rapid.Byte(), 0, 32).Draw(t, "body")
	method := rapid.SampledFrom([]string{http.MethodGet, http.MethodPut, http.MethodPost, http.MethodDelete}).Draw(t, "method")
	headers := append([]specParam{{"Host", rapid.SampledFrom([]string{"localhost:4566", "bucket.localhost:4566"}).Draw(t, "host")}}, drawHeaders(t)...)

	if rapid.Bool().Draw(t, "presigned") {
		params = append(params,
			specParam{"X-Amz-Algorithm", "AWS4-HMAC-SHA256"}, specParam{"X-Amz-Credential", c.key + "/" + c.scope()},
			specParam{"X-Amz-Date", stamp}, specParam{"X-Amz-Expires", strconv.Itoa(rapid.IntRange(1, 604800).Draw(t, "expires"))})
		signed := signedNames(headers)
		params = append(params, specParam{"X-Amz-SignedHeaders", strings.Join(signed, ";")})
		payload := specHash(nil)
		if c.service == "s3" {
			payload = "UNSIGNED-PAYLOAD"
		} else {
			body = nil // a Coral presign signs the empty body
		}
		sig := specSignature(c, stamp, method, specPath(path, c.service), specQuery(params), headers, signed, payload)
		params = append(params, specParam{"X-Amz-Signature", sig})
		return signedWire{raw: renderWire(t, method, path, params, headers, body), key: c.key, secret: c.secret, now: now}
	}
	headers = append(headers, specParam{"X-Amz-Date", stamp})
	payload := specHash(body)
	if c.service == "s3" {
		if rapid.Bool().Draw(t, "unsigned payload") {
			payload = "UNSIGNED-PAYLOAD"
		}
		headers = append(headers, specParam{"x-amz-content-sha256", payload})
	}
	signed := signedNames(headers)
	sig := specSignature(c, stamp, method, specPath(path, c.service), specQuery(params), headers, signed, payload)
	separator := rapid.SampledFrom([]string{", ", ","}).Draw(t, "separator")
	headers = append(headers, specParam{"Authorization", "AWS4-HMAC-SHA256 " + strings.Join([]string{
		"Credential=" + c.key + "/" + c.scope(), "SignedHeaders=" + strings.Join(signed, ";"), "Signature=" + sig,
	}, separator)})
	return signedWire{raw: renderWire(t, method, path, params, headers, body), key: c.key, secret: c.secret, now: now}
}

func signedNames(headers []specParam) []string {
	names := make([]string, len(headers))
	for i, h := range headers {
		names[i] = strings.ToLower(h.name)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func renderWire(t *rapid.T, method, path string, params, headers []specParam, body []byte) []byte {
	pairs := make([]string, len(params))
	for i, p := range params {
		pairs[i] = drawEncodedText(t, p.name) + "=" + drawEncodedText(t, p.value)
	}
	target := path
	if len(pairs) > 0 {
		target += "?" + strings.Join(rapid.Permutation(pairs).Draw(t, "query order"), "&")
	}
	var b bytes.Buffer
	b.WriteString(method + " " + target + " HTTP/1.1\r\n")
	for _, h := range headers {
		b.WriteString(h.name + ":" + h.value + "\r\n")
	}
	b.WriteString("User-Agent: spec\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n")
	b.Write(body)
	return b.Bytes()
}

// accepts reads raw as net/http hands a request to the emulator and reports
// whether package auth verifies it for a caller that knows only key and
// secret, under the S3 dialect for s3 and presigned requests and Coral's for
// the rest, with why not otherwise.
func accepts(t *testing.T, raw []byte, key, secret string, now time.Time) (ok bool, why string) {
	t.Helper()
	r, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(raw)))
	if err != nil {
		return false, "net/http: " + err.Error()
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return false, "net/http: " + err.Error()
	}
	a, perr := auth.Parse(r, aws.KnownRegions())
	if perr != nil {
		return false, fmt.Sprintf("Parse: %#v", perr)
	}
	if sent, _ := auth.AccessKey(a); sent != key {
		return false, "unknown access key " + strconv.Quote(sent)
	}
	req := auth.Normalize(r, auth.Hashed{SHA256: sha256.Sum256(body)})
	switch a := a.(type) {
	case auth.SigV4Header:
		v := jsonVocabulary(t)
		if a.Credential.Service == "s3" {
			v = s3Vocabulary(t)
		}
		if err := auth.Verify(a, req, secret, now, v); err != nil {
			return false, err.Message
		}
	case auth.SigV4Query:
		if err := auth.VerifyPresignedSince(a, req, secret, now, clock.FromWire(now), clock.FromWire(now), s3Vocabulary(t)); err != nil {
			return false, err.Message
		}
	case auth.Anonymous, auth.SigV2Header, auth.SigV2Query:
		return false, fmt.Sprintf("Parse = %T", a)
	}
	return true, ""
}

// checkMutation signs a request by the specification, requires auth to
// accept it, then changes one byte anywhere in it, headers, framing and
// body included, and requires auth to accept the result only when the
// specification still does.
func checkMutation(t *testing.T) func(*rapid.T) {
	t.Helper()
	return func(rt *rapid.T) {
		w := drawSignedWire(rt)
		if !specAccepts(w.raw, w.key, w.secret, w.now) {
			rt.Fatalf("the test's verifier refuses its own signature:\n%q", w.raw)
		}
		if ok, why := accepts(t, w.raw, w.key, w.secret, w.now); !ok {
			rt.Fatalf("auth refuses a request signed by the specification: %s\n%q", why, w.raw)
		}
		i := rapid.IntRange(0, len(w.raw)-1).Draw(rt, "index")
		mutated := slices.Clone(w.raw)
		mutated[i] = rapid.Byte().Filter(func(b byte) bool { return b != w.raw[i] }).Draw(rt, "byte")
		if ok, _ := accepts(t, mutated, w.key, w.secret, w.now); ok && !specAccepts(mutated, w.key, w.secret, w.now) {
			rt.Fatalf("auth accepts a request whose byte %d changed from %q to %q, which the specification refuses:\n%q", i, w.raw[i], mutated[i], mutated)
		}
	}
}

func TestVerifyAgreesWithTheSpecification(t *testing.T) {
	rapid.Check(t, checkMutation(t))
}

func FuzzVerifyAgreesWithTheSpecification(f *testing.F) {
	f.Fuzz(func(t *testing.T, data []byte) {
		rapid.MakeFuzz(checkMutation(t))(t, data)
	})
}
