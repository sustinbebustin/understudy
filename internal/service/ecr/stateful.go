package ecr

import (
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

// Name returns "ecr".
func (*Service) Name() ref.ServiceID { return "ecr" }

// SchemaVersion returns the version of State.
func (*Service) SchemaVersion() int { return stateVersion }

// Export serializes every non-empty registry to one section.
func (s *Service) Export() ([]store.Section, error) {
	return s.cells.Export(store.ScopeKeys(), stateVersion)
}

// Import loads sections written by Export of this schema version.
func (s *Service) Import(ss []store.Section) error {
	return s.cells.Import(store.ScopeKeys(), stateVersion, ss)
}

// Reset drops the registries rs covers.
func (s *Service) Reset(rs kernel.ResetScope) {
	s.cells.Reset(func(k aws.Scope) bool { return !rs.Covers(k) })
}

// Rearm has nothing to arm: ECR runs no timer, lifecycle rules included.
func (*Service) Rearm(clock.Instant) {}

// Resources lists the repositories of scope in name order.
func (s *Service) Resources(scope aws.Scope) []kernel.Resource {
	return store.View(s.cells, scope, func(st *State) []kernel.Resource {
		out := make([]kernel.Resource, 0, len(st.Repositories))
		for _, name := range slices.Sorted(maps.Keys(st.Repositories)) {
			out = append(out, kernel.Resource{
				ARN:     repositoryRef{registry: scope, name: name}.arn(),
				Summary: "image tags " + string(st.Repositories[name].TagMutability.Setting),
			})
		}
		return out
	})
}

// Scopes returns the accounts and regions that hold a state cell.
func (s *Service) Scopes() []aws.Scope { return s.cells.Keys(store.ScopeKeys()) }
