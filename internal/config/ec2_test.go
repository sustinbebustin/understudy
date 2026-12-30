package config_test

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/config"
)

// ec2.vpcs declares VPCs and their subnets with the ids a configuration
// holds as literals. An entry that names no account or Region leaves both
// zero, as a lambda.hotReload entry does.
func TestDeclaredVPCs(t *testing.T) {
	cfg := load(t, nil, nil, files{config.DefaultConfigFile: `{
		"regions": ["local-1"],
		"ec2": {"vpcs": [
			{"id": "vpc-0a1b2c3d4e5f60718", "cidr": "10.0.0.0/16", "tags": {"Name": "prod"}, "subnets": [
				{"id": "subnet-0a1b2c3d4e5f60718", "cidr": "10.0.1.0/24", "availabilityZone": "us-east-1a", "tags": {"Tier": "private"}},
				{"id": "subnet-1a2b3c4d", "cidr": "10.0.2.0/24", "availabilityZone": "us-east-1f"}]},
			{"id": "vpc-1a2b3c4d", "cidr": "10.1.0.0/16", "account": "111111111111", "region": "local-1", "subnets": [
				{"id": "subnet-2a2b3c4d", "cidr": "10.1.0.0/16", "availabilityZone": "local-1a"}]}]}}`})
	want := []config.VPC{
		{
			ID: "vpc-0a1b2c3d4e5f60718", CIDR: netip.MustParsePrefix("10.0.0.0/16"), Tags: map[string]string{"Name": "prod"},
			Subnets: []config.Subnet{
				{ID: "subnet-0a1b2c3d4e5f60718", CIDR: netip.MustParsePrefix("10.0.1.0/24"), Zone: "us-east-1a", Tags: map[string]string{"Tier": "private"}},
				{ID: "subnet-1a2b3c4d", CIDR: netip.MustParsePrefix("10.0.2.0/24"), Zone: "us-east-1f"},
			},
		},
		{
			ID: "vpc-1a2b3c4d", CIDR: netip.MustParsePrefix("10.1.0.0/16"), Account: mustAccount(t, "111111111111"), Region: cfg.Regions[0],
			Subnets: []config.Subnet{{ID: "subnet-2a2b3c4d", CIDR: netip.MustParsePrefix("10.1.0.0/16"), Zone: "local-1a"}},
		},
	}
	if !reflect.DeepEqual(cfg.EC2.VPCs, want) {
		t.Errorf("ec2.vpcs = %+v\nwant %+v", cfg.EC2.VPCs, want)
	}
	if got := load(t, nil, nil, files{}).EC2.VPCs; got != nil {
		t.Errorf("unset ec2.vpcs = %+v, want none", got)
	}
}

// A refused entry is named by its place in the file, and the error says
// what form the value takes.
func TestDeclaredVPCsRefused(t *testing.T) {
	const (
		vpc    = "understudy.json: ec2.vpcs"
		subnet = `{"id": "subnet-1a2b3c4d", "cidr": "10.0.1.0/24", "availabilityZone": "us-east-1a"}`
	)
	one := func(subnets string) string {
		return `{"id": "vpc-1a2b3c4d", "cidr": "10.0.0.0/16", "subnets": [` + subnets + `]}`
	}
	for _, c := range []struct{ name, vpcs, where, says string }{
		{"a malformed VPC id", `{"id": "vpc-prod", "cidr": "10.0.0.0/16"}`, vpc + "[0].id", "vpc- and 8 or 17"},
		{"a missing VPC id", `{"cidr": "10.0.0.0/16"}`, vpc + "[0].id", "vpc- and 8 or 17"},
		{"an upper-case id", `{"id": "vpc-1A2B3C4D", "cidr": "10.0.0.0/16"}`, vpc + "[0].id", "lower-case"},
		{"a VPC id twice", one("") + `,{"id": "vpc-1a2b3c4d", "cidr": "10.1.0.0/16"}`, vpc + "[1].id", "ec2.vpcs[0]"},
		{"a malformed subnet id", one(`{"id": "1a2b3c4d", "cidr": "10.0.1.0/24", "availabilityZone": "us-east-1a"}`), vpc + "[0].subnets[0].id", "subnet- and 8 or 17"},
		{
			"a subnet id twice, in two VPCs", one(subnet) + `,{"id": "vpc-2a2b3c4d", "cidr": "10.0.0.0/16", "subnets": [` + subnet + `]}`,
			vpc + "[1].subnets[0].id", "ec2.vpcs[0].subnets[0]",
		},
		{"a CIDR that is no CIDR", `{"id": "vpc-1a2b3c4d", "cidr": "10.0.0.0"}`, vpc + "[0].cidr", "10.0.0.0/16"},
		{"an IPv6 CIDR", `{"id": "vpc-1a2b3c4d", "cidr": "fd00::/56"}`, vpc + "[0].cidr", "IPv4"},
		{"a CIDR with host bits", `{"id": "vpc-1a2b3c4d", "cidr": "10.0.3.7/16"}`, vpc + "[0].cidr", "10.0.0.0/16"},
		{"a VPC larger than /16", `{"id": "vpc-1a2b3c4d", "cidr": "10.0.0.0/8"}`, vpc + "[0].cidr", "/16 to /28"},
		{"a subnet outside its VPC", one(`{"id": "subnet-1a2b3c4d", "cidr": "10.9.1.0/24", "availabilityZone": "us-east-1a"}`), vpc + "[0].subnets[0].cidr", "10.0.0.0/16"},
		{"overlapping subnets", one(subnet + `,{"id": "subnet-2a2b3c4d", "cidr": "10.0.0.0/20", "availabilityZone": "us-east-1b"}`), vpc + "[0].subnets[1].cidr", "subnet-1a2b3c4d"},
		{"a missing zone", one(`{"id": "subnet-1a2b3c4d", "cidr": "10.0.1.0/24"}`), vpc + "[0].subnets[0].availabilityZone", "us-east-1a"},
		{"a zone of another Region", one(`{"id": "subnet-1a2b3c4d", "cidr": "10.0.1.0/24", "availabilityZone": "eu-west-1a"}`), vpc + "[0].subnets[0].availabilityZone", "us-east-1"},
		{"an account of the wrong form", `{"id": "vpc-1a2b3c4d", "cidr": "10.0.0.0/16", "account": "12"}`, vpc + "[0].account", "12-digit"},
		{"an unknown Region", `{"id": "vpc-1a2b3c4d", "cidr": "10.0.0.0/16", "region": "local-2"}`, vpc + "[0].region", "regions"},
		{"a reserved tag key", `{"id": "vpc-1a2b3c4d", "cidr": "10.0.0.0/16", "tags": {"aws:x": "y"}}`, vpc + "[0].tags", "aws:"},
		{"an unknown key", `{"id": "vpc-1a2b3c4d", "cidrBlock": "10.0.0.0/16"}`, vpc + "[0].cidrBlock", "cidr"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := loadErr(t, nil, nil, files{config.DefaultConfigFile: `{"ec2": {"vpcs": [` + c.vpcs + `]}}`})
			if err.Where != c.where || !strings.Contains(err.Error(), c.says) {
				t.Errorf("error = %v\nwant it at %q saying %q", err, c.where, c.says)
			}
		})
	}
}
