package ecr_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
)

// sameRepository compares two repositories on what AWS sends, not on the
// decoder's private bookkeeping.
var sameRepository = cmp.Options{
	cmpopts.IgnoreUnexported(ecrapi.EncryptionConfiguration{}, ecrapi.ImageTagMutabilityExclusionFilter{}),
	cmpopts.EquateEmpty(),
}

// A repository created with only a name answers its ARN, registry and URI
// (ecr.md 2.2) and AWS's defaults: mutable tags, no scan on push, AES256
// (ecr.md 3.2). DescribeRepositories answers the same record.
func TestCreateRepositoryAnswersTheDefaults(t *testing.T) {
	run(t, func(h *harness) {
		now := h.Clock.Now().Wire()
		got := h.create("project-a/nginx-web-app")
		if created := val(got.CreatedAt); !created.Equal(now) {
			h.Errorf("createdAt = %v, want the emulator clock's %v", created, now)
		}
		want := ecrapi.Repository{
			RepositoryArn:              new(arnPrefix + "project-a/nginx-web-app"),
			RegistryId:                 new("000000000000"),
			RepositoryName:             new("project-a/nginx-web-app"),
			RepositoryUri:              new(uriPrefix + "project-a/nginx-web-app"),
			CreatedAt:                  got.CreatedAt,
			ImageTagMutability:         new(ecrapi.ImageTagMutabilityMutable),
			ImageScanningConfiguration: &ecrapi.ImageScanningConfiguration{},
			EncryptionConfiguration:    &ecrapi.EncryptionConfiguration{EncryptionType: ecrapi.EncryptionTypeAes256},
		}
		if diff := cmp.Diff(want, got, sameRepository); diff != "" {
			h.Errorf("CreateRepository (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(got, h.describe("project-a/nginx-web-app"), sameRepository); diff != "" {
			h.Errorf("DescribeRepositories differs from CreateRepository (-created +described):\n%s", diff)
		}
	})
}

// Settings sent at creation are stored and answered as they were sent.
func TestCreateRepositoryKeepsItsSettings(t *testing.T) {
	run(t, func(h *harness) {
		const key = "arn:aws:kms:us-east-1:000000000000:key/11111111-2222-3333-4444-555555555555"
		filters := []ecrapi.ImageTagMutabilityExclusionFilter{{FilterType: ecrapi.ImageTagMutabilityExclusionFilterTypeWildcard, Filter: "dev-*"}}
		must(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{
			RepositoryName:                     "app",
			ImageTagMutability:                 new(ecrapi.ImageTagMutabilityImmutableWithExclusion),
			ImageTagMutabilityExclusionFilters: filters,
			ImageScanningConfiguration:         &ecrapi.ImageScanningConfiguration{ScanOnPush: true},
			EncryptionConfiguration:            &ecrapi.EncryptionConfiguration{EncryptionType: ecrapi.EncryptionTypeKms, KmsKey: new(key)},
		})
		got := h.describe("app")
		want := got
		want.ImageTagMutability = new(ecrapi.ImageTagMutabilityImmutableWithExclusion)
		want.ImageTagMutabilityExclusionFilters = filters
		want.ImageScanningConfiguration = &ecrapi.ImageScanningConfiguration{ScanOnPush: true}
		want.EncryptionConfiguration = &ecrapi.EncryptionConfiguration{EncryptionType: ecrapi.EncryptionTypeKms, KmsKey: new(key)}
		if diff := cmp.Diff(want, got, sameRepository); diff != "" {
			h.Errorf("DescribeRepositories (-want +got):\n%s", diff)
		}
	})
}

// One missing name fails the whole call (ecr.md 3.3).
func TestDescribeRepositoriesRefusesAMissingName(t *testing.T) {
	run(t, func(h *harness) {
		h.create("app")
		wantError(h, "DescribeRepositories of a missing name",
			errOf(call(h, ecrapi.OpDescribeRepositories, &ecrapi.DescribeRepositoriesInput{RepositoryNames: []string{"app", "gone"}})),
			ecrapi.IdentityRepositoryNotFoundException(),
			"The repository with name 'gone' does not exist in the registry with id '000000000000'")
	})
}

// A listing pages through the whole registry with maxResults and
// nextToken; neither goes with repositoryNames (ecr.md 3.3). That this and a
// made-up token answer InvalidParameterException is inferred (ECR-04).
func TestDescribeRepositoriesPages(t *testing.T) {
	run(t, func(h *harness) {
		for _, name := range []string{"c", "a", "e", "b", "d"} {
			h.create("app/" + name)
		}
		var got []string
		var pages []int
		in := &ecrapi.DescribeRepositoriesInput{MaxResults: new(int32(2))}
		for {
			out := must(h, ecrapi.OpDescribeRepositories, in)
			got = append(got, namesOf(out.Repositories)...)
			pages = append(pages, len(out.Repositories))
			if out.NextToken == nil {
				break
			}
			in = &ecrapi.DescribeRepositoriesInput{MaxResults: new(int32(2)), NextToken: out.NextToken}
		}
		if want := []string{"app/a", "app/b", "app/c", "app/d", "app/e"}; !slices.Equal(got, want) {
			h.Errorf("paged listing = %v, want %v", got, want)
		}
		if !slices.Equal(pages, []int{2, 2, 1}) {
			h.Errorf("page sizes = %v, want [2 2 1]", pages)
		}
		for what, in := range map[string]*ecrapi.DescribeRepositoriesInput{
			"a made-up token":        {NextToken: new("nope")},
			"names with maxResults":  {RepositoryNames: []string{"app/a"}, MaxResults: new(int32(2))},
			"names with a nextToken": {RepositoryNames: []string{"app/a"}, NextToken: in.NextToken},
		} {
			wantError(h, what, errOf(call(h, ecrapi.OpDescribeRepositories, in)), ecrapi.IdentityInvalidParameterException(), "")
		}
	})
}

// maxResults is 100 when not sent (ecr.md 3.3).
func TestDescribeRepositoriesDefaultsToAHundred(t *testing.T) {
	run(t, func(h *harness) {
		for i := range 101 {
			h.create(fmt.Sprintf("app-%03d", i))
		}
		out := must(h, ecrapi.OpDescribeRepositories, &ecrapi.DescribeRepositoriesInput{})
		if len(out.Repositories) != 100 || out.NextToken == nil {
			h.Errorf("first page = %d repositories, token %v; want 100 and a token", len(out.Repositories), out.NextToken)
		}
	})
}

// registryId names another account's registry in the call's region, apart
// from the caller's (ecr.md 2.2).
func TestRegistryIDNamesAnotherRegistry(t *testing.T) {
	run(t, func(h *harness) {
		const other = "123456789012"
		h.create("app")
		wantError(h, "DescribeRepositories in another registry",
			errOf(call(h, ecrapi.OpDescribeRepositories, &ecrapi.DescribeRepositoriesInput{RegistryId: new(other), RepositoryNames: []string{"app"}})),
			ecrapi.IdentityRepositoryNotFoundException(),
			"The repository with name 'app' does not exist in the registry with id '123456789012'")
		got := must(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{RegistryId: new(other), RepositoryName: "app"}).Repository
		if val(got.RepositoryUri) != other+".dkr.ecr.us-east-1.amazonaws.com/app" {
			h.Errorf("repositoryUri = %s, want the named registry's", val(got.RepositoryUri))
		}
	})
}

// DeleteRepository answers the repository it deleted, and succeeds with and
// without force, since a repository never holds an image (ecr.md 3.4,
// 11.1).
func TestDeleteRepository(t *testing.T) {
	run(t, func(h *harness) {
		for _, force := range []bool{false, true} {
			created := h.create("app")
			out := must(h, ecrapi.OpDeleteRepository, &ecrapi.DeleteRepositoryInput{RepositoryName: "app", Force: force})
			if diff := cmp.Diff(created, val(out.Repository), sameRepository); diff != "" {
				h.Errorf("DeleteRepository force=%v (-created +deleted):\n%s", force, diff)
			}
			if got := h.names(); len(got) != 0 {
				h.Errorf("after DeleteRepository force=%v the registry lists %v", force, got)
			}
		}
		wantError(h, "DeleteRepository of a missing repository",
			errOf(call(h, ecrapi.OpDeleteRepository, &ecrapi.DeleteRepositoryInput{RepositoryName: "app"})),
			ecrapi.IdentityRepositoryNotFoundException(),
			"The repository with name 'app' does not exist in the registry with id '000000000000'")
	})
}

// PutImageScanningConfiguration and PutImageTagMutability replace their
// setting and echo it (ecr.md 5).
func TestPutSettings(t *testing.T) {
	run(t, func(h *harness) {
		h.create("app")
		scan := must(h, ecrapi.OpPutImageScanningConfiguration, &ecrapi.PutImageScanningConfigurationInput{
			RepositoryName: "app", ImageScanningConfiguration: ecrapi.ImageScanningConfiguration{ScanOnPush: true},
		})
		if val(scan.RegistryId) != "000000000000" || val(scan.RepositoryName) != "app" || !val(scan.ImageScanningConfiguration).ScanOnPush {
			h.Errorf("PutImageScanningConfiguration = %+v", scan)
		}
		filters := []ecrapi.ImageTagMutabilityExclusionFilter{{FilterType: ecrapi.ImageTagMutabilityExclusionFilterTypeWildcard, Filter: "v*"}}
		mut := must(h, ecrapi.OpPutImageTagMutability, &ecrapi.PutImageTagMutabilityInput{
			RepositoryName: "app", ImageTagMutability: ecrapi.ImageTagMutabilityMutableWithExclusion, ImageTagMutabilityExclusionFilters: filters,
		})
		if val(mut.RegistryId) != "000000000000" || val(mut.RepositoryName) != "app" || val(mut.ImageTagMutability) != ecrapi.ImageTagMutabilityMutableWithExclusion ||
			!cmp.Equal(mut.ImageTagMutabilityExclusionFilters, filters, sameRepository) {
			h.Errorf("PutImageTagMutability = %+v", mut)
		}
		got := h.describe("app")
		if !val(got.ImageScanningConfiguration).ScanOnPush || val(got.ImageTagMutability) != ecrapi.ImageTagMutabilityMutableWithExclusion ||
			!cmp.Equal(got.ImageTagMutabilityExclusionFilters, filters, sameRepository) {
			h.Errorf("the settings were not stored: %+v", got)
		}

		must(h, ecrapi.OpPutImageTagMutability, &ecrapi.PutImageTagMutabilityInput{RepositoryName: "app", ImageTagMutability: ecrapi.ImageTagMutabilityImmutable})
		if got := h.describe("app"); val(got.ImageTagMutability) != ecrapi.ImageTagMutabilityImmutable || len(got.ImageTagMutabilityExclusionFilters) != 0 {
			h.Errorf("a put without filters kept %+v", got)
		}
		wantError(h, "PutImageScanningConfiguration of a missing repository",
			errOf(call(h, ecrapi.OpPutImageScanningConfiguration, &ecrapi.PutImageScanningConfigurationInput{RepositoryName: "gone"})),
			ecrapi.IdentityRepositoryNotFoundException(), "")
		wantError(h, "PutImageTagMutability of a missing repository",
			errOf(call(h, ecrapi.OpPutImageTagMutability, &ecrapi.PutImageTagMutabilityInput{RepositoryName: "gone", ImageTagMutability: ecrapi.ImageTagMutabilityMutable})),
			ecrapi.IdentityRepositoryNotFoundException(), "")
	})
}

// A repository name is unique in its registry and region (ecr.md 3.1), and
// a name outside the model's constraint is an invalid parameter (ecr.md
// 2.4).
func TestCreateRepositoryRefusals(t *testing.T) {
	run(t, func(h *harness) {
		h.create("app")
		wantError(h, "a second CreateRepository", errOf(call(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{RepositoryName: "app"})),
			ecrapi.IdentityRepositoryAlreadyExistsException(),
			"The repository with name 'app' already exists in the registry with id '000000000000'")
		for _, name := range []string{"a", "Upper", "a//b", "/a", "a/", "-ab", "ab-", "a___b"} {
			wantError(h, "CreateRepository "+name, errOf(call(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{RepositoryName: name})),
				ecrapi.IdentityInvalidParameterException(), "")
		}
		if got := h.names(); !slices.Equal(got, []string{"app"}) {
			h.Errorf("refused creates left %v, want only app", got)
		}
	})
}
