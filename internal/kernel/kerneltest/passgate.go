package kerneltest

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/sustinbebustin/understudy/internal/kernel"
)

// PassGate is a step 8 Authorizer that records each iam:PassRole pair it
// is asked about, as "<role> to <iam:PassedToService>", and denies a
// question that holds an action in Deny.
type PassGate struct {
	// Deny lists the actions refused, such as "iam:PassRole". A test
	// changes it only while no call runs.
	Deny []string

	mu     sync.Mutex
	passed []string
}

// Authorize implements kernel.Authorizer.
func (g *PassGate) Authorize(_ context.Context, _ *kernel.Call, q kernel.AuthzQuery) kernel.Verdict {
	g.mu.Lock()
	defer g.mu.Unlock()
	var verdict kernel.Verdict = kernel.Allowed{}
	for _, p := range q.Pairs {
		action := p.Action.String()
		if r, ok := p.Resource.(kernel.ResourceARN); ok && action == "iam:PassRole" {
			g.passed = append(g.passed, r.ARN.String()+" to "+strings.Join(q.KeysFor(p.Action)["iam:PassedToService"], ","))
		}
		if slices.Contains(g.Deny, action) {
			verdict = kernel.Denied{Message: "denied " + action}
		}
	}
	return verdict
}

// Take returns the passes asked about since the last Take.
func (g *PassGate) Take() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.passed
	g.passed = nil
	return out
}
