package events_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/events"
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

const otherRole = "arn:aws:iam::000000000000:role/other"

// PutRule and PutTargets ask at step 8 for iam:PassRole on each role they
// pass, with iam:PassedToService events.amazonaws.com, the value the
// Service Authorization Reference fixes for both (iam-enforcement-surfaces.md
// 8.4, 10.2); a call that passes no role asks for none (10.4).
func TestPutRuleAndPutTargetsAskPassRoleOnThePassedRole(t *testing.T) {
	g := &passGate{}
	kerneltest.Run(t, func(k *kerneltest.K) {
		events.New(k.Deps(eventbridgeapi.Service()), events.Options{})
		ctx := k.Context()
		put := func(name string, role *string) {
			t.Helper()
			if _, err := k.Invoke(ctx, eventbridgeapi.OpPutRule, &eventbridgeapi.PutRuleInput{Name: name, ScheduleExpression: new("rate(1 hour)"), RoleArn: role}); err != nil {
				t.Fatalf("PutRule = %s", err.Message)
			}
		}
		targets := func(ts ...eventbridgeapi.Target) {
			t.Helper()
			if _, err := k.Invoke(ctx, eventbridgeapi.OpPutTargets, &eventbridgeapi.PutTargetsInput{Rule: "plain", Targets: ts}); err != nil {
				t.Fatalf("PutTargets = %s", err.Message)
			}
		}
		const queue = "arn:aws:sqs:us-east-1:000000000000:q"

		put("plain", nil)
		targets(eventbridgeapi.Target{Id: "plain", Arn: queue})
		if got := g.take(); len(got) != 0 {
			t.Errorf("calls that pass no role asked for %v, want no iam:PassRole", got)
		}

		put("roled", new(invokerRole))
		if got, want := g.take(), []string{invokerRole + " to events.amazonaws.com"}; !slices.Equal(got, want) {
			t.Errorf("PutRule with a RoleArn asked for %v, want %v", got, want)
		}

		// PutRule checks no RoleArn's form, so an IAM ARN that names no
		// role is asked as the pass of that ARN, and a value that is no
		// IAM ARN passes nothing. What AWS answers either is unrecorded
		// (iam-enforcement-surfaces.md 10.4, IAM-ENF-45).
		const user = "arn:aws:iam::000000000000:user/bob"
		put("user", new(user))
		if got, want := g.take(), []string{user + " to events.amazonaws.com"}; !slices.Equal(got, want) {
			t.Errorf("PutRule with a user's ARN as RoleArn asked for %v, want %v", got, want)
		}
		put("queue", new(queue))
		if got := g.take(); len(got) != 0 {
			t.Errorf("PutRule with a queue's ARN as RoleArn asked for %v, want no iam:PassRole", got)
		}

		targets(
			eventbridgeapi.Target{Id: "a", Arn: queue, RoleArn: new(invokerRole)},
			eventbridgeapi.Target{Id: "b", Arn: queue},
			eventbridgeapi.Target{Id: "c", Arn: queue, RoleArn: new(otherRole)},
		)
		want := []string{invokerRole + " to events.amazonaws.com", otherRole + " to events.amazonaws.com"}
		if got := g.take(); !slices.Equal(got, want) {
			t.Errorf("PutTargets with two roles asked for %v, want %v", got, want)
		}
	}, kerneltest.Services(eventbridgeapi.Service()), kerneltest.Authorizer(g))
}

// A caller denied iam:PassRole is refused the whole call with
// EventBridge's denial identity, AccessDeniedException at 400 (switch
// events.denial.status), and nothing is stored: neither the rule nor any
// target of the call, the ones without a role included. That the refusal
// is the whole call's, not a failed entry's, is inferred (switch
// events.passrole.denied; iam-enforcement-surfaces.md 12.8).
func TestPassRoleDenialStoresNoRuleAndNoTarget(t *testing.T) {
	g := &passGate{}
	kerneltest.Run(t, func(k *kerneltest.K) {
		events.New(k.Deps(eventbridgeapi.Service()), events.Options{})
		ctx := k.Context()
		if _, err := k.Invoke(ctx, eventbridgeapi.OpPutRule, &eventbridgeapi.PutRuleInput{Name: "plain", ScheduleExpression: new("rate(1 hour)")}); err != nil {
			t.Fatalf("PutRule = %s", err.Message)
		}
		g.mu.Lock()
		g.deny = []string{"iam:PassRole"}
		g.mu.Unlock()
		wantDenied := func(what string, err *awserr.Error) {
			t.Helper()
			if err == nil || err.ID.Status != 400 || err.ID.Shape.Name() != "AccessDeniedException" {
				t.Errorf("%s with a role the caller may not pass = %+v, want AccessDeniedException at 400", what, err)
			}
		}

		_, err := k.Invoke(ctx, eventbridgeapi.OpPutRule, &eventbridgeapi.PutRuleInput{Name: "roled", ScheduleExpression: new("rate(1 hour)"), RoleArn: new(invokerRole)})
		wantDenied("PutRule", err)
		if _, err := k.Invoke(ctx, eventbridgeapi.OpDescribeRule, &eventbridgeapi.DescribeRuleInput{Name: "roled"}); err == nil || err.ID.Shape.Name() != "ResourceNotFoundException" {
			t.Errorf("DescribeRule after the refused PutRule = %+v, want ResourceNotFoundException", err)
		}

		const queue = "arn:aws:sqs:us-east-1:000000000000:q"
		_, err = k.Invoke(ctx, eventbridgeapi.OpPutTargets, &eventbridgeapi.PutTargetsInput{Rule: "plain", Targets: []eventbridgeapi.Target{
			{Id: "plain", Arn: queue}, {Id: "roled", Arn: queue, RoleArn: new(invokerRole)},
		}})
		wantDenied("PutTargets", err)
		listed, err := k.Invoke(ctx, eventbridgeapi.OpListTargetsByRule, &eventbridgeapi.ListTargetsByRuleInput{Rule: "plain"})
		if err != nil || len(listed.Targets) != 0 {
			t.Errorf("ListTargetsByRule after the refused PutTargets = %+v, %+v, want no target", listed, err)
		}
	}, kerneltest.Services(eventbridgeapi.Service()), kerneltest.Authorizer(g))
}
