package auth_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/fuzzseed"
)

// Parsing and refusing a request allocates at most this much: a fixed part
// for the region table and the error texts, and a multiple of the input.
// S3's mismatch answer spells the canonical request three times over in hex
// (CanonicalRequestBytes), whose every byte percent-encoding can triple.
const (
	parseFixedBytes   = 1 << 20
	parseBytesPerByte = 400
)

// refusals verifies a against a secret no seed was signed with, in both
// dialects, and returns each attempt's answer.
func refusals(t *testing.T, a auth.Auth, r *http.Request) []bool {
	t.Helper()
	const secret = "a secret no seed is signed with"
	req := auth.Normalize(r, auth.Unread{})
	var refused []bool
	for _, vocabulary := range []func(*testing.T) auth.Vocabulary{jsonVocabulary, s3Vocabulary} {
		v := vocabulary(t)
		switch a := a.(type) {
		case auth.SigV4Header:
			hashed := auth.Normalize(r, auth.Hashed{})
			refused = append(refused, auth.Verify(a, hashed, secret, a.Time, v) != nil)
		case auth.SigV4Query:
			at := clock.FromWire(a.Time)
			refused = append(refused, auth.VerifyPresignedSince(a, req, secret, a.Time, at, at, v) != nil)
		case auth.SigV2Header:
			refused = append(refused, auth.VerifySigV2(a, req, "/", secret, a.Time, v) != nil)
		case auth.SigV2Query:
			refused = append(refused, auth.VerifySigV2Presigned(a, req, "/", secret, clock.FromWire(docTime), v) != nil)
		case auth.Anonymous:
		}
	}
	return refused
}

// FuzzParse checks the credentials of an arbitrary request: Parse returns
// an Auth or a ParseError and never both or neither, every ParseError
// renders in both dialects, no signature verifies against a secret it was
// not made with, and none of it panics or allocates out of proportion to
// the request.
func FuzzParse(f *testing.F) {
	const (
		zeros  = "0000000000000000000000000000000000000000000000000000000000000000"
		header = "AWS4-HMAC-SHA256 Credential=" + docCredential + ", SignedHeaders=host;x-amz-date, Signature=" + zeros
	)
	f.Add("/test.txt", header, "20130524T000000Z", "", emptyHash, "x-amz-security-token", "token")
	f.Add("/", header, "", "Fri, 24 May 2013 00:00:00 GMT", "UNSIGNED-PAYLOAD", "Range", "bytes=0-9")
	f.Add("/", "AWS4-ECDSA-P256-SHA256 Credential="+docCredential+", SignedHeaders=host, Signature=0", "20130524T000000Z", "", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD", "", "")
	f.Add("/", "AWS AKIAIOSFODNN7EXAMPLE:frJIUN8DYpKDtOLCwo//yllqDzg=", "", "Tue, 27 Mar 2007 19:36:42 +0000", "", "Content-Md5", "x")
	f.Add("/b/k?AWSAccessKeyId=AKIAIOSFODNN7EXAMPLE&Signature=x%3D&Expires=1175139620", "", "", "", "", "", "")
	f.Add("/b/k?AWSAccessKeyId=a&X-Amz-Algorithm=AWS4-HMAC-SHA256", header, "", "", "", "", "")
	f.Add("/", "Bearer token", "", "", "", "", "")
	f.Add("/", strings.Replace(header, "/us-east-1/s3/", "/aws-global/iam/", 1), "20130524T000000Z", "", "", "", "")
	f.Add("/?Action=GetCallerIdentity&"+docPresignQuery(map[string]string{"X-Amz-Credential": url.QueryEscape(globalScope("sts"))}), "", "", "", "", "", "")
	for _, r := range fuzzseed.RecordedRequests(f, "s3") {
		if u, err := url.Parse(r.Request.URL); err == nil && strings.Contains(u.RawQuery, "X-Amz-") {
			f.Add(u.RequestURI(), "", "", "", "", "", "")
		}
	}
	regions := aws.KnownRegions()
	f.Fuzz(func(t *testing.T, target, authz, amzDate, date, payload, name, value string) {
		u, err := url.ParseRequestURI(target)
		if err != nil {
			t.Skip()
		}
		r := &http.Request{Method: http.MethodGet, URL: u, RequestURI: target, Host: "localhost:4566", Header: http.Header{}}
		r.Header.Set("Authorization", authz)
		r.Header.Set("X-Amz-Date", amzDate)
		r.Header.Set("Date", date)
		r.Header.Set("X-Amz-Content-Sha256", payload)
		r.Header.Add(name, value)
		size := len(target) + len(authz) + len(amzDate) + len(date) + len(payload) + len(name) + len(value)

		var a auth.Auth
		var perr auth.ParseError
		var refused []bool
		allocated := fuzzseed.Allocated(func() {
			auth.HoistedHeader(r)
			auth.SessionToken(r)
			if a, perr = auth.Parse(r, regions); perr != nil {
				perr.AWSError(jsonVocabulary(t))
				perr.AWSError(s3Vocabulary(t))
				return
			}
			refused = refusals(t, a, r)
		})
		if (a == nil) == (perr == nil) {
			t.Fatalf("Parse returned auth %#v and error %#v; want exactly one", a, perr)
		}
		for _, ok := range refused {
			if !ok {
				t.Fatalf("%#v verified against a secret it was not signed with", a)
			}
		}
		if limit := uint64(parseFixedBytes + parseBytesPerByte*size); allocated > limit {
			t.Fatalf("a request of %d bytes allocated %d, over %d", size, allocated, limit)
		}
	})
}
