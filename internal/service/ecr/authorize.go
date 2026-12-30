package ecr

import (
	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// What step 8 asks about each ECR call (ecr.md 9): the operation's ecr:
// action on the ARN of the repository the input names, whether or not it
// exists.

// inRepository names the one repository an input addresses by registry and
// name.
func inRepository[In any](of func(*In) (registryID *string, name string)) kernel.BindOption {
	return kernel.WithResources(func(c *kernel.Call, in *In) []aws.ARN {
		registryID, name := of(in)
		return repositoriesOf(c, registryID, name)
	})
}

func repositoriesOf(c *kernel.Call, registryID *string, names ...string) []aws.ARN {
	scope, err := registryOf(c, registryID)
	if err != nil {
		return nil
	}
	out := make([]aws.ARN, len(names))
	for i, name := range names {
		out[i] = repositoryRef{registry: scope, name: name}.arn()
	}
	return out
}

// byARN names the repository of a tag operation's resourceArn; an ARN of
// anything else names nothing, and the handler refuses it.
func byARN[In any](of func(*In) string) kernel.BindOption {
	return kernel.WithResources(func(c *kernel.Call, in *In) []aws.ARN {
		ref, err := parseRepositoryARN(c, of(in))
		if err != nil {
			return nil
		}
		return []aws.ARN{ref.arn()}
	})
}

// describedRepositories names every repository DescribeRepositories asks
// for. A listing names none, and a denial of it names repository/*, as the
// recorded denials of other services' listings do (inferred; ecr.md 9).
func describedRepositories() []kernel.BindOption {
	return []kernel.BindOption{
		kernel.WithResources(func(c *kernel.Call, in *ecrapi.DescribeRepositoriesInput) []aws.ARN {
			return repositoriesOf(c, in.RegistryId, in.RepositoryNames...)
		}),
		kernel.WithDenialResource(func(c *kernel.Call, in *ecrapi.DescribeRepositoriesInput) string {
			every, err := repositoryIn(c, in.RegistryId, "*")
			if err != nil || len(in.RepositoryNames) > 0 {
				return ""
			}
			return every.arn().String()
		}),
	}
}

// createActions declares ecr:TagResource beside ecr:CreateRepository only
// for a create that carries tags (inferred; ecr.md 9).
func createActions() kernel.BindOption {
	return kernel.WithActions(func(_ *kernel.Call, in *ecrapi.CreateRepositoryInput) []registry.IAMAction {
		if len(in.Tags) == 0 {
			return nil
		}
		return []registry.IAMAction{{Prefix: "ecr", Name: "TagResource"}}
	})
}
