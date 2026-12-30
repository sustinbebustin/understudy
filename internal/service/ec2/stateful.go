package ec2

import (
	"fmt"
	"maps"
	"slices"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/store"
)

// The service is the snapshot and reset view of its state.
var _ kernel.Stateful = (*Service)(nil)

// stateVersion is the schema version of the service's snapshot section.
const stateVersion = 1

func resourceARN(scope aws.Scope, kind, id string) aws.ARN {
	return aws.ARN{Partition: scope.Partition.String(), Service: "ec2", Region: scope.Region.String(), Account: scope.Account.String(), Resource: kind + "/" + id}
}

func groupARN(scope aws.Scope, id string) aws.ARN { return resourceARN(scope, "security-group", id) }

func ruleARN(scope aws.Scope, id string) aws.ARN {
	return resourceARN(scope, "security-group-rule", id)
}

// Name returns "ec2".
func (*Service) Name() ref.ServiceID { return "ec2" }

// SchemaVersion returns the version of State.
func (*Service) SchemaVersion() int { return stateVersion }

// Export serializes every non-empty scope to one section.
func (s *Service) Export() ([]store.Section, error) {
	return s.cells.Export(store.ScopeKeys(), stateVersion)
}

// Import loads sections written by Export of this schema version.
func (s *Service) Import(ss []store.Section) error {
	return s.cells.Import(store.ScopeKeys(), stateVersion, ss)
}

// Reset drops the security groups of the scopes rs covers and undoes the
// changes to their default groups. VPCs and subnets are not state.
func (s *Service) Reset(rs kernel.ResetScope) {
	s.cells.Reset(func(k aws.Scope) bool { return !rs.Covers(k) })
}

// Rearm does nothing: EC2 has no timers.
func (*Service) Rearm(clock.Instant) {}

// Resources lists the declared VPCs and subnets of scope and its security
// groups: the created ones, and a default group once a call changed it. The
// default VPC and its subnets exist in every scope and are left out, as the
// predefined KMS keys nothing used are.
func (s *Service) Resources(scope aws.Scope) []kernel.Resource {
	var out []kernel.Resource
	vpcs := s.vpcs(scope)
	for i := range vpcs {
		v := &vpcs[i]
		if v.isDefault {
			continue
		}
		out = append(out, kernel.Resource{ARN: resourceARN(scope, "vpc", v.ID), Summary: v.CIDR.String() + ", declared in ec2.vpcs"})
		for _, sub := range v.Subnets {
			out = append(out, kernel.Resource{ARN: resourceARN(scope, "subnet", sub.ID), Summary: sub.CIDR.String() + " in " + sub.Zone})
		}
	}
	return append(out, store.View(s.cells, scope, func(st *State) []kernel.Resource {
		groups := make([]kernel.Resource, 0, len(st.Groups))
		for _, id := range slices.Sorted(maps.Keys(st.Groups)) {
			g := st.Groups[id]
			groups = append(groups, kernel.Resource{ARN: groupARN(scope, id), Summary: fmt.Sprintf("%s, rules: %d", g.Name, len(g.Rules))})
		}
		return groups
	})...)
}

// Scopes returns the accounts and regions Resources lists anything for.
func (s *Service) Scopes() []aws.Scope {
	var out []aws.Scope
	for _, scope := range s.cells.Keys(store.ScopeKeys()) {
		if store.View(s.cells, scope, func(st *State) bool { return !st.IsZero() }) {
			out = append(out, scope)
		}
	}
	for i := range s.opts.VPCs {
		if scope := s.opts.VPCs[i].Scope; !slices.Contains(out, scope) {
			out = append(out, scope)
		}
	}
	return out
}
