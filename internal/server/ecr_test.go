package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/server"
)

const ecrTarget = "AmazonEC2ContainerRegistry_V20150921."

// ecrCall sends one ECR request signed by s.
func ecrCall(t *testing.T, s signer, endpoint, op, body string) wire {
	t.Helper()
	return jsonCall(t, s, endpoint, "ecr", "1.1", ecrTarget+op, body)
}

// mustECR sends one ECR request as the default account's root; any status
// but 200 fails the test.
func mustECR(t *testing.T, endpoint, op, body string) string {
	t.Helper()
	w := ecrCall(t, dummy, endpoint, op, body)
	if w.status != http.StatusOK {
		t.Fatalf("ecr %s = %d %s", op, w.status, w.body)
	}
	return w.body
}

// ECR is wired over awsJson1_1 (ecr.md 2.1) and works with no Docker
// configured: a repository answers the URI Lambda resolves in the local
// image store, and createdAt as epoch seconds.
func TestECRIsWired(t *testing.T) {
	_, endpoint := adminServer(t, server.Config{Docker: server.DockerDisabled{}})
	var out struct {
		Repository struct {
			RepositoryARN, RepositoryURI string
			CreatedAt                    json.Number
		}
	}
	if err := json.Unmarshal([]byte(mustECR(t, endpoint, "CreateRepository", `{"repositoryName":"team/app"}`)), &out); err != nil {
		t.Fatal(err)
	}
	got := out.Repository
	if got.RepositoryARN != "arn:aws:ecr:us-east-1:000000000000:repository/team/app" || got.RepositoryURI != "000000000000.dkr.ecr.us-east-1.amazonaws.com/team/app" {
		t.Errorf("CreateRepository = %+v", got)
	}
	if at, err := got.CreatedAt.Float64(); err != nil || int64(at) != 1791547200 {
		t.Errorf("createdAt = %s, want the frozen clock's 1791547200", got.CreatedAt)
	}
	if body := mustECR(t, endpoint, "DescribeImages", `{"repositoryName":"team/app"}`); strings.TrimSpace(body) != `{"imageDetails":[]}` {
		t.Errorf("DescribeImages = %s, want an empty list", body)
	}
}

// What pushes, pulls or reads an image answers 501, never an empty success
// (ecr.md 11.1): there is no registry.
func TestECRHasNoRegistry(t *testing.T) {
	_, endpoint := start(t)
	mustECR(t, endpoint, "CreateRepository", `{"repositoryName":"app"}`)
	for op, body := range map[string]string{
		"BatchGetImage":               `{"repositoryName":"app","imageIds":[{"imageTag":"latest"}]}`,
		"GetAuthorizationToken":       `{}`,
		"InitiateLayerUpload":         `{"repositoryName":"app"}`,
		"BatchCheckLayerAvailability": `{"repositoryName":"app","layerDigests":["sha256:00"]}`,
		"PutImage":                    `{"repositoryName":"app","imageManifest":"{}"}`,
		"ListImages":                  `{"repositoryName":"app"}`,
		"PutRegistryPolicy":           `{"policyText":"{}"}`,
	} {
		if w := ecrCall(t, dummy, endpoint, op, body); w.status != http.StatusNotImplemented || jsonType(w) != "NotImplemented" {
			t.Errorf("%s = %d %s, want 501 NotImplemented", op, w.status, w.body)
		}
	}
}

// A repository policy is stored and never evaluated, under any iam.enforce
// mode (ecr.md 11.1): one that denies everyone changes no answer and
// journals no advisory, and one that allows everyone grants nothing.
func TestRepositoryPolicyIsNeverEvaluated(t *testing.T) {
	const denyAll = `{"repositoryName":"app","policyText":"{\"Version\":\"2012-10-17\",\"Statement\":[{\"Effect\":\"Deny\",\"Principal\":\"*\",\"Action\":\"ecr:*\"}]}"}`
	const allowAll = `{"repositoryName":"app","policyText":"{\"Version\":\"2012-10-17\",\"Statement\":[{\"Effect\":\"Allow\",\"Principal\":\"*\",\"Action\":\"ecr:*\"}]}"}`
	reads := map[string]string{
		"DescribeRepositories": `{"repositoryNames":["app"]}`,
		"DescribeImages":       `{"repositoryName":"app"}`,
		"ListTagsForResource":  `{"resourceArn":"arn:aws:ecr:us-east-1:000000000000:repository/app"}`,
	}
	for name, mode := range map[string]server.IAMEnforce{"off": server.IAMEnforceOff, "advise": server.IAMEnforceAdvise, "enforce": server.IAMEnforceEnforce} {
		t.Run(name, func(t *testing.T) {
			c, endpoint, u := enforced(t, mode)
			putUserPolicy(t, endpoint, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ecr:*","Resource":"arn:aws:ecr:us-east-1:000000000000:repository/app"}]}`)
			mustECR(t, endpoint, "CreateRepository", `{"repositoryName":"app"}`)

			before := map[string]wire{}
			for op, body := range reads {
				before[op] = ecrCall(t, u, endpoint, op, body)
			}
			mustECR(t, endpoint, "SetRepositoryPolicy", denyAll)
			for op, body := range reads {
				if got := ecrCall(t, u, endpoint, op, body); got.status != http.StatusOK || got.status != before[op].status || got.body != before[op].body {
					t.Errorf("%s = %d %s with a denying repository policy, %d %s without", op, got.status, got.body, before[op].status, before[op].body)
				}
			}
			if w := ecrCall(t, u, endpoint, "DeleteRepositoryPolicy", `{"repositoryName":"app"}`); w.status != http.StatusOK {
				t.Errorf("DeleteRepositoryPolicy = %d %s, want 200", w.status, w.body)
			}
			for _, kind := range []string{"access-denied", "access-would-deny"} {
				if got := enforcementAdvisories(t, c, kind); len(got) != 0 {
					t.Errorf("%s advisories = %q, want none", kind, got)
				}
			}
		})
	}

	_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	mustECR(t, endpoint, "CreateRepository", `{"repositoryName":"app"}`)
	mustECR(t, endpoint, "SetRepositoryPolicy", allowAll)
	deny := ecrapi.DenialError()
	if w := ecrCall(t, u, endpoint, "DescribeImages", reads["DescribeImages"]); w.status != deny.Status || jsonType(w) != shortName(deny) ||
		!strings.Contains(w.body, "ecr:DescribeImages on resource: arn:aws:ecr:us-east-1:000000000000:repository/app") {
		t.Errorf("DescribeImages with no identity policy = %d %s, want ECR's denial", w.status, w.body)
	}

	// Another account's repository needs a policy of its own that allows the
	// caller, which understudy never reads, so the call is always denied.
	putUserPolicy(t, endpoint, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ecr:*","Resource":"*"}]}`)
	if w := ecrCall(t, u, endpoint, "DescribeImages", `{"registryId":"111111111111","repositoryName":"app"}`); w.status != deny.Status || jsonType(w) != shortName(deny) {
		t.Errorf("DescribeImages in another account = %d %s, want ECR's denial", w.status, w.body)
	}
}

// Repositories are listed by `understudy resources`, cleared by reset, and
// come back with their settings, tags and policies from a snapshot.
func TestAdminSnapshotKeepsRepositories(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	mustECR(t, endpoint, "CreateRepository", `{"repositoryName":"app","tags":[{"Key":"env","Value":"dev"}],"imageTagMutability":"IMMUTABLE"}`)
	mustECR(t, endpoint, "PutImageScanningConfiguration", `{"repositoryName":"app","imageScanningConfiguration":{"scanOnPush":true}}`)
	mustECR(t, endpoint, "SetRepositoryPolicy", `{"repositoryName":"app","policyText":"{\"Statement\":[{\"Effect\":\"Allow\",\"Principal\":\"*\",\"Action\":\"ecr:*\"}]}"}`)
	mustECR(t, endpoint, "PutLifecyclePolicy", `{"repositoryName":"app","lifecyclePolicyText":"{\"rules\":[]}`+strings.Repeat(" ", 100)+`"}`)

	reads := map[string]string{
		"DescribeRepositories": `{}`,
		"ListTagsForResource":  `{"resourceArn":"arn:aws:ecr:us-east-1:000000000000:repository/app"}`,
		"GetRepositoryPolicy":  `{"repositoryName":"app"}`,
		"GetLifecyclePolicy":   `{"repositoryName":"app"}`,
	}
	before := map[string]string{}
	for op, body := range reads {
		before[op] = mustECR(t, endpoint, op, body)
	}
	isECR := func(r admin.Resource) bool { return r.Service == "ecr" }
	res, err := c.Resources(t.Context(), admin.ResourceQuery{})
	if err != nil {
		t.Fatal(err)
	}
	want := admin.Resource{Service: "ecr", Account: "000000000000", Region: "us-east-1", ARN: "arn:aws:ecr:us-east-1:000000000000:repository/app", Summary: "image tags IMMUTABLE"}
	if i := slices.IndexFunc(res, isECR); i < 0 || res[i] != want {
		t.Fatalf("resources = %+v, want %+v among them", res, want)
	}

	var archive bytes.Buffer
	if _, err := c.SaveSnapshot(t.Context(), &archive, admin.SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reset(t.Context(), admin.ResetRequest{}); err != nil {
		t.Fatal(err)
	}
	if res, err := c.Resources(t.Context(), admin.ResourceQuery{}); err != nil || slices.ContainsFunc(res, isECR) {
		t.Fatalf("resources after reset = %+v, %v", res, err)
	}
	if w := ecrCall(t, dummy, endpoint, "GetRepositoryPolicy", reads["GetRepositoryPolicy"]); jsonType(w) != "RepositoryNotFoundException" {
		t.Errorf("GetRepositoryPolicy after reset = %d %s, want RepositoryNotFoundException", w.status, w.body)
	}
	if _, err := c.LoadSnapshot(t.Context(), &archive); err != nil {
		t.Fatal(err)
	}
	for op, body := range reads {
		if got := mustECR(t, endpoint, op, body); got != before[op] {
			t.Errorf("%s after the snapshot = %s, before it %s", op, got, before[op])
		}
	}
}
