package ec2

import (
	"context"
	"slices"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// oneRule is the single-rule form of the ingress calls: the members of a
// permission given as parameters of their own.
type oneRule struct {
	protocol, block, sourceName, sourceOwner *string
	from, to                                 *int32
}

func (o oneRule) given() bool { return o != oneRule{} }

// permissions returns what a call's two forms ask for as permissions
// (ec2.md 4.2).
func (o oneRule) permissions(listed []ec2api.IpPermission, operation string) ([]ec2api.IpPermission, *awserr.Error) {
	switch {
	case !o.given():
		return listed, nil
	case len(listed) > 0:
		return nil, ec2api.ErrInvalidParameterCombination("The parameter ipPermissions may not be used with the parameters of a single rule")
	case o.sourceName != nil || o.sourceOwner != nil:
		return nil, errNotImplemented("SourceSecurityGroupName; name the group in IpPermissions", operation)
	}
	return []ec2api.IpPermission{{IpProtocol: o.protocol, FromPort: o.from, ToPort: o.to, IpRanges: []ec2api.IpRange{{CidrIp: o.block}}}}, nil
}

// refuseOnEgress refuses the single-rule form, which the egress calls carry
// for compatibility and do not support (ec2.md 4.2).
func (o oneRule) refuseOnEgress() *awserr.Error {
	if o.given() {
		return errInvalidValue("The parameters of a single rule are not supported for egress rules. Use IpPermissions instead.")
	}
	return nil
}

func (s *Service) authorizeSecurityGroupIngress(_ context.Context, c *kernel.Call, in *ec2api.AuthorizeSecurityGroupIngressInput) (*ec2api.AuthorizeSecurityGroupIngressOutput, *awserr.Error) {
	single := oneRule{
		protocol: in.IpProtocol, from: in.FromPort, to: in.ToPort, block: in.CidrIp,
		sourceName: in.SourceSecurityGroupName, sourceOwner: in.SourceSecurityGroupOwnerId,
	}
	permissions, err := single.permissions(in.IpPermissions, "AuthorizeSecurityGroupIngress")
	if err != nil {
		return nil, err
	}
	rules, err := s.authorize(c, authorization{
		group: groupRef{in.GroupId, in.GroupName}, direction: ingress, permissions: permissions, tags: in.TagSpecifications, dryRun: in.DryRun,
	})
	if err != nil {
		return nil, err
	}
	return &ec2api.AuthorizeSecurityGroupIngressOutput{Return: new(true), SecurityGroupRules: rules}, nil
}

func (s *Service) authorizeSecurityGroupEgress(_ context.Context, c *kernel.Call, in *ec2api.AuthorizeSecurityGroupEgressInput) (*ec2api.AuthorizeSecurityGroupEgressOutput, *awserr.Error) {
	single := oneRule{
		protocol: in.IpProtocol, from: in.FromPort, to: in.ToPort, block: in.CidrIp,
		sourceName: in.SourceSecurityGroupName, sourceOwner: in.SourceSecurityGroupOwnerId,
	}
	if err := single.refuseOnEgress(); err != nil {
		return nil, err
	}
	rules, err := s.authorize(c, authorization{
		group: groupRef{id: &in.GroupId}, direction: egress, permissions: in.IpPermissions, tags: in.TagSpecifications, dryRun: in.DryRun,
	})
	if err != nil {
		return nil, err
	}
	return &ec2api.AuthorizeSecurityGroupEgressOutput{Return: new(true), SecurityGroupRules: rules}, nil
}

// authorization is what an authorize call of either direction asks for.
type authorization struct {
	group       groupRef
	direction   direction
	permissions []ec2api.IpPermission
	tags        []ec2api.TagSpecification
	dryRun      *bool
}

// authorize adds the rules a asks for to its group, all of them or none.
func (s *Service) authorize(c *kernel.Call, a authorization) ([]ec2api.SecurityGroupRule, *awserr.Error) {
	tags, err := tagsFor(ec2api.ResourceTypeSecurityGroupRule, a.tags)
	if err != nil {
		return nil, err
	}
	return writeGroups(s, c, func(v view, st *State) ([]ec2api.SecurityGroupRule, *awserr.Error) {
		g, err := a.group.find(v)
		if err != nil {
			return nil, err
		}
		added, err := expand(a.permissions, a.direction, v.existingPeer(c, g))
		if err != nil {
			return nil, err
		}
		for i, r := range added {
			if slices.ContainsFunc(added[:i], func(other rule) bool { return other.Traffic == r.Traffic }) {
				return nil, errInvalidValue("The same permission must not appear multiple times")
			}
			if g.allows(r.Traffic, "") {
				return nil, errPermissionDuplicate(r.Traffic)
			}
		}
		if err := dryRun(a.dryRun); err != nil {
			return nil, err
		}
		out := make([]ec2api.SecurityGroupRule, 0, len(added))
		for i := range added {
			added[i].ID, added[i].Tags = string(s.ids.SecurityGroupRuleID()), tags
			out = append(out, placedRule{added[i], g.ID}.wire(c.Scope()))
		}
		g.Rules = slices.Concat(g.Rules, added)
		st.Groups[g.ID] = g
		return out, nil
	})
}

// allows reports whether a rule of g other than the one named except
// already allows t.
func (g group) allows(t traffic, except string) bool {
	return slices.ContainsFunc(g.Rules, func(r rule) bool { return r.Traffic == t && r.ID != except })
}

// existingPeer resolves the peer group of a rule of g, which must exist in
// g's VPC (ec2.md 4.2). A group of another account, or over a peering
// connection, needs networking understudy does not model. What AWS answers
// for a group of another VPC of the account is unrecorded (switch
// ec2.rule.other-vpc-group).
func (v view) existingPeer(c *kernel.Call, g group) peerOf {
	return func(p ec2api.UserIdGroupPair) (peer, *awserr.Error) {
		if deref(p.VpcPeeringConnectionId) != "" || (deref(p.UserId) != "" && *p.UserId != c.Scope().Account.String()) {
			return peer{}, errNotImplemented("a rule for a security group of another account or over a peering connection", c.Op().ID.Name)
		}
		at, err := v.namedPeer(g)(p)
		if err != nil {
			return peer{}, err
		}
		other, ok := v.group(at.Value)
		if !ok {
			return peer{}, errGroupMissing(at.Value)
		}
		if other.VPC != g.VPC {
			return peer{}, ec2api.ErrInvalidGroupNotFound("You have specified two resources that belong to different networks.")
		}
		return at, nil
	}
}

// namedPeer resolves the peer group of a rule of g to its id without
// asking that the id exists: a rule may outlive the group it names.
func (v view) namedPeer(g group) peerOf {
	return func(p ec2api.UserIdGroupPair) (peer, *awserr.Error) {
		switch {
		case deref(p.GroupId) != "":
			return peer{Kind: peerGroup, Value: *p.GroupId}, nil
		case deref(p.GroupName) != "":
			if other, ok := v.named(g.VPC, *p.GroupName); ok {
				return peer{Kind: peerGroup, Value: other.ID}, nil
			}
			return peer{}, errGroupMissing(*p.GroupName)
		}
		return peer{}, errMissing("groupId")
	}
}

func (s *Service) revokeSecurityGroupIngress(_ context.Context, c *kernel.Call, in *ec2api.RevokeSecurityGroupIngressInput) (*ec2api.RevokeSecurityGroupIngressOutput, *awserr.Error) {
	single := oneRule{
		protocol: in.IpProtocol, from: in.FromPort, to: in.ToPort, block: in.CidrIp,
		sourceName: in.SourceSecurityGroupName, sourceOwner: in.SourceSecurityGroupOwnerId,
	}
	permissions, err := single.permissions(in.IpPermissions, "RevokeSecurityGroupIngress")
	if err != nil {
		return nil, err
	}
	out, err := s.revoke(c, revocation{
		group: groupRef{in.GroupId, in.GroupName}, direction: ingress, permissions: permissions, ruleIDs: in.SecurityGroupRuleIds, dryRun: in.DryRun,
	})
	if err != nil {
		return nil, err
	}
	return &ec2api.RevokeSecurityGroupIngressOutput{Return: new(true), RevokedSecurityGroupRules: out.rules, UnknownIpPermissions: out.unknown}, nil
}

func (s *Service) revokeSecurityGroupEgress(_ context.Context, c *kernel.Call, in *ec2api.RevokeSecurityGroupEgressInput) (*ec2api.RevokeSecurityGroupEgressOutput, *awserr.Error) {
	single := oneRule{
		protocol: in.IpProtocol, from: in.FromPort, to: in.ToPort, block: in.CidrIp,
		sourceName: in.SourceSecurityGroupName, sourceOwner: in.SourceSecurityGroupOwnerId,
	}
	if err := single.refuseOnEgress(); err != nil {
		return nil, err
	}
	out, err := s.revoke(c, revocation{
		group: groupRef{id: &in.GroupId}, direction: egress, permissions: in.IpPermissions, ruleIDs: in.SecurityGroupRuleIds, dryRun: in.DryRun,
	})
	if err != nil {
		return nil, err
	}
	return &ec2api.RevokeSecurityGroupEgressOutput{Return: new(true), RevokedSecurityGroupRules: out.rules, UnknownIpPermissions: out.unknown}, nil
}

// revocation is what a revoke call of either direction asks for: rules by
// id or, without ids, by what they allow.
type revocation struct {
	group       groupRef
	direction   direction
	permissions []ec2api.IpPermission
	ruleIDs     []string
	dryRun      *bool
}

// revoked is what a revoke did: the rules it removed, and in the default
// VPC the permissions that matched none.
type revoked struct {
	rules   []ec2api.RevokedSecurityGroupRule
	unknown []ec2api.IpPermission
}

// revoke removes the rules r names from its group. A permission the group
// does not have is an error that revokes nothing, except in the default
// VPC, where it is reported and the others are revoked (ec2.md 4.2).
func (s *Service) revoke(c *kernel.Call, r revocation) (revoked, *awserr.Error) {
	return writeGroups(s, c, func(v view, st *State) (revoked, *awserr.Error) {
		g, err := r.group.find(v)
		if err != nil {
			return revoked{}, err
		}
		var drop []string
		var unknown []rule
		if len(r.ruleIDs) > 0 {
			drop, err = g.checkRuleIDs(r.ruleIDs, r.direction)
		} else {
			drop, unknown, err = g.match(r.permissions, r.direction, v.namedPeer(g))
		}
		if err != nil {
			return revoked{}, err
		}
		if len(unknown) > 0 && g.VPC != v.defaultVPC().ID {
			return revoked{}, errPermissionMissing()
		}
		if err := dryRun(r.dryRun); err != nil {
			return revoked{}, err
		}
		out := revoked{unknown: permissionsOf(c.Scope().Account.String(), unknown, r.direction)}
		var kept []rule
		for _, held := range g.Rules {
			if slices.Contains(drop, held.ID) {
				out.rules = append(out.rules, placedRule{held, g.ID}.revoked())
			} else {
				kept = append(kept, held)
			}
		}
		if len(out.rules) > 0 {
			g.Rules = kept
			st.Groups[g.ID] = g
		}
		return out, nil
	})
}

// checkRuleIDs returns ids, each of which must be a rule of g in the
// direction d.
func (g group) checkRuleIDs(ids []string, d direction) ([]string, *awserr.Error) {
	for _, id := range ids {
		if !slices.ContainsFunc(g.Rules, func(r rule) bool { return r.ID == id && r.Traffic.Direction == d }) {
			return nil, errRuleMissing(id)
		}
	}
	return ids, nil
}

// match returns the ids of g's rules that allow what permissions name, and
// what of them no rule allows. A description is not compared, and neither
// are ports sent with a protocol that has none, such as -1: expand drops
// them (switch ec2.revoke.all-protocols-ports).
func (g group) match(permissions []ec2api.IpPermission, d direction, groupPeer peerOf) (ids []string, unknown []rule, refused *awserr.Error) {
	asked, err := expand(permissions, d, groupPeer)
	if err != nil {
		return nil, nil, err
	}
	for _, a := range asked {
		i := slices.IndexFunc(g.Rules, func(r rule) bool { return r.Traffic == a.Traffic })
		if i < 0 {
			unknown = append(unknown, a)
			continue
		}
		ids = append(ids, g.Rules[i].ID)
	}
	return ids, unknown, nil
}

// modifySecurityGroupRules replaces what each named rule allows and its
// description, all of them or none; a rule keeps its id, direction and
// tags.
func (s *Service) modifySecurityGroupRules(_ context.Context, c *kernel.Call, in *ec2api.ModifySecurityGroupRulesInput) (*ec2api.ModifySecurityGroupRulesOutput, *awserr.Error) {
	_, err := writeGroups(s, c, func(v view, st *State) (struct{}, *awserr.Error) {
		g, err := groupRef{id: &in.GroupId}.find(v)
		if err != nil {
			return struct{}{}, err
		}
		g.Rules = slices.Clone(g.Rules)
		for _, u := range in.SecurityGroupRules {
			i := slices.IndexFunc(g.Rules, func(r rule) bool { return r.ID == u.SecurityGroupRuleId })
			if i < 0 {
				return struct{}{}, errRuleMissing(u.SecurityGroupRuleId)
			}
			to, err := replacement(u.SecurityGroupRule, g.Rules[i].Traffic.Direction, v.existingPeer(c, g))
			if err != nil {
				return struct{}{}, err
			}
			g.Rules[i].Traffic, g.Rules[i].Description = to.Traffic, to.Description
		}
		for _, r := range g.Rules {
			if g.allows(r.Traffic, r.ID) {
				return struct{}{}, errPermissionDuplicate(r.Traffic)
			}
		}
		if err := dryRun(in.DryRun); err != nil {
			return struct{}{}, err
		}
		st.Groups[g.ID] = g
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}
	return &ec2api.ModifySecurityGroupRulesOutput{Return: new(true)}, nil
}

// replacement is the rule r asks for: the permission it writes in the
// single-peer form.
func replacement(r *ec2api.SecurityGroupRuleRequest, d direction, groupPeer peerOf) (rule, *awserr.Error) {
	if r == nil {
		return rule{}, errMissing("SecurityGroupRule")
	}
	p := ec2api.IpPermission{IpProtocol: r.IpProtocol, FromPort: r.FromPort, ToPort: r.ToPort}
	if r.CidrIpv4 != nil {
		p.IpRanges = []ec2api.IpRange{{CidrIp: r.CidrIpv4, Description: r.Description}}
	}
	if r.CidrIpv6 != nil {
		p.Ipv6Ranges = []ec2api.Ipv6Range{{CidrIpv6: r.CidrIpv6, Description: r.Description}}
	}
	if r.PrefixListId != nil {
		p.PrefixListIds = []ec2api.PrefixListId{{PrefixListId: r.PrefixListId, Description: r.Description}}
	}
	if r.ReferencedGroupId != nil {
		p.UserIdGroupPairs = []ec2api.UserIdGroupPair{{GroupId: r.ReferencedGroupId, Description: r.Description}}
	}
	rules, err := expandOne(&p, d, groupPeer)
	if err != nil {
		return rule{}, err
	}
	if len(rules) != 1 {
		return rule{}, ec2api.ErrInvalidParameterCombination("Only one of cidrIpv4, cidrIpv6, prefixListId, or referencedGroupId can be specified")
	}
	return rules[0], nil
}

// placedRule is a rule with the group that holds it.
type placedRule struct {
	rule

	group string
}

func placedRuleID(r placedRule) string { return r.ID }

// peerMembers are the members a rule's one peer is written in; the member
// of its kind is set.
type peerMembers struct{ ipv4, ipv6, prefixList, group *string }

func (p peer) members() peerMembers {
	switch p.Kind {
	case peerIPv4:
		return peerMembers{ipv4: &p.Value}
	case peerIPv6:
		return peerMembers{ipv6: &p.Value}
	case peerPrefixList:
		return peerMembers{prefixList: &p.Value}
	case peerGroup:
		return peerMembers{group: &p.Value}
	}
	return peerMembers{}
}

func (r placedRule) wire(scope aws.Scope) ec2api.SecurityGroupRule {
	t, at := r.Traffic, r.Traffic.Peer.members()
	out := ec2api.SecurityGroupRule{
		SecurityGroupRuleId: new(r.ID), SecurityGroupRuleArn: new(ruleARN(scope, r.ID).String()), GroupId: new(r.group), GroupOwnerId: new(scope.Account.String()),
		IsEgress: new(t.Direction == egress), IpProtocol: new(t.Protocol), FromPort: new(t.FromPort), ToPort: new(t.ToPort),
		CidrIpv4: at.ipv4, CidrIpv6: at.ipv6, PrefixListId: at.prefixList, Description: optional(r.Description), Tags: tagList(r.Tags),
	}
	if at.group != nil {
		out.ReferencedGroupInfo = &ec2api.ReferencedSecurityGroup{GroupId: at.group, UserId: new(scope.Account.String())}
	}
	return out
}

func (r placedRule) revoked() ec2api.RevokedSecurityGroupRule {
	t, at := r.Traffic, r.Traffic.Peer.members()
	return ec2api.RevokedSecurityGroupRule{
		SecurityGroupRuleId: new(r.ID), GroupId: new(r.group), IsEgress: new(t.Direction == egress), IpProtocol: new(t.Protocol),
		FromPort: new(t.FromPort), ToPort: new(t.ToPort), CidrIpv4: at.ipv4, CidrIpv6: at.ipv6, PrefixListId: at.prefixList, ReferencedGroupId: at.group,
		Description: optional(r.Description),
	}
}

func ruleFilters() attributes[placedRule] {
	return attributes[placedRule]{
		"group-id":               one(func(r placedRule) string { return r.group }),
		"security-group-rule-id": one(placedRuleID),
	}
}

func (s *Service) describeSecurityGroupRules(_ context.Context, c *kernel.Call, in *ec2api.DescribeSecurityGroupRulesInput) (*ec2api.DescribeSecurityGroupRulesOutput, *awserr.Error) {
	if err := dryRun(in.DryRun); err != nil {
		return nil, err
	}
	rules := readGroups(s, c.Scope(), func(v view) []placedRule {
		var out []placedRule
		for _, g := range v.groups() {
			for _, r := range g.Rules {
				out = append(out, placedRule{r, g.ID})
			}
		}
		return out
	})
	rules, err := named(rules, in.SecurityGroupRuleIds, placedRuleID, errRuleMissing)
	if err != nil {
		return nil, err
	}
	if rules, err = matching("DescribeSecurityGroupRules", rules, in.Filters, ruleFilters(), func(r placedRule) map[string]string { return r.Tags }); err != nil {
		return nil, err
	}
	p, err := page("DescribeSecurityGroupRules", rules, placedRuleID, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	out := &ec2api.DescribeSecurityGroupRulesOutput{SecurityGroupRules: make([]ec2api.SecurityGroupRule, 0, len(p.Items)), NextToken: p.Next}
	for _, r := range p.Items {
		out.SecurityGroupRules = append(out.SecurityGroupRules, r.wire(c.Scope()))
	}
	return out, nil
}
