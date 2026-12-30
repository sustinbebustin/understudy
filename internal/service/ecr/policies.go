package ecr

import (
	"context"
	"encoding/json"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/policydoc"
)

// setRepositoryPolicy stores the policy as it was sent once it parses
// (ecr.md 6; switch ecr.policy-text.echo). Nothing evaluates it, so force
// has no effect: no policy can lock the caller out.
func (s *Service) setRepositoryPolicy(_ context.Context, c *kernel.Call, in *ecrapi.SetRepositoryPolicyInput) (*ecrapi.SetRepositoryPolicyOutput, *awserr.Error) {
	ref, err := repositoryIn(c, in.RegistryId, in.RepositoryName)
	if err != nil {
		return nil, err
	}
	if _, perr := policydoc.Parse([]byte(in.PolicyText)); perr != nil {
		return nil, errInvalidParameter("PolicyText", "Invalid repository policy provided")
	}
	r, err := s.update(c, ref, func(r *Repository) *awserr.Error {
		r.Policy = new(in.PolicyText)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &ecrapi.SetRepositoryPolicyOutput{RegistryId: new(ref.registry.Account.String()), RepositoryName: new(ref.name), PolicyText: r.Policy}, nil
}

func (s *Service) getRepositoryPolicy(_ context.Context, c *kernel.Call, in *ecrapi.GetRepositoryPolicyInput) (*ecrapi.GetRepositoryPolicyOutput, *awserr.Error) {
	ref, err := repositoryIn(c, in.RegistryId, in.RepositoryName)
	if err != nil {
		return nil, err
	}
	r, err := s.find(ref)
	if err != nil {
		return nil, err
	}
	if r.Policy == nil {
		return nil, errNoRepositoryPolicy(ref)
	}
	return &ecrapi.GetRepositoryPolicyOutput{RegistryId: new(ref.registry.Account.String()), RepositoryName: new(ref.name), PolicyText: r.Policy}, nil
}

func (s *Service) deleteRepositoryPolicy(_ context.Context, c *kernel.Call, in *ecrapi.DeleteRepositoryPolicyInput) (*ecrapi.DeleteRepositoryPolicyOutput, *awserr.Error) {
	ref, err := repositoryIn(c, in.RegistryId, in.RepositoryName)
	if err != nil {
		return nil, err
	}
	var gone *string
	_, err = s.update(c, ref, func(r *Repository) *awserr.Error {
		if r.Policy == nil {
			return errNoRepositoryPolicy(ref)
		}
		gone, r.Policy = r.Policy, nil
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &ecrapi.DeleteRepositoryPolicyOutput{RegistryId: new(ref.registry.Account.String()), RepositoryName: new(ref.name), PolicyText: gone}, nil
}

// putLifecyclePolicy stores the policy as it was sent once it reads as one
// (ecr.md 7). No rule ever runs: there is no image to expire.
func (s *Service) putLifecyclePolicy(_ context.Context, c *kernel.Call, in *ecrapi.PutLifecyclePolicyInput) (*ecrapi.PutLifecyclePolicyOutput, *awserr.Error) {
	ref, err := repositoryIn(c, in.RegistryId, in.RepositoryName)
	if err != nil {
		return nil, err
	}
	if !isLifecyclePolicy(in.LifecyclePolicyText) {
		return nil, errInvalidParameter("LifecyclePolicyText", "Lifecycle policy validation failure: not a JSON object with a list of rules")
	}
	r, err := s.update(c, ref, func(r *Repository) *awserr.Error {
		r.LifecyclePolicy = new(in.LifecyclePolicyText)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &ecrapi.PutLifecyclePolicyOutput{RegistryId: new(ref.registry.Account.String()), RepositoryName: new(ref.name), LifecyclePolicyText: r.LifecyclePolicy}, nil
}

// isLifecyclePolicy reports whether text is a JSON object with a list of
// rules, the grammar understudy infers. The rules themselves are not
// checked: which ones AWS refuses is unrecorded (ecr.md 7).
func isLifecyclePolicy(text string) bool {
	var policy struct {
		Rules []json.RawMessage `json:"rules"`
	}
	return json.Unmarshal([]byte(text), &policy) == nil && policy.Rules != nil
}

func (s *Service) getLifecyclePolicy(_ context.Context, c *kernel.Call, in *ecrapi.GetLifecyclePolicyInput) (*ecrapi.GetLifecyclePolicyOutput, *awserr.Error) {
	ref, err := repositoryIn(c, in.RegistryId, in.RepositoryName)
	if err != nil {
		return nil, err
	}
	r, err := s.find(ref)
	if err != nil {
		return nil, err
	}
	if r.LifecyclePolicy == nil {
		return nil, errNoLifecyclePolicy(ref)
	}
	return &ecrapi.GetLifecyclePolicyOutput{RegistryId: new(ref.registry.Account.String()), RepositoryName: new(ref.name), LifecyclePolicyText: r.LifecyclePolicy}, nil
}

func (s *Service) deleteLifecyclePolicy(_ context.Context, c *kernel.Call, in *ecrapi.DeleteLifecyclePolicyInput) (*ecrapi.DeleteLifecyclePolicyOutput, *awserr.Error) {
	ref, err := repositoryIn(c, in.RegistryId, in.RepositoryName)
	if err != nil {
		return nil, err
	}
	var gone *string
	_, err = s.update(c, ref, func(r *Repository) *awserr.Error {
		if r.LifecyclePolicy == nil {
			return errNoLifecyclePolicy(ref)
		}
		gone, r.LifecyclePolicy = r.LifecyclePolicy, nil
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &ecrapi.DeleteLifecyclePolicyOutput{RegistryId: new(ref.registry.Account.String()), RepositoryName: new(ref.name), LifecyclePolicyText: gone}, nil
}
