package ecr

import (
	"context"
	"slices"
	"unicode/utf8"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// The tag limits the API reference states in prose (ecr.md 4). The model
// constrains neither.
const (
	maxTags     = 50
	maxTagKey   = 128
	maxTagValue = 256
)

// addTags is tags with add applied in order: a new key is appended, an
// existing key takes the new value (ecr.md 4). tags is not modified.
func addTags(tags []Tag, add []ecrapi.Tag) ([]Tag, *awserr.Error) {
	out := slices.Clone(tags)
	for _, t := range add {
		if n := utf8.RuneCountInString(t.Key); n == 0 || n > maxTagKey || utf8.RuneCountInString(t.Value) > maxTagValue {
			return nil, errInvalidTag()
		}
		if i := slices.IndexFunc(out, func(o Tag) bool { return o.Key == t.Key }); i >= 0 {
			out[i].Value = t.Value
			continue
		}
		out = append(out, Tag{Key: t.Key, Value: t.Value})
	}
	if len(out) > maxTags {
		return nil, errTooManyTags()
	}
	return out, nil
}

func (s *Service) tagResource(_ context.Context, c *kernel.Call, in *ecrapi.TagResourceInput) (*ecrapi.TagResourceOutput, *awserr.Error) {
	ref, err := parseRepositoryARN(c, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	_, err = s.update(c, ref, func(r *Repository) (err *awserr.Error) {
		r.Tags, err = addTags(r.Tags, in.Tags)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &ecrapi.TagResourceOutput{}, nil
}

// untagResource removes tag keys; a key the repository does not carry is
// ignored.
func (s *Service) untagResource(_ context.Context, c *kernel.Call, in *ecrapi.UntagResourceInput) (*ecrapi.UntagResourceOutput, *awserr.Error) {
	ref, err := parseRepositoryARN(c, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	_, err = s.update(c, ref, func(r *Repository) *awserr.Error {
		r.Tags = slices.DeleteFunc(slices.Clone(r.Tags), func(t Tag) bool { return slices.Contains(in.TagKeys, t.Key) })
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &ecrapi.UntagResourceOutput{}, nil
}

// listTagsForResource lists a repository's tags in the order they were
// first set; AWS's order is unrecorded (ecr.md 4).
func (s *Service) listTagsForResource(_ context.Context, c *kernel.Call, in *ecrapi.ListTagsForResourceInput) (*ecrapi.ListTagsForResourceOutput, *awserr.Error) {
	ref, err := parseRepositoryARN(c, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	r, err := s.find(ref)
	if err != nil {
		return nil, err
	}
	tags := make([]ecrapi.Tag, len(r.Tags))
	for i, t := range r.Tags {
		tags[i] = ecrapi.Tag{Key: t.Key, Value: t.Value}
	}
	return &ecrapi.ListTagsForResourceOutput{Tags: tags}, nil
}
