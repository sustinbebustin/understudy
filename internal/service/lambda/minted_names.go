package lambda

import (
	"slices"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/service/lambda/furl"
	"github.com/sustinbebustin/understudy/internal/store"
)

// MintedNames is a service that mints host names under localhost for the
// endpoints it creates, as the API Gateway services do for their APIs.
// Inside a function container such a name resolves to the container's own
// loopback, so the Execution gives every environment a host entry for each
// one (ADR 0011, amendment 2026-12-29). Services do not import each other;
// the server binds the implementations (ExecutionOptions.Names).
type MintedNames interface {
	// MintedNames returns the names of the endpoints that exist now in
	// scope, in any order. It is called before each invocation leases its
	// environment, with no Lambda cell held.
	MintedNames(scope aws.Scope) []string
}

// mintedNames are the names minted in scope, sorted: its function URLs'
// and those of the services the server bound. Each service's cell is read
// on its own, one after the other (ADR 0005).
func (x *Execution) mintedNames(scope aws.Scope) []string {
	names := store.View(x.svc.cells, scope, func(st *State) []string { return st.urlHosts(scope) })
	for _, n := range x.names {
		names = append(names, n.MintedNames(scope)...)
	}
	slices.Sort(names)
	return names
}

// urlHosts are the hosts of scope's function URLs, in no order.
func (st *State) urlHosts(scope aws.Scope) []string {
	var hosts []string
	for name := range st.Functions {
		for _, u := range st.Functions[name].URLs {
			hosts = append(hosts, furl.Host(u.ID, scope.Region.String()))
		}
	}
	return hosts
}
