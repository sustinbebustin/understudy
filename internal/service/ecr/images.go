package ecr

import (
	"context"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// describeImages answers an empty list for every repository, since none
// ever holds an image (ecr.md 8). Terraform's aws_ecr_repository data
// source always makes this call and fails on any error. A call that names
// images gets the empty list too, where AWS answers ImageNotFoundException
// (ecr.md 11.1).
func (s *Service) describeImages(_ context.Context, c *kernel.Call, in *ecrapi.DescribeImagesInput) (*ecrapi.DescribeImagesOutput, *awserr.Error) {
	ref, err := repositoryIn(c, in.RegistryId, in.RepositoryName)
	if err != nil {
		return nil, err
	}
	if _, err := s.find(ref); err != nil {
		return nil, err
	}
	return &ecrapi.DescribeImagesOutput{ImageDetails: []ecrapi.ImageDetail{}}, nil
}
