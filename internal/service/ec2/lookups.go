package ec2

import (
	"context"
	"slices"
	"strconv"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

func vpcID(v VPC) string              { return v.ID }
func vpcTags(v VPC) map[string]string { return v.Tags }

// associationID is the id of a VPC's one CIDR block association.
func (v VPC) associationID() string { return predefinedID(v.Scope, "vpc-cidr-assoc", v.ID) }

// vpcFilters holds isDefault beside the documented is-default: it is the
// name the AWS provider's data "aws_vpc" sends (ec2.md 2).
func vpcFilters() attributes[VPC] {
	isDefault := one(func(v VPC) string { return boolText(v.isDefault) })
	return attributes[VPC]{
		"cidr":                                        one(func(v VPC) string { return v.CIDR.String() }),
		"cidr-block-association.cidr-block":           one(func(v VPC) string { return v.CIDR.String() }),
		"cidr-block-association.association-id":       one(VPC.associationID),
		"cidr-block-association.state":                always[VPC](string(ec2api.VpcCidrBlockStateCodeAssociated)),
		"dhcp-options-id":                             nil,
		"ipv6-cidr-block-association.ipv6-cidr-block": none[VPC],
		"ipv6-cidr-block-association.ipv6-pool":       none[VPC],
		"ipv6-cidr-block-association.association-id":  none[VPC],
		"ipv6-cidr-block-association.state":           none[VPC],
		"is-default":                                  isDefault, "isDefault": isDefault,
		"owner-id": one(func(v VPC) string { return v.Scope.Account.String() }),
		"state":    always[VPC](string(ec2api.VpcStateAvailable)),
		"vpc-id":   one(vpcID),
	}
}

func (s *Service) describeVpcs(_ context.Context, c *kernel.Call, in *ec2api.DescribeVpcsInput) (*ec2api.DescribeVpcsOutput, *awserr.Error) {
	if err := dryRun(in.DryRun); err != nil {
		return nil, err
	}
	vpcs, err := named(s.vpcs(c.Scope()), in.VpcIds, vpcID, errVPCMissing)
	if err != nil {
		return nil, err
	}
	if vpcs, err = matching("DescribeVpcs", vpcs, in.Filters, vpcFilters(), vpcTags); err != nil {
		return nil, err
	}
	p, err := page("DescribeVpcs", vpcs, vpcID, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	out := &ec2api.DescribeVpcsOutput{Vpcs: make([]ec2api.Vpc, 0, len(p.Items)), NextToken: p.Next}
	for i := range p.Items {
		out.Vpcs = append(out.Vpcs, p.Items[i].wire())
	}
	return out, nil
}

func (v VPC) wire() ec2api.Vpc {
	return ec2api.Vpc{
		VpcId: new(v.ID), CidrBlock: new(v.CIDR.String()), IsDefault: new(v.isDefault), OwnerId: new(v.Scope.Account.String()),
		State: new(ec2api.VpcStateAvailable), InstanceTenancy: new(ec2api.TenancyDefault), Tags: tagList(v.Tags),
		CidrBlockAssociationSet: []ec2api.VpcCidrBlockAssociation{{
			AssociationId: new(v.associationID()), CidrBlock: new(v.CIDR.String()),
			CidrBlockState: &ec2api.VpcCidrBlockState{State: new(ec2api.VpcCidrBlockStateCodeAssociated)},
		}},
	}
}

// describeVpcAttribute reads one attribute of a VPC. Nothing sets one, so
// each has the value AWS creates the VPC with: DNS resolution on, DNS
// hostnames on in a default VPC only, address usage metrics off (ec2.md
// 3.3).
func (s *Service) describeVpcAttribute(_ context.Context, c *kernel.Call, in *ec2api.DescribeVpcAttributeInput) (*ec2api.DescribeVpcAttributeOutput, *awserr.Error) {
	if err := dryRun(in.DryRun); err != nil {
		return nil, err
	}
	v, ok := s.vpc(c.Scope(), in.VpcId)
	if !ok {
		return nil, errVPCMissing(in.VpcId)
	}
	out := &ec2api.DescribeVpcAttributeOutput{VpcId: new(v.ID)}
	switch in.Attribute {
	case ec2api.VpcAttributeNameEnableDnsSupport:
		out.EnableDnsSupport = &ec2api.AttributeBooleanValue{Value: new(true)}
	case ec2api.VpcAttributeNameEnableDnsHostnames:
		out.EnableDnsHostnames = &ec2api.AttributeBooleanValue{Value: new(v.isDefault)}
	case ec2api.VpcAttributeNameEnableNetworkAddressUsageMetrics:
		out.EnableNetworkAddressUsageMetrics = &ec2api.AttributeBooleanValue{Value: new(false)}
	default:
		return nil, errInvalidValue("Value (" + string(in.Attribute) + ") for parameter attribute is invalid. Unknown attribute.")
	}
	return out, nil
}

func placedID(s placedSubnet) string              { return s.ID }
func placedTags(s placedSubnet) map[string]string { return s.Tags }

func (s placedSubnet) arn() string { return resourceARN(s.vpc.Scope, "subnet", s.ID).String() }

func (s placedSubnet) zoneIDs() []string {
	if id, ok := zoneID(s.vpc.Scope.Region, s.Zone); ok {
		return []string{id}
	}
	return nil
}

func subnetFilters() attributes[placedSubnet] {
	zone := one(func(s placedSubnet) string { return s.Zone })
	block := one(func(s placedSubnet) string { return s.CIDR.String() })
	isDefault := one(func(s placedSubnet) string { return boolText(s.vpc.isDefault) })
	off := always[placedSubnet](boolText(false))
	return attributes[placedSubnet]{
		"availability-zone": zone, "availabilityZone": zone,
		"availability-zone-id": placedSubnet.zoneIDs, "availabilityZoneId": placedSubnet.zoneIDs,
		"available-ip-address-count": one(func(s placedSubnet) string { return strconv.Itoa(int(s.addresses())) }),
		"cidr-block":                 block, "cidr": block, "cidrBlock": block,
		"customer-owned-ipv4-pool": none[placedSubnet],
		"default-for-az":           isDefault, "defaultForAz": isDefault,
		"enable-dns64":                                     off,
		"enable-lni-at-device-index":                       none[placedSubnet],
		"ipv6-cidr-block-association.ipv6-cidr-block":      none[placedSubnet],
		"ipv6-cidr-block-association.association-id":       none[placedSubnet],
		"ipv6-cidr-block-association.state":                none[placedSubnet],
		"ipv6-native":                                      off,
		"map-customer-owned-ip-on-launch":                  off,
		"map-public-ip-on-launch":                          isDefault,
		"outpost-arn":                                      none[placedSubnet],
		"owner-id":                                         one(func(s placedSubnet) string { return s.vpc.Scope.Account.String() }),
		"private-dns-name-options-on-launch.hostname-type": always[placedSubnet](string(ec2api.HostnameTypeIpName)),
		"private-dns-name-options-on-launch.enable-resource-name-dns-a-record":    off,
		"private-dns-name-options-on-launch.enable-resource-name-dns-aaaa-record": off,
		"state":      always[placedSubnet](string(ec2api.SubnetStateAvailable)),
		"subnet-arn": one(placedSubnet.arn),
		"subnet-id":  one(placedID),
		"vpc-id":     one(func(s placedSubnet) string { return s.vpc.ID }),
	}
}

func (s *Service) describeSubnets(_ context.Context, c *kernel.Call, in *ec2api.DescribeSubnetsInput) (*ec2api.DescribeSubnetsOutput, *awserr.Error) {
	if err := dryRun(in.DryRun); err != nil {
		return nil, err
	}
	subnets, err := named(s.subnets(c.Scope()), in.SubnetIds, placedID, errSubnetMissing)
	if err != nil {
		return nil, err
	}
	if subnets, err = matching("DescribeSubnets", subnets, in.Filters, subnetFilters(), placedTags); err != nil {
		return nil, err
	}
	p, err := page("DescribeSubnets", subnets, placedID, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	out := &ec2api.DescribeSubnetsOutput{Subnets: make([]ec2api.Subnet, 0, len(p.Items)), NextToken: p.Next}
	for i := range p.Items {
		out.Subnets = append(out.Subnets, p.Items[i].wire())
	}
	return out, nil
}

// wire is the subnet as DescribeSubnets returns it: IPv4 only, with the
// launch settings AWS creates a subnet with; a default subnet gives its
// instances public addresses (ec2.md 3.3).
func (s placedSubnet) wire() ec2api.Subnet {
	out := ec2api.Subnet{
		SubnetId: new(s.ID), SubnetArn: new(s.arn()), VpcId: new(s.vpc.ID), OwnerId: new(s.vpc.Scope.Account.String()),
		State: new(ec2api.SubnetStateAvailable), CidrBlock: new(s.CIDR.String()), AvailableIpAddressCount: new(s.addresses()),
		AvailabilityZone: new(s.Zone), DefaultForAz: new(s.vpc.isDefault), MapPublicIpOnLaunch: new(s.vpc.isDefault),
		AssignIpv6AddressOnCreation: new(false), EnableDns64: new(false), Ipv6Native: new(false), MapCustomerOwnedIpOnLaunch: new(false),
		PrivateDnsNameOptionsOnLaunch: &ec2api.PrivateDnsNameOptionsOnLaunch{
			HostnameType: new(ec2api.HostnameTypeIpName), EnableResourceNameDnsARecord: new(false), EnableResourceNameDnsAAAARecord: new(false),
		},
		Tags: tagList(s.Tags),
	}
	if id := s.zoneIDs(); len(id) > 0 {
		out.AvailabilityZoneId = new(id[0])
	}
	return out
}

// zone is one Availability Zone of a Region.
type zone struct {
	region   aws.Region
	name, id string
}

func (z zone) group() string { return z.region.String() + "-zg-1" }

func zonesOf(region aws.Region) []zone {
	out := make([]zone, 0, len(defaultZones))
	for _, letter := range defaultZones {
		name := region.String() + string(letter)
		id, _ := zoneID(region, name)
		out = append(out, zone{region: region, name: name, id: id})
	}
	return out
}

func zoneFilters() attributes[zone] {
	region := one(func(z zone) string { return z.region.String() })
	return attributes[zone]{
		"group-long-name":  nil,
		"group-name":       one(zone.group),
		"message":          none[zone],
		"opt-in-status":    always[zone](string(ec2api.AvailabilityZoneOptInStatusOptInNotRequired)),
		"parent-zone-id":   none[zone],
		"parent-zone-name": none[zone],
		"region-name":      region,
		"state":            always[zone](string(ec2api.AvailabilityZoneStateAvailable)),
		"zone-id":          one(func(z zone) string { return z.id }),
		"zone-name":        one(func(z zone) string { return z.name }),
		"zone-type":        always[zone](zoneType),
	}
}

// zoneType is the ZoneType of a zone that is neither Local nor Wavelength.
const zoneType = "availability-zone"

func (s *Service) describeAvailabilityZones(_ context.Context, c *kernel.Call, in *ec2api.DescribeAvailabilityZonesInput) (*ec2api.DescribeAvailabilityZonesOutput, *awserr.Error) {
	if err := dryRun(in.DryRun); err != nil {
		return nil, err
	}
	zones, err := named(zonesOf(c.Scope().Region), in.ZoneNames, func(z zone) string { return z.name }, errZoneInvalid)
	if err != nil {
		return nil, err
	}
	if zones, err = named(zones, in.ZoneIds, func(z zone) string { return z.id }, errZoneInvalid); err != nil {
		return nil, err
	}
	if zones, err = matching("DescribeAvailabilityZones", zones, in.Filters, zoneFilters(), func(zone) map[string]string { return nil }); err != nil {
		return nil, err
	}
	out := &ec2api.DescribeAvailabilityZonesOutput{AvailabilityZones: make([]ec2api.AvailabilityZone, 0, len(zones))}
	for _, z := range zones {
		out.AvailabilityZones = append(out.AvailabilityZones, ec2api.AvailabilityZone{
			ZoneName: new(z.name), ZoneId: new(z.id), RegionName: new(z.region.String()), GroupName: new(z.group()), NetworkBorderGroup: new(z.region.String()),
			State: new(ec2api.AvailabilityZoneStateAvailable), OptInStatus: new(ec2api.AvailabilityZoneOptInStatusOptInNotRequired), ZoneType: new(zoneType),
		})
	}
	return out, nil
}

// describeNetworkInterfaces lists none: understudy models no network
// interface, a Lambda function's included. The filters are not read, since
// no interface exists for one to match.
func (*Service) describeNetworkInterfaces(_ context.Context, _ *kernel.Call, in *ec2api.DescribeNetworkInterfacesInput) (*ec2api.DescribeNetworkInterfacesOutput, *awserr.Error) {
	if err := dryRun(in.DryRun); err != nil {
		return nil, err
	}
	if len(in.NetworkInterfaceIds) > 0 {
		return nil, errInterfaceMissing(slices.Min(in.NetworkInterfaceIds))
	}
	return &ec2api.DescribeNetworkInterfacesOutput{}, nil
}
