package ec2_test

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/ec2"
)

func (h *harness) vpcs(filters ...ec2api.Filter) []ec2api.Vpc {
	h.Helper()
	return must(h, ec2api.OpDescribeVpcs, &ec2api.DescribeVpcsInput{Filters: filters}).Vpcs
}

func (h *harness) subnets(filters ...ec2api.Filter) []ec2api.Subnet {
	h.Helper()
	return must(h, ec2api.OpDescribeSubnets, &ec2api.DescribeSubnetsInput{Filters: filters}).Subnets
}

func subnetIDs(subnets []ec2api.Subnet) []string {
	out := make([]string, 0, len(subnets))
	for i := range subnets {
		out = append(out, val(subnets[i].SubnetId))
	}
	return out
}

// Every account and Region holds a default VPC of 172.31.0.0/16 with a /20
// default subnet in each of its zones a, b and c, without configuration
// (ec2.md 3.2).
func TestDefaultVPC(t *testing.T) {
	run(t, nil, func(h *harness) {
		vpcs := h.vpcs(filter("is-default", "true"))
		if len(vpcs) != 1 {
			h.Fatalf("is-default true matches %d VPCs, want 1", len(vpcs))
		}
		vpc := vpcs[0]
		if val(vpc.CidrBlock) != "172.31.0.0/16" || !val(vpc.IsDefault) || val(vpc.State) != ec2api.VpcStateAvailable ||
			val(vpc.InstanceTenancy) != ec2api.TenancyDefault || val(vpc.OwnerId) != h.Scope.Account.String() {
			h.Errorf("default VPC = %+v", vpc)
		}
		if a := vpc.CidrBlockAssociationSet; len(a) != 1 || val(a[0].CidrBlock) != "172.31.0.0/16" || val(a[0].CidrBlockState.State) != ec2api.VpcCidrBlockStateCodeAssociated {
			h.Errorf("default VPC's CIDR associations = %+v", a)
		}
		zones := map[string]string{}
		for _, s := range h.subnets(filter("vpc-id", *vpc.VpcId)) {
			zones[val(s.AvailabilityZone)] = val(s.CidrBlock)
			if !val(s.DefaultForAz) || !val(s.MapPublicIpOnLaunch) || val(s.AvailableIpAddressCount) != 4091 {
				h.Errorf("default subnet = %+v", s)
			}
		}
		want := map[string]string{"us-east-1a": "172.31.0.0/20", "us-east-1b": "172.31.16.0/20", "us-east-1c": "172.31.32.0/20"}
		if !maps.Equal(zones, want) {
			h.Errorf("default subnets by zone = %v, want %v", zones, want)
		}
	})
}

// The default objects' ids are the same in every run, seeded or not, and
// differ between accounts and Regions (ADR 0018, amendment 2026-12-30).
func TestDefaultIDsAreStable(t *testing.T) {
	collect := func(seed uint64, region string) []string {
		var got []string
		run(t, nil, func(h *harness) {
			if err := h.Scope.Region.UnmarshalText([]byte(region)); err != nil {
				h.Fatal(err)
			}
			for _, v := range h.vpcs() {
				got = append(got, *v.VpcId)
			}
			got = append(got, subnetIDs(h.subnets())...)
			for _, g := range must(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{}).SecurityGroups {
				got = append(got, *g.GroupId)
			}
			for _, r := range must(h, ec2api.OpDescribeSecurityGroupRules, &ec2api.DescribeSecurityGroupRulesInput{}).SecurityGroupRules {
				got = append(got, *r.SecurityGroupRuleId)
			}
		}, kerneltest.Seed(seed))
		return got
	}
	first := collect(1, "us-east-1")
	if len(first) != 7 { // a VPC, three subnets, a group and its two rules
		t.Fatalf("a fresh account lists %v", first)
	}
	if again := collect(2, "us-east-1"); !slices.Equal(again, first) {
		t.Errorf("ids of another run = %v, want %v", again, first)
	}
	for _, id := range collect(1, "eu-west-1") {
		if slices.Contains(first, id) {
			t.Errorf("eu-west-1 shares the id %s with us-east-1", id)
		}
	}
}

// A declared VPC is found by its id and by a tag, with its CIDR, and its
// subnets with theirs and their zones; it is not the default VPC.
func TestDeclaredVPC(t *testing.T) {
	run(t, prod, func(h *harness) {
		byID := must(h, ec2api.OpDescribeVpcs, &ec2api.DescribeVpcsInput{VpcIds: []string{prodVPC}}).Vpcs
		byTag := h.vpcs(filter("tag:Name", "prod"))
		for how, vpcs := range map[string][]ec2api.Vpc{"id": byID, "tag": byTag} {
			if len(vpcs) != 1 || val(vpcs[0].VpcId) != prodVPC || val(vpcs[0].CidrBlock) != "10.0.0.0/16" || val(vpcs[0].IsDefault) ||
				!maps.Equal(tagMap(vpcs[0].Tags), map[string]string{"Name": "prod"}) {
				h.Errorf("the declared VPC by %s = %+v", how, vpcs)
			}
		}
		subnet := h.subnets(filter("subnet-id", privateA))
		if len(subnet) != 1 {
			h.Fatalf("subnet-id %s matches %d subnets", privateA, len(subnet))
		}
		s := subnet[0]
		wantARN := fmt.Sprintf("arn:aws:ec2:us-east-1:%s:subnet/%s", h.Scope.Account, privateA)
		if val(s.VpcId) != prodVPC || val(s.CidrBlock) != "10.0.1.0/24" || val(s.AvailabilityZone) != "us-east-1a" || val(s.AvailabilityZoneId) != "use1-az1" ||
			val(s.AvailableIpAddressCount) != 251 || val(s.DefaultForAz) || val(s.SubnetArn) != wantARN {
			h.Errorf("the declared subnet = %+v", s)
		}
		if got := subnetIDs(h.subnets(filter("vpc-id", prodVPC), filter("tag:Tier", "priv*"))); !slices.Equal(got, []string{privateA, privateB}) {
			h.Errorf("tag:Tier priv* in %s = %v", prodVPC, got)
		}
		if got := h.vpcs(); len(got) != 2 {
			h.Errorf("the scope holds %d VPCs, want the default and the declared one", len(got))
		}
	})
}

// A VPC declared in one Region is not in another.
func TestDeclaredVPCIsInItsRegionOnly(t *testing.T) {
	run(t, prod, func(h *harness) {
		if err := h.Scope.Region.UnmarshalText([]byte("eu-west-1")); err != nil {
			h.Fatal(err)
		}
		wantRefused(h, ec2api.OpDescribeVpcs, &ec2api.DescribeVpcsInput{VpcIds: []string{prodVPC}}, "InvalidVpcID.NotFound")
		if got := h.subnets(filter("vpc-id", prodVPC)); len(got) != 0 {
			h.Errorf("eu-west-1 lists the subnets of a us-east-1 VPC: %v", subnetIDs(got))
		}
	})
}

// Filters combine with and, their values with or; * and ? are wildcards
// and values are case-sensitive (the filter documentation of the model,
// ec2.md 6).
func TestFilters(t *testing.T) {
	run(t, prod, func(h *harness) {
		for _, c := range []struct {
			name    string
			filters []ec2api.Filter
			want    []string
		}{
			{"values are alternatives", []ec2api.Filter{filter("availability-zone", "us-east-1a", "us-east-1f"), filter("vpc-id", prodVPC)}, []string{privateA, privateB}},
			{"filters all hold", []ec2api.Filter{filter("vpc-id", prodVPC), filter("availability-zone", "us-east-1f")}, []string{privateB}},
			{"the camel-case spelling", []ec2api.Filter{filter("availabilityZone", "us-east-1f")}, []string{privateB}},
			{"a question mark", []ec2api.Filter{filter("cidr-block", "10.0.?.0/24")}, []string{privateA, privateB}},
			{"an escaped star is a star", []ec2api.Filter{filter("tag:Tier", `priv\*`)}, nil},
			{"case matters", []ec2api.Filter{filter("tag:Tier", "Private")}, nil},
			{"tag-key", []ec2api.Filter{filter("tag-key", "Name")}, []string{privateA}},
			{"default-for-az", []ec2api.Filter{filter("vpc-id", prodVPC), filter("default-for-az", "true")}, nil},
		} {
			if got := subnetIDs(h.subnets(c.filters...)); !slices.Equal(got, c.want) {
				h.Errorf("%s: %v, want %v", c.name, got, c.want)
			}
		}
		// The AWS provider names is-default this way (ec2.md 2).
		if got := h.vpcs(filter("isDefault", "true")); len(got) != 1 || !val(got[0].IsDefault) {
			h.Errorf("isDefault true = %+v, want the default VPC", got)
		}
		wantRefused(h, ec2api.OpDescribeSubnets, &ec2api.DescribeSubnetsInput{Filters: []ec2api.Filter{filter("colour", "red")}}, "InvalidParameterValue")
		// A documented filter on what understudy does not hold is not
		// answered with an empty list.
		wantRefused(h, ec2api.OpDescribeVpcs, &ec2api.DescribeVpcsInput{Filters: []ec2api.Filter{filter("dhcp-options-id", "dopt-1")}}, "NotImplemented")
	})
}

func TestUnknownIDsAreNotFound(t *testing.T) {
	run(t, nil, func(h *harness) {
		wantRefused(h, ec2api.OpDescribeVpcs, &ec2api.DescribeVpcsInput{VpcIds: []string{prodVPC}}, "InvalidVpcID.NotFound")
		wantRefused(h, ec2api.OpDescribeSubnets, &ec2api.DescribeSubnetsInput{SubnetIds: []string{privateA}}, "InvalidSubnetID.NotFound")
		wantRefused(h, ec2api.OpDescribeVpcAttribute, &ec2api.DescribeVpcAttributeInput{VpcId: prodVPC, Attribute: ec2api.VpcAttributeNameEnableDnsSupport}, "InvalidVpcID.NotFound")
	})
}

// A page of a listing resumes where it ended.
func TestSubnetPages(t *testing.T) {
	run(t, prod, func(h *harness) {
		all := subnetIDs(h.subnets())
		in := &ec2api.DescribeSubnetsInput{MaxResults: new(int32(5))}
		if len(all) != 5 {
			h.Fatalf("the scope holds %d subnets, want 5", len(all))
		}
		if out := must(h, ec2api.OpDescribeSubnets, in); out.NextToken != nil || len(out.Subnets) != 5 {
			h.Errorf("a full last page = %d subnets, token %v", len(out.Subnets), out.NextToken)
		}
		wantRefused(h, ec2api.OpDescribeSubnets, &ec2api.DescribeSubnetsInput{NextToken: new("nonsense")}, "InvalidNextToken")
	})
	more := func(h *harness) []ec2.VPC {
		vpc := ec2.VPC{Scope: h.Scope, ID: prodVPC, CIDR: netip.MustParsePrefix("10.0.0.0/16")}
		for i := range 8 {
			vpc.Subnets = append(vpc.Subnets, ec2.Subnet{ID: fmt.Sprintf("subnet-0000000%d", i), CIDR: netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, byte(i), 0}), 24), Zone: "us-east-1a"})
		}
		return []ec2.VPC{vpc}
	}
	run(t, more, func(h *harness) {
		var got []string
		in := &ec2api.DescribeSubnetsInput{MaxResults: new(int32(5))}
		for {
			out := must(h, ec2api.OpDescribeSubnets, in)
			got = append(got, subnetIDs(out.Subnets)...)
			if out.NextToken == nil {
				break
			}
			in.NextToken = out.NextToken
		}
		if want := subnetIDs(h.subnets()); len(want) != 11 || !slices.Equal(got, want) {
			h.Errorf("pages of 5 = %v, want %v", got, want)
		}
	})
}

// MaxResults is 5 to 1000 for each listing that takes one (the model's
// range, ec2.md 6); the code of the refusal is understudy's choice.
func TestMaxResultsOutOfRange(t *testing.T) {
	run(t, nil, func(h *harness) {
		for _, n := range []int32{4, 1001} {
			wantRefused(h, ec2api.OpDescribeVpcs, &ec2api.DescribeVpcsInput{MaxResults: &n}, "InvalidParameterValue")
			wantRefused(h, ec2api.OpDescribeSubnets, &ec2api.DescribeSubnetsInput{MaxResults: &n}, "InvalidParameterValue")
			wantRefused(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{MaxResults: &n}, "InvalidParameterValue")
			wantRefused(h, ec2api.OpDescribeSecurityGroupRules, &ec2api.DescribeSecurityGroupRulesInput{MaxResults: &n}, "InvalidParameterValue")
			wantRefused(h, ec2api.OpDescribeTags, &ec2api.DescribeTagsInput{MaxResults: &n}, "InvalidParameterValue")
		}
	})
}

// "If this parameter is not specified, then all items are returned" (the
// MaxResults documentation of DescribeSecurityGroupRules, ec2.md 6).
func TestAllItemsWithoutMaxResults(t *testing.T) {
	run(t, nil, func(h *harness) {
		id := h.create("app", "")
		perm := ports("tcp", 80, 80)
		for i := range 1001 {
			perm = with(perm, netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i >> 8), byte(i), 0}), 24).String())
		}
		must(h, ec2api.OpAuthorizeSecurityGroupIngress, ingress(id, perm))
		out := must(h, ec2api.OpDescribeSecurityGroupRules, &ec2api.DescribeSecurityGroupRulesInput{Filters: []ec2api.Filter{filter("group-id", id)}})
		if len(out.SecurityGroupRules) != 1002 || out.NextToken != nil {
			h.Errorf("without MaxResults %d rules are listed, token %v, want all 1002 and none", len(out.SecurityGroupRules), out.NextToken)
		}
	})
}

// The three attributes data "aws_vpc" reads: a default VPC resolves and
// assigns DNS names, another VPC only resolves them, as AWS creates each
// (ec2.md 3.3).
func TestVPCAttributes(t *testing.T) {
	run(t, prod, func(h *harness) {
		read := func(vpc string, name ec2api.VpcAttributeName) bool {
			out := must(h, ec2api.OpDescribeVpcAttribute, &ec2api.DescribeVpcAttributeInput{VpcId: vpc, Attribute: name})
			if val(out.VpcId) != vpc {
				h.Errorf("DescribeVpcAttribute of %s names %s", vpc, val(out.VpcId))
			}
			for _, a := range []*ec2api.AttributeBooleanValue{out.EnableDnsSupport, out.EnableDnsHostnames, out.EnableNetworkAddressUsageMetrics} {
				if a != nil {
					return val(a.Value)
				}
			}
			h.Fatalf("DescribeVpcAttribute(%s) of %s carries no value", name, vpc)
			return false
		}
		def := *h.vpcs(filter("is-default", "true"))[0].VpcId
		for _, c := range []struct {
			vpc  string
			name ec2api.VpcAttributeName
			want bool
		}{
			{def, ec2api.VpcAttributeNameEnableDnsSupport, true},
			{def, ec2api.VpcAttributeNameEnableDnsHostnames, true},
			{def, ec2api.VpcAttributeNameEnableNetworkAddressUsageMetrics, false},
			{prodVPC, ec2api.VpcAttributeNameEnableDnsSupport, true},
			{prodVPC, ec2api.VpcAttributeNameEnableDnsHostnames, false},
			{prodVPC, ec2api.VpcAttributeNameEnableNetworkAddressUsageMetrics, false},
		} {
			if got := read(c.vpc, c.name); got != c.want {
				h.Errorf("%s of %s = %v, want %v", c.name, c.vpc, got, c.want)
			}
		}
	})
}

// A Region has the zones the default subnets are in, whatever zones the
// real one has (ec2.md 3.2).
func TestAvailabilityZones(t *testing.T) {
	run(t, nil, func(h *harness) {
		zones := func(in ec2api.DescribeAvailabilityZonesInput) []string {
			listed := must(h, ec2api.OpDescribeAvailabilityZones, &in).AvailabilityZones
			out := make([]string, 0, len(listed))
			for _, z := range listed {
				if val(z.RegionName) != h.Scope.Region.String() || val(z.State) != ec2api.AvailabilityZoneStateAvailable || val(z.ZoneType) != "availability-zone" {
					h.Errorf("zone = %+v", z)
				}
				out = append(out, val(z.ZoneName)+" "+val(z.ZoneId))
			}
			return out
		}
		if got, want := zones(ec2api.DescribeAvailabilityZonesInput{}), []string{"us-east-1a use1-az1", "us-east-1b use1-az2", "us-east-1c use1-az3"}; !slices.Equal(got, want) {
			h.Errorf("zones = %v, want %v", got, want)
		}
		if got := zones(ec2api.DescribeAvailabilityZonesInput{Filters: []ec2api.Filter{filter("zone-name", "*b")}}); len(got) != 1 {
			h.Errorf("zone-name *b = %v", got)
		}
		if got := zones(ec2api.DescribeAvailabilityZonesInput{ZoneNames: []string{"us-east-1c"}}); len(got) != 1 {
			h.Errorf("us-east-1c = %v", got)
		}
		wantRefused(h, ec2api.OpDescribeAvailabilityZones, &ec2api.DescribeAvailabilityZonesInput{ZoneNames: []string{"us-east-1z"}}, "InvalidParameterValue")
	})
}

// understudy models no network interface, so the listing Terraform reads
// for Lambda's before it deletes a security group is empty.
func TestNoNetworkInterfaces(t *testing.T) {
	run(t, nil, func(h *harness) {
		out := must(h, ec2api.OpDescribeNetworkInterfaces, &ec2api.DescribeNetworkInterfacesInput{Filters: []ec2api.Filter{filter("group-id", "sg-1")}})
		if len(out.NetworkInterfaces) != 0 {
			h.Errorf("network interfaces = %+v", out.NetworkInterfaces)
		}
		wantRefused(h, ec2api.OpDescribeNetworkInterfaces, &ec2api.DescribeNetworkInterfacesInput{NetworkInterfaceIds: []string{"eni-1a2b3c4d"}}, "InvalidNetworkInterfaceID.NotFound")
	})
}

// SubnetVPC is what Lambda asks: the VPC of a subnet the scope holds.
func TestSubnetVPC(t *testing.T) {
	run(t, prod, func(h *harness) {
		if vpc, ok := h.svc.SubnetVPC(h.Scope, privateB); !ok || vpc != prodVPC {
			h.Errorf("SubnetVPC(%s) = %q, %v", privateB, vpc, ok)
		}
		def := h.subnets(filter("default-for-az", "true"))[0]
		if vpc, ok := h.svc.SubnetVPC(h.Scope, *def.SubnetId); !ok || vpc != *def.VpcId {
			h.Errorf("SubnetVPC of a default subnet = %q, %v", vpc, ok)
		}
		other := h.Scope
		other.Account = account(h.T, "111111111111")
		for _, c := range []struct {
			scope  aws.Scope
			subnet string
		}{{h.Scope, "subnet-made-up"}, {other, privateB}} {
			if vpc, ok := h.svc.SubnetVPC(c.scope, c.subnet); ok {
				h.Errorf("SubnetVPC(%s) of %v = %s, want none", c.subnet, c.scope, vpc)
			}
		}
	})
}

func account(t *testing.T, digits string) aws.AccountID {
	t.Helper()
	a, err := aws.ParseAccountID(digits)
	if err != nil {
		t.Fatal(err)
	}
	return a
}
