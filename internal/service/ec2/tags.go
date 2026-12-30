package ec2

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/ec2tag"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// withTags returns held with add over it, both unchanged.
func withTags(held map[string]string, add []ec2api.Tag) (map[string]string, *awserr.Error) {
	out := maps.Clone(held)
	if out == nil {
		out = make(map[string]string, len(add))
	}
	for _, t := range add {
		key, value := deref(t.Key), deref(t.Value)
		switch ec2tag.Check(key, value) {
		case ec2tag.None:
		case ec2tag.EmptyKey:
			return nil, errMissing("Tag.Key")
		case ec2tag.ReservedKey:
			return nil, errInvalidValue("Tag keys starting with '" + ec2tag.ReservedPrefix + "' are reserved for internal use")
		case ec2tag.KeyTooLong:
			return nil, errInvalidValue(fmt.Sprintf("Tag key exceeds the maximum length of %d characters", ec2tag.MaxKey))
		case ec2tag.ValueTooLong:
			return nil, errInvalidValue(fmt.Sprintf("Tag value exceeds the maximum length of %d characters", ec2tag.MaxValue))
		}
		out[key] = value
	}
	if len(out) > ec2tag.MaxPerResource {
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

// heldTag is one tag of one resource, an item of DescribeTags.
type heldTag struct {
	kind       ec2api.ResourceType
	id         string
	key, value string
}

func heldTags(kind ec2api.ResourceType, id string, tags map[string]string) []heldTag {
	out := make([]heldTag, 0, len(tags))
	for k, v := range tags {
		out = append(out, heldTag{kind: kind, id: id, key: k, value: v})
	}
	return out
}

// tagsHeld returns every tag in scope: those of its VPCs and subnets, which
// the configuration gives them, and those of its groups and their rules.
func (s *Service) tagsHeld(scope aws.Scope) []heldTag {
	var out []heldTag
	vpcs := s.vpcs(scope)
	for i := range vpcs {
		out = append(out, heldTags(ec2api.ResourceTypeVpc, vpcs[i].ID, vpcs[i].Tags)...)
		for _, sub := range vpcs[i].Subnets {
			out = append(out, heldTags(ec2api.ResourceTypeSubnet, sub.ID, sub.Tags)...)
		}
	}
	return append(out, readGroups(s, scope, func(v view) []heldTag {
		var of []heldTag
		for _, g := range v.groups() {
			of = append(of, heldTags(ec2api.ResourceTypeSecurityGroup, g.ID, g.Tags)...)
			for i := range g.Rules {
				of = append(of, heldTags(ec2api.ResourceTypeSecurityGroupRule, g.Rules[i].ID, g.Rules[i].Tags)...)
			}
		}
		return of
	})...)
}

func tagFilters() attributes[heldTag] {
	return attributes[heldTag]{
		"key":           one(func(t heldTag) string { return t.key }),
		"resource-id":   one(func(t heldTag) string { return t.id }),
		"resource-type": one(func(t heldTag) string { return string(t.kind) }),
		"value":         one(func(t heldTag) string { return t.value }),
	}
}

func (s *Service) describeTags(_ context.Context, c *kernel.Call, in *ec2api.DescribeTagsInput) (*ec2api.DescribeTagsOutput, *awserr.Error) {
	if err := dryRun(in.DryRun); err != nil {
		return nil, err
	}
	tags, err := matching("DescribeTags", s.tagsHeld(c.Scope()), in.Filters, tagFilters(), func(t heldTag) map[string]string {
		return map[string]string{t.key: t.value}
	})
	if err != nil {
		return nil, err
	}
	// An id has no slash, so the page key is unique whatever the tag key.
	p, err := page("DescribeTags", tags, func(t heldTag) string { return t.id + "/" + t.key }, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	out := &ec2api.DescribeTagsOutput{Tags: make([]ec2api.TagDescription, 0, len(p.Items)), NextToken: p.Next}
	for _, t := range p.Items {
		out.Tags = append(out.Tags, ec2api.TagDescription{ResourceType: new(t.kind), ResourceId: new(t.id), Key: new(t.key), Value: new(t.value)})
	}
	return out, nil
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
