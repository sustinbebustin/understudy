package ecr_test

import (
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
)

// DescribeImages answers an empty list for a repository that exists, which
// is what Terraform's data source reads, and AWS's not-found error for one
// that does not (ecr.md 8). It lists nothing when the call names images
// either, a deviation the coverage note states (ecr.md 11.1).
func TestDescribeImagesIsAlwaysEmpty(t *testing.T) {
	run(t, func(h *harness) {
		h.create("app")
		for what, in := range map[string]*ecrapi.DescribeImagesInput{
			"every image": {RepositoryName: "app"},
			"one tag":     {RepositoryName: "app", ImageIds: []ecrapi.ImageIdentifier{{ImageTag: new("latest")}}},
		} {
			out := must(h, ecrapi.OpDescribeImages, in)
			if out.ImageDetails == nil || len(out.ImageDetails) != 0 || out.NextToken != nil {
				h.Errorf("DescribeImages of %s = %+v, want an empty list and no token", what, out)
			}
		}
		wantError(h, "DescribeImages of a missing repository", errOf(call(h, ecrapi.OpDescribeImages, &ecrapi.DescribeImagesInput{RepositoryName: "gone"})),
			ecrapi.IdentityRepositoryNotFoundException(), "The repository with name 'gone' does not exist in the registry with id '000000000000'")
	})
}
