package kernel_test

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/sustinbebustin/understudy/internal/access"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// WithPassedRoles asks step 8 for iam:PassRole on each role the input
// passes, with iam:PassedToService the service it names, beside the
// primary action, and the access record keeps the pass with that service,
// so the rendered policy grants it to that service alone
// (iam-enforcement-surfaces.md 10.2, 12.6). A call that passes no role
// asks and records no iam:PassRole (10.4).
func TestWithPassedRolesAsksAndRecordsThePass(t *testing.T) {
	a := &fakeAuthorizer{}
	runDeploy(t, func(k *kerneltest.K, deploy, _ kernel.Op[deployInput, deployOutput]) {
		kernel.Bind(k.Kernel.Binder(deploy.Descriptor().Service), deploy, deployed, registry.Full{},
			kernel.WithPassedRoles("deploy.amazonaws.com", passedRole))
		primary := kernel.Pair{Action: registry.IAMAction{Prefix: "deploy", Name: "Deploy"}, Resource: kernel.AnyResource{}}

		invokeDeploy(k, deploy, deployInput{})
		invokeDeploy(k, deploy, deployInput{Role: deployRole})
		role, err := aws.ParseARN(deployRole)
		if err != nil {
			t.Fatal(err)
		}
		asked := a.questions()
		if len(asked) != 2 {
			t.Fatalf("step 8 asked %d questions, want one for each call: %+v", len(asked), asked)
		}
		plain, passing := asked[0].Query, asked[1].Query
		if !reflect.DeepEqual(plain.Pairs, []kernel.Pair{primary}) || len(plain.Keys) != 0 {
			t.Errorf("a call without a role asked %+v, want the primary action alone and no key", plain)
		}
		wantPairs := []kernel.Pair{primary, {Action: passRole, Resource: kernel.ResourceARN{ARN: role}}}
		if !reflect.DeepEqual(passing.Pairs, wantPairs) || !slices.Equal(passing.KeysFor(passRole)["iam:PassedToService"], []string{"deploy.amazonaws.com"}) {
			t.Errorf("a call with a role asked %+v, want %+v with iam:PassedToService deploy.amazonaws.com", passing, wantPairs)
		}
		if got := passing.KeysFor(primary.Action); len(got) != 0 {
			t.Errorf("the primary action's pair carries %v, want no key: iam:PassedToService is a key of iam:PassRole alone", got)
		}
		if got, want := usedActions(k), []string{"deploy:Deploy on *", "iam:PassRole on " + deployRole}; !slices.Equal(got, want) {
			t.Errorf("recorded %v, want %v", got, want)
		}
		if u, ok := useOf(k, passRole, access.OnResource{ARN: role}); !ok || u.PassedToService != "deploy.amazonaws.com" || u.Calls != 1 {
			t.Errorf("access record of iam:PassRole = %+v (found %v), want one call passed to deploy.amazonaws.com", u, ok)
		}
	}, kerneltest.Authorizer(a))
}

// A caller refused iam:PassRole is refused the call before its handler
// runs.
func TestWithPassedRolesDenialEndsTheCall(t *testing.T) {
	a := &fakeAuthorizer{decide: denyAction(passRole, "may not pass the role")}
	runDeploy(t, func(k *kerneltest.K, deploy, _ kernel.Op[deployInput, deployOutput]) {
		ran := false
		kernel.Bind(k.Kernel.Binder(deploy.Descriptor().Service), deploy,
			func(context.Context, *kernel.Call, *deployInput) (*deployOutput, *awserr.Error) {
				ran = true
				return &deployOutput{}, nil
			}, registry.Full{}, kernel.WithPassedRoles("deploy.amazonaws.com", passedRole))
		if _, err := k.Invoke(k.Context(), deploy, &deployInput{Role: deployRole}); err == nil || ran {
			t.Errorf("a refused pass = %+v, handler ran %v; want an error before the handler", err, ran)
		}
		invokeDeploy(k, deploy, deployInput{})
		if !ran {
			t.Error("a call that passes no role was not served")
		}
	}, kerneltest.Authorizer(a))
}
