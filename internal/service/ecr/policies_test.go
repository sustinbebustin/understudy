package ecr_test

import (
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
)

// repositoryPolicy is the shape of the model's own example (ecr.md 6): a
// policy with no Resource, laid out as nobody would normalize it.
const repositoryPolicy = `{
  "Version" : "2008-10-17",
  "Statement" : [ { "Sid" : "new statement", "Effect" : "Allow",
    "Principal" : { "AWS" : "arn:aws:iam::012345678901:role/CodeDeployDemo" },
    "Action" : [ "ecr:GetDownloadUrlForLayer", "ecr:BatchGetImage" ] } ]
}`

const lifecyclePolicy = `{"rules": [{"rulePriority": 1, "description": "expire untagged images",
  "selection": {"tagStatus": "untagged", "countType": "imageCountMoreThan", "countNumber": 5}, "action": {"type": "expire"}}]}`

const (
	noRepositoryPolicy = "Repository policy does not exist for the repository with name 'app' in the registry with id '000000000000'"
	noLifecyclePolicy  = "Lifecycle policy does not exist for the repository with name 'app' in the registry with id '000000000000'"
)

// A repository policy is stored and answered as it was sent, by the set,
// the get and the delete (ecr.md 6; switch ecr.policy-text.echo).
func TestRepositoryPolicyRoundTrip(t *testing.T) {
	run(t, func(h *harness) {
		h.create("app")
		in := &ecrapi.GetRepositoryPolicyInput{RepositoryName: "app"}
		wantError(h, "GetRepositoryPolicy without a policy", errOf(call(h, ecrapi.OpGetRepositoryPolicy, in)),
			ecrapi.IdentityRepositoryPolicyNotFoundException(), noRepositoryPolicy)

		set := must(h, ecrapi.OpSetRepositoryPolicy, &ecrapi.SetRepositoryPolicyInput{RepositoryName: "app", PolicyText: repositoryPolicy})
		if val(set.RegistryId) != "000000000000" || val(set.RepositoryName) != "app" || val(set.PolicyText) != repositoryPolicy {
			h.Errorf("SetRepositoryPolicy = %+v", set)
		}
		if got := must(h, ecrapi.OpGetRepositoryPolicy, in); val(got.RegistryId) != "000000000000" || val(got.RepositoryName) != "app" || val(got.PolicyText) != repositoryPolicy {
			h.Errorf("GetRepositoryPolicy = %+v", got)
		}

		deleted := must(h, ecrapi.OpDeleteRepositoryPolicy, &ecrapi.DeleteRepositoryPolicyInput{RepositoryName: "app"})
		if val(deleted.RegistryId) != "000000000000" || val(deleted.RepositoryName) != "app" || val(deleted.PolicyText) != repositoryPolicy {
			h.Errorf("DeleteRepositoryPolicy = %+v, want the policy it deleted", deleted)
		}
		wantError(h, "GetRepositoryPolicy after the delete", errOf(call(h, ecrapi.OpGetRepositoryPolicy, in)),
			ecrapi.IdentityRepositoryPolicyNotFoundException(), noRepositoryPolicy)
		wantError(h, "a second DeleteRepositoryPolicy",
			errOf(call(h, ecrapi.OpDeleteRepositoryPolicy, &ecrapi.DeleteRepositoryPolicyInput{RepositoryName: "app"})),
			ecrapi.IdentityRepositoryPolicyNotFoundException(), noRepositoryPolicy)
	})
}

// A document that is no policy is refused with the text the Terraform
// provider looks for (ecr.md 6), and the stored one is kept.
func TestSetRepositoryPolicyRefusesWhatIsNoPolicy(t *testing.T) {
	run(t, func(h *harness) {
		h.create("app")
		must(h, ecrapi.OpSetRepositoryPolicy, &ecrapi.SetRepositoryPolicyInput{RepositoryName: "app", PolicyText: repositoryPolicy})
		for _, text := range []string{"", "nope", `[]`, `{"Statement": 1}`} {
			err := errOf(call(h, ecrapi.OpSetRepositoryPolicy, &ecrapi.SetRepositoryPolicyInput{RepositoryName: "app", PolicyText: text}))
			wantError(h, "SetRepositoryPolicy "+text, err, ecrapi.IdentityInvalidParameterException(), "")
			if err != nil && !strings.Contains(err.Message, "Invalid repository policy provided") {
				h.Errorf("SetRepositoryPolicy %q said %q", text, err.Message)
			}
		}
		if got := val(must(h, ecrapi.OpGetRepositoryPolicy, &ecrapi.GetRepositoryPolicyInput{RepositoryName: "app"}).PolicyText); got != repositoryPolicy {
			h.Errorf("a refused policy replaced the stored one: %s", got)
		}
	})
}

// A lifecycle policy is stored and answered as it was sent (ecr.md 7). It
// never runs, so no answer carries lastEvaluatedAt.
func TestLifecyclePolicyRoundTrip(t *testing.T) {
	run(t, func(h *harness) {
		h.create("app")
		in := &ecrapi.GetLifecyclePolicyInput{RepositoryName: "app"}
		wantError(h, "GetLifecyclePolicy without a policy", errOf(call(h, ecrapi.OpGetLifecyclePolicy, in)),
			ecrapi.IdentityLifecyclePolicyNotFoundException(), noLifecyclePolicy)

		put := must(h, ecrapi.OpPutLifecyclePolicy, &ecrapi.PutLifecyclePolicyInput{RepositoryName: "app", LifecyclePolicyText: lifecyclePolicy})
		if val(put.RegistryId) != "000000000000" || val(put.RepositoryName) != "app" || val(put.LifecyclePolicyText) != lifecyclePolicy {
			h.Errorf("PutLifecyclePolicy = %+v", put)
		}
		got := must(h, ecrapi.OpGetLifecyclePolicy, in)
		if val(got.RegistryId) != "000000000000" || val(got.RepositoryName) != "app" || val(got.LifecyclePolicyText) != lifecyclePolicy || got.LastEvaluatedAt != nil {
			h.Errorf("GetLifecyclePolicy = %+v", got)
		}
		deleted := must(h, ecrapi.OpDeleteLifecyclePolicy, &ecrapi.DeleteLifecyclePolicyInput{RepositoryName: "app"})
		if val(deleted.RegistryId) != "000000000000" || val(deleted.RepositoryName) != "app" || val(deleted.LifecyclePolicyText) != lifecyclePolicy || deleted.LastEvaluatedAt != nil {
			h.Errorf("DeleteLifecyclePolicy = %+v, want the policy it deleted", deleted)
		}
		wantError(h, "GetLifecyclePolicy after the delete", errOf(call(h, ecrapi.OpGetLifecyclePolicy, in)),
			ecrapi.IdentityLifecyclePolicyNotFoundException(), noLifecyclePolicy)
		wantError(h, "a second DeleteLifecyclePolicy",
			errOf(call(h, ecrapi.OpDeleteLifecyclePolicy, &ecrapi.DeleteLifecyclePolicyInput{RepositoryName: "app"})),
			ecrapi.IdentityLifecyclePolicyNotFoundException(), noLifecyclePolicy)
	})
}

// A lifecycle policy has at least a hundred characters, as the model
// constrains it. That it is a JSON object with a list of rules is inferred
// (ecr.md 7, ECR-08).
func TestPutLifecyclePolicyRefusesWhatIsNoPolicy(t *testing.T) {
	run(t, func(h *harness) {
		h.create("app")
		pad := strings.Repeat(" ", 100)
		for _, text := range []string{`{"rules":[]}`, "nope" + pad, "[]" + pad, `{"rules": 1}` + pad, `{}` + pad, lifecyclePolicy + "x"} {
			wantError(h, "PutLifecyclePolicy "+text,
				errOf(call(h, ecrapi.OpPutLifecyclePolicy, &ecrapi.PutLifecyclePolicyInput{RepositoryName: "app", LifecyclePolicyText: text})),
				ecrapi.IdentityInvalidParameterException(), "")
		}
	})
}

// The policies go with the repository, so one created again under its name
// has none, and every policy operation refuses a missing repository.
func TestPoliciesBelongToTheirRepository(t *testing.T) {
	run(t, func(h *harness) {
		h.create("app")
		must(h, ecrapi.OpSetRepositoryPolicy, &ecrapi.SetRepositoryPolicyInput{RepositoryName: "app", PolicyText: repositoryPolicy})
		must(h, ecrapi.OpPutLifecyclePolicy, &ecrapi.PutLifecyclePolicyInput{RepositoryName: "app", LifecyclePolicyText: lifecyclePolicy})
		must(h, ecrapi.OpDeleteRepository, &ecrapi.DeleteRepositoryInput{RepositoryName: "app"})

		missing := ecrapi.IdentityRepositoryNotFoundException()
		wantError(h, "SetRepositoryPolicy", errOf(call(h, ecrapi.OpSetRepositoryPolicy, &ecrapi.SetRepositoryPolicyInput{RepositoryName: "app", PolicyText: repositoryPolicy})), missing, "")
		wantError(h, "GetRepositoryPolicy", errOf(call(h, ecrapi.OpGetRepositoryPolicy, &ecrapi.GetRepositoryPolicyInput{RepositoryName: "app"})), missing, "")
		wantError(h, "DeleteRepositoryPolicy", errOf(call(h, ecrapi.OpDeleteRepositoryPolicy, &ecrapi.DeleteRepositoryPolicyInput{RepositoryName: "app"})), missing, "")
		wantError(h, "PutLifecyclePolicy", errOf(call(h, ecrapi.OpPutLifecyclePolicy, &ecrapi.PutLifecyclePolicyInput{RepositoryName: "app", LifecyclePolicyText: lifecyclePolicy})), missing, "")
		wantError(h, "GetLifecyclePolicy", errOf(call(h, ecrapi.OpGetLifecyclePolicy, &ecrapi.GetLifecyclePolicyInput{RepositoryName: "app"})), missing, "")
		wantError(h, "DeleteLifecyclePolicy", errOf(call(h, ecrapi.OpDeleteLifecyclePolicy, &ecrapi.DeleteLifecyclePolicyInput{RepositoryName: "app"})), missing, "")

		h.create("app")
		wantError(h, "GetRepositoryPolicy of the new repository", errOf(call(h, ecrapi.OpGetRepositoryPolicy, &ecrapi.GetRepositoryPolicyInput{RepositoryName: "app"})),
			ecrapi.IdentityRepositoryPolicyNotFoundException(), "")
		wantError(h, "GetLifecyclePolicy of the new repository", errOf(call(h, ecrapi.OpGetLifecyclePolicy, &ecrapi.GetLifecyclePolicyInput{RepositoryName: "app"})),
			ecrapi.IdentityLifecyclePolicyNotFoundException(), "")
	})
}
