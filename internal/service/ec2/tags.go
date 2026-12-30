package ec2

import (
	"context"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// The documented limits of a resource's tags (ec2.md 4.4).
const (
	maxTags     = 50
	maxTagKey   = 127
	maxTagValue = 256
)

// withTags returns held with add over it, both unchanged.
func withTags(held map[string]string, add []ec2api.Tag) (map[string]string, *awserr.Error) {
	out := maps.Clone(held)
	if out == nil {
		out = make(map[string]string, len(add))
	}
	for _, t := range add {
		key, value := deref(t.Key), deref(t.Value)
		switch {
		case key == "":
			return nil, errMissing("Tag.Key")
		case strings.HasPrefix(strings.ToLower(key), "aws:"):
			return nil, errInvalidValue("Tag keys starting with 'aws:' are reserved for internal use")
		case utf8.RuneCountInString(key) > maxTagKey:
			return nil, errInvalidValue("Tag key exceeds the maximum length of 127 characters")
		case utf8.RuneCountInString(value) > maxTagValue:
			return nil, errInvalidValue("Tag value exceeds the maximum length of 256 characters")
		}
		out[key] = value
	}
	if len(out) > maxTags {
		return nil, errTagLimit()
	}
	return out, nil
}

// withoutTags returns held less what drop names: a key with a value takes
// the tag only when it has that value, a key alone takes it whatever its
// value, and no drop at all takes every tag (the DeleteTags documentation,
// ec2.md 4.4).
func withoutTags(held map[string]string, drop []ec2api.Tag) map[string]string {
	if len(drop) == 0 {
		return nil
	}
	out := maps.Clone(held)
	for _, t := range drop {
		if value, ok := out[deref(t.Key)]; ok && (t.Value == nil || *t.Value == value) {
			delete(out, deref(t.Key))
		}
	}
	return out
}

// tagsFor is the tags specs give the one resource type the call creates.
func tagsFor(kind ec2api.ResourceType, specs []ec2api.TagSpecification) (map[string]string, *awserr.Error) {
	var tags map[string]string
	for _, spec := range specs {
		if spec.ResourceType == nil || *spec.ResourceType != kind {
			got := "null"
			if spec.ResourceType != nil {
				got = string(*spec.ResourceType)
			}
			return nil, errInvalidValue("'" + got + "' is not a valid taggable resource type for this operation.")
		}
		var err *awserr.Error
		if tags, err = withTags(tags, spec.Tags); err != nil {
			return nil, err
		}
	}
	return tags, nil
}

// tagList renders tags in key order.
func tagList(tags map[string]string) []ec2api.Tag {
	out := make([]ec2api.Tag, 0, len(tags))
	for _, k := range slices.Sorted(maps.Keys(tags)) {
		out = append(out, ec2api.Tag{Key: new(k), Value: new(tags[k])})
	}
	return out
}

func (s *Service) createTags(_ context.Context, c *kernel.Call, in *ec2api.CreateTagsInput) (*ec2api.CreateTagsOutput, *awserr.Error) {
	err := s.retag(c, in.Resources, in.DryRun, func(held map[string]string) (map[string]string, *awserr.Error) {
		return withTags(held, in.Tags)
	})
	if err != nil {
		return nil, err
	}
	return &ec2api.CreateTagsOutput{}, nil
}

func (s *Service) deleteTags(_ context.Context, c *kernel.Call, in *ec2api.DeleteTagsInput) (*ec2api.DeleteTagsOutput, *awserr.Error) {
	err := s.retag(c, in.Resources, in.DryRun, func(held map[string]string) (map[string]string, *awserr.Error) {
		return withoutTags(held, in.Tags), nil
	})
	if err != nil {
		return nil, err
	}
	return &ec2api.DeleteTagsOutput{}, nil
}

// tagged is the resources ids name, by the prefix of each; an id of
// another form names nothing, and the handler refuses it.
func tagged(scope aws.Scope, ids []string) []aws.ARN {
	var out []aws.ARN
	for _, id := range ids {
		for prefix, kind := range map[string]string{"sg-": "security-group", "sgr-": "security-group-rule", "vpc-": "vpc", "subnet-": "subnet"} {
			if strings.HasPrefix(id, prefix) {
				out = append(out, resourceARN(scope, kind, id))
			}
		}
	}
	return out
}

// retag replaces the tags of every resource with what change makes of
// them, all of the resources or none.
func (s *Service) retag(c *kernel.Call, resources []string, dry *bool, change tagChange) *awserr.Error {
	_, err := writeGroups(s, c, func(v view, st *State) (struct{}, *awserr.Error) {
		changed := map[string]group{}
		for _, id := range resources {
			target, err := s.taggable(c, v, changed, id)
			if err != nil {
				return struct{}{}, err
			}
			g, err := target.retagged(change)
			if err != nil {
				return struct{}{}, err
			}
			changed[g.ID] = g
		}
		if err := dryRun(dry); err != nil {
			return struct{}{}, err
		}
		maps.Copy(st.Groups, changed)
		return struct{}{}, nil
	})
	return err
}

// tagChange makes a resource's new tags of those it holds.
type tagChange func(held map[string]string) (map[string]string, *awserr.Error)

// tagTarget is a resource a tag call changes: a taggedGroup or a
// taggedRule.
type tagTarget interface {
	// retagged is the group that holds the target, the target's tags
	// changed.
	retagged(tagChange) (group, *awserr.Error)
}

// taggedGroup is a security group itself.
type taggedGroup struct{ group group }

func (t taggedGroup) retagged(change tagChange) (group, *awserr.Error) {
	tags, err := change(t.group.Tags)
	t.group.Tags = tags
	return t.group, err
}

// taggedRule is the rule of group at index at.
type taggedRule struct {
	group group
	at    int
}

func (t taggedRule) retagged(change tagChange) (group, *awserr.Error) {
	t.group.Rules = slices.Clone(t.group.Rules)
	tags, err := change(t.group.Rules[t.at].Tags)
	t.group.Rules[t.at].Tags = tags
	return t.group, err
}

// taggable finds the resource id names. A group already in changed is read
// from there. A VPC or subnet has the tags the configuration gives it,
// which no call changes.
func (s *Service) taggable(c *kernel.Call, v view, changed map[string]group, id string) (tagTarget, *awserr.Error) {
	current := func(g group) group {
		if c, ok := changed[g.ID]; ok {
			return c
		}
		return g
	}
	switch {
	case strings.HasPrefix(id, "sg-"):
		g, ok := v.group(id)
		if !ok {
			return nil, errGroupMissing(id)
		}
		return taggedGroup{current(g)}, nil
	case strings.HasPrefix(id, "sgr-"):
		for _, g := range v.groups() {
			if i := slices.IndexFunc(g.Rules, func(r rule) bool { return r.ID == id }); i >= 0 {
				return taggedRule{group: current(g), at: i}, nil
			}
		}
		return nil, errRuleMissing(id)
	}
	_, isVPC := s.vpc(c.Scope(), id)
	_, isSubnet := s.SubnetVPC(c.Scope(), id)
	if isVPC || isSubnet {
		return nil, errNotImplemented("tagging a VPC or subnet; "+id+" has the tags ec2.vpcs in the configuration file gives it", c.Op().ID.Name)
	}
	return nil, ec2api.ErrInvalidID("The ID '" + id + "' is not valid")
}
