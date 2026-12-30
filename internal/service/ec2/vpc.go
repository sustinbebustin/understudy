package ec2

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/ids"
)

// VPC is a VPC that exists without being created: declared in the
// configuration (ec2.vpcs), or a scope's default VPC. No call changes it.
type VPC struct {
	Scope aws.Scope
	ID    string
	CIDR  netip.Prefix
	Tags  map[string]string
	// Subnets are in the order they were declared.
	Subnets []Subnet

	// isDefault marks the scope's default VPC; Options.VPCs cannot set it.
	isDefault bool
}

// Subnet is a subnet of a VPC, in the Availability Zone named Zone.
type Subnet struct {
	ID   string
	CIDR netip.Prefix
	Zone string
	Tags map[string]string
}

// defaultZones are the letters of the Availability Zones every Region has
// here, each with a default subnet. AWS's Regions have between two and six;
// this uniform rule is understudy's (switch ec2.region.zones, ec2.md 3.2).
const defaultZones = "abc"

// defaultSubnetBits is the prefix length of a default subnet (ec2.md 3.2).
const defaultSubnetBits = 20

// defaultVPCBlock is the CIDR block of every default VPC (ec2.md 3.2).
func defaultVPCBlock() netip.Prefix {
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 31, 0, 0}), 16)
}

// predefinedID derives the id of the object name that scope holds without
// anyone creating it (ADR 0018, amendment 2026-12-30).
func predefinedID(scope aws.Scope, prefix, name string) string {
	return ids.PredefinedEC2ID(prefix, scope.Account.String(), scope.Region.String(), name)
}

// DefaultVPC is the default VPC of scope: 172.31.0.0/16 with a /20 subnet
// in each of defaultZones, in address order (ec2.md 3.2).
func DefaultVPC(scope aws.Scope) VPC {
	v := VPC{Scope: scope, ID: predefinedID(scope, "vpc", "default"), CIDR: defaultVPCBlock(), isDefault: true}
	// A /20 spans 16 values of the third octet.
	for third := byte(0); int(third)/16 < len(defaultZones); third += 16 {
		letter := defaultZones[third/16 : third/16+1]
		v.Subnets = append(v.Subnets, Subnet{
			ID:   predefinedID(scope, "subnet", "default/"+letter),
			CIDR: netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 31, third, 0}), defaultSubnetBits),
			Zone: scope.Region.String() + letter,
		})
	}
	return v
}

// placedSubnet is a subnet with the VPC that holds it.
type placedSubnet struct {
	Subnet

	vpc VPC
}

// addresses is AvailableIpAddressCount: the block's addresses less the five
// AWS reserves in every subnet, since nothing here takes one (ec2.md 3.3).
func (s Subnet) addresses() int32 {
	return int32(1)<<(32-s.CIDR.Bits()) - 5
}

// vpcs returns the VPCs of scope: its default one, then those declared in
// it.
func (s *Service) vpcs(scope aws.Scope) []VPC {
	out := []VPC{DefaultVPC(scope)}
	for i := range s.opts.VPCs {
		if s.opts.VPCs[i].Scope == scope {
			out = append(out, s.opts.VPCs[i])
		}
	}
	return out
}

// vpc returns the VPC id of scope.
func (s *Service) vpc(scope aws.Scope, id string) (VPC, bool) {
	vpcs := s.vpcs(scope)
	i := slices.IndexFunc(vpcs, func(v VPC) bool { return v.ID == id })
	if i < 0 {
		return VPC{}, false
	}
	return vpcs[i], true
}

// subnets returns every subnet of scope.
func (s *Service) subnets(scope aws.Scope) []placedSubnet {
	var out []placedSubnet
	vpcs := s.vpcs(scope)
	for i := range vpcs {
		for _, sub := range vpcs[i].Subnets {
			out = append(out, placedSubnet{Subnet: sub, vpc: vpcs[i]})
		}
	}
	return out
}

// SubnetVPC returns the id of the VPC that holds the subnet id in scope,
// and false when scope holds no such subnet. It takes no lock, since VPCs
// never change, so a caller may hold its own.
func (s *Service) SubnetVPC(scope aws.Scope, id string) (string, bool) {
	subnets := s.subnets(scope)
	i := slices.IndexFunc(subnets, func(sub placedSubnet) bool { return sub.ID == id })
	if i < 0 {
		return "", false
	}
	return subnets[i].vpc.ID, true
}

// zoneID is the AZ ID of the zone name: the Region's short form and the
// letter's place in the alphabet, use1-az1 for us-east-1a. AWS maps letters
// to AZ IDs differently in each account, so this mapping is understudy's
// (ec2.md 3.2). The name of a Local or Wavelength Zone gives no such id.
func zoneID(region aws.Region, zone string) (string, bool) {
	letter, ok := strings.CutPrefix(zone, region.String())
	if !ok || len(letter) != 1 {
		return "", false
	}
	return shortRegion(region) + "-az" + strconv.Itoa(int(letter[0]-'a')+1), true
}

// shortRegion is the Region as AZ IDs abbreviate it: us-east-1 is use1,
// ap-southeast-2 apse2, us-gov-west-1 usgw1.
func shortRegion(region aws.Region) string {
	parts := strings.Split(region.String(), "-")
	var b strings.Builder
	for i, p := range parts {
		switch {
		case i == 0 || i == len(parts)-1:
			b.WriteString(p)
		default:
			b.WriteString(initials(p))
		}
	}
	return b.String()
}

// initials abbreviates one word of a Region name: a compound direction to
// two letters (southeast is se), any other word to its first.
func initials(word string) string {
	for _, half := range []string{"north", "south"} {
		if rest, ok := strings.CutPrefix(word, half); ok && rest != "" {
			return half[:1] + rest[:1]
		}
	}
	return word[:1]
}
