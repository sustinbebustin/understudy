package lambda

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
)

// A poll timer that found a poller registered after its step ended it, and
// before retire removed it, starts no step on it: a poller started for the
// same mapping once it is removed never runs a step beside it.
func TestRetiredPollerStartsNoStep(t *testing.T) {
	kerneltest.Run(t, func(k *kerneltest.K) {
		svc := New(k.Deps(lambdaapi.Service()), Options{})
		p := &pollers{x: &Execution{svc: svc, k: k.Kernel, running: newConcurrency()}, byID: map[string]*poller{}}
		pl := &poller{id: "arn:aws:lambda:us-east-1:000000000000:event-source-mapping:m", uuid: "m", scope: k.Scope, stop: func() {}, phase: phaseStepping}
		p.byID[pl.id] = pl
		if !p.end(pl, pollStop{}) {
			k.Fatal("a step that stopped its poller did not retire it")
		}
		p.onPoll(nil, clock.TimerKey{Kind: TimerPoll, ID: pl.id}, k.Clock.Now())
		pl.mu.Lock()
		got := pl.phase
		pl.mu.Unlock()
		if got != phaseRetired {
			k.Fatalf("a poll timer started a step on a retired poller: phase %d, want %d", got, phaseRetired)
		}
		p.retire(pl)
		if _, ok := p.byID[pl.id]; ok {
			k.Fatal("retire left the poller registered")
		}
	}, kerneltest.Services(lambdaapi.Service()))
}

// A request for a step that reaches a poller while its step runs is
// followed by another step as soon as that one ends, whatever the step
// decided: the request's timer fired and found the step running, so
// nothing else would start one. A step that found its queue empty would
// otherwise leave the message whose send asked for the step waiting for
// the next wake of its queue. Without a request the step's own decision
// stands. The poller here has no mapping, so a step that runs is seen by
// its retiring the poller.
func TestStepEndFollowsARequestMadeWhileItRan(t *testing.T) {
	for _, tc := range []struct {
		name      string
		next      func(now clock.Instant) pollNext
		requested bool
		want      phase
	}{
		{"idle after a request", func(clock.Instant) pollNext { return pollIdle{} }, true, phaseRetired},
		{"a later step after a request", func(now clock.Instant) pollNext { return pollAt{at: now.Add(time.Hour)} }, true, phaseRetired},
		{"idle", func(clock.Instant) pollNext { return pollIdle{} }, false, phaseIdle},
		{"a later step", func(now clock.Instant) pollNext { return pollAt{at: now.Add(time.Hour)} }, false, phaseIdle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kerneltest.Run(t, func(k *kerneltest.K) {
				svc := New(k.Deps(lambdaapi.Service()), Options{})
				p := &pollers{x: &Execution{svc: svc, k: k.Kernel, running: newConcurrency()}, byID: map[string]*poller{}}
				p.kind = k.Kernel.Timers().Handle(TimerPoll, p.onPoll)
				pl := &poller{id: "arn:aws:lambda:us-east-1:000000000000:event-source-mapping:m", uuid: "m", scope: k.Scope, stop: func() {}, phase: phaseStepping}
				p.byID[pl.id] = pl
				settle := func() {
					synctest.Wait()
					if _, err := k.Kernel.Settle(k.Context(), time.Minute); err != nil {
						k.Fatal(err)
					}
				}
				if tc.requested {
					p.request(pl, wokenBySource)
					// The request's timer fires into the running step.
					settle()
				}
				if p.end(pl, tc.next(k.Clock.Now())) {
					k.Fatal("a step that did not stop its poller retired it")
				}
				settle()
				pl.mu.Lock()
				got := pl.phase
				pl.mu.Unlock()
				if got != tc.want {
					k.Fatalf("after the step ended the poller is in phase %d, want %d", got, tc.want)
				}
			}, kerneltest.Services(lambdaapi.Service()))
		})
	}
}
