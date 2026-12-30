package ecr

import (
	"strings"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// repositoryRef is a repository a call names, whether or not it exists: its
// name in the registry of one account and region.
type repositoryRef struct {
	registry aws.Scope
	name     string
}

// registryOf is the registry a call addresses: the account registryId
// names, by default the caller's, in the call's region (ecr.md 2.2).
func registryOf(c *kernel.Call, registryID *string) (aws.Scope, *awserr.Error) {
	if registryID == nil {
		return c.Scope(), nil
	}
	account, err := aws.ParseAccountID(*registryID)
	if err != nil {
		return aws.Scope{}, errInvalidParameter("registryId", err.Error())
	}
	return kernel.ResolveScope(c, kernel.CrossAccount{Account: account})
}

// repositoryIn is the repository an input names by registryId and name.
func repositoryIn(c *kernel.Call, registryID *string, name string) (repositoryRef, *awserr.Error) {
	registry, err := registryOf(c, registryID)
	if err != nil {
		return repositoryRef{}, err
	}
	return repositoryRef{registry: registry, name: name}, nil
}

// parseRepositoryARN is the repository a tag operation's resourceArn names.
// Only a repository can be tagged, only through the endpoint of its own
// region, and in the registry of the account the ARN carries (ecr.md 4).
func parseRepositoryARN(c *kernel.Call, raw string) (repositoryRef, *awserr.Error) {
	refused := errInvalidParameter("resourceArn", "not the ARN of a repository in "+c.Scope().Region.String())
	arn, err := aws.ParseARN(raw)
	if err != nil {
		return repositoryRef{}, refused
	}
	account, err := aws.ParseAccountID(arn.Account)
	if err != nil {
		return repositoryRef{}, refused
	}
	registry, rerr := kernel.ResolveScope(c, kernel.CrossAccount{Account: account})
	if rerr != nil {
		return repositoryRef{}, rerr
	}
	name, ok := strings.CutPrefix(arn.Resource, repositoryResource)
	ref := repositoryRef{registry: registry, name: name}
	if !ok || name == "" || arn != ref.arn() {
		return repositoryRef{}, refused
	}
	return ref, nil
}

// repositoryResource starts the resource part of a repository's ARN.
const repositoryResource = "repository/"

// arn is the repository's ARN (ecr.md 2.2).
func (r repositoryRef) arn() aws.ARN {
	return r.registry.ARN("ecr", repositoryResource+r.name)
}

// uri is the name an image of the repository is tagged with and run by
// (ecr.md 2.2). Lambda resolves it in the local Docker image store.
func (r repositoryRef) uri() string {
	return r.registry.Account.String() + ".dkr.ecr." + r.registry.Region.String() + ".amazonaws.com/" + r.name
}
