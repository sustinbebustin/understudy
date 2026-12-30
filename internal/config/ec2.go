package config

import (
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sustinbebustin/understudy/internal/aws"
)

// The ids AWS gives VPCs and subnets: 17 hex digits, or 8 for one made
// before the longer ids (ec2.md 3.1).
var (
	vpcID    = regexp.MustCompile(`^vpc-([0-9a-f]{8}|[0-9a-f]{17})$`)
	subnetID = regexp.MustCompile(`^subnet-([0-9a-f]{8}|[0-9a-f]{17})$`)
)

// A VPC's and a subnet's IPv4 block is a /16 to a /28 (ec2.md 3.3).
const minCIDRBits, maxCIDRBits = 16, 28

// applyEC2 reads the ec2 section: the VPCs declared under ec2.vpcs, whose
// ids and those of their subnets are unique in the file.
func (d *draft) applyEC2(s *fileEC2, where string) *Error {
	if s == nil {
		return nil
	}
	// declared is where each id was declared, without the file's name.
	declared := map[string]string{}
	for i, v := range s.VPCs {
		entry := ".vpcs[" + strconv.Itoa(i) + "]"
		vpc, err := d.vpc(v, where, entry, declared)
		if err != nil {
			return err
		}
		d.cfg.EC2.VPCs = append(d.cfg.EC2.VPCs, vpc)
	}
	return nil
}

func (d *draft) vpc(v fileVPC, where, entry string, declared map[string]string) (VPC, *Error) {
	at := where + entry
	if err := declareID(v.ID, vpcID, "vpc-", at, "ec2"+entry, declared); err != nil {
		return VPC{}, err
	}
	block, err := blockOf(v.CIDR, at)
	if err != nil {
		return VPC{}, err
	}
	account, region, err := d.accountRegion(v.Account, v.Region, at)
	if err != nil {
		return VPC{}, err
	}
	if err := checkDeclaredTags(v.Tags, at); err != nil {
		return VPC{}, err
	}
	out := VPC{ID: v.ID, CIDR: block, Account: account, Region: region, Tags: v.Tags}
	for i, s := range v.Subnets {
		subnetEntry := entry + ".subnets[" + strconv.Itoa(i) + "]"
		if err := declareID(s.ID, subnetID, "subnet-", where+subnetEntry, "ec2"+subnetEntry, declared); err != nil {
			return VPC{}, err
		}
		subnet, err := out.subnet(s, where+subnetEntry)
		if err != nil {
			return VPC{}, err
		}
		out.Subnets = append(out.Subnets, subnet)
	}
	return out, nil
}

// subnet parses a subnet of v, whose earlier subnets are read already: its
// block is inside v's and overlaps none of theirs, and its zone is one of
// v's Region.
func (v VPC) subnet(s fileSubnet, at string) (Subnet, *Error) {
	block, err := blockOf(s.CIDR, at)
	if err != nil {
		return Subnet{}, err
	}
	if !v.CIDR.Contains(block.Addr()) || block.Bits() < v.CIDR.Bits() {
		return Subnet{}, &Error{Where: at + ".cidr", Reason: quote(s.CIDR) + " is not inside the VPC's " + v.CIDR.String(), Hint: "a subnet's block is part of its VPC's"}
	}
	for _, other := range v.Subnets {
		if other.CIDR.Overlaps(block) {
			return Subnet{}, &Error{Where: at + ".cidr", Reason: quote(s.CIDR) + " overlaps " + other.CIDR.String() + " of " + other.ID, Hint: "give each subnet of a VPC its own block"}
		}
	}
	region := v.Region
	if region.IsZero() {
		region = aws.DefaultRegion()
	}
	if zone, ok := strings.CutPrefix(s.AvailabilityZone, region.String()); !ok || !zoneSuffix.MatchString(zone) {
		return Subnet{}, &Error{Where: at + ".availabilityZone", Reason: quote(s.AvailabilityZone) + " is not a zone of " + region.String(), Hint: "write the Region and a letter, such as " + region.String() + "a"}
	}
	if err := checkDeclaredTags(s.Tags, at); err != nil {
		return Subnet{}, err
	}
	return Subnet{ID: s.ID, CIDR: block, Zone: s.AvailabilityZone, Tags: s.Tags}, nil
}

// zoneSuffix is what follows the Region in a zone name: a letter, after a
// location for a Local or Wavelength Zone (us-west-2-lax-1a).
var zoneSuffix = regexp.MustCompile(`^(-[a-z0-9-]+-\d+)?[a-z]$`)

// declareID refuses an id that is not of the form re, prefix and hex
// digits, or that an earlier entry declared, and records it under entry.
func declareID(id string, re *regexp.Regexp, prefix, at, entry string, declared map[string]string) *Error {
	if !re.MatchString(id) {
		return &Error{Where: at + ".id", Reason: quote(id) + " is not " + prefix + " and 8 or 17 lower-case hex digits", Hint: "write it as AWS shows it, such as " + prefix + "0a1b2c3d4e5f60718"}
	}
	if first, ok := declared[id]; ok {
		return &Error{Where: at + ".id", Reason: quote(id) + " is already declared by " + first, Hint: "give each VPC and subnet its own id"}
	}
	declared[id] = entry
	return nil
}

func blockOf(text, at string) (netip.Prefix, *Error) {
	block, err := netip.ParsePrefix(text)
	switch {
	case err != nil || !block.Addr().Is4():
		return netip.Prefix{}, &Error{Where: at + ".cidr", Reason: quote(text) + " is not an IPv4 CIDR block", Hint: "write it as 10.0.0.0/16"}
	case block.Bits() < minCIDRBits || block.Bits() > maxCIDRBits:
		return netip.Prefix{}, &Error{Where: at + ".cidr", Reason: quote(text) + " is not a /16 to /28 block, the sizes AWS takes"}
	case block != block.Masked():
		return netip.Prefix{}, &Error{Where: at + ".cidr", Reason: quote(text) + " has bits set beyond its prefix", Hint: "write it as " + block.Masked().String()}
	}
	return block, nil
}

func checkDeclaredTags(tags map[string]string, at string) *Error {
	for _, key := range slices.Sorted(maps.Keys(tags)) {
		if key == "" || strings.HasPrefix(strings.ToLower(key), "aws:") {
			return &Error{Where: at + ".tags", Reason: "has the key " + quote(key) + "; a tag key is not empty and does not start with aws:"}
		}
	}
	return nil
}
