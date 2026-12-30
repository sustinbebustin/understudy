package config_test

import (
	"fmt"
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

// tags writes n tags as the members of a JSON object.
func tags(n int) string {
	pairs := make([]string, n)
	for i := range pairs {
		pairs[i] = fmt.Sprintf(`"k%d": "v"`, i)
	}
	return strings.Join(pairs, ", ")
}

// A tag as long as AWS takes, counted in characters, and 50 of them are
// accepted (ec2.md 4.4).
func TestDeclaredTagsAtTheLimits(t *testing.T) {
	long := `"` + strings.Repeat("é", 127) + `": "` + strings.Repeat("é", 256) + `"`
	cfg := load(t, nil, nil, files{config.DefaultConfigFile: `{"ec2": {"vpcs": [{"id": "vpc-1a2b3c4d", "cidr": "10.0.0.0/16", "tags": {` + long + `, ` + tags(49) + `}}]}}`})
	if got := len(cfg.EC2.VPCs[0].Tags); got != 50 {
		t.Errorf("the VPC has %d tags, want 50", got)
	}
}

// A subnet's zone is named after the Region: with a letter, or as a Local
// or a Wavelength Zone (ec2.md 3.2).
func TestDeclaredZones(t *testing.T) {
	for zone, accepted := range map[string]bool{
		"us-east-1a":              true,
		"us-east-1-atl-2a":        true,
		"us-east-1-wl1-bos-wlz-1": true,
		"us-east-1-foe-wlz-1a":    true,
		"us-east-1":               false,
		"us-east-1ab":             false,
		"us-east-11":              false,
		"us-east-1-atl-2":         false, // the group of a Local Zone, not a zone
		"us-east-1-wl1":           false, // the group of a Wavelength Zone
		"us-east-1-wl1-bos-wlz-":  false,
		"us-east-1-wl1--wlz-1":    false,
		"us-west-2-wl1-las-wlz-1": false, // another Region's
		"US-EAST-1-wl1-bos-wlz-1": false,
	} {
		file := files{config.DefaultConfigFile: `{"ec2": {"vpcs": [{"id": "vpc-1a2b3c4d", "cidr": "10.0.0.0/16", "subnets": [
			{"id": "subnet-1a2b3c4d", "cidr": "10.0.1.0/24", "availabilityZone": "` + zone + `"}]}]}}`}
		if accepted {
			if got := load(t, nil, nil, file).EC2.VPCs[0].Subnets[0].Zone; got != zone {
				t.Errorf("availabilityZone %q reads as %q", zone, got)
			}
			continue
		}
		if err := loadErr(t, nil, nil, file); err.Where != "understudy.json: ec2.vpcs[0].subnets[0].availabilityZone" {
			t.Errorf("availabilityZone %q = %v, want a refusal of the zone", zone, err)
		}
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
		{"an empty tag key", `{"id": "vpc-1a2b3c4d", "cidr": "10.0.0.0/16", "tags": {"": "y"}}`, vpc + "[0].tags", "empty"},
		{"a tag key of 128 characters", `{"id": "vpc-1a2b3c4d", "cidr": "10.0.0.0/16", "tags": {"` + strings.Repeat("k", 128) + `": "y"}}`, vpc + "[0].tags", "127 characters"},
		{
			"a tag value of 257 characters, on a subnet",
			one(`{"id": "subnet-1a2b3c4d", "cidr": "10.0.1.0/24", "availabilityZone": "us-east-1a", "tags": {"k": "` + strings.Repeat("v", 257) + `"}}`),
			vpc + "[0].subnets[0].tags", "256 characters",
		},
		{"51 tags", `{"id": "vpc-1a2b3c4d", "cidr": "10.0.0.0/16", "tags": {` + tags(51) + `}}`, vpc + "[0].tags", "50 tags"},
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
