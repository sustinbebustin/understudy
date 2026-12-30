package ec2_test

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
)

func (h *harness) group(id string) ec2api.SecurityGroup {
	h.Helper()
	groups := must(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{GroupIds: []string{id}}).SecurityGroups
	if len(groups) != 1 {
		h.Fatalf("DescribeSecurityGroups(%s) lists %d groups", id, len(groups))
	}
	return groups[0]
}

func (h *harness) rules(group string) []ec2api.SecurityGroupRule {
	h.Helper()
	return must(h, ec2api.OpDescribeSecurityGroupRules, &ec2api.DescribeSecurityGroupRulesInput{Filters: []ec2api.Filter{filter("group-id", group)}}).SecurityGroupRules
}

// create makes a group in vpc, the default VPC when it is empty.
func (h *harness) create(name, vpc string) string {
	h.Helper()
	in := &ec2api.CreateSecurityGroupInput{GroupName: name, Description: "Managed by Terraform"}
	if vpc != "" {
		in.VpcId = &vpc
	}
	return *must(h, ec2api.OpCreateSecurityGroup, in).GroupId
}

func (h *harness) defaultVPC() string {
	h.Helper()
	return *h.vpcs(filter("is-default", "true"))[0].VpcId
}

// ruleText is a rule in one line, for comparing.
func ruleText(r *ec2api.SecurityGroupRule) string {
	direction := "ingress"
	if val(r.IsEgress) {
		direction = "egress"
	}
	peer := val(r.CidrIpv4) + val(r.CidrIpv6) + val(r.PrefixListId)
	if r.ReferencedGroupInfo != nil {
		peer += val(r.ReferencedGroupInfo.GroupId)
	}
	return fmt.Sprintf("%s %s %d-%d %s %q", direction, val(r.IpProtocol), val(r.FromPort), val(r.ToPort), peer, val(r.Description))
}

func (h *harness) wantRules(group string, want ...string) {
	h.Helper()
	rules := h.rules(group)
	got := make([]string, 0, len(rules))
	for i := range rules {
		got = append(got, ruleText(&rules[i]))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		h.Errorf("rules of %s = %v\nwant %v", group, got, want)
	}
}

const allowAllOut = `egress -1 -1--1 0.0.0.0/0 ""`

// A new group lands in the default VPC when it names none and starts with
// one rule: all traffic out to 0.0.0.0/0 (the CreateSecurityGroup
// documentation, ec2.md 4.1). Terraform revokes that rule at once and
// fails if it is missing.
func TestCreateSecurityGroup(t *testing.T) {
	run(t, prod, func(h *harness) {
		out := must(h, ec2api.OpCreateSecurityGroup, &ec2api.CreateSecurityGroupInput{
			GroupName: "app", Description: "the app",
			TagSpecifications: []ec2api.TagSpecification{{ResourceType: new(ec2api.ResourceTypeSecurityGroup), Tags: []ec2api.Tag{{Key: new("Name"), Value: new("app")}}}},
		})
		id := *out.GroupId
		if !regexp.MustCompile(`^sg-[0-9a-f]{17}$`).MatchString(id) || !maps.Equal(tagMap(out.Tags), map[string]string{"Name": "app"}) {
			h.Errorf("CreateSecurityGroup = %+v", out)
		}
		g := h.group(id)
		wantARN := fmt.Sprintf("arn:aws:ec2:us-east-1:%s:security-group/%s", h.Scope.Account, id)
		if val(g.VpcId) != h.defaultVPC() || val(g.GroupName) != "app" || val(g.Description) != "the app" || val(g.SecurityGroupArn) != wantARN ||
			val(g.OwnerId) != h.Scope.Account.String() || !maps.Equal(tagMap(g.Tags), map[string]string{"Name": "app"}) || len(g.IpPermissions) != 0 {
			h.Errorf("the group = %+v", g)
		}
		if p := g.IpPermissionsEgress; len(p) != 1 || val(p[0].IpProtocol) != "-1" || p[0].FromPort != nil || p[0].ToPort != nil ||
			len(p[0].IpRanges) != 1 || val(p[0].IpRanges[0].CidrIp) != "0.0.0.0/0" {
			h.Errorf("the group's egress = %+v", p)
		}
		h.wantRules(id, allowAllOut)

		if got := val(h.group(h.create("app", prodVPC)).VpcId); got != prodVPC {
			h.Errorf("a group of %s is in %s", prodVPC, got)
		}
	})
}

func TestCreateSecurityGroupRefusals(t *testing.T) {
	run(t, prod, func(h *harness) {
		h.create("app", "")
		for _, c := range []struct {
			name string
			in   ec2api.CreateSecurityGroupInput
			code string
		}{
			{"a name twice in a VPC", ec2api.CreateSecurityGroupInput{GroupName: "app", Description: "d"}, "InvalidGroup.Duplicate"},
			{"a name twice in another case", ec2api.CreateSecurityGroupInput{GroupName: "APP", Description: "d"}, "InvalidGroup.Duplicate"},
			// Understudy's choice, unrecorded (ec2.md 8, EC2-01).
			{"the default group's name", ec2api.CreateSecurityGroupInput{GroupName: "default", Description: "d"}, "InvalidParameterValue"},
			{"the default group's name in another case", ec2api.CreateSecurityGroupInput{GroupName: "Default", Description: "d"}, "InvalidGroup.Duplicate"},
			{"a name like an id", ec2api.CreateSecurityGroupInput{GroupName: "sg-app", Description: "d"}, "InvalidParameterValue"},
			{"a name of 256 characters", ec2api.CreateSecurityGroupInput{GroupName: strings.Repeat("a", 256), Description: "d"}, "InvalidParameterValue"},
			{"a description outside the character set", ec2api.CreateSecurityGroupInput{GroupName: "b", Description: "it's"}, "InvalidParameterValue"},
			{"an unknown VPC", ec2api.CreateSecurityGroupInput{GroupName: "b", Description: "d", VpcId: new("vpc-1a2b3c4d")}, "InvalidVpcID.NotFound"},
			{"tags of another resource type", ec2api.CreateSecurityGroupInput{GroupName: "b", Description: "d", TagSpecifications: []ec2api.TagSpecification{
				{ResourceType: new(ec2api.ResourceTypeVpc), Tags: []ec2api.Tag{{Key: new("a"), Value: new("b")}}},
			}}, "InvalidParameterValue"},
		} {
			if got, message := refused(h, ec2api.OpCreateSecurityGroup, &c.in); got != c.code {
				h.Errorf("%s = %s: %s, want %s", c.name, got, message, c.code)
			}
		}
		if groups := must(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{}).SecurityGroups; len(groups) != 3 {
			h.Errorf("after the refusals the scope holds %d groups, want app and two default ones", len(groups))
		}
	})
}

// Every VPC, declared ones included, has a default group that lets its
// members reach each other and everything out; it cannot be deleted
// (ec2.md 3.2, 4.3).
func TestDefaultSecurityGroups(t *testing.T) {
	run(t, prod, func(h *harness) {
		for _, vpc := range []string{h.defaultVPC(), prodVPC} {
			groups := must(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{Filters: []ec2api.Filter{filter("vpc-id", vpc), filter("group-name", "default")}}).SecurityGroups
			if len(groups) != 1 {
				h.Fatalf("%s has %d default groups", vpc, len(groups))
			}
			id := *groups[0].GroupId
			h.wantRules(id, allowAllOut, fmt.Sprintf(`ingress -1 -1--1 %s ""`, id))
			wantRefused(h, ec2api.OpDeleteSecurityGroup, &ec2api.DeleteSecurityGroupInput{GroupId: &id}, "CannotDelete")

			// It takes rules and tags as any group does, and keeps its id.
			must(h, ec2api.OpAuthorizeSecurityGroupIngress, &ec2api.AuthorizeSecurityGroupIngressInput{GroupId: &id, IpProtocol: new("tcp"), FromPort: new(int32(22)), ToPort: new(int32(22)), CidrIp: new("10.0.0.0/8")})
			must(h, ec2api.OpCreateTags, &ec2api.CreateTagsInput{Resources: []string{id}, Tags: []ec2api.Tag{{Key: new("Name"), Value: new("d")}}})
			h.wantRules(id, allowAllOut, fmt.Sprintf(`ingress -1 -1--1 %s ""`, id), `ingress tcp 22-22 10.0.0.0/8 ""`)
			if g := h.group(id); tagMap(g.Tags)["Name"] != "d" {
				h.Errorf("the tagged default group = %+v", g)
			}
			wantRefused(h, ec2api.OpDeleteSecurityGroup, &ec2api.DeleteSecurityGroupInput{GroupId: &id}, "CannotDelete")
		}
	})
}

func TestDeleteSecurityGroup(t *testing.T) {
	run(t, nil, func(h *harness) {
		id, other := h.create("app", ""), h.create("other", "")
		// Another group's rule names the group: AWS would refuse with
		// DependencyViolation, understudy deletes it (ec2.md 4.3).
		must(h, ec2api.OpAuthorizeSecurityGroupIngress, &ec2api.AuthorizeSecurityGroupIngressInput{GroupId: &other, IpPermissions: []ec2api.IpPermission{
			{IpProtocol: new("-1"), UserIdGroupPairs: []ec2api.UserIdGroupPair{{GroupId: &id}}},
		}})
		if out := must(h, ec2api.OpDeleteSecurityGroup, &ec2api.DeleteSecurityGroupInput{GroupId: &id}); val(out.GroupId) != id || !val(out.Return) {
			h.Errorf("DeleteSecurityGroup = %+v", out)
		}
		// Terraform waits for this code after a delete.
		wantRefused(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{GroupIds: []string{id}}, "InvalidGroup.NotFound")
		wantRefused(h, ec2api.OpDeleteSecurityGroup, &ec2api.DeleteSecurityGroupInput{GroupId: &id}, "InvalidGroup.NotFound")
		wantRefused(h, ec2api.OpDeleteSecurityGroup, &ec2api.DeleteSecurityGroupInput{}, "MissingParameter")
		// By name, in the default VPC.
		must(h, ec2api.OpDeleteSecurityGroup, &ec2api.DeleteSecurityGroupInput{GroupName: new("other")})
		wantRefused(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{GroupIds: []string{other}}, "InvalidGroup.NotFound")
	})
}

func TestDescribeSecurityGroups(t *testing.T) {
	run(t, prod, func(h *harness) {
		web := h.create("web", prodVPC)
		db := h.create("db", prodVPC)
		must(h, ec2api.OpCreateTags, &ec2api.CreateTagsInput{Resources: []string{db}, Tags: []ec2api.Tag{{Key: new("city"), Value: new("Zürich")}}})
		must(h, ec2api.OpAuthorizeSecurityGroupIngress, &ec2api.AuthorizeSecurityGroupIngressInput{GroupId: &db, IpPermissions: []ec2api.IpPermission{
			{IpProtocol: new("tcp"), FromPort: new(int32(5432)), ToPort: new(int32(5432)), UserIdGroupPairs: []ec2api.UserIdGroupPair{{GroupId: &web}}, IpRanges: []ec2api.IpRange{{CidrIp: new("10.0.0.0/16")}}},
		}})
		for _, c := range []struct {
			name    string
			filters []ec2api.Filter
			want    []string
		}{
			{"name and VPC, as data aws_security_group asks", []ec2api.Filter{filter("group-name", "web"), filter("vpc-id", prodVPC)}, []string{web}},
			{"a rule's port", []ec2api.Filter{filter("ip-permission.from-port", "5432")}, []string{db}},
			{"a rule's group", []ec2api.Filter{filter("ip-permission.group-id", web)}, []string{db}},
			{"a rule's group by name", []ec2api.Filter{filter("ip-permission.group-name", "web")}, []string{db}},
			{"a rule's block", []ec2api.Filter{filter("ip-permission.cidr", "10.0.0.0/16")}, []string{db}},
			{"a question mark is a character, not a byte", []ec2api.Filter{filter("tag:city", "Z?rich")}, []string{db}},
		} {
			groups := must(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{Filters: c.filters}).SecurityGroups
			got := make([]string, 0, len(groups))
			for _, g := range groups {
				got = append(got, *g.GroupId)
			}
			if !slices.Equal(got, c.want) {
				h.Errorf("%s = %v, want %v", c.name, got, c.want)
			}
		}
		// The two peers of one port range are one permission.
		if p := h.group(db).IpPermissions; len(p) != 1 || len(p[0].IpRanges) != 1 || len(p[0].UserIdGroupPairs) != 1 ||
			val(p[0].UserIdGroupPairs[0].GroupId) != web || val(p[0].UserIdGroupPairs[0].UserId) != h.Scope.Account.String() || val(p[0].FromPort) != 5432 {
			h.Errorf("ingress of db = %+v", p)
		}
		// GroupNames looks in the default VPC only.
		wantRefused(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{GroupNames: []string{"web"}}, "InvalidGroup.NotFound")
		wantRefused(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{GroupIds: []string{"web"}}, "InvalidGroupId.Malformed")
	})
}

// Tags are added and removed on groups and rules (the CreateTags and
// DeleteTags documentation, ec2.md 4.4).
func TestTags(t *testing.T) {
	run(t, prod, func(h *harness) {
		id := h.create("app", "")
		rule := *h.rules(id)[0].SecurityGroupRuleId
		tag := func(pairs ...string) []ec2api.Tag {
			var out []ec2api.Tag
			for pair := range slices.Chunk(pairs, 2) {
				out = append(out, ec2api.Tag{Key: &pair[0], Value: &pair[1]})
			}
			return out
		}
		both := []string{id, rule}
		want := func(what string, tags map[string]string) {
			h.Helper()
			if got := tagMap(h.group(id).Tags); !maps.Equal(got, tags) {
				h.Errorf("%s: the group's tags = %v, want %v", what, got, tags)
			}
			if got := tagMap(h.rules(id)[0].Tags); !maps.Equal(got, tags) {
				h.Errorf("%s: the rule's tags = %v, want %v", what, got, tags)
			}
		}
		must(h, ec2api.OpCreateTags, &ec2api.CreateTagsInput{Resources: both, Tags: tag("a", "1", "b", "2", "c", "")})
		must(h, ec2api.OpCreateTags, &ec2api.CreateTagsInput{Resources: both, Tags: tag("a", "3")})
		want("after CreateTags", map[string]string{"a": "3", "b": "2", "c": ""})
		must(h, ec2api.OpDeleteTags, &ec2api.DeleteTagsInput{Resources: both, Tags: tag("a", "other", "b", "2")})
		want("a value that differs keeps its tag", map[string]string{"a": "3", "c": ""})
		must(h, ec2api.OpDeleteTags, &ec2api.DeleteTagsInput{Resources: both, Tags: []ec2api.Tag{{Key: new("a")}}})
		want("a key without a value", map[string]string{"c": ""})
		must(h, ec2api.OpDeleteTags, &ec2api.DeleteTagsInput{Resources: both})
		want("no tags named", map[string]string{})

		create := func(resource string, tags []ec2api.Tag) *ec2api.CreateTagsInput {
			return &ec2api.CreateTagsInput{Resources: []string{id, resource}, Tags: tags}
		}
		wantRefused(h, ec2api.OpCreateTags, create("sg-1a2b3c4d", tag("a", "1")), "InvalidGroup.NotFound")
		wantRefused(h, ec2api.OpCreateTags, create("sgr-1a2b3c4d", tag("a", "1")), "InvalidSecurityGroupRuleId.NotFound")
		wantRefused(h, ec2api.OpCreateTags, create("i-1a2b3c4d", tag("a", "1")), "InvalidID")
		wantRefused(h, ec2api.OpCreateTags, create(rule, tag("aws:a", "1")), "InvalidParameterValue")
		wantRefused(h, ec2api.OpCreateTags, create(rule, tag(strings.Repeat("k", 129), "1")), "InvalidParameterValue")
		// The configuration owns a declared VPC's tags.
		wantRefused(h, ec2api.OpCreateTags, create(prodVPC, tag("a", "1")), "NotImplemented")
		wantRefused(h, ec2api.OpDeleteTags, &ec2api.DeleteTagsInput{Resources: []string{privateA}}, "NotImplemented")
		many := make([]ec2api.Tag, 0, 51)
		for i := range 51 {
			many = append(many, tag(fmt.Sprintf("k%d", i), "")...)
		}
		wantRefused(h, ec2api.OpCreateTags, create(rule, many), "TagLimitExceeded")
		want("after the refusals", map[string]string{})
	})
}

// DescribeTags lists one item per tag of every resource that has any, as
// the AWS provider asks for a group after it sets a tag to an empty value
// (ec2.md 2, 4.4).
func TestDescribeTags(t *testing.T) {
	run(t, prod, func(h *harness) {
		id := h.create("app", "")
		rule := *h.rules(id)[0].SecurityGroupRuleId
		must(h, ec2api.OpCreateTags, &ec2api.CreateTagsInput{Resources: []string{id, rule}, Tags: []ec2api.Tag{
			{Key: new("Name"), Value: new("app")}, {Key: new("note"), Value: new("")},
		}})
		for _, c := range []struct {
			name    string
			filters []ec2api.Filter
			want    []string
		}{
			{"one resource", []ec2api.Filter{filter("resource-id", id)}, []string{"security-group " + id + " Name=app", "security-group " + id + " note="}},
			{"one tag of a resource", []ec2api.Filter{filter("resource-id", rule), filter("key", "note")}, []string{"security-group-rule " + rule + " note="}},
			{"a resource type", []ec2api.Filter{filter("resource-type", "vpc", "subnet"), filter("key", "Name")}, []string{"subnet " + privateA + " Name=a", "vpc " + prodVPC + " Name=prod"}},
			{"a value", []ec2api.Filter{filter("value", "priv*")}, []string{"subnet " + privateA + " Tier=private", "subnet " + privateB + " Tier=private"}},
			{"a key and value", []ec2api.Filter{filter("tag:Name", "prod")}, []string{"vpc " + prodVPC + " Name=prod"}},
			{"a resource that does not exist", []ec2api.Filter{filter("resource-id", "sg-1a2b3c4d")}, nil},
		} {
			tags := must(h, ec2api.OpDescribeTags, &ec2api.DescribeTagsInput{Filters: c.filters}).Tags
			got := make([]string, 0, len(tags))
			for _, d := range tags {
				if d.Value == nil {
					h.Errorf("%s: the tag %s has no value, want an empty one", c.name, val(d.Key))
				}
				got = append(got, fmt.Sprintf("%s %s %s=%s", val(d.ResourceType), val(d.ResourceId), val(d.Key), val(d.Value)))
			}
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				h.Errorf("%s = %q, want %q", c.name, got, c.want)
			}
		}

		// The scope holds 8 tags: 4 above and 4 declared.
		first := must(h, ec2api.OpDescribeTags, &ec2api.DescribeTagsInput{MaxResults: new(int32(5))})
		rest := must(h, ec2api.OpDescribeTags, &ec2api.DescribeTagsInput{MaxResults: new(int32(5)), NextToken: first.NextToken})
		if len(first.Tags) != 5 || len(rest.Tags) != 3 || rest.NextToken != nil {
			h.Errorf("pages of 5 = %d and %d tags, token %v, want 5, 3 and none", len(first.Tags), len(rest.Tags), rest.NextToken)
		}
		wantRefused(h, ec2api.OpDescribeTags, &ec2api.DescribeTagsInput{Filters: []ec2api.Filter{filter("vpc-id", prodVPC)}}, "InvalidParameterValue")
		wantRefused(h, ec2api.OpDescribeTags, &ec2api.DescribeTagsInput{DryRun: new(true)}, "DryRunOperation")
	})
}

// DryRun changes nothing and answers DryRunOperation.
func TestDryRun(t *testing.T) {
	run(t, nil, func(h *harness) {
		wantRefused(h, ec2api.OpCreateSecurityGroup, &ec2api.CreateSecurityGroupInput{GroupName: "app", Description: "d", DryRun: new(true)}, "DryRunOperation")
		if groups := must(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{}).SecurityGroups; len(groups) != 1 {
			h.Errorf("a dry run left %d groups", len(groups))
		}
		id := h.create("app", "")
		wantRefused(h, ec2api.OpDeleteSecurityGroup, &ec2api.DeleteSecurityGroupInput{GroupId: &id, DryRun: new(true)}, "DryRunOperation")
		h.group(id)
	})
}
