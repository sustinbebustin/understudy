package ec2_test

import (
	"fmt"
	"regexp"
	"slices"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
)

func ports(protocol string, from, to int32) ec2api.IpPermission {
	return ec2api.IpPermission{IpProtocol: &protocol, FromPort: &from, ToPort: &to}
}

func with(p ec2api.IpPermission, blocks ...string) ec2api.IpPermission {
	for _, b := range blocks {
		p.IpRanges = append(p.IpRanges, ec2api.IpRange{CidrIp: &b})
	}
	return p
}

func ingress(group string, perms ...ec2api.IpPermission) *ec2api.AuthorizeSecurityGroupIngressInput {
	return &ec2api.AuthorizeSecurityGroupIngressInput{GroupId: &group, IpPermissions: perms}
}

// A permission becomes one rule per peer, each with its own id, in the
// form AWS stores: protocol numbers by name, CIDR blocks without host
// bits, no ports for a protocol that has none (ec2.md 4.2).
func TestAuthorize(t *testing.T) {
	run(t, nil, func(h *harness) {
		id := h.create("app", "")
		all := ec2api.IpPermission{
			IpProtocol: new("-1"), FromPort: new(int32(80)), ToPort: new(int32(80)),
			Ipv6Ranges: []ec2api.Ipv6Range{{CidrIpv6: new("2001:DB8::1/32"), Description: new("v6")}}, PrefixListIds: []ec2api.PrefixListId{{PrefixListId: new("pl-1a2b3c4d")}},
			UserIdGroupPairs: []ec2api.UserIdGroupPair{{GroupId: &id, Description: new("self")}},
		}
		out := must(h, ec2api.OpAuthorizeSecurityGroupIngress, &ec2api.AuthorizeSecurityGroupIngressInput{
			GroupId: &id, IpPermissions: []ec2api.IpPermission{with(ports("6", 443, 443), "100.68.0.18/18", "10.0.0.0/8"), all, with(ports("icmp", 8, -1), "0.0.0.0/0"), with(ec2api.IpPermission{IpProtocol: new("50")}, "10.0.0.0/8")},
			TagSpecifications: []ec2api.TagSpecification{{ResourceType: new(ec2api.ResourceTypeSecurityGroupRule), Tags: []ec2api.Tag{{Key: new("t"), Value: new("v")}}}},
		})
		want := []string{
			`ingress tcp 443-443 100.68.0.0/18 ""`, `ingress tcp 443-443 10.0.0.0/8 ""`,
			`ingress -1 -1--1 2001:db8::/32 "v6"`, `ingress -1 -1--1 pl-1a2b3c4d ""`, fmt.Sprintf(`ingress -1 -1--1 %s "self"`, id),
			`ingress icmp 8--1 0.0.0.0/0 ""`, `ingress 50 -1--1 10.0.0.0/8 ""`,
		}
		got := make([]string, 0, len(want))
		seen := map[string]bool{}
		for i := range out.SecurityGroupRules {
			r := &out.SecurityGroupRules[i]
			got = append(got, ruleText(r))
			seen[*r.SecurityGroupRuleId] = regexp.MustCompile(`^sgr-[0-9a-f]{17}$`).MatchString(*r.SecurityGroupRuleId)
			if val(r.GroupId) != id || val(r.GroupOwnerId) != h.Scope.Account.String() || tagMap(r.Tags)["t"] != "v" ||
				val(r.SecurityGroupRuleArn) != fmt.Sprintf("arn:aws:ec2:us-east-1:%s:security-group-rule/%s", h.Scope.Account, *r.SecurityGroupRuleId) {
				h.Errorf("rule = %+v", r)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !val(out.Return) || !slices.Equal(got, want) || len(seen) != len(want) {
			h.Errorf("AuthorizeSecurityGroupIngress = %v\nwant %v with ids of their own", got, want)
		}
		for ruleID, wellFormed := range seen {
			if !wellFormed {
				h.Errorf("rule id %s", ruleID)
			}
		}
		h.wantRules(id, append([]string{allowAllOut}, want...)...)

		// The ports of tcp are given, and those of -1 are not.
		for _, p := range h.group(id).IpPermissions {
			if hasPorts := p.FromPort != nil && p.ToPort != nil; hasPorts != (val(p.IpProtocol) == "tcp" || val(p.IpProtocol) == "icmp") {
				h.Errorf("permission = %+v", p)
			}
		}
	})
}

// The single-rule parameters of ingress are one permission.
func TestAuthorizeFlatParameters(t *testing.T) {
	run(t, nil, func(h *harness) {
		h.create("app", "")
		must(h, ec2api.OpAuthorizeSecurityGroupIngress, &ec2api.AuthorizeSecurityGroupIngressInput{GroupName: new("app"), IpProtocol: new("tcp"), FromPort: new(int32(80)), ToPort: new(int32(81)), CidrIp: new("10.0.0.0/8")})
		id := *must(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{GroupNames: []string{"app"}}).SecurityGroups[0].GroupId
		h.wantRules(id, allowAllOut, `ingress tcp 80-81 10.0.0.0/8 ""`)
	})
}

func TestAuthorizeRefusals(t *testing.T) {
	run(t, prod, func(h *harness) {
		id, elsewhere := h.create("app", ""), h.create("elsewhere", prodVPC)
		web := with(ports("tcp", 80, 80), "0.0.0.0/0")
		must(h, ec2api.OpAuthorizeSecurityGroupIngress, ingress(id, web))
		peer := func(p ec2api.UserIdGroupPair) ec2api.IpPermission {
			return ec2api.IpPermission{IpProtocol: new("-1"), UserIdGroupPairs: []ec2api.UserIdGroupPair{p}}
		}
		described := with(ports("tcp", 80, 80), "0.0.0.0/0")
		described.IpRanges[0].Description = new("the same rule, described")
		for _, c := range []struct {
			name string
			in   *ec2api.AuthorizeSecurityGroupIngressInput
			code string
		}{
			{"a rule the group has", ingress(id, with(ports("tcp", 443, 443), "0.0.0.0/0"), web), "InvalidPermission.Duplicate"},
			{"a description does not make it another rule", ingress(id, described), "InvalidPermission.Duplicate"},
			{"a rule twice in the call", ingress(id, with(ports("tcp", 443, 443), "10.0.0.0/8", "10.0.0.1/8")), "InvalidParameterValue"},
			{"an unknown group", ingress("sg-1a2b3c4d", web), "InvalidGroup.NotFound"},
			{"no group", &ec2api.AuthorizeSecurityGroupIngressInput{IpPermissions: []ec2api.IpPermission{web}}, "MissingParameter"},
			{"no permission", ingress(id), "MissingParameter"},
			{"no protocol", ingress(id, with(ec2api.IpPermission{}, "10.0.0.0/8")), "MissingParameter"},
			{"no peer", ingress(id, ports("tcp", 80, 80)), "MissingParameter"},
			{"an unknown protocol", ingress(id, with(ports("tpc", 80, 80), "10.0.0.0/8")), "InvalidParameterValue"},
			{"tcp without ports", ingress(id, with(ec2api.IpPermission{IpProtocol: new("tcp")}, "10.0.0.0/8")), "InvalidParameterValue"},
			{"a port range backwards", ingress(id, with(ports("tcp", 81, 80), "10.0.0.0/8")), "InvalidParameterValue"},
			{"a port past 65535", ingress(id, with(ports("udp", 1, 65536), "10.0.0.0/8")), "InvalidParameterValue"},
			{"a malformed block", ingress(id, with(ports("tcp", 80, 80), "10.0.0.0")), "InvalidParameterValue"},
			{"an IPv6 block among the IPv4 ones", ingress(id, with(ports("tcp", 80, 80), "::/0")), "InvalidParameterValue"},
			{"an unknown peer group", ingress(id, peer(ec2api.UserIdGroupPair{GroupId: new("sg-1a2b3c4d")})), "InvalidGroup.NotFound"},
			{"a peer group of another VPC", ingress(id, peer(ec2api.UserIdGroupPair{GroupId: &elsewhere})), "InvalidGroup.NotFound"},
			{"a peer group of another account", ingress(id, peer(ec2api.UserIdGroupPair{GroupId: new("sg-1a2b3c4d"), UserId: new("111111111111")})), "NotImplemented"},
			{"a group by name in the single-rule form", &ec2api.AuthorizeSecurityGroupIngressInput{GroupId: &id, SourceSecurityGroupName: new("app")}, "NotImplemented"},
			{"both forms", &ec2api.AuthorizeSecurityGroupIngressInput{GroupId: &id, CidrIp: new("10.0.0.0/8"), IpPermissions: []ec2api.IpPermission{web}}, "InvalidParameterCombination"},
		} {
			if got, message := refused(h, ec2api.OpAuthorizeSecurityGroupIngress, c.in); got != c.code {
				h.Errorf("%s = %s: %s, want %s", c.name, got, message, c.code)
			}
		}
		// The egress call does not take the single-rule form.
		wantRefused(h, ec2api.OpAuthorizeSecurityGroupEgress, &ec2api.AuthorizeSecurityGroupEgressInput{GroupId: id, CidrIp: new("10.0.0.0/8"), IpProtocol: new("-1")}, "InvalidParameterValue")
		h.wantRules(id, allowAllOut, `ingress tcp 80-80 0.0.0.0/0 ""`)
	})
}

// The two revokes Terraform makes after it creates a group: the IPv4
// default rule, which must be there, then the IPv6 one, which a group of a
// VPC without IPv6 does not have (ec2.md 2).
func TestRevokeTheDefaultEgressRule(t *testing.T) {
	v4 := with(ec2api.IpPermission{IpProtocol: new("-1")}, "0.0.0.0/0")
	v6 := ec2api.IpPermission{IpProtocol: new("-1"), Ipv6Ranges: []ec2api.Ipv6Range{{CidrIpv6: new("::/0")}}}
	revoke := func(group string, p ec2api.IpPermission) *ec2api.RevokeSecurityGroupEgressInput {
		return &ec2api.RevokeSecurityGroupEgressInput{GroupId: group, IpPermissions: []ec2api.IpPermission{p}}
	}
	run(t, prod, func(h *harness) {
		// In a VPC that is not the default one a rule the group lacks is an
		// error, and nothing is revoked.
		id := h.create("app", prodVPC)
		wantRefused(h, ec2api.OpRevokeSecurityGroupEgress, &ec2api.RevokeSecurityGroupEgressInput{GroupId: id, IpPermissions: []ec2api.IpPermission{v4, v6}}, "InvalidPermission.NotFound")
		h.wantRules(id, allowAllOut)
		out := must(h, ec2api.OpRevokeSecurityGroupEgress, revoke(id, v4))
		if r := out.RevokedSecurityGroupRules; !val(out.Return) || len(r) != 1 || val(r[0].CidrIpv4) != "0.0.0.0/0" || val(r[0].GroupId) != id || !val(r[0].IsEgress) {
			h.Errorf("RevokeSecurityGroupEgress = %+v", out)
		}
		h.wantRules(id)
		wantRefused(h, ec2api.OpRevokeSecurityGroupEgress, revoke(id, v6), "InvalidPermission.NotFound")

		// In the default VPC it is reported in the answer instead.
		id = h.create("app", "")
		both := must(h, ec2api.OpRevokeSecurityGroupEgress, &ec2api.RevokeSecurityGroupEgressInput{GroupId: id, IpPermissions: []ec2api.IpPermission{v4, v6}})
		if len(both.RevokedSecurityGroupRules) != 1 || len(both.UnknownIpPermissions) != 1 || val(both.UnknownIpPermissions[0].Ipv6Ranges[0].CidrIpv6) != "::/0" {
			h.Errorf("RevokeSecurityGroupEgress in the default VPC = %+v", both)
		}
		h.wantRules(id)
	})
}

func TestRevokeIngress(t *testing.T) {
	run(t, nil, func(h *harness) {
		id := h.create("app", "")
		perm := with(ports("tcp", 80, 80), "10.0.0.0/8", "10.1.0.0/16", "192.168.0.0/16")
		perm.IpRanges[0].Description = new("a description need not be given to revoke")
		rules := must(h, ec2api.OpAuthorizeSecurityGroupIngress, ingress(id, perm)).SecurityGroupRules
		must(h, ec2api.OpRevokeSecurityGroupIngress, &ec2api.RevokeSecurityGroupIngressInput{GroupId: &id, IpPermissions: []ec2api.IpPermission{with(ports("6", 80, 80), "10.0.0.0/8")}})
		h.wantRules(id, allowAllOut, `ingress tcp 80-80 10.1.0.0/16 ""`, `ingress tcp 80-80 192.168.0.0/16 ""`)

		byID := func(ids ...string) *ec2api.RevokeSecurityGroupIngressInput {
			return &ec2api.RevokeSecurityGroupIngressInput{GroupId: &id, SecurityGroupRuleIds: ids}
		}
		second, third := *rules[1].SecurityGroupRuleId, *rules[2].SecurityGroupRuleId
		wantRefused(h, ec2api.OpRevokeSecurityGroupIngress, byID(second, "sgr-1a2b3c4d"), "InvalidSecurityGroupRuleId.NotFound")
		// An egress rule is not an ingress one.
		for _, r := range h.rules(id) {
			if val(r.IsEgress) {
				wantRefused(h, ec2api.OpRevokeSecurityGroupIngress, byID(*r.SecurityGroupRuleId), "InvalidSecurityGroupRuleId.NotFound")
			}
		}
		must(h, ec2api.OpRevokeSecurityGroupIngress, byID(second, third))
		h.wantRules(id, allowAllOut)
		must(h, ec2api.OpAuthorizeSecurityGroupIngress, ingress(id, with(ports("tcp", 80, 80), "10.0.0.0/8")))
		must(h, ec2api.OpRevokeSecurityGroupIngress, &ec2api.RevokeSecurityGroupIngressInput{GroupId: &id, IpProtocol: new("tcp"), FromPort: new(int32(80)), ToPort: new(int32(80)), CidrIp: new("10.0.0.0/8")})
		h.wantRules(id, allowAllOut)
	})
}

// A rule is modified in place: it keeps its id, direction and tags.
func TestModifySecurityGroupRules(t *testing.T) {
	run(t, nil, func(h *harness) {
		id := h.create("app", "")
		rules := must(h, ec2api.OpAuthorizeSecurityGroupIngress, ingress(id, with(ports("tcp", 80, 80), "10.0.0.0/8", "10.1.0.0/16"))).SecurityGroupRules
		rule := *rules[0].SecurityGroupRuleId
		must(h, ec2api.OpCreateTags, &ec2api.CreateTagsInput{Resources: []string{rule}, Tags: []ec2api.Tag{{Key: new("t"), Value: new("v")}}})
		modify := func(rule string, r *ec2api.SecurityGroupRuleRequest) *ec2api.ModifySecurityGroupRulesInput {
			return &ec2api.ModifySecurityGroupRulesInput{GroupId: id, SecurityGroupRules: []ec2api.SecurityGroupRuleUpdate{{SecurityGroupRuleId: rule, SecurityGroupRule: r}}}
		}
		to := func(cidr string, port int32) *ec2api.SecurityGroupRuleRequest {
			return &ec2api.SecurityGroupRuleRequest{IpProtocol: new("tcp"), FromPort: &port, ToPort: &port, CidrIpv4: &cidr, Description: new("moved")}
		}
		must(h, ec2api.OpModifySecurityGroupRules, modify(rule, to("10.2.0.0/16", 8080)))
		h.wantRules(id, allowAllOut, `ingress tcp 8080-8080 10.2.0.0/16 "moved"`, `ingress tcp 80-80 10.1.0.0/16 ""`)
		got := must(h, ec2api.OpDescribeSecurityGroupRules, &ec2api.DescribeSecurityGroupRulesInput{SecurityGroupRuleIds: []string{rule}}).SecurityGroupRules
		if len(got) != 1 || val(got[0].CidrIpv4) != "10.2.0.0/16" || tagMap(got[0].Tags)["t"] != "v" {
			h.Errorf("the modified rule = %+v", got)
		}
		// The same values again are no duplicate of the rule itself.
		must(h, ec2api.OpModifySecurityGroupRules, modify(rule, to("10.2.0.0/16", 8080)))

		wantRefused(h, ec2api.OpModifySecurityGroupRules, modify(rule, to("10.1.0.0/16", 80)), "InvalidPermission.Duplicate")
		wantRefused(h, ec2api.OpModifySecurityGroupRules, modify("sgr-1a2b3c4d", to("10.3.0.0/16", 80)), "InvalidSecurityGroupRuleId.NotFound")
		wantRefused(h, ec2api.OpModifySecurityGroupRules, modify(rule, nil), "MissingParameter")
		two := to("10.3.0.0/16", 80)
		two.CidrIpv6 = new("::/0")
		wantRefused(h, ec2api.OpModifySecurityGroupRules, modify(rule, two), "InvalidParameterCombination")
		h.wantRules(id, allowAllOut, `ingress tcp 8080-8080 10.2.0.0/16 "moved"`, `ingress tcp 80-80 10.1.0.0/16 ""`)
	})
}

func TestDescribeSecurityGroupRulesByID(t *testing.T) {
	run(t, nil, func(h *harness) {
		wantRefused(h, ec2api.OpDescribeSecurityGroupRules, &ec2api.DescribeSecurityGroupRulesInput{SecurityGroupRuleIds: []string{"sgr-1a2b3c4d"}}, "InvalidSecurityGroupRuleId.NotFound")
		// Terraform lists a group's rules by the group-id filter, which an
		// unknown group matches with nothing.
		if got := h.rules("sg-1a2b3c4d"); len(got) != 0 {
			h.Errorf("rules of an unknown group = %+v", got)
		}
	})
}
