package ecr

import (
	"context"
	"maps"
	"slices"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/paging"
	"github.com/sustinbebustin/understudy/internal/store"
)

// find reads the repository ref names.
func (s *Service) find(ref repositoryRef) (Repository, *awserr.Error) {
	r, ok := store.View2(s.cells, ref.registry, func(st *State) (Repository, bool) {
		r, ok := st.Repositories[ref.name]
		return r, ok
	})
	if !ok {
		return Repository{}, errRepositoryNotFound(ref)
	}
	return r, nil
}

// wire is the repository, stored in registry, as every operation answers
// it, defaults included (ecr.md 3.2).
func (r *Repository) wire(registry aws.Scope) ecrapi.Repository {
	ref := repositoryRef{registry: registry, name: r.Name}
	return ecrapi.Repository{
		RepositoryArn:                      new(ref.arn().String()),
		RegistryId:                         new(registry.Account.String()),
		RepositoryName:                     new(r.Name),
		RepositoryUri:                      new(ref.uri()),
		CreatedAt:                          new(r.Created.Wire()),
		ImageTagMutability:                 new(r.TagMutability.Setting),
		ImageTagMutabilityExclusionFilters: r.TagMutability.wireFilters(),
		ImageScanningConfiguration:         &ecrapi.ImageScanningConfiguration{ScanOnPush: r.ScanOnPush},
		EncryptionConfiguration:            &ecrapi.EncryptionConfiguration{EncryptionType: r.Encryption.Type, KmsKey: r.Encryption.KMSKey},
	}
}

func (m tagMutability) wireFilters() []ecrapi.ImageTagMutabilityExclusionFilter {
	if len(m.Exclusions) == 0 {
		return nil
	}
	out := make([]ecrapi.ImageTagMutabilityExclusionFilter, len(m.Exclusions))
	for i, f := range m.Exclusions {
		out[i] = ecrapi.ImageTagMutabilityExclusionFilter{FilterType: ecrapi.ImageTagMutabilityExclusionFilterTypeWildcard, Filter: f}
	}
	return out
}

// tagMutabilityOf keeps the filters' patterns; WILDCARD is the only filter
// type (ecr.md 5).
func tagMutabilityOf(setting ecrapi.ImageTagMutability, filters []ecrapi.ImageTagMutabilityExclusionFilter) tagMutability {
	m := tagMutability{Setting: setting}
	for _, f := range filters {
		m.Exclusions = append(m.Exclusions, f.Filter)
	}
	return m
}

// createRepository stores a repository with its settings, AWS's defaults
// for the ones not sent (ecr.md 3.2).
func (s *Service) createRepository(_ context.Context, c *kernel.Call, in *ecrapi.CreateRepositoryInput) (*ecrapi.CreateRepositoryOutput, *awserr.Error) {
	ref, err := repositoryIn(c, in.RegistryId, in.RepositoryName)
	if err != nil {
		return nil, err
	}
	repo := Repository{
		Name:          ref.name,
		TagMutability: tagMutabilityOf(ecrapi.ImageTagMutabilityMutable, in.ImageTagMutabilityExclusionFilters),
		Encryption:    encryption{Type: ecrapi.EncryptionTypeAes256},
	}
	if repo.Tags, err = addTags(nil, in.Tags); err != nil {
		return nil, err
	}
	if in.ImageTagMutability != nil {
		repo.TagMutability.Setting = *in.ImageTagMutability
	}
	if in.ImageScanningConfiguration != nil {
		repo.ScanOnPush = in.ImageScanningConfiguration.ScanOnPush
	}
	if e := in.EncryptionConfiguration; e != nil {
		repo.Encryption = encryption{Type: e.EncryptionType, KMSKey: e.KmsKey}
	}
	repo, err = kernel.Write(c, s.cells, ref.registry, func(st *State, now clock.Instant, tx *kernel.Tx) (Repository, *awserr.Error) {
		if _, ok := st.Repositories[ref.name]; ok {
			tx.Unchanged()
			return Repository{}, errRepositoryExists(ref)
		}
		repo.Created = now
		st.Repositories[ref.name] = repo
		return repo, nil
	})
	if err != nil {
		return nil, err
	}
	return &ecrapi.CreateRepositoryOutput{Repository: new(repo.wire(ref.registry))}, nil
}

const listingRepositories paging.Listing = "ecr.repositories"

// defaultPage is what an absent maxResults means (ecr.md 3.3).
const defaultPage = 100

// describeRepositories answers the named repositories in the order asked,
// or a page of the registry in name order (switch
// ecr.describe-repositories.order).
func (s *Service) describeRepositories(_ context.Context, c *kernel.Call, in *ecrapi.DescribeRepositoriesInput) (*ecrapi.DescribeRepositoriesOutput, *awserr.Error) {
	registry, err := registryOf(c, in.RegistryId)
	if err != nil {
		return nil, err
	}
	if len(in.RepositoryNames) == 0 {
		return s.listRepositories(registry, in)
	}
	if in.MaxResults != nil || in.NextToken != nil {
		return nil, errPagedNames()
	}
	repos := make([]ecrapi.Repository, 0, len(in.RepositoryNames))
	for _, name := range in.RepositoryNames {
		r, err := s.find(repositoryRef{registry: registry, name: name})
		if err != nil {
			return nil, err
		}
		repos = append(repos, r.wire(registry))
	}
	return &ecrapi.DescribeRepositoriesOutput{Repositories: repos}, nil
}

func (s *Service) listRepositories(registry aws.Scope, in *ecrapi.DescribeRepositoriesInput) (*ecrapi.DescribeRepositoriesOutput, *awserr.Error) {
	limit := defaultPage
	if in.MaxResults != nil {
		limit = int(*in.MaxResults)
	}
	all := store.View(s.cells, registry, func(st *State) []Repository { return slices.Collect(maps.Values(st.Repositories)) })
	page, perr := paging.SortedKeyset(listingRepositories, all, func(r Repository) string { return r.Name }, limit, in.NextToken)
	if perr != nil {
		return nil, errInvalidParameter("nextToken", "not a token this listing returned")
	}
	repos := make([]ecrapi.Repository, len(page.Items))
	for i := range page.Items {
		repos[i] = page.Items[i].wire(registry)
	}
	return &ecrapi.DescribeRepositoriesOutput{Repositories: repos, NextToken: page.Next}, nil
}

// update changes the repository ref names and returns it as stored. When
// change fails, nothing is written.
func (s *Service) update(c *kernel.Call, ref repositoryRef, change func(*Repository) *awserr.Error) (Repository, *awserr.Error) {
	return kernel.Write(c, s.cells, ref.registry, func(st *State, _ clock.Instant, tx *kernel.Tx) (Repository, *awserr.Error) {
		r, ok := st.Repositories[ref.name]
		if !ok {
			tx.Unchanged()
			return Repository{}, errRepositoryNotFound(ref)
		}
		if err := change(&r); err != nil {
			tx.Unchanged()
			return Repository{}, err
		}
		st.Repositories[ref.name] = r
		return r, nil
	})
}

// deleteRepository deletes a repository with its policies and tags, with or
// without force: a repository never holds an image, so
// RepositoryNotEmptyException has no case (ecr.md 3.4, 11.1).
func (s *Service) deleteRepository(_ context.Context, c *kernel.Call, in *ecrapi.DeleteRepositoryInput) (*ecrapi.DeleteRepositoryOutput, *awserr.Error) {
	ref, err := repositoryIn(c, in.RegistryId, in.RepositoryName)
	if err != nil {
		return nil, err
	}
	gone, err := kernel.Write(c, s.cells, ref.registry, func(st *State, _ clock.Instant, tx *kernel.Tx) (Repository, *awserr.Error) {
		r, ok := st.Repositories[ref.name]
		if !ok {
			tx.Unchanged()
			return Repository{}, errRepositoryNotFound(ref)
		}
		delete(st.Repositories, ref.name)
		return r, nil
	})
	if err != nil {
		return nil, err
	}
	return &ecrapi.DeleteRepositoryOutput{Repository: new(gone.wire(ref.registry))}, nil
}

func (s *Service) putImageScanningConfiguration(_ context.Context, c *kernel.Call, in *ecrapi.PutImageScanningConfigurationInput) (*ecrapi.PutImageScanningConfigurationOutput, *awserr.Error) {
	ref, err := repositoryIn(c, in.RegistryId, in.RepositoryName)
	if err != nil {
		return nil, err
	}
	r, err := s.update(c, ref, func(r *Repository) *awserr.Error {
		r.ScanOnPush = in.ImageScanningConfiguration.ScanOnPush
		return nil
	})
	if err != nil {
		return nil, err
	}
	w := r.wire(ref.registry)
	return &ecrapi.PutImageScanningConfigurationOutput{
		RegistryId: w.RegistryId, RepositoryName: w.RepositoryName, ImageScanningConfiguration: w.ImageScanningConfiguration,
	}, nil
}

func (s *Service) putImageTagMutability(_ context.Context, c *kernel.Call, in *ecrapi.PutImageTagMutabilityInput) (*ecrapi.PutImageTagMutabilityOutput, *awserr.Error) {
	ref, err := repositoryIn(c, in.RegistryId, in.RepositoryName)
	if err != nil {
		return nil, err
	}
	r, err := s.update(c, ref, func(r *Repository) *awserr.Error {
		r.TagMutability = tagMutabilityOf(in.ImageTagMutability, in.ImageTagMutabilityExclusionFilters)
		return nil
	})
	if err != nil {
		return nil, err
	}
	w := r.wire(ref.registry)
	return &ecrapi.PutImageTagMutabilityOutput{
		RegistryId: w.RegistryId, RepositoryName: w.RepositoryName,
		ImageTagMutability: w.ImageTagMutability, ImageTagMutabilityExclusionFilters: w.ImageTagMutabilityExclusionFilters,
	}, nil
}
