package auth_test

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
)

// The tests in this file state understudy's own leniency, not AWS's
// behaviour: an SDK client built with the pseudo-region aws-global signs
// the scope region aws-global for IAM and STS once an endpoint override is
// set, where the services' endpoint rules make it sign us-east-1 on AWS
// (sigv4-checksums-endpoints.md 1.4). What IAM and STS answer a request
// that really carries that scope is unrecorded (recording queue AUTH-09).

// globalScope is a credential scope naming aws-global for service.
func globalScope(service string) string {
	return docKeyID + "/20130524/aws-global/" + service + "/aws4_request"
}

// credentialOf is the credential of a parsed SigV4 request.
func credentialOf(t *testing.T, a auth.Auth) auth.Credential {
	t.Helper()
	switch a := a.(type) {
	case auth.SigV4Header:
		return a.Credential
	case auth.SigV4Query:
		return a.Credential
	case auth.SigV2Header, auth.SigV2Query, auth.Anonymous:
	}
	t.Fatalf("Parse = %#v, want a SigV4 credential", a)
	return auth.Credential{}
}

// A scope naming aws-global and signed for IAM or STS is served in the
// default region, in the header and the presigned form: the request's
// region, which the edge routes by and the journal shows, is us-east-1.
func TestParseServesAGlobalRegionScopeOfIAMAndSTSInTheDefaultRegion(t *testing.T) {
	for _, service := range []string{"iam", "sts"} {
		for _, tc := range []struct {
			name string
			r    *http.Request
		}{
			{"header", serverRequest(t, http.MethodPost, "/", "localhost:4566", map[string]string{
				"X-Amz-Date":    "20130524T000000Z",
				"Authorization": docAuthorization(globalScope(service), "host;x-amz-date"),
			})},
			{"presigned", serverRequest(t, http.MethodGet, "/?Action=GetCallerIdentity&Version=2011-06-15&"+
				docPresignQuery(map[string]string{"X-Amz-Credential": url.QueryEscape(globalScope(service))}), "localhost:4566", nil)},
		} {
			t.Run(service+" "+tc.name, func(t *testing.T) {
				a, perr := auth.Parse(tc.r, aws.KnownRegions())
				if perr != nil {
					t.Fatalf("Parse refused the scope: %#v", perr)
				}
				cred := credentialOf(t, a)
				if cred.Region != aws.DefaultRegion() || cred.Service != service || cred.Key != docKeyID || cred.Date != "20130524" {
					t.Errorf("credential = %+v; want key %s, date 20130524, region %s, service %s", cred, docKeyID, aws.DefaultRegion(), service)
				}
				if src := a.RegionSource(); src != (aws.CredentialScope{Region: aws.DefaultRegion()}) {
					t.Errorf("RegionSource = %#v, want the credential scope's region %s", src, aws.DefaultRegion())
				}
			})
		}
	}
}

// Every other signing name keeps refusing aws-global: S3 as AWS was
// recorded refusing it (s3.md 3.2), the rest by the region table (ADR 0012).
// Under iam and sts the scope's other faults are still reported, and no
// other name the table lacks is accepted.
func TestParseRefusesAGlobalRegionScopeOfOtherServices(t *testing.T) {
	parse := func(scope string) auth.ParseError {
		_, perr := auth.Parse(serverRequest(t, http.MethodPost, "/", "localhost:4566", map[string]string{
			"X-Amz-Date":           "20130524T000000Z",
			"X-Amz-Content-Sha256": emptyHash,
			"Authorization":        docAuthorization(scope, "host;x-amz-date"),
		}), aws.KnownRegions())
		return perr
	}
	for _, service := range []string{"s3", "sqs", "sns", "lambda", "dynamodb", "iams", "IAM", "ststs", ""} {
		perr := parse(globalScope(service))
		unknown, ok := perr.(auth.UnknownRegion)
		if !ok || unknown.Region != "aws-global" || unknown.Service != service {
			t.Errorf("service %q: Parse error = %#v; want UnknownRegion aws-global", service, perr)
		}
	}
	for _, tc := range []struct {
		name, scope string
		want        auth.Problem
	}{
		{"terminator", docKeyID + "/20130524/aws-global/iam/aws5_request", auth.InvalidTerminator},
		{"scope date", docKeyID + "/2013-5-24/aws-global/sts/aws4_request", auth.InvalidScopeDate},
	} {
		perr := parse(tc.scope)
		if invalid, ok := perr.(auth.Invalid); !ok || invalid.Problem != tc.want {
			t.Errorf("aws-global with a wrong %s: Parse error = %#v; want Invalid with problem %d", tc.name, perr, tc.want)
		}
	}
	for _, region := range []string{"aws-cn-global", "aws-us-gov-global", "global", "AWS-GLOBAL", "xx-nowhere-1"} {
		perr := parse(docKeyID + "/20130524/" + region + "/iam/aws4_request")
		if _, ok := perr.(auth.UnknownRegion); !ok {
			t.Errorf("region %q signed for iam: Parse error = %#v; want UnknownRegion", region, perr)
		}
	}
}

// A table that lists aws-global among its extras keeps it a region of its
// own for every service, as before the leniency: the configured name wins.
func TestParseKeepsAConfiguredGlobalRegionName(t *testing.T) {
	table, err := aws.KnownRegions().WithExtra("aws-global")
	if err != nil {
		t.Fatal(err)
	}
	for _, service := range []string{"iam", "sts", "sqs"} {
		a, perr := auth.Parse(serverRequest(t, http.MethodPost, "/", "localhost:4566", map[string]string{
			"X-Amz-Date":    "20130524T000000Z",
			"Authorization": docAuthorization(globalScope(service), "host;x-amz-date"),
		}), table)
		if perr != nil {
			t.Fatalf("%s: Parse refused a configured region: %#v", service, perr)
		}
		if got := credentialOf(t, a).Region.String(); got != "aws-global" {
			t.Errorf("%s: region %q, want the configured aws-global", service, got)
		}
	}
}

// globalWire is an awsQuery request to service whose credential scope
// names aws-global, header signed or presigned by the test's second signer
// (specsigner_test.go). The signer derives its key and string to sign for
// keyRegion: aws-global is what a client sends, another region a signature
// that does not belong to the scope sent.
func globalWire(t *testing.T, service, keyRegion, secret string, presigned bool) *http.Request {
	t.Helper()
	const stamp = "20130524T000000Z"
	c := specCredential{key: docKeyID, secret: secret, date: stamp[:8], region: keyRegion, service: service}
	host := specParam{"Host", "localhost:4566"}
	if presigned {
		params := []specParam{
			{"Action", "GetCallerIdentity"},
			{"Version", "2011-06-15"},
			{"X-Amz-Algorithm", "AWS4-HMAC-SHA256"},
			{"X-Amz-Credential", globalScope(service)},
			{"X-Amz-Date", stamp},
			{"X-Amz-Expires", "900"},
			{"X-Amz-SignedHeaders", "host"},
		}
		sig := specSignature(c, stamp, http.MethodGet, "/", specQuery(params), []specParam{host}, []string{"host"}, specHash(nil))
		return serverRequest(t, http.MethodGet, "/?"+specQuery(params)+"&X-Amz-Signature="+sig, host.value, nil)
	}
	headers := []specParam{host, {"X-Amz-Date", stamp}}
	signed := []string{"host", "x-amz-date"}
	sig := specSignature(c, stamp, http.MethodPost, "/", "", headers, signed, specHash(nil))
	return serverRequest(t, http.MethodPost, "/", host.value, map[string]string{
		"X-Amz-Date":    stamp,
		"Authorization": "AWS4-HMAC-SHA256 Credential=" + globalScope(service) + ", SignedHeaders=" + strings.Join(signed, ";") + ", Signature=" + sig,
	})
}

// verifyGlobal parses r against the default table and verifies it with the
// documentation secret, as the edge does under sigv4 verify.
func verifyGlobal(t *testing.T, r *http.Request, v auth.Vocabulary) *awserr.Error {
	t.Helper()
	a, perr := auth.Parse(r, aws.KnownRegions())
	if perr != nil {
		t.Fatalf("Parse refused the scope: %#v", perr)
	}
	req := auth.Normalize(r, auth.Hashed{SHA256: sha256.Sum256(nil)})
	switch a := a.(type) {
	case auth.SigV4Header:
		return auth.Verify(a, req, docSecret, docTime, v)
	case auth.SigV4Query:
		return auth.VerifyPresignedSince(a, req, docSecret, docTime, clock.FromWire(a.Time), clock.FromWire(docTime), v)
	case auth.SigV2Header, auth.SigV2Query, auth.Anonymous:
	}
	t.Fatalf("Parse = %#v, want a SigV4 credential", a)
	return nil
}

// Under sigv4 verify the signature is checked against the scope as the
// client signed it: the signing key and the string to sign both name
// aws-global, though the request is served in us-east-1. A request that
// names aws-global with a signature made for us-east-1 does not verify.
func TestVerifyChecksAGlobalRegionScopeAsSent(t *testing.T) {
	v := queryVocabulary(t)
	for _, service := range []string{"iam", "sts"} {
		for _, form := range []struct {
			name      string
			presigned bool
		}{{"header", false}, {"presigned", true}} {
			t.Run(service+" "+form.name, func(t *testing.T) {
				mustVerify(t, verifyGlobal(t, globalWire(t, service, "aws-global", docSecret, form.presigned), v))

				err := verifyGlobal(t, globalWire(t, service, "aws-global", "another-secret", form.presigned), v)
				if err == nil || err.ID != v.Mismatch {
					t.Fatalf("a wrong secret: verify = %#v; want Mismatch", err)
				}
				if scope := "20130524/aws-global/" + service + "/aws4_request"; !strings.Contains(err.Message, "\n"+scope+"\n") {
					t.Errorf("the mismatch's string to sign does not carry the scope as sent, %s:\n%s", scope, err.Message)
				}

				err = verifyGlobal(t, globalWire(t, service, "us-east-1", docSecret, form.presigned), v)
				if err == nil || err.ID != v.Mismatch {
					t.Errorf("a signature made for us-east-1 under a scope naming aws-global: verify = %#v; want Mismatch", err)
				}
			})
		}
	}
}

// Sign and Presign, the client side tests and tools play, and the
// verifiers agree on a scope naming aws-global.
func TestSignAndVerifyAgreeOnAGlobalRegionScope(t *testing.T) {
	table, err := aws.KnownRegions().WithExtra("aws-global")
	if err != nil {
		t.Fatal(err)
	}
	global, err := table.Parse("aws-global")
	if err != nil {
		t.Fatal(err)
	}
	v := queryVocabulary(t)
	for _, service := range []string{"iam", "sts"} {
		signer := auth.Signer{AccessKeyID: docKeyID, SecretAccessKey: docSecret, Region: global, Service: service}
		client := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost:4566/", http.NoBody)
		auth.Sign(client, nil, signer, docTime)
		header := serverRequest(t, http.MethodPost, "/", "localhost:4566", nil)
		header.Header = client.Header.Clone()
		mustVerify(t, verifyGlobal(t, header, v))

		client = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:4566/?Action=GetCallerIdentity&Version=2011-06-15", http.NoBody)
		auth.Presign(client, signer, 15*time.Minute, docTime)
		mustVerify(t, verifyGlobal(t, serverRequest(t, http.MethodGet, client.URL.RequestURI(), "localhost:4566", nil), v))
	}
}
