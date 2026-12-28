package kernel_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
)

// pendingNow is what Settle finds pending at this instant, without waiting:
// it asks with a context already ended.
func pendingNow(t *testing.T, k *kerneltest.K) string {
	t.Helper()
	ended, end := context.WithCancel(t.Context())
	end()
	pending, err := k.Kernel.Settle(ended, time.Second)
	if (err == nil) != (len(pending) == 0) {
		t.Fatalf("Settle = %v, %v; an error goes with pending work and only with it", pending, err)
	}
	return pending.String()
}

// subscribed subscribes to key and runs react at each wake on a goroutine
// that ends with the test.
func subscribed(t *testing.T, k *kerneltest.K, react func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	sub := k.Kernel.Subscribe(ctx, "k")
	var wg sync.WaitGroup
	wg.Go(func() { sub.Run(react) })
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
}

// TestSubscriptionWakeIsPendingUntilItsReactionReturns: a wake of a
// Subscription counts as wake-pending from the moment Wake returns, before
// the subscriber's goroutine has run, until its reaction has returned
// (ARCHITECTURE.md 16). The wake here comes straight from the Waiters, as a
// timer handler's or a Rearm's does, with no write around it.
func TestSubscriptionWakeIsPendingUntilItsReactionReturns(t *testing.T) {
	run(t, func(k *kerneltest.K) {
		t := k.T
		entered, release := make(chan struct{}), make(chan struct{})
		subscribed(t, k, func() {
			entered <- struct{}{}
			<-release
		})
		synctest.Wait()
		if got := pendingNow(t, k); got != "" {
			t.Fatalf("pending with an idle subscription = %q, want nothing", got)
		}
		k.Kernel.Waiters().Wake("k")
		if got := pendingNow(t, k); got != "wake-pending=1" {
			t.Fatalf("pending right after Wake returned = %q, want wake-pending=1", got)
		}
		<-entered
		if got := pendingNow(t, k); got != "wake-pending=1" {
			t.Fatalf("pending while the reaction runs = %q, want wake-pending=1", got)
		}
		close(release)
		if pending, err := k.Kernel.Settle(t.Context(), time.Second); err != nil || len(pending) != 0 {
			t.Fatalf("Settle once the reaction returned = %v, %v; want settled", pending, err)
		}
	})
}

// TestSettleFollowsAWriteThroughASubscription: Settle alone, right after a
// write that wakes a subscribed key, waits for the tracked work the
// subscriber's reaction leads to: the wake is an effect of the write, the
// reaction arms a due timer, and the timer's handler starts the work. This
// is the chain from a SendMessage to an event source mapping's invocation.
func TestSettleFollowsAWriteThroughASubscription(t *testing.T) {
	run(t, func(k *kerneltest.K) {
		t := k.T
		var ran atomic.Bool
		kind := k.Kernel.Timers().Handle(kindLater, func(*kernel.Call, clock.TimerKey, clock.Instant) {
			k.Kernel.Go(kernel.InvocationRunning, func(context.Context) { ran.Store(true) })
		})
		subscribed(t, k, func() {
			k.Kernel.Timers().Scheduler().Arm(kind.Key("poll"), k.Clock.Now())
		})
		p := cells(k)
		c := k.Call(sqsapi.OpSendMessage.Descriptor())
		if _, err := kernel.Write(c, p, k.Scope, func(s *int, _ clock.Instant, tx *kernel.Tx) (struct{}, *awserr.Error) {
			*s++
			tx.Wake("k")
			return struct{}{}, nil
		}); err != nil {
			t.Fatal(err.AsError())
		}
		if pending, err := k.Kernel.Settle(t.Context(), time.Second); err != nil || len(pending) != 0 {
			t.Fatalf("Settle = %v, %v; want settled", pending, err)
		}
		if !ran.Load() {
			t.Error("Settle answered before the work the wake led to had run")
		}
	})
}

// TestSubscriptionWakesBeforeAReactionAreOne: wakes that arrive before a
// reaction starts count once and get one reaction, which sees the state
// after all of them; a wake during a reaction gets another.
func TestSubscriptionWakesBeforeAReactionAreOne(t *testing.T) {
	run(t, func(k *kerneltest.K) {
		t := k.T
		var reactions atomic.Int32
		entered, release := make(chan struct{}), make(chan struct{})
		subscribed(t, k, func() {
			reactions.Add(1)
			entered <- struct{}{}
			<-release
		})
		for range 3 {
			k.Kernel.Waiters().Wake("k")
		}
		if got := pendingNow(t, k); got != "wake-pending=1" {
			t.Fatalf("pending after three wakes = %q, want wake-pending=1", got)
		}
		<-entered
		k.Kernel.Waiters().Wake("k")
		if got := pendingNow(t, k); got != "wake-pending=2" {
			t.Fatalf("pending after a wake during the reaction = %q, want wake-pending=2", got)
		}
		release <- struct{}{}
		<-entered
		close(release)
		if pending, err := k.Kernel.Settle(t.Context(), time.Second); err != nil || len(pending) != 0 {
			t.Fatalf("Settle = %v, %v; want settled", pending, err)
		}
		if got := reactions.Load(); got != 2 {
			t.Errorf("reactions = %d, want 2: one for the three wakes, one for the wake during it", got)
		}
	})
}

// TestSubscriptionEndReleasesAnUntakenWake: a wake nobody reacted to stops
// counting when the subscription's context ends, and a wake after that is
// not counted, so a stopped subscriber never holds a settle.
func TestSubscriptionEndReleasesAnUntakenWake(t *testing.T) {
	run(t, func(k *kerneltest.K) {
		t := k.T
		ctx, cancel := context.WithCancel(t.Context())
		k.Kernel.Subscribe(ctx, "k")
		k.Kernel.Waiters().Wake("k")
		if got := pendingNow(t, k); got != "wake-pending=1" {
			t.Fatalf("pending after a wake = %q, want wake-pending=1", got)
		}
		cancel()
		synctest.Wait()
		if got := pendingNow(t, k); got != "" {
			t.Fatalf("pending after the subscription ended = %q, want nothing", got)
		}
		k.Kernel.Waiters().Wake("k")
		if got := pendingNow(t, k); got != "" {
			t.Fatalf("pending after a wake of an ended subscription = %q, want nothing", got)
		}
	})
}

// TestSubscriptionsUnderConcurrentWakesLoseAndLeakNothing: wakers on many
// goroutines wake one key while half of its subscribers end. Once the
// wakers are done Settle answers, so no count leaked from a wake that raced
// a subscription's end, and every subscriber still standing has started a
// reaction after the last wake, so no wake was folded into a reaction that
// had already read the state.
func TestSubscriptionsUnderConcurrentWakesLoseAndLeakNothing(t *testing.T) {
	run(t, func(k *kerneltest.K) {
		t := k.T
		const subscribers, wakers, wakesEach = 8, 8, 200
		var issued atomic.Int64
		seen := make([]atomic.Int64, subscribers)
		cancels := make([]context.CancelFunc, subscribers)
		var running sync.WaitGroup
		for i := range subscribers {
			ctx, cancel := context.WithCancel(t.Context())
			cancels[i] = cancel
			sub := k.Kernel.Subscribe(ctx, "k")
			running.Go(func() { sub.Run(func() { seen[i].Store(issued.Load()) }) })
		}
		var waking sync.WaitGroup
		for w := range wakers {
			waking.Go(func() {
				for n := range wakesEach {
					if w == 0 && n == wakesEach/2 {
						for _, cancel := range cancels[:subscribers/2] {
							cancel()
						}
					}
					issued.Add(1)
					k.Kernel.Waiters().Wake("k")
				}
			})
		}
		waking.Wait()
		if pending, err := k.Kernel.Settle(t.Context(), time.Minute); err != nil || len(pending) != 0 {
			t.Fatalf("Settle after the wakers finished = %v, %v; want settled", pending, err)
		}
		for i := subscribers / 2; i < subscribers; i++ {
			if got, want := seen[i].Load(), issued.Load(); got != want {
				t.Errorf("subscriber %d last reacted after %d wakes of %d; a wake was lost", i, got, want)
			}
		}
		for _, cancel := range cancels {
			cancel()
		}
		running.Wait()
		synctest.Wait()
		if got := pendingNow(t, k); got != "" {
			t.Errorf("pending once every subscription ended = %q, want nothing", got)
		}
	})
}

// TestSubscriptionParkedWaitIsNeverPending: a wake of a Waiters.Wait, a
// client long poll, counts for nothing, woken or not: its reaction is its
// own caller's request (ARCHITECTURE.md 16, parked waiters never count).
func TestSubscriptionParkedWaitIsNeverPending(t *testing.T) {
	run(t, func(k *kerneltest.K) {
		t := k.T
		woke := k.Kernel.Waiters().Wait(t.Context(), "k")
		if got := pendingNow(t, k); got != "" {
			t.Fatalf("pending with a parked wait = %q, want nothing", got)
		}
		k.Kernel.Waiters().Wake("k")
		if got := pendingNow(t, k); got != "" {
			t.Fatalf("pending after waking a parked wait = %q, want nothing", got)
		}
		<-woke
	})
}
