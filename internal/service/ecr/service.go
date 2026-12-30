package ecr

import (
	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/store"
)

// Service is the ECR control plane: one state cell per account and region,
// which AWS calls a registry.
type Service struct {
	cells *store.Partitioned[aws.Scope, State]
}

// New binds the fifteen control plane operations (ecr.md 11.1). Every other
// ECR operation, those that push or pull an image included, stays unbound
// and answers 501.
func New(d kernel.ServiceDeps, _ Options) *Service {
	s := &Service{cells: store.NewPartitioned(d.Kernel.Gate(), stateCodec(), newState)}
	b := ecrapi.NewBinder(d.Binder)

	b.CreateRepository(s.createRepository, registry.Partial{Note: noteCreateRepository},
		inRepository(func(in *ecrapi.CreateRepositoryInput) (*string, string) { return in.RegistryId, in.RepositoryName }), createActions())
	b.DescribeRepositories(s.describeRepositories, registry.Partial{Note: noteDescribeRepositories}, describedRepositories()...)
	b.DeleteRepository(s.deleteRepository, registry.Full{},
		inRepository(func(in *ecrapi.DeleteRepositoryInput) (*string, string) { return in.RegistryId, in.RepositoryName }))
	b.PutImageScanningConfiguration(s.putImageScanningConfiguration, registry.StoredOnly{Note: noteScanning},
		inRepository(func(in *ecrapi.PutImageScanningConfigurationInput) (*string, string) {
			return in.RegistryId, in.RepositoryName
		}))
	b.PutImageTagMutability(s.putImageTagMutability, registry.StoredOnly{Note: noteTagMutability},
		inRepository(func(in *ecrapi.PutImageTagMutabilityInput) (*string, string) { return in.RegistryId, in.RepositoryName }))
	b.DescribeImages(s.describeImages, registry.Partial{Note: noteDescribeImages},
		inRepository(func(in *ecrapi.DescribeImagesInput) (*string, string) { return in.RegistryId, in.RepositoryName }))

	b.SetRepositoryPolicy(s.setRepositoryPolicy, registry.StoredOnly{Note: noteSetRepositoryPolicy},
		inRepository(func(in *ecrapi.SetRepositoryPolicyInput) (*string, string) { return in.RegistryId, in.RepositoryName }))
	b.GetRepositoryPolicy(s.getRepositoryPolicy, registry.StoredOnly{Note: noteRepositoryPolicy},
		inRepository(func(in *ecrapi.GetRepositoryPolicyInput) (*string, string) { return in.RegistryId, in.RepositoryName }))
	b.DeleteRepositoryPolicy(s.deleteRepositoryPolicy, registry.StoredOnly{Note: noteRepositoryPolicy},
		inRepository(func(in *ecrapi.DeleteRepositoryPolicyInput) (*string, string) {
			return in.RegistryId, in.RepositoryName
		}))
	b.PutLifecyclePolicy(s.putLifecyclePolicy, registry.StoredOnly{Note: notePutLifecyclePolicy},
		inRepository(func(in *ecrapi.PutLifecyclePolicyInput) (*string, string) { return in.RegistryId, in.RepositoryName }))
	b.GetLifecyclePolicy(s.getLifecyclePolicy, registry.StoredOnly{Note: noteLifecyclePolicy},
		inRepository(func(in *ecrapi.GetLifecyclePolicyInput) (*string, string) { return in.RegistryId, in.RepositoryName }))
	b.DeleteLifecyclePolicy(s.deleteLifecyclePolicy, registry.StoredOnly{Note: noteLifecyclePolicy},
		inRepository(func(in *ecrapi.DeleteLifecyclePolicyInput) (*string, string) { return in.RegistryId, in.RepositoryName }))

	b.TagResource(s.tagResource, registry.Partial{Note: noteTagKeys}, byARN(func(in *ecrapi.TagResourceInput) string { return in.ResourceArn }))
	b.UntagResource(s.untagResource, registry.Partial{Note: noteUntagResource}, byARN(func(in *ecrapi.UntagResourceInput) string { return in.ResourceArn }))
	b.ListTagsForResource(s.listTagsForResource, registry.Partial{Note: noteListTags}, byARN(func(in *ecrapi.ListTagsForResourceInput) string { return in.ResourceArn }))
	return s
}

// The coverage notes (ecr.md 11.1).
const (
	noteCreateRepository = "the encryption configuration is stored and echoed: no KMS key is looked up, so one that does not exist is accepted, " +
		"a KMS configuration sent without a key reads back without one, and nothing is encrypted; " +
		"the scanning and tag mutability settings are stored only, since nothing can be pushed; " + noteTagKeys
	noteDescribeRepositories = "repositories are listed in name order, where AWS's order is unrecorded; " +
		"repositoryNames sent with maxResults or nextToken answers InvalidParameterException, an inferred error (unrecorded); " +
		"under iam.enforce, a listing without repositoryNames is authorized on Resource *, " +
		"so a policy that allows it on repository ARNs alone does not allow it (unrecorded)"
	noteScanning      = "nothing can be pushed, so no image is ever scanned"
	noteTagMutability = "nothing can be pushed, so no tag is ever protected; " +
		"unrecorded, understudy's choice: exclusion filters are accepted with any setting, and an _WITH_EXCLUSION setting without filters"
	noteDescribeImages = "always answers an empty list for a repository that exists: understudy has no registry, so nothing is ever pushed. " +
		"It does not reflect the images Lambda can run, which are in the local Docker image store, " +
		"and a call that names images in imageIds gets the empty list too, where AWS answers ImageNotFoundException"

	noteRepositoryPolicy = "the policy is never evaluated, under any iam.enforce mode: it neither grants nor denies access to the repository, " +
		"so under enforce a call to another account's registry is denied even where the policy allows it"
	noteSetRepositoryPolicy = noteRepositoryPolicy + "; force has no effect: a policy that would lock the caller out is accepted without it, where AWS refuses it"
	noteLifecyclePolicy     = "no rule ever runs, since a repository never holds an image, so lastEvaluatedAt is never answered"
	notePutLifecyclePolicy  = "no rule ever runs, since a repository never holds an image; " +
		"the text must be a JSON object with a list of rules, but the rules are not checked, so AWS refuses some that understudy accepts"

	noteTagKeys = "unrecorded, understudy's choice: a tag key beginning aws: is accepted, an empty one answers InvalidTagParameterException, " +
		"and a key sent twice takes the last value"
	noteUntagResource = "unrecorded, understudy's choice: a tag key the repository does not carry is ignored"
	noteListTags      = "tags are listed in the order they were first set, where AWS's order is unrecorded"
)

// Switches lists the behaviors chosen before AWS's were recorded (ecr.md
// 11.2). None is recorded yet.
func (*Service) Switches() []fidelity.Entry {
	const ref = "docs/research/ecr.md#"
	unrecorded := fidelity.NoScenario{Reason: "real AWS has not been recorded for ECR (ecr.md 12)"}
	return []fidelity.Entry{
		fidelity.Switch[string]{
			Name:   "ecr.error.message-text",
			Value:  "names-repository-and-registry",
			Label:  evidence.Inferred,
			Ref:    ref + "23-errors",
			Record: "ECR-01",
			Ops: []string{
				"ecr.CreateRepository", "ecr.DescribeRepositories", "ecr.DeleteRepository", "ecr.DescribeImages",
				"ecr.PutImageScanningConfiguration", "ecr.PutImageTagMutability",
				"ecr.SetRepositoryPolicy", "ecr.GetRepositoryPolicy", "ecr.DeleteRepositoryPolicy",
				"ecr.PutLifecyclePolicy", "ecr.GetLifecyclePolicy", "ecr.DeleteLifecyclePolicy",
				"ecr.TagResource", "ecr.UntagResource", "ecr.ListTagsForResource",
			},
			Settles: unrecorded,
		}.Entry(),
		fidelity.Switch[string]{
			Name:    "ecr.describe-repositories.order",
			Value:   "name-ascending",
			Label:   evidence.Inferred,
			Ref:     ref + "33-listing",
			Record:  "ECR-04",
			Ops:     []string{"ecr.DescribeRepositories"},
			Settles: unrecorded,
		}.Entry(),
		fidelity.Switch[string]{
			Name:    "ecr.policy-text.echo",
			Value:   "verbatim",
			Label:   evidence.Inferred,
			Ref:     ref + "6-repository-policy",
			Record:  "ECR-07, ECR-08",
			Ops:     []string{"ecr.SetRepositoryPolicy", "ecr.GetRepositoryPolicy", "ecr.DeleteRepositoryPolicy", "ecr.PutLifecyclePolicy", "ecr.GetLifecyclePolicy", "ecr.DeleteLifecyclePolicy"},
			Settles: unrecorded,
		}.Entry(),
		fidelity.Switch[string]{
			Name:    "ecr.denial.status",
			Value:   "400 com.amazon.coral.service#AccessDeniedException",
			Label:   evidence.Inferred,
			Ref:     ref + "9-iam",
			Record:  "ECR-10",
			Ops:     []string{"ecr.CreateRepository", "ecr.DescribeRepositories"},
			Settles: unrecorded,
		}.Entry(),
	}
}
