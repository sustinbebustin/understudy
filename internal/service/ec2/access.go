package ec2

import (
	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// declareAccess states what each call needs from IAM beyond the action of
// its own name on "*": which security group it applies to, and
// ec2:CreateTags when it tags what it creates (ec2.md 4.4). The describe
// calls take no resource, except DescribeVpcAttribute.
func (s *Service) declareAccess(b *kernel.Binder) {
	const group, anyNew = "security-group", "*"
	kernel.Declare(b, ec2api.OpDescribeVpcAttribute, kernel.WithResources(func(c *kernel.Call, in *ec2api.DescribeVpcAttributeInput) []aws.ARN {
		return []aws.ARN{resourceARN(c.Scope(), "vpc", in.VpcId)}
	}))
	kernel.Declare(b, ec2api.OpCreateSecurityGroup,
		kernel.WithActions(func(_ *kernel.Call, in *ec2api.CreateSecurityGroupInput) []registry.IAMAction {
			return taggingAction(in.TagSpecifications)
		}),
		kernel.WithResourcesFor([]registry.IAMAction{action("CreateSecurityGroup")}, func(c *kernel.Call, in *ec2api.CreateSecurityGroupInput) []aws.ARN {
			vpc := DefaultVPC(c.Scope()).ID
			if in.VpcId != nil {
				vpc = *in.VpcId
			}
			return []aws.ARN{resourceARN(c.Scope(), group, anyNew), resourceARN(c.Scope(), "vpc", vpc)}
		}),
		kernel.WithResourcesFor([]registry.IAMAction{action("CreateTags")}, func(c *kernel.Call, _ *ec2api.CreateSecurityGroupInput) []aws.ARN {
			return []aws.ARN{resourceARN(c.Scope(), group, anyNew)}
		}))
	kernel.Declare(b, ec2api.OpDeleteSecurityGroup, kernel.WithResources(func(c *kernel.Call, in *ec2api.DeleteSecurityGroupInput) []aws.ARN {
		return s.groupOf(c, groupRef{in.GroupId, in.GroupName})
	}))
	kernel.Declare(b, ec2api.OpAuthorizeSecurityGroupIngress,
		kernel.WithActions(func(_ *kernel.Call, in *ec2api.AuthorizeSecurityGroupIngressInput) []registry.IAMAction {
			return taggingAction(in.TagSpecifications)
		}),
		kernel.WithResourcesFor([]registry.IAMAction{action("AuthorizeSecurityGroupIngress")}, func(c *kernel.Call, in *ec2api.AuthorizeSecurityGroupIngressInput) []aws.ARN {
			return s.groupOf(c, groupRef{in.GroupId, in.GroupName})
		}),
		kernel.WithResourcesFor([]registry.IAMAction{action("CreateTags")}, func(c *kernel.Call, _ *ec2api.AuthorizeSecurityGroupIngressInput) []aws.ARN {
			return []aws.ARN{ruleARN(c.Scope(), anyNew)}
		}))
	kernel.Declare(b, ec2api.OpAuthorizeSecurityGroupEgress,
		kernel.WithActions(func(_ *kernel.Call, in *ec2api.AuthorizeSecurityGroupEgressInput) []registry.IAMAction {
			return taggingAction(in.TagSpecifications)
		}),
		kernel.WithResourcesFor([]registry.IAMAction{action("AuthorizeSecurityGroupEgress")}, func(c *kernel.Call, in *ec2api.AuthorizeSecurityGroupEgressInput) []aws.ARN {
			return s.groupOf(c, groupRef{id: &in.GroupId})
		}),
		kernel.WithResourcesFor([]registry.IAMAction{action("CreateTags")}, func(c *kernel.Call, _ *ec2api.AuthorizeSecurityGroupEgressInput) []aws.ARN {
			return []aws.ARN{ruleARN(c.Scope(), anyNew)}
		}))
	kernel.Declare(b, ec2api.OpRevokeSecurityGroupIngress, kernel.WithResources(func(c *kernel.Call, in *ec2api.RevokeSecurityGroupIngressInput) []aws.ARN {
		return s.groupOf(c, groupRef{in.GroupId, in.GroupName})
	}))
	kernel.Declare(b, ec2api.OpRevokeSecurityGroupEgress, kernel.WithResources(func(c *kernel.Call, in *ec2api.RevokeSecurityGroupEgressInput) []aws.ARN {
		return s.groupOf(c, groupRef{id: &in.GroupId})
	}))
	kernel.Declare(b, ec2api.OpModifySecurityGroupRules, kernel.WithResources(func(c *kernel.Call, in *ec2api.ModifySecurityGroupRulesInput) []aws.ARN {
		return s.groupOf(c, groupRef{id: &in.GroupId})
	}))
	kernel.Declare(b, ec2api.OpCreateTags, kernel.WithResources(func(c *kernel.Call, in *ec2api.CreateTagsInput) []aws.ARN {
		return tagged(c.Scope(), in.Resources)
	}))
	kernel.Declare(b, ec2api.OpDeleteTags, kernel.WithResources(func(c *kernel.Call, in *ec2api.DeleteTagsInput) []aws.ARN {
		return tagged(c.Scope(), in.Resources)
	}))
}

func action(name string) registry.IAMAction { return registry.IAMAction{Prefix: "ec2", Name: name} }

// taggingAction is ec2:CreateTags when a creating call carries tags.
func taggingAction(specs []ec2api.TagSpecification) []registry.IAMAction {
	for _, spec := range specs {
		if len(spec.Tags) > 0 {
			return []registry.IAMAction{action("CreateTags")}
		}
	}
	return nil
}

// groupOf is the security group r names: by its id as sent, or the one its
// name finds. A name that finds none names nothing, and the handler answers
// it.
func (s *Service) groupOf(c *kernel.Call, r groupRef) []aws.ARN {
	if r.id != nil {
		return []aws.ARN{groupARN(c.Scope(), *r.id)}
	}
	id := readGroups(s, c.Scope(), func(v view) string {
		g, err := r.find(v)
		if err != nil {
			return ""
		}
		return g.ID
	})
	if id == "" {
		return nil
	}
	return []aws.ARN{groupARN(c.Scope(), id)}
}
