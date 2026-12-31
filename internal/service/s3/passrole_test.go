package s3_test

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/s3api"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/s3"
)

// passGate is a step 8 Authorizer that records each iam:PassRole pair it
// is asked about, as "<role> to <iam:PassedToService>", and denies a
// question that holds an action in deny.
type passGate struct {
	mu     sync.Mutex
	deny   []string
	passed []string
}

func (g *passGate) Authorize(_ context.Context, _ *kernel.Call, q kernel.AuthzQuery) kernel.Verdict {
	g.mu.Lock()
	defer g.mu.Unlock()
	var verdict kernel.Verdict = kernel.Allowed{}
	for _, p := range q.Pairs {
		action := p.Action.String()
		if r, ok := p.Resource.(kernel.ResourceARN); ok && action == "iam:PassRole" {
			g.passed = append(g.passed, r.ARN.String()+" to "+strings.Join(q.KeysFor(p.Action)["iam:PassedToService"], ","))
		}
		if slices.Contains(g.deny, action) {
			verdict = kernel.Denied{Message: "denied " + action}
		}
	}
	return verdict
}

// take returns the passes asked about since the last take.
func (g *passGate) take() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.passed
	g.passed = nil
	return out
}

// PutBucketReplication asks at step 8 for iam:PassRole on the replication
// role with iam:PassedToService s3.amazonaws.com, the value the Service
// Authorization Reference fixes (iam-enforcement-surfaces.md 10.2;
// PutBucketReplication, Permissions: "the user or role performing the
// action must have the iam:PassRole permission"). A caller denied it is
// refused with S3's AccessDenied at 403 and no configuration is stored;
// that S3 answers a refused pass with it is inferred (switch
// s3.passrole.denied, 12.8).
func TestPutBucketReplicationAsksPassRoleOnTheRole(t *testing.T) {
	g := &passGate{}
	kerneltest.Run(t, func(k *kerneltest.K) {
		h := &harness{K: k, svc: s3.New(k.Deps(s3api.Service()), s3.Options{}), logs: &bytes.Buffer{}}
		h.createBucket("src")
		h.enableVersioning("src")
		const role = "arn:aws:iam::000000000000:role/replicator"
		put := &s3api.PutBucketReplicationInput{Bucket: "src", ReplicationConfiguration: s3api.ReplicationConfiguration{
			Role:  role,
			Rules: []s3api.ReplicationRule{{Status: s3api.ReplicationRuleStatusEnabled, Prefix: new(""), Destination: s3api.Destination{Bucket: "arn:aws:s3:::dst"}}},
		}}
		if got := g.take(); len(got) != 0 {
			t.Errorf("calls that pass no role asked for %v, want no iam:PassRole", got)
		}

		g.mu.Lock()
		g.deny = []string{"iam:PassRole"}
		g.mu.Unlock()
		if _, err := invoke(h, s3api.OpPutBucketReplication, put); err == nil || err.ID.Status != 403 || err.ID.Shape.Name() != "AccessDenied" {
			t.Errorf("PutBucketReplication with a role the caller may not pass = %+v, want AccessDenied at 403", err)
		}
		if got, want := g.take(), []string{role + " to s3.amazonaws.com"}; !slices.Equal(got, want) {
			t.Errorf("PutBucketReplication asked for %v, want %v", got, want)
		}
		if _, err := invoke(h, s3api.OpGetBucketReplication, &s3api.GetBucketReplicationInput{Bucket: "src"}); err == nil || err.ID.Shape.Name() != "ReplicationConfigurationNotFoundError" {
			t.Errorf("GetBucketReplication after the refused put = %+v, want ReplicationConfigurationNotFoundError", err)
		}

		g.mu.Lock()
		g.deny = nil
		g.mu.Unlock()
		ok(h, who{}, s3api.OpPutBucketReplication, put)
	}, kerneltest.Services(s3api.Service()), kerneltest.Authorizer(g))
}
