package kernel_test

import (
	"context"
	"testing"

	"github.com/sustinbebustin/understudy/internal/access"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
)

// touchesThing1 is a handler that touches guardThing1 once it runs, after
// step 8, as a create handler touches what it created.
func touchesThing1(ctx context.Context, c *kernel.Call, in *guardInput) (*guardOutput, *awserr.Error) {
	c.Touch(guardThing1)
	return guardDone(ctx, c, in)
}

// The access record pairs each action with the resources step 8 pairs it
// with (ARCHITECTURE.md 17): a resource the handler creates and touches
// after step 8 asked, such as a key CreateKey mints, is not one the call
// was authorized on, so the record keeps the action on "*", where step 8
// asked it, under every iam.enforce mode (none: no Authorizer).
func TestTheAccessRecordPairsActionsWithStep8sResources(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    kernel.Authorizer
	}{{"no authorizer", nil}, {"authorizer", &fakeAuthorizer{}}} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGuard(guardDenial())
			runGuard(t, g, tc.a, func(k *kerneltest.K) {
				bindGuard(k, g.run, touchesThing1)
				if _, err := k.Invoke(k.Context(), g.run, &guardInput{}); err != nil {
					k.Fatalf("call = %s", err.Message)
				}
				if _, ok := useOf(k, guardRun, access.AnyResource{}); !ok {
					k.Errorf("the access record lacks %s on *, where step 8 asked it; it holds %+v", guardRun, k.Access.Usage(access.Filter{}))
				}
				if _, ok := useOf(k, guardRun, access.OnResource{ARN: guardThing1}); ok {
					k.Errorf("the access record holds %s on %s, which the handler touched after step 8", guardRun, guardThing1)
				}
			})
		})
	}
}

// Step 8 never asks an AuthorizedInHandler binding's primary action; the
// handler asks it on the resource it resolved (Authorize). The record
// keeps the action only where the handler asked, never on "*", which
// would grant it on every resource (GetRole: iam-evaluation.md 2.1).
func TestTheAccessRecordKeepsAnInHandlerPrimaryOnlyWhereTheHandlerAsked(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    kernel.Authorizer
	}{{"no authorizer", nil}, {"authorizer", &fakeAuthorizer{}}} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGuard(guardDenial())
			runGuard(t, g, tc.a, func(k *kerneltest.K) {
				bindGuard(k, g.run, authorizeRunOn(guardThing1), kernel.AuthorizedInHandler())
				if _, err := k.Invoke(k.Context(), g.run, &guardInput{}); err != nil {
					k.Fatalf("call = %s", err.Message)
				}
				if _, ok := useOf(k, guardRun, access.OnResource{ARN: guardThing1}); !ok {
					k.Errorf("the access record lacks %s on %s, where the handler asked it; it holds %+v", guardRun, guardThing1, k.Access.Usage(access.Filter{}))
				}
				if _, ok := useOf(k, guardRun, access.AnyResource{}); ok {
					k.Errorf("the access record holds %s on *, which nothing asked; it holds %+v", guardRun, k.Access.Usage(access.Filter{}))
				}
			})
		})
	}
}

// GrantedByResource marks the pairs on the resources it names and no
// other, and step 8 still asks about every one.
func TestTheAccessRecordMarksWhatTheResourceGrants(t *testing.T) {
	g := newGuard(guardDenial())
	a := &fakeAuthorizer{}
	runGuard(t, g, a, func(k *kerneltest.K) {
		bindGuard(k, g.run, guardDone,
			kernel.WithResources(func(*kernel.Call, *guardInput) []aws.ARN { return []aws.ARN{guardThing1, guardThing2} }),
			kernel.GrantedByResource(func(_ *kernel.Call, r aws.ARN) bool { return r == guardThing1 }))
		if _, err := k.Invoke(k.Context(), g.run, &guardInput{}); err != nil {
			k.Fatalf("call = %s", err.Message)
		}
		for thing, want := range map[aws.ARN]bool{guardThing1: true, guardThing2: false} {
			if u, ok := useOf(k, guardRun, access.OnResource{ARN: thing}); !ok || u.GrantedByResource != want {
				k.Errorf("access record of %s on %s = %+v (found %v), want GrantedByResource %v", guardRun, thing, u, ok, want)
			}
		}
		if got := a.questions(); len(got) != 1 || len(got[0].Query.Pairs) != 2 {
			k.Errorf("step 8 asked %+v, want one question about both things", got)
		}
	})
}

// An AuthorizedAfterResolve binding is asked at its first Write, Invoke or
// return, about what the call touched by then; the record pairs it the
// same way, with or without an Authorizer.
func TestTheAccessRecordPairsADeferredActionWithWhatItWasAskedOn(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    kernel.Authorizer
	}{{"no authorizer", nil}, {"authorizer", &fakeAuthorizer{}}} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGuard(guardDenial())
			runGuard(t, g, tc.a, func(k *kerneltest.K) {
				bindGuard(k, g.run, touchesThing1, kernel.AuthorizedAfterResolve())
				if _, err := k.Invoke(k.Context(), g.run, &guardInput{}); err != nil {
					k.Fatalf("call = %s", err.Message)
				}
				if _, ok := useOf(k, guardRun, access.OnResource{ARN: guardThing1}); !ok {
					k.Errorf("the access record lacks %s on %s, which the call touched before its deferred authorization; it holds %+v", guardRun, guardThing1, k.Access.Usage(access.Filter{}))
				}
			})
		})
	}
}
