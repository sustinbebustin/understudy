package ecr

import (
	"fmt"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
)

// The message builders over the generated constructors. No text is recorded
// against AWS (ecr.md 2.3; switch ecr.error.not-found-text), so they are
// kept here, where a capture changes them in one place.

func errRepositoryNotFound(registry aws.Scope, name string) *awserr.Error {
	return ecrapi.ErrRepositoryNotFoundException(fmt.Sprintf(
		"The repository with name '%s' does not exist in the registry with id '%s'", name, registry.Account))
}

func errRepositoryExists(registry aws.Scope, name string) *awserr.Error {
	return ecrapi.ErrRepositoryAlreadyExistsException(fmt.Sprintf(
		"The repository with name '%s' already exists in the registry with id '%s'", name, registry.Account))
}

func errNoRepositoryPolicy(registry aws.Scope, name string) *awserr.Error {
	return ecrapi.ErrRepositoryPolicyNotFoundException(fmt.Sprintf(
		"Repository policy does not exist for the repository with name '%s' in the registry with id '%s'", name, registry.Account))
}

func errNoLifecyclePolicy(registry aws.Scope, name string) *awserr.Error {
	return ecrapi.ErrLifecyclePolicyNotFoundException(fmt.Sprintf(
		"Lifecycle policy does not exist for the repository with name '%s' in the registry with id '%s'", name, registry.Account))
}

// errTooManyTags and errInvalidTag state the limits as the model documents
// the two errors (ecr.md 4).
func errTooManyTags() *awserr.Error {
	return ecrapi.ErrTooManyTagsException("The list of tags on the repository is over the limit. The maximum number of tags that can be applied to a repository is 50.")
}

func errInvalidTag() *awserr.Error {
	return ecrapi.ErrInvalidTagParameterException("An invalid parameter has been specified. Tag keys can have a maximum character length of 128 characters, and tag values can have a maximum length of 256 characters.")
}

// errPagedNames refuses a DescribeRepositories that names repositories and
// asks for a page, which AWS documents as not combinable (ecr.md 3.3).
func errPagedNames() *awserr.Error {
	return ecrapi.ErrInvalidParameterException("Invalid request: nextToken and maxResults cannot be used with repositoryNames")
}

// errInvalidParameter refuses the value of parameter for reason.
func errInvalidParameter(parameter, reason string) *awserr.Error {
	return ecrapi.ErrInvalidParameterException(fmt.Sprintf(
		"Invalid parameter at '%s' failed to satisfy constraint: '%s'", parameter, reason))
}
