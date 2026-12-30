package ecr_test

import (
	"context"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
)

// gate is a fake Authorizer that records the step-8 questions, by
// operation name as "action resource", and answers each with verdict.
type gate struct {
	mu      sync.Mutex
	verdict kernel.Verdict
	asked   map[string][]string
}

func (g *gate) Authorize(_ context.Context, c *kernel.Call, q kernel.AuthzQuery) kernel.Verdict {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range q.Pairs {
		resource := "*"
		if r, ok := p.Resource.(kernel.ResourceARN); ok {
			resource = r.ARN.String()
		}
		if p.DenialResource != "" {
			resource += ", denied as " + p.DenialResource
		}
		g.asked[c.Op().ID.Name] = append(g.asked[c.Op().ID.Name], p.Action.String()+" "+resource)
	}
	return g.verdict
}

func runGated(t *testing.T, verdict kernel.Verdict, fn func(h *harness, g *gate)) {
	t.Helper()
	g := &gate{verdict: verdict, asked: map[string][]string{}}
	run(t, func(h *harness) { fn(h, g) }, kerneltest.Authorizer(g))
}

// Step 8 asks about each operation's own ecr: action on the ARN of every
// repository it names, whether or not it exists, and about
// ecr:TagResource beside ecr:CreateRepository only when the call carries
// tags (ecr.md 9).
func TestStep8AsksAboutTheRepository(t *testing.T) {
	runGated(t, kernel.Allowed{}, func(h *harness, g *gate) {
		if undeclared := kerneltest.UndeclaredActions(h.Kernel, ecrapi.Service()); len(undeclared) != 0 {
			h.Errorf("bindings without declared actions: %v", undeclared)
		}
		const app = arnPrefix + "team/app"
		name := "team/app"
		h.create("plain")
		must(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{RepositoryName: name, Tags: wire("a=b")})
		h.names()
		must(h, ecrapi.OpDescribeRepositories, &ecrapi.DescribeRepositoriesInput{RepositoryNames: []string{name, "plain"}})
		_, _ = call(h, ecrapi.OpDescribeImages, &ecrapi.DescribeImagesInput{RegistryId: new("123456789012"), RepositoryName: "gone"})
		must(h, ecrapi.OpPutImageScanningConfiguration, &ecrapi.PutImageScanningConfigurationInput{RepositoryName: name})
		must(h, ecrapi.OpPutImageTagMutability, &ecrapi.PutImageTagMutabilityInput{RepositoryName: name, ImageTagMutability: ecrapi.ImageTagMutabilityMutable})
		must(h, ecrapi.OpSetRepositoryPolicy, &ecrapi.SetRepositoryPolicyInput{RepositoryName: name, PolicyText: repositoryPolicy})
		must(h, ecrapi.OpGetRepositoryPolicy, &ecrapi.GetRepositoryPolicyInput{RepositoryName: name})
		must(h, ecrapi.OpDeleteRepositoryPolicy, &ecrapi.DeleteRepositoryPolicyInput{RepositoryName: name})
		must(h, ecrapi.OpPutLifecyclePolicy, &ecrapi.PutLifecyclePolicyInput{RepositoryName: name, LifecyclePolicyText: lifecyclePolicy})
		must(h, ecrapi.OpGetLifecyclePolicy, &ecrapi.GetLifecyclePolicyInput{RepositoryName: name})
		must(h, ecrapi.OpDeleteLifecyclePolicy, &ecrapi.DeleteLifecyclePolicyInput{RepositoryName: name})
		must(h, ecrapi.OpTagResource, &ecrapi.TagResourceInput{ResourceArn: app, Tags: wire("c=d")})
		must(h, ecrapi.OpListTagsForResource, &ecrapi.ListTagsForResourceInput{ResourceArn: app})
		must(h, ecrapi.OpUntagResource, &ecrapi.UntagResourceInput{ResourceArn: app, TagKeys: []string{"c"}})
		must(h, ecrapi.OpDeleteRepository, &ecrapi.DeleteRepositoryInput{RepositoryName: name})

		want := map[string][]string{
			"CreateRepository": {
				"ecr:CreateRepository " + arnPrefix + "plain",
				"ecr:CreateRepository " + app, "ecr:TagResource " + app,
			},
			"DescribeRepositories": {
				"ecr:DescribeRepositories *, denied as " + arnPrefix + "*",
				"ecr:DescribeRepositories " + app, "ecr:DescribeRepositories " + arnPrefix + "plain",
			},
			"DescribeImages": {"ecr:DescribeImages arn:aws:ecr:us-east-1:123456789012:repository/gone"},
		}
		for _, op := range []string{
			"PutImageScanningConfiguration", "PutImageTagMutability", "SetRepositoryPolicy", "GetRepositoryPolicy", "DeleteRepositoryPolicy",
			"PutLifecyclePolicy", "GetLifecyclePolicy", "DeleteLifecyclePolicy", "TagResource", "ListTagsForResource", "UntagResource", "DeleteRepository",
		} {
			want[op] = []string{"ecr:" + op + " " + app}
		}
		if diff := cmp.Diff(want, g.asked); diff != "" {
			h.Errorf("step 8 (-want +asked):\n%s", diff)
		}
		if bound := len(slices.Collect(maps.Keys(g.asked))); bound != 15 {
			h.Errorf("the test calls %d operations, want all 15 bound ones", bound)
		}
	})
}

// A denied call answers the generic Coral identity at 400 (ecr.md 9;
// switch ecr.denial.status) and writes nothing.
func TestDeniedCreateStoresNothing(t *testing.T) {
	runGated(t, kernel.Denied{Message: "User: u is not authorized to perform: ecr:CreateRepository"}, func(h *harness, _ *gate) {
		_, err := call(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{RepositoryName: "app"})
		denial := ecrapi.Service().Denial.Identity
		if denial.Shape != "com.amazon.coral.service#AccessDeniedException" || denial.Status != 400 {
			h.Errorf("ecr denial identity = %s %d, want com.amazon.coral.service#AccessDeniedException 400", denial.Shape, denial.Status)
		}
		wantError(h, "a denied CreateRepository", err, denial, "")
		if got := h.svc.Resources(h.Scope); len(got) != 0 {
			h.Errorf("a denied CreateRepository stored %+v", got)
		}
	})
}
