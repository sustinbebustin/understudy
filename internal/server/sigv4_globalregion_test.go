package server_test

import (
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/coverage"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/server"
)

// The tests in this file state understudy's own leniency, not AWS's
// behaviour: an SDK client built with the pseudo-region aws-global, as
// AWS's Java samples build their IAM clients, signs the scope region
// aws-global for IAM and STS once an endpoint override is set, where the
// services' endpoint rules make it sign us-east-1 on AWS
// (sigv4-checksums-endpoints.md 1.4). What IAM and STS answer a request
// that really carries that scope is unrecorded (recording queue AUTH-09).

// globalScoped is s's credentials for service with the scope region
// aws-global, as a client built with the pseudo-region signs against an
// endpoint override.
func globalScoped(t *testing.T, s signer, service string) auth.Signer {
	t.Helper()
	table, err := aws.KnownRegions().WithExtra("aws-global")
	if err != nil {
		t.Fatal(err)
	}
	global, err := table.Parse("aws-global")
	if err != nil {
		t.Fatal(err)
	}
	out := s.scoped(service)
	out.Region = global
	return out
}

// queryAs sends an awsQuery form header-signed by s.
func queryAs(t *testing.T, s auth.Signer, endpoint string, form url.Values) reply {
	t.Helper()
	body := form.Encode()
	req := newRequest(t, http.MethodPost, endpoint+"/", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	auth.Sign(req, []byte(body), s, time.Now())
	return sigv4Do(t, req)
}

// presignedQueryAs sends an awsQuery GET presigned by s.
func presignedQueryAs(t *testing.T, s auth.Signer, endpoint string, form url.Values) reply {
	t.Helper()
	req := newRequest(t, http.MethodGet, endpoint+"/?"+form.Encode(), "")
	auth.Presign(req, s, time.Minute, time.Now())
	return fetch(t, req.URL.String(), nil)
}

// journalRegions are the regions of the journal's events for operation, in
// order.
func journalRegions(t *testing.T, c *admin.Client, operation string) []string {
	t.Helper()
	var out []string
	q := admin.JournalQuery{Operation: operation}
	for {
		page, err := c.JournalEvents(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		for i := range page.Events {
			out = append(out, page.Events[i].Scope.Region)
		}
		if page.Next == 0 {
			return out
		}
		q.Cursor = page.Next
	}
}

// TestGlobalRegionScopeIsServedForIAMAndSTS: under sigv4 parse and verify,
// awsQuery requests to IAM and STS whose credential scope names aws-global
// are served, header signed and presigned, in us-east-1: the journal shows
// that region, and IAM's state is the account's, read back under a
// us-east-1 scope. Under verify the signature is checked against the scope
// as sent.
func TestGlobalRegionScopeIsServedForIAMAndSTS(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode server.SigV4Mode
	}{{"parse", server.SigV4ParseOnly}, {"verify", server.SigV4Verify}} {
		t.Run(tc.name, func(t *testing.T) {
			c, endpoint, _ := sigv4Server(t, server.Config{SigV4: tc.mode})
			iam, sts := globalScoped(t, dummy, "iam"), globalScoped(t, dummy, "sts")
			identity := url.Values{"Action": {"GetCallerIdentity"}, "Version": {"2011-06-15"}}

			created := queryAs(t, iam, endpoint, url.Values{"Action": {"CreateUser"}, "Version": {"2010-05-08"}, "UserName": {"global-user"}})
			if created.status != http.StatusOK {
				t.Fatalf("IAM CreateUser signed for aws-global = %d %s", created.status, created.body)
			}
			if arn := xmlElement(t, created.body, "Arn"); arn != "arn:aws:iam::000000000000:user/global-user" {
				t.Errorf("the user's ARN is %s, want arn:aws:iam::000000000000:user/global-user", arn)
			}
			listed := query(t, dummy, endpoint, "iam", url.Values{"Action": {"ListUsers"}, "Version": {"2010-05-08"}})
			if listed.status != http.StatusOK || !strings.Contains(listed.body, "<UserName>global-user</UserName>") {
				t.Errorf("IAM ListUsers signed for us-east-1 = %d %s; want the user created under aws-global", listed.status, listed.body)
			}
			if got := queryAs(t, sts, endpoint, identity); got.status != http.StatusOK || xmlElement(t, got.body, "Account") != "000000000000" {
				t.Errorf("STS GetCallerIdentity signed for aws-global = %d %s", got.status, got.body)
			}
			if got := presignedQueryAs(t, sts, endpoint, identity); got.status != http.StatusOK || xmlElement(t, got.body, "Account") != "000000000000" {
				t.Errorf("STS GetCallerIdentity presigned for aws-global = %d %s", got.status, got.body)
			}
			if got := presignedQueryAs(t, iam, endpoint, url.Values{"Action": {"ListUsers"}, "Version": {"2010-05-08"}}); got.status != http.StatusOK {
				t.Errorf("IAM ListUsers presigned for aws-global = %d %s", got.status, got.body)
			}

			for operation, calls := range map[string]int{"iam.CreateUser": 1, "sts.GetCallerIdentity": 2} {
				regions := journalRegions(t, c, operation)
				if len(regions) != calls || slices.ContainsFunc(regions, func(r string) bool { return r != "us-east-1" }) {
					t.Errorf("the journal's %s events are in regions %v; want %d in us-east-1", operation, regions, calls)
				}
			}

			if tc.mode != server.SigV4Verify {
				return
			}
			wrong := globalScoped(t, signer{key: "test", secret: "wrong-secret-value"}, "sts")
			for form, got := range map[string]reply{"header": queryAs(t, wrong, endpoint, identity), "presigned": presignedQueryAs(t, wrong, endpoint, identity)} {
				wantAnswer(t, "STS "+form+"-signed for aws-global with a wrong secret", got, 403, "<Code>SignatureDoesNotMatch</Code>")
				if !strings.Contains(got.body, "/aws-global/sts/aws4_request") {
					t.Errorf("%s: the mismatch does not show the scope as sent: %s", form, got.body)
				}
			}
		})
	}
}

// TestGlobalRegionScopeIsRefusedForOtherServices: the leniency is IAM's and
// STS's alone. S3 refuses the scope as AWS was recorded refusing it (s3.md
// 3.2), and every other service by the region table (ADR 0012), with the
// text that names the configuration remedy.
func TestGlobalRegionScopeIsRefusedForOtherServices(t *testing.T) {
	const refusal = "Credential should be scoped to a valid region, not 'aws-global'."
	for _, tc := range []struct {
		name string
		mode server.SigV4Mode
	}{{"parse", server.SigV4ParseOnly}, {"verify", server.SigV4Verify}} {
		t.Run(tc.name, func(t *testing.T) {
			_, endpoint, _ := sigv4Server(t, server.Config{SigV4: tc.mode})

			sqsQuery := queryAs(t, globalScoped(t, dummy, "sqs"), endpoint, url.Values{"Action": {"ListQueues"}, "Version": {"2012-11-05"}})
			wantAnswer(t, "SQS Query signed for aws-global", sqsQuery, 403, "<Code>SignatureDoesNotMatch</Code>")
			if !strings.Contains(html.UnescapeString(sqsQuery.body), refusal) {
				t.Errorf("SQS Query signed for aws-global: %s; want %q", sqsQuery.body, refusal)
			}

			req := newRequest(t, http.MethodPost, endpoint+"/", "{}")
			req.Header.Set("Content-Type", "application/x-amz-json-1.0")
			req.Header.Set("X-Amz-Target", "AmazonSQS.ListQueues")
			auth.Sign(req, []byte("{}"), globalScoped(t, dummy, "sqs"), time.Now())
			wantAnswer(t, "SQS JSON signed for aws-global", sigv4Do(t, req), 400, "InvalidSignatureException")

			req = newRequest(t, http.MethodGet, endpoint+"/", "")
			auth.Sign(req, nil, globalScoped(t, dummy, "s3"), time.Now())
			s3 := sigv4Do(t, req)
			wantAnswer(t, "S3 ListBuckets signed for aws-global", s3, 400, "<Code>AuthorizationHeaderMalformed</Code>")
			// s3.md 3.2: "The authorization header is malformed; the region
			// 'aws-global' is wrong; expecting 'us-east-1'".
			if !strings.Contains(html.UnescapeString(s3.body), "the region 'aws-global' is wrong; expecting 'us-east-1'") {
				t.Errorf("S3 signed for aws-global: %s; want the recorded text naming us-east-1", s3.body)
			}
		})
	}
}

// TestGlobalRegionScopeFollowsTheSigningName: the leniency reads the scope's
// signing name, not the service the request reaches. A presigned REST
// request is S3's whatever its scope names (ARCHITECTURE.md 4.1 rule 8),
// so one whose scope names iam and aws-global gets the answer S3 gives the
// same request scoped to iam and us-east-1, and not S3's refusal of the
// region. No SDK presigns an S3 request with either scope; the test states
// how far the leniency reaches, not what AWS answers.
func TestGlobalRegionScopeFollowsTheSigningName(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode server.SigV4Mode
	}{{"parse", server.SigV4ParseOnly}, {"verify", server.SigV4Verify}} {
		t.Run(tc.name, func(t *testing.T) {
			_, endpoint, _ := sigv4Server(t, server.Config{SigV4: tc.mode})
			presigned := func(s auth.Signer) reply {
				req := newRequest(t, http.MethodGet, endpoint+"/no-such-bucket/key", "")
				auth.Presign(req, s, time.Minute, time.Now())
				return fetch(t, req.URL.String(), nil)
			}
			regional, global := presigned(dummy.scoped("iam")), presigned(globalScoped(t, dummy, "iam"))
			if global.status != regional.status || xmlElement(t, global.body, "Code") != xmlElement(t, regional.body, "Code") {
				t.Errorf("a presigned S3 GET scoped to iam and aws-global = %d %s; want the answer to the us-east-1 scope, %d %s",
					global.status, global.body, regional.status, regional.body)
			}
			if strings.Contains(global.body, "aws-global") {
				t.Errorf("a presigned S3 GET scoped to iam and aws-global is refused for its region: %s", global.body)
			}
			wantAnswer(t, "a presigned S3 GET scoped to s3 and aws-global", presigned(globalScoped(t, dummy, "s3")), 400, "<Code>AuthorizationQueryParametersError</Code>")
		})
	}
}

// TestConfiguredGlobalRegionNameIsStillARegion: a configuration that lists
// aws-global among its regions keeps it a region of its own for every
// service, as before the leniency: the journal shows the name as signed.
func TestConfiguredGlobalRegionNameIsStillARegion(t *testing.T) {
	c, endpoint, _ := sigv4Server(t, server.Config{SigV4: server.SigV4Verify, Regions: []string{"aws-global"}})
	if got := queryAs(t, globalScoped(t, dummy, "iam"), endpoint, url.Values{"Action": {"CreateUser"}, "Version": {"2010-05-08"}, "UserName": {"configured"}}); got.status != http.StatusOK {
		t.Fatalf("IAM CreateUser signed for a configured aws-global = %d %s", got.status, got.body)
	}
	if got := queryAs(t, globalScoped(t, dummy, "sqs"), endpoint, url.Values{"Action": {"ListQueues"}, "Version": {"2012-11-05"}}); got.status != http.StatusOK {
		t.Errorf("SQS ListQueues signed for a configured aws-global = %d %s", got.status, got.body)
	}
	if regions := journalRegions(t, c, "iam.CreateUser"); !slices.Equal(regions, []string{"aws-global"}) {
		t.Errorf("the journal's iam.CreateUser events are in regions %v; want the configured aws-global", regions)
	}
}

// The coverage report lists the leniency as a switch of each service it
// applies to, governing every bound operation, labelled inferred and
// settled by no scenario: AWS's answer is unrecorded (AUTH-09), so the
// switch never reads as recorded.
func TestGlobalRegionScopeSwitchesAreReported(t *testing.T) {
	r := wiredReport(t)
	for _, service := range []string{"iam", "sts"} {
		name := service + ".sigv4.aws-global-scope"
		i := slices.IndexFunc(r.Switches, func(sw coverage.Switch) bool { return sw.Name == name })
		if i < 0 {
			t.Errorf("switch %s is not reported", name)
			continue
		}
		sw := r.Switches[i]
		if sw.Value != "served-in-us-east-1" || sw.Label != evidence.Inferred || sw.Record != "AUTH-09" || sw.Ref != "docs/research/sigv4-checksums-endpoints.md#1.4" {
			t.Errorf("switch %s = %s (%s), record %s, ref %s; want served-in-us-east-1 (inferred), AUTH-09 and the research note's section 1.4",
				name, sw.Value, sw.Label, sw.Record, sw.Ref)
		}
		if none, ok := sw.Settles.(fidelity.NoScenario); !ok || !strings.HasPrefix(none.Reason, "unrecorded: ") {
			t.Errorf("switch %s: Settles = %#v; want NoScenario with a reason that opens \"unrecorded: \"", name, sw.Settles)
		}
		var bound []string
		for _, s := range r.Services {
			if string(s.Service) != service {
				continue
			}
			for _, op := range s.Operations {
				if _, unbound := op.Status.(coverage.Unbound); !unbound {
					bound = append(bound, service+"."+op.Name)
				}
			}
		}
		slices.Sort(bound)
		if got := slices.Sorted(slices.Values(sw.Ops)); len(bound) == 0 || !slices.Equal(got, bound) {
			t.Errorf("switch %s governs %v; want every bound operation of %s, %v", name, got, service, bound)
		}
	}
}
