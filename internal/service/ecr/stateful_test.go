package ecr_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/store"
)

// A snapshot export, a reset and an import restore a repository with its
// settings, tags and policies; an import of another state version is
// refused. Resources lists the repositories by ARN.
func TestResourcesAndSnapshotRoundTrip(t *testing.T) {
	run(t, func(h *harness) {
		h.create("bare")
		must(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{
			RepositoryName:                     "a/full",
			ImageTagMutability:                 new(ecrapi.ImageTagMutabilityImmutableWithExclusion),
			ImageTagMutabilityExclusionFilters: []ecrapi.ImageTagMutabilityExclusionFilter{{FilterType: ecrapi.ImageTagMutabilityExclusionFilterTypeWildcard, Filter: "dev-*"}},
			ImageScanningConfiguration:         &ecrapi.ImageScanningConfiguration{ScanOnPush: true},
			EncryptionConfiguration:            &ecrapi.EncryptionConfiguration{EncryptionType: ecrapi.EncryptionTypeKms, KmsKey: new("alias/app")},
			Tags:                               wire("z=1", "a=2"),
		})
		must(h, ecrapi.OpSetRepositoryPolicy, &ecrapi.SetRepositoryPolicyInput{RepositoryName: "a/full", PolicyText: repositoryPolicy})
		must(h, ecrapi.OpPutLifecyclePolicy, &ecrapi.PutLifecyclePolicyInput{RepositoryName: "a/full", LifecyclePolicyText: lifecyclePolicy})
		before := h.describe("a/full")

		resources := func() []string {
			rs := h.svc.Resources(h.Scope)
			out := make([]string, len(rs))
			for i, r := range rs {
				out[i] = r.ARN.String() + " " + r.Summary
			}
			return out
		}
		want := []string{arnPrefix + "a/full image tags IMMUTABLE_WITH_EXCLUSION", arnPrefix + "bare image tags MUTABLE"}
		if got := resources(); !slices.Equal(got, want) {
			h.Errorf("Resources = %v, want %v", got, want)
		}

		sections, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		if len(sections) != 1 {
			h.Fatalf("Export wrote %d sections, want one for the one scope", len(sections))
		}
		h.svc.Reset(kernel.ResetScope{})
		if got := h.names(); len(got) != 0 {
			h.Errorf("repositories %v survived the reset", got)
		}
		if err := h.svc.Import(sections); err != nil {
			h.Fatal(err)
		}
		if diff := cmp.Diff(before, h.describe("a/full"), sameRepository); diff != "" {
			h.Errorf("the repository changed over a snapshot (-before +after):\n%s", diff)
		}
		h.wantTags("a/full", "z=1", "a=2")
		if got := val(must(h, ecrapi.OpGetRepositoryPolicy, &ecrapi.GetRepositoryPolicyInput{RepositoryName: "a/full"}).PolicyText); got != repositoryPolicy {
			h.Errorf("after the import the repository policy is %s", got)
		}
		if got := val(must(h, ecrapi.OpGetLifecyclePolicy, &ecrapi.GetLifecyclePolicyInput{RepositoryName: "a/full"}).LifecyclePolicyText); got != lifecyclePolicy {
			h.Errorf("after the import the lifecycle policy is %s", got)
		}
		if got := resources(); !slices.Equal(got, want) {
			h.Errorf("Resources after the import = %v, want %v", got, want)
		}

		sections[0].Version++
		var mismatch *store.VersionMismatchError
		if err := h.svc.Import(sections); !errors.As(err, &mismatch) {
			h.Errorf("Import of another state version = %v, want *store.VersionMismatchError", err)
		}
	})
}
