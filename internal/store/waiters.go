package store

import (
	"context"
	"slices"
	"sync"
)

// WaitKey names something a blocked operation waits for, such as "messages
// are available on this queue".
type WaitKey string

// Waiters lets blocking operations (long polls) wait for a key to be woken,
// and lets a standing subscriber be told of every wake of a key.
// Waiting is channel-based so testing/synctest bubbles can advance, and every
// registration ends when its context does, so abandoned waits leak nothing.
//
// The zero value is ready to use. Its mutex is a leaf lock.
type Waiters struct {
	mu   sync.Mutex
	regs map[WaitKey]map[*registration]struct{}
	// subs are each key's subscribers. A key's slice is replaced, never
	// changed in place, so Wake calls the one it read after unlocking.
	subs map[WaitKey][]*subscriber
}

type registration struct {
	ch   chan struct{}
	stop func() bool
}

// subscriber is one Subscribe; its address is its identity.
type subscriber struct {
	woke func()
}

// Wait registers interest in k and returns a channel closed by the next Wake
// of k. The registration is removed when ctx ends. Callers subscribe before
// checking state, so a Wake between the check and the select is not lost.
func (w *Waiters) Wait(ctx context.Context, k WaitKey) <-chan struct{} {
	r := &registration{ch: make(chan struct{})}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.regs == nil {
		w.regs = map[WaitKey]map[*registration]struct{}{}
	}
	set, ok := w.regs[k]
	if !ok {
		set = map[*registration]struct{}{}
		w.regs[k] = set
	}
	set[r] = struct{}{}
	r.stop = context.AfterFunc(ctx, func() { w.remove(k, r) })
	return r.ch
}

// Subscribe has every Wake of k call woke until ctx ends: on the waking
// goroutine, outside the Waiters' lock, and before that Wake returns. Where
// Wait hands the next wake to a parked operation, a subscriber stands, so
// it misses no wake between two of its reactions, and it has been told of a
// wake by the time the waker goes on. woke must not block. The subscription
// is removed asynchronously once ctx ends, so any Wake shortly after may
// still call woke.
func (w *Waiters) Subscribe(ctx context.Context, k WaitKey, woke func()) {
	s := &subscriber{woke: woke}
	w.mu.Lock()
	if w.subs == nil {
		w.subs = map[WaitKey][]*subscriber{}
	}
	w.subs[k] = slices.Concat(w.subs[k], []*subscriber{s})
	w.mu.Unlock()
	context.AfterFunc(ctx, func() { w.unsubscribe(k, s) })
}

// Wake tells every subscriber of k, then closes the channel of every current
// registration for k and removes them. Waking a key nobody waits for does
// nothing.
func (w *Waiters) Wake(k WaitKey) {
	w.mu.Lock()
	set := w.regs[k]
	delete(w.regs, k)
	subs := w.subs[k]
	w.mu.Unlock()
	for _, s := range subs {
		s.woke()
	}
	for r := range set {
		r.stop()
		close(r.ch)
	}
}

// Len reports how many Wait registrations for k are live; subscribers are
// not registrations.
func (w *Waiters) Len(k WaitKey) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.regs[k])
}

func (w *Waiters) remove(k WaitKey, r *registration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	set := w.regs[k]
	delete(set, r)
	if len(set) == 0 {
		delete(w.regs, k)
	}
}

func (w *Waiters) unsubscribe(k WaitKey, s *subscriber) {
	w.mu.Lock()
	defer w.mu.Unlock()
	rest := slices.DeleteFunc(slices.Clone(w.subs[k]), func(o *subscriber) bool { return o == s })
	if len(rest) == 0 {
		delete(w.subs, k)
		return
	}
	w.subs[k] = rest
}
