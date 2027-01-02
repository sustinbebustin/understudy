package kernel

import (
	"context"
	"sync"

	"github.com/sustinbebustin/understudy/internal/store"
)

// Subscription is a standing interest in a wait key whose reaction to a
// wake starts work: an event source mapping's poller, which arms its poll
// when its queue is woken, or the pollers' supervisor, which starts and
// steps pollers when the mappings change. Each wake is tracked work,
// WakePending, from inside the Wake until the reaction has returned, so
// Settle never answers in the gap between a wake and what its subscriber
// does about it, by whatever route the wake came: a write's Tx.Wake, a
// timer handler, a Rearm after a load (ARCHITECTURE.md 16). The wake is
// counted before Wake returns, while the waker's own work still counts, and
// a reaction that arms a due timer or starts tracked work does so before
// it returns, so the three overlap.
//
// Nothing counts while no wake is outstanding, so an idle subscriber holds
// no settle. An operation that only waits for a wake and then answers its
// own caller, a client long poll, uses Waiters.Wait and never counts.
type Subscription struct {
	k *Kernel
	// done ends the subscription: the Subscribe context's Done.
	done <-chan struct{}
	// woke holds one token while a wake waits for Run to take it.
	woke chan struct{}

	mu sync.Mutex
	// pending reports that woke holds a token, which is counted.
	pending bool
	// ended is set once the context ended; wakes no longer count.
	ended bool
}

// Subscribe subscribes to key until ctx ends. The subscription stands from
// this call, so no wake after it is lost; start Run on a goroutine at once,
// as a wake stays pending, and holds every Settle, until Run reacts to it
// or ctx ends.
func (k *Kernel) Subscribe(ctx context.Context, key store.WaitKey) *Subscription {
	s := &Subscription{k: k, done: ctx.Done(), woke: make(chan struct{}, 1)}
	k.waiters.Subscribe(ctx, key, s.wake)
	context.AfterFunc(ctx, s.end)
	return s
}

// Run calls react after each wake of the key, one call at a time, until the
// Subscribe context ends. Wakes that arrive before a reaction starts are
// one wake, since that reaction sees the state after all of them; a wake
// during a reaction asks for another. react runs with no lock held.
func (s *Subscription) Run(react func()) {
	for {
		select {
		case <-s.woke:
			if !s.take() {
				return
			}
			s.react(react)
		case <-s.done:
			return
		}
	}
}

// wake counts a wake and hands it to Run. The Waiters call it on the waking
// goroutine.
func (s *Subscription) wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended || s.pending {
		return
	}
	s.pending = true
	s.k.work.add(WakePending, 1)
	// Never blocks: pending was false, so Run has taken the last token.
	s.woke <- struct{}{}
}

// take claims the wake Run received for a reaction, which then owns its
// count. It reports false when the subscription ended first, which
// released the count.
func (s *Subscription) take() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.pending {
		return false
	}
	s.pending = false
	return true
}

func (s *Subscription) react(react func()) {
	defer s.k.work.done(WakePending, 1)
	react()
}

// end follows the context's end: a wake no reaction took stops counting,
// and later wakes are ignored.
func (s *Subscription) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
	if s.pending {
		s.pending = false
		s.k.work.done(WakePending, 1)
	}
}
