package store_test

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/sustinbebustin/understudy/internal/store"
)

func TestWaitersCancelledWaitsLeaveNoRegistrations(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var w store.Waiters
		const key = store.WaitKey("queue")
		for range 1000 {
			ctx, cancel := context.WithCancel(t.Context())
			woke := w.Wait(ctx, key)
			cancel()
			synctest.Wait()
			select {
			case <-woke:
				t.Fatal("a cancelled wait was woken without a Wake")
			default:
			}
		}
		if n := w.Len(key); n != 0 {
			t.Fatalf("Len = %d after 1,000 cancelled waits, want 0", n)
		}
	})
}

func TestWaitersWakeClosesEveryRegistrationForTheKey(t *testing.T) {
	t.Parallel()
	var w store.Waiters
	a1 := w.Wait(t.Context(), "a")
	a2 := w.Wait(t.Context(), "a")
	b := w.Wait(t.Context(), "b")
	w.Wake("a")
	<-a1
	<-a2
	select {
	case <-b:
		t.Fatal("Wake(a) woke a waiter on b")
	default:
	}
	if w.Len("a") != 0 || w.Len("b") != 1 {
		t.Fatalf("Len(a) = %d, Len(b) = %d; want 0 and 1", w.Len("a"), w.Len("b"))
	}
}

func TestWaitersWakeWithoutWaitersIsANoOp(t *testing.T) {
	t.Parallel()
	var w store.Waiters
	w.Wake("nobody")
	if w.Len("nobody") != 0 {
		t.Fatalf("Len = %d, want 0", w.Len("nobody"))
	}
	woke := w.Wait(t.Context(), "nobody")
	select {
	case <-woke:
		t.Fatal("an earlier Wake woke a later Wait")
	default:
	}
}

// A subscriber is told of every wake of its key, and has been by the time
// Wake returns; it is not a registration, and a wake of it still wakes the
// key's waiters.
func TestWaitersSubscribeIsToldOfEveryWakeBeforeItReturns(t *testing.T) {
	t.Parallel()
	var w store.Waiters
	var a, b int
	w.Subscribe(t.Context(), "a", func() { a++ })
	w.Subscribe(t.Context(), "b", func() { b++ })
	if n := w.Len("a"); n != 0 {
		t.Fatalf("Len = %d with one subscriber, want 0: a subscriber is not a registration", n)
	}
	waiting := w.Wait(t.Context(), "a")
	for want := 1; want <= 3; want++ {
		w.Wake("a")
		if a != want || b != 0 {
			t.Fatalf("after %d wakes of a: a's subscriber was told %d times and b's %d, want %d and 0", want, a, b, want)
		}
	}
	select {
	case <-waiting:
	default:
		t.Fatal("a wake of a subscribed key did not wake its waiter")
	}
}

// Two subscribers of one key are both told, and one whose context ended is
// told no more while the other still is.
func TestWaitersSubscribeEndsWithItsContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var w store.Waiters
		var kept, ended int
		ctx, cancel := context.WithCancel(t.Context())
		w.Subscribe(t.Context(), "k", func() { kept++ })
		w.Subscribe(ctx, "k", func() { ended++ })
		w.Wake("k")
		cancel()
		synctest.Wait()
		w.Wake("k")
		if kept != 2 || ended != 1 {
			t.Fatalf("the standing subscriber was told %d times and the ended one %d, want 2 and 1", kept, ended)
		}
	})
}

func TestWaitersWaitAfterContextEndedLeavesNoRegistration(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var w store.Waiters
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		w.Wait(ctx, "k")
		synctest.Wait()
		if n := w.Len("k"); n != 0 {
			t.Fatalf("Len = %d, want 0", n)
		}
	})
}
