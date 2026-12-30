package ec2

import (
	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/store"
)

// Options configures the service.
type Options struct {
	// VPCs are the declared VPCs. Their ids, and their subnets', are unique
	// and are not those of a default VPC or its subnets.
	VPCs []VPC
}

// Service is the served part of Amazon EC2: one state cell per account and
// region.
type Service struct {
	opts  Options
	ids   *ids.Source
	cells *store.Partitioned[aws.Scope, State]
}

// What the coverage page says of the operations (docs/coverage.md).
const (
	noteVPCs   = "answers for the default VPC and the VPCs declared in ec2.vpcs; no call creates one and no network exists"
	noteGroup  = "a security group filters no traffic"
	noteRule   = "a rule allows or blocks nothing"
	noteAdding = noteRule + "; quotas on rules per group are not applied; a peer group of another account or over a peering connection answers 501; " + notePeer
	notePeer   = "a peer group of another VPC of the account answers InvalidGroup.NotFound, unrecorded (switch ec2.rule.other-vpc-group)"
	noteTags   = "security groups and their rules only; the tags of a VPC or subnet come from ec2.vpcs and changing them answers 501"
)

// New binds the operations Terraform's VPC, subnet and security group data
// sources and its security group resources call (ec2.md 2). Every other EC2
// operation stays unbound and answers 501.
func New(d kernel.ServiceDeps, o Options) *Service {
	s := &Service{opts: o, ids: d.IDs, cells: store.NewPartitioned(d.Kernel.Gate(), codec(), newState)}
	// partial marks an operation that answers 501 to part of its input.
	stored := func(note string) registry.StoredOnly { return registry.StoredOnly{Note: note} }
	partial := func(note string) registry.Partial { return registry.Partial{Note: "stored only; " + note} }
	b := ec2api.NewBinder(d.Binder)

	b.DescribeVpcs(s.describeVpcs, partial(noteVPCs+"; DhcpOptionsId is absent and the dhcp-options-id filter answers 501"))
	b.DescribeVpcAttribute(s.describeVpcAttribute, stored("the values AWS creates a VPC with; ModifyVpcAttribute answers 501"))
	b.DescribeSubnets(s.describeSubnets, stored("answers for the subnets of the default VPC and of the VPCs declared in ec2.vpcs; no call creates one and no network exists; AvailableIpAddressCount never falls"))
	b.DescribeAvailabilityZones(s.describeAvailabilityZones, partial("three zones, a, b and c, in every Region (switch ec2.region.zones); a zone named only by a declared subnet is not listed; the group-long-name filter answers 501"))
	b.DescribeNetworkInterfaces(s.describeNetworkInterfaces, stored("always empty: understudy models no network interface, a Lambda function's included; filters are not checked"))

	b.CreateSecurityGroup(s.createSecurityGroup, stored(noteGroup+"; quotas on groups are not applied; the name default answers InvalidParameterValue, and in another casing InvalidGroup.Duplicate, both unrecorded (switch ec2.group.reserved-name)"))
	b.DeleteSecurityGroup(s.deleteSecurityGroup, stored(noteGroup+"; never answers DependencyViolation, so a group in use is deleted"))
	b.DescribeSecurityGroups(s.describeSecurityGroups, stored(noteGroup))
	b.AuthorizeSecurityGroupIngress(s.authorizeSecurityGroupIngress, partial(noteAdding+"; SourceSecurityGroupName answers 501"))
	b.AuthorizeSecurityGroupEgress(s.authorizeSecurityGroupEgress, partial(noteAdding))
	b.RevokeSecurityGroupIngress(s.revokeSecurityGroupIngress, partial(noteRule+"; SourceSecurityGroupName answers 501"))
	b.RevokeSecurityGroupEgress(s.revokeSecurityGroupEgress, stored(noteRule))
	b.ModifySecurityGroupRules(s.modifySecurityGroupRules, stored(noteRule+"; "+notePeer))
	b.DescribeSecurityGroupRules(s.describeSecurityGroupRules, stored(noteRule))

	b.CreateTags(s.createTags, partial(noteTags))
	b.DeleteTags(s.deleteTags, partial(noteTags))
	b.DescribeTags(s.describeTags, stored("the tags of security groups, their rules, and the VPCs and subnets declared in ec2.vpcs"))
	s.declareAccess(d.Binder)
	return s
}

// Switches lists the service's fidelity switches: the zones, and the
// answers ec2.md 8 lists as unrecorded.
func (*Service) Switches() []fidelity.Entry {
	const note = "docs/research/ec2.md"
	return []fidelity.Entry{
		fidelity.Switch[string]{
			Name: "ec2.region.zones", Value: "a, b and c in every Region", Label: evidence.Inferred, Ref: note + "#32-default-objects-and-zones",
			Ops:     []string{"ec2.DescribeAvailabilityZones", "ec2.DescribeSubnets"},
			Settles: fidelity.NoScenario{Reason: "a uniform rule by choice: AWS's Regions have between two and six zones, and each account maps their letters itself"},
		}.Entry(),
		fidelity.Switch[string]{
			Name: "ec2.group.reserved-name", Value: "default: InvalidParameterValue; another casing: InvalidGroup.Duplicate", Label: evidence.Inferred, Ref: note + "#41-creating", Record: "EC2-01",
			Ops:     []string{"ec2.CreateSecurityGroup"},
			Settles: fidelity.NoScenario{Reason: "unrecorded: no recording creates a group named default"},
		}.Entry(),
		fidelity.Switch[string]{
			Name: "ec2.revoke.all-protocols-ports", Value: "ignored", Label: evidence.Inferred, Ref: note + "#42-rules", Record: "EC2-02",
			Ops:     []string{"ec2.RevokeSecurityGroupEgress", "ec2.RevokeSecurityGroupIngress"},
			Settles: fidelity.NoScenario{Reason: "unrecorded: Terraform sends ports 0 to 0 with protocol -1 and fails on an error, which shows it for a new group's egress rule only"},
		}.Entry(),
		fidelity.Switch[string]{
			Name: "ec2.rule.other-vpc-group", Value: "InvalidGroup.NotFound", Label: evidence.Inferred, Ref: note + "#42-rules", Record: "EC2-03",
			Ops:     []string{"ec2.AuthorizeSecurityGroupEgress", "ec2.AuthorizeSecurityGroupIngress", "ec2.ModifySecurityGroupRules"},
			Settles: fidelity.NoScenario{Reason: "unrecorded: no recording names a group of an unpeered VPC in a rule"},
		}.Entry(),
		fidelity.Switch[string]{
			Name: "ec2.paging.max-results-range", Value: "InvalidParameterValue outside 5 to 1000", Label: evidence.Inferred, Ref: note + "#6-filters-and-paging", Record: "EC2-04",
			Ops:     []string{"ec2.DescribeSecurityGroupRules", "ec2.DescribeSecurityGroups", "ec2.DescribeSubnets", "ec2.DescribeTags", "ec2.DescribeVpcs"},
			Settles: fidelity.NoScenario{Reason: "unrecorded: the model states the range, not what a value outside it answers"},
		}.Entry(),
	}
}
