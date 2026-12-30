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
	registry, err := registryOf(c, in.RegistryId)
	if err != nil {
		return nil, err
	}
	if _, err := s.find(registry, in.RepositoryName); err != nil {
		return nil, err
	}
	return &ecrapi.DescribeImagesOutput{ImageDetails: []ecrapi.ImageDetail{}}, nil
}
