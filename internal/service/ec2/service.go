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
	noteLookup = "answers for the default VPC and the VPCs declared in ec2.vpcs; no call creates one and no network exists; DhcpOptionsId is absent and its filter answers 501"
	noteGroup  = "a security group filters no traffic"
	noteRule   = "a rule allows or blocks nothing; quotas on rules per group are not applied; a peer group of another account or VPC answers 501"
	noteTags   = "security groups and their rules only; the tags of a VPC or subnet come from ec2.vpcs and changing them answers 501"
)

// New binds the operations Terraform's VPC, subnet and security group data
// sources and its security group resources call (ec2.md 2). Every other EC2
// operation stays unbound and answers 501.
func New(d kernel.ServiceDeps, o Options) *Service {
	s := &Service{opts: o, ids: d.IDs, cells: store.NewPartitioned(d.Kernel.Gate(), codec(), newState)}
	stored := func(note string) registry.StoredOnly { return registry.StoredOnly{Note: note} }
	b := ec2api.NewBinder(d.Binder)

	b.DescribeVpcs(s.describeVpcs, stored(noteLookup))
	b.DescribeVpcAttribute(s.describeVpcAttribute, stored("the values AWS creates a VPC with; ModifyVpcAttribute answers 501"))
	b.DescribeSubnets(s.describeSubnets, stored(noteLookup+"; AvailableIpAddressCount never falls"))
	b.DescribeAvailabilityZones(s.describeAvailabilityZones, stored("three zones, a, b and c, in every Region (switch ec2.region.zones); a zone named only by a declared subnet is not listed"))
	b.DescribeNetworkInterfaces(s.describeNetworkInterfaces, stored("always empty: understudy models no network interface, a Lambda function's included; filters are not checked"))

	b.CreateSecurityGroup(s.createSecurityGroup, stored(noteGroup+"; quotas on groups are not applied"))
	b.DeleteSecurityGroup(s.deleteSecurityGroup, stored(noteGroup+"; never answers DependencyViolation, so a group in use is deleted"))
	b.DescribeSecurityGroups(s.describeSecurityGroups, stored(noteGroup))
	b.AuthorizeSecurityGroupIngress(s.authorizeSecurityGroupIngress, stored(noteRule+", as does SourceSecurityGroupName"))
	b.AuthorizeSecurityGroupEgress(s.authorizeSecurityGroupEgress, stored(noteRule))
	b.RevokeSecurityGroupIngress(s.revokeSecurityGroupIngress, stored("a rule allows or blocks nothing; SourceSecurityGroupName answers 501"))
	b.RevokeSecurityGroupEgress(s.revokeSecurityGroupEgress, stored("a rule allows or blocks nothing"))
	b.ModifySecurityGroupRules(s.modifySecurityGroupRules, stored(noteRule))
	b.DescribeSecurityGroupRules(s.describeSecurityGroupRules, stored("a rule allows or blocks nothing"))

	b.CreateTags(s.createTags, stored(noteTags))
	b.DeleteTags(s.deleteTags, stored(noteTags))
	s.declareAccess(d.Binder)
	return s
}

// Switches lists the service's one fidelity switch.
func (*Service) Switches() []fidelity.Entry {
	return []fidelity.Entry{fidelity.Switch[string]{
		Name:    "ec2.region.zones",
		Value:   "a, b and c in every Region",
		Label:   evidence.Inferred,
		Ref:     "docs/research/ec2.md#32-default-objects-and-zones",
		Ops:     []string{"ec2.DescribeAvailabilityZones", "ec2.DescribeSubnets"},
		Settles: fidelity.NoScenario{Reason: "a uniform rule by choice: AWS's Regions have between two and six zones, and each account maps their letters itself"},
	}.Entry()}
}
