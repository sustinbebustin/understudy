package ec2

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/store"
)

// maxGroupText is the longest name and description of a security group
// (ec2.md 4.1).
const maxGroupText = 255

// checkGroupText refuses a group name or description outside AWS's length
// and character set (ec2.md 4.1).
func checkGroupText(parameter, value string) *awserr.Error {
	if value == "" || len(value) > maxGroupText || !inCharset(value) {
		return errInvalidValue("Value (" + value + ") for parameter " + parameter + " is invalid. " +
			"It takes 1 to 255 characters from the set a-zA-Z0-9. _-:/()#,@[]+=&;{}!$*")
	}
	return nil
}

// checkGroupName refuses a name no created group may have. What AWS answers
// for default is unrecorded: the code and text here are inferred, not its
// (switch ec2.group.reserved-name). Another casing of it passes, and is
// then a duplicate of the VPC's own default group.
func checkGroupName(name string) *awserr.Error {
	switch {
	case name == defaultGroupName:
		return errInvalidValue("Cannot use reserved security group name: " + defaultGroupName)
	case strings.HasPrefix(name, "sg-"):
		return errInvalidValue("Value (" + name + ") for parameter GroupName is invalid. Group names may not be in the format sg-*")
	}
	return checkGroupText("GroupName", name)
}

// readGroups runs fn over the security groups of scope.
func readGroups[R any](s *Service, scope aws.Scope, fn func(view) R) R {
	vpcs := s.vpcs(scope)
	return store.View(s.cells, scope, func(st *State) R { return fn(view{st: st, vpcs: vpcs}) })
}

// writeGroups runs fn over the security groups of c's scope, which it
// changes through st.
func writeGroups[R any](s *Service, c *kernel.Call, fn func(v view, st *State) (R, *awserr.Error)) (R, *awserr.Error) {
	vpcs := s.vpcs(c.Scope())
	return kernel.Write(c, s.cells, c.Scope(), func(st *State, _ clock.Instant, _ *kernel.Tx) (R, *awserr.Error) {
		return fn(view{st: st, vpcs: vpcs}, st)
	})
}

// createSecurityGroup creates a group in a VPC, the default one when none
// is named, with the egress rule AWS gives every new group (ec2.md 4.1).
func (s *Service) createSecurityGroup(_ context.Context, c *kernel.Call, in *ec2api.CreateSecurityGroupInput) (*ec2api.CreateSecurityGroupOutput, *awserr.Error) {
	if err := checkGroupName(in.GroupName); err != nil {
		return nil, err
	}
	if err := checkGroupText("GroupDescription", in.Description); err != nil {
		return nil, err
	}
	tags, err := tagsFor(ec2api.ResourceTypeSecurityGroup, in.TagSpecifications)
	if err != nil {
		return nil, err
	}
	scope := c.Scope()
	vpc := DefaultVPC(scope)
	if in.VpcId != nil {
		var ok bool
		if vpc, ok = s.vpc(scope, *in.VpcId); !ok {
			return nil, errVPCMissing(*in.VpcId)
		}
	}
	if err := dryRun(in.DryRun); err != nil {
		return nil, err
	}
	g, err := writeGroups(s, c, func(v view, st *State) (group, *awserr.Error) {
		if _, held := v.named(vpc.ID, in.GroupName); held {
			return group{}, errGroupDuplicate(in.GroupName, vpc.ID)
		}
		g := group{
			ID: string(s.ids.SecurityGroupID()), Name: in.GroupName, Description: in.Description, VPC: vpc.ID, Tags: tags,
			Rules: []rule{{ID: string(s.ids.SecurityGroupRuleID()), Traffic: allTraffic(egress, anyIPv4())}},
		}
		st.Groups[g.ID] = g
		return g, nil
	})
	if err != nil {
		return nil, err
	}
	return &ec2api.CreateSecurityGroupOutput{GroupId: new(g.ID), SecurityGroupArn: new(groupARN(scope, g.ID).String()), Tags: tagList(g.Tags)}, nil
}

// groupRef is how a call names a security group: by id, or by name in the
// default VPC.
type groupRef struct{ id, name *string }

// find returns the group r names.
func (r groupRef) find(v view) (group, *awserr.Error) {
	switch {
	case r.id != nil:
		if !strings.HasPrefix(*r.id, "sg-") {
			return group{}, errGroupMalformed(*r.id)
		}
		if g, ok := v.group(*r.id); ok {
			return g, nil
		}
		return group{}, errGroupMissing(*r.id)
	case r.name != nil:
		if g, ok := v.named(v.defaultVPC().ID, *r.name); ok {
			return g, nil
		}
		return group{}, errGroupMissing(*r.name)
	}
	return group{}, errMissing("groupName or groupId")
}

// deleteSecurityGroup deletes any group but a VPC's default one. AWS
// answers DependencyViolation for a group a network interface or another
// group's rule uses; understudy models no interface and deletes either
// (ec2.md 4.3). A rule that names the group stays, as a rule whose peered
// group is gone does in AWS.
func (s *Service) deleteSecurityGroup(_ context.Context, c *kernel.Call, in *ec2api.DeleteSecurityGroupInput) (*ec2api.DeleteSecurityGroupOutput, *awserr.Error) {
	id, err := writeGroups(s, c, func(v view, st *State) (string, *awserr.Error) {
		g, err := groupRef{in.GroupId, in.GroupName}.find(v)
		if err != nil {
			return "", err
		}
		if g.isDefault() {
			return "", errGroupIsDefault(g.ID)
		}
		if err := dryRun(in.DryRun); err != nil {
			return "", err
		}
		delete(st.Groups, g.ID)
		return g.ID, nil
	})
	if err != nil {
		return nil, err
	}
	return &ec2api.DeleteSecurityGroupOutput{Return: new(true), GroupId: &id}, nil
}

func groupID(g group) string              { return g.ID }
func groupTags(g group) map[string]string { return g.Tags }

// groupFilters are DescribeSecurityGroups' filters; names maps a group id
// to its name, for the filters on the name of a rule's peer group.
func groupFilters(scope aws.Scope, names map[string]string) attributes[group] {
	out := attributes[group]{
		"description": one(func(g group) string { return g.Description }),
		"group-id":    one(groupID),
		"group-name":  one(func(g group) string { return g.Name }),
		"owner-id":    always[group](scope.Account.String()),
		"vpc-id":      one(func(g group) string { return g.VPC }),
	}
	for prefix, side := range map[string]direction{"ip-permission.": ingress, "egress.ip-permission.": egress} {
		// over lists what of gives for each rule of the direction it holds of.
		over := func(of func(traffic) (string, bool)) func(group) []string {
			return func(g group) []string {
				var values []string
				for _, r := range g.Rules {
					if v, ok := of(r.Traffic); ok && r.Traffic.Direction == side {
						values = append(values, v)
					}
				}
				return values
			}
		}
		peerValue := func(kind peerKind) func(group) []string {
			return over(func(t traffic) (string, bool) { return t.Peer.Value, t.Peer.Kind == kind })
		}
		out[prefix+"cidr"] = peerValue(peerIPv4)
		out[prefix+"ipv6-cidr"] = peerValue(peerIPv6)
		out[prefix+"prefix-list-id"] = peerValue(peerPrefixList)
		out[prefix+"group-id"] = peerValue(peerGroup)
		out[prefix+"group-name"] = over(func(t traffic) (string, bool) {
			name, ok := names[t.Peer.Value]
			return name, ok && t.Peer.Kind == peerGroup
		})
		out[prefix+"user-id"] = over(func(t traffic) (string, bool) { return scope.Account.String(), t.Peer.Kind == peerGroup })
		out[prefix+"protocol"] = over(func(t traffic) (string, bool) { return t.Protocol, true })
		out[prefix+"from-port"] = over(func(t traffic) (string, bool) { return strconv.Itoa(int(t.FromPort)), hasPorts(t.Protocol) })
		out[prefix+"to-port"] = over(func(t traffic) (string, bool) { return strconv.Itoa(int(t.ToPort)), hasPorts(t.Protocol) })
	}
	return out
}

func (s *Service) describeSecurityGroups(_ context.Context, c *kernel.Call, in *ec2api.DescribeSecurityGroupsInput) (*ec2api.DescribeSecurityGroupsOutput, *awserr.Error) {
	if err := dryRun(in.DryRun); err != nil {
		return nil, err
	}
	scope := c.Scope()
	groups := readGroups(s, scope, view.groups)
	names := make(map[string]string, len(groups))
	for _, g := range groups {
		names[g.ID] = g.Name
	}
	for _, id := range in.GroupIds {
		if !strings.HasPrefix(id, "sg-") {
			return nil, errGroupMalformed(id)
		}
	}
	groups, err := named(groups, in.GroupIds, groupID, errGroupMissing)
	if err != nil {
		return nil, err
	}
	if len(in.GroupNames) > 0 {
		inDefault := slices.DeleteFunc(slices.Clone(groups), func(g group) bool { return g.VPC != DefaultVPC(scope).ID })
		if groups, err = named(inDefault, in.GroupNames, func(g group) string { return g.Name }, errGroupMissing); err != nil {
			return nil, err
		}
	}
	if groups, err = matching("DescribeSecurityGroups", groups, in.Filters, groupFilters(scope, names), groupTags); err != nil {
		return nil, err
	}
	p, err := page("DescribeSecurityGroups", groups, groupID, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	out := &ec2api.DescribeSecurityGroupsOutput{SecurityGroups: make([]ec2api.SecurityGroup, 0, len(p.Items)), NextToken: p.Next}
	for _, g := range p.Items {
		out.SecurityGroups = append(out.SecurityGroups, g.wire(scope))
	}
	return out, nil
}

func (g group) wire(scope aws.Scope) ec2api.SecurityGroup {
	account := scope.Account.String()
	return ec2api.SecurityGroup{
		GroupId: new(g.ID), GroupName: new(g.Name), Description: new(g.Description), VpcId: new(g.VPC), OwnerId: &account,
		SecurityGroupArn: new(groupARN(scope, g.ID).String()), Tags: tagList(g.Tags),
		IpPermissions: permissionsOf(account, g.Rules, ingress), IpPermissionsEgress: permissionsOf(account, g.Rules, egress),
	}
}
