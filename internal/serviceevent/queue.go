// Package serviceevent sends the events an AWS service puts on
// EventBridge's default bus about its own resources, such as a CloudWatch
// alarm's state change, a Parameter Store change, an S3 object change in
// a bucket with EventBridge enabled or a Step Functions execution's status
// change, through EventBridge's internal PutServiceEventInternal operation
// after the write that made the change commits (ADR 0015).
//
// A Queue sends them in the order of the writes that made them, so they
// reach the bus, draw their seeded ids and enqueue their rule targets'
// deliveries in that order however goroutines are scheduled (ADR 0018). One
// drainer at a time sends them: the handler that finds the queue idle, or
// tracked work started for a timer, which must not block the clock (ADR
// 0006).
//
// An event is sent on behalf of the call that made the change, and
// kernel.Invoke refuses a parent that holds a cell lock (ARCHITECTURE.md 8
// rule 1). The call queues its event under its cell's lock, where another
// call's drainer already sees it, so an event waits until its call flushes
// it: the call has left its writes then. The drainer waits at such an event
// rather than send the ones behind it first.
package serviceevent

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/ref"
)

// Event is one service event and whom it is put as.
type Event struct {
	// Scope is the account and Region whose default bus receives it.
	Scope aws.Scope
	// Principal is the service principal the event is put as, such as
	// "cloudwatch.amazonaws.com".
	Principal string
	// Via is the mechanism the internal call is journaled under.
	Via        ref.Via
	Source     string
	DetailType string
	// Detail is the event's detail, a JSON object.
	Detail string
	// Sensitive says Detail repeats values the service's model marks
	// sensitive. The journal then redacts the whole Detail; the bus still
	// receives it in clear.
	Sensitive bool
	Resources []string
}

// LostFunc reports an event that did not reach the default bus and is not
// sent again; why says what failed. Each service words the warning for
// its own resources.
type LostFunc func(ctx context.Context, e *Event, why string)

// Queue holds a service's events waiting to be sent, in commit order.
type Queue struct {
	k    *kernel.Kernel
	lost LostFunc

	mu sync.Mutex
	// flushed wakes the drainer waiting for the event at the head to be
	// flushed.
	flushed sync.Cond
	// pending are the events not sent yet; the one being sent stays at its
	// head until its send returns.
	pending  []*Queued
	draining bool
}

// Queued is one event, the call it is sent on behalf of and the instant
// it is admitted at (zero: the call's admission). flushed, under the
// queue's lock, is set once its call has flushed it; withdrawn is set once
// Withdraw has dropped it, and is read without the queue's lock; sent is
// closed once it has been sent, its send has failed or it was skipped as
// withdrawn.
type Queued struct {
	parent    *kernel.Call
	at        clock.Instant
	event     Event
	flushed   bool
	withdrawn atomic.Bool
	sent      chan struct{}
}

// New is an empty queue sending through k, which reports a lost event to
// lost.
func New(k *kernel.Kernel, lost LostFunc) *Queue {
	q := &Queue{k: k, lost: lost}
	q.flushed.L = &q.mu
	return q
}

// Push queues e once the change it reports has committed: inside the write
// that made it, under its cell's lock, so events queue in commit order.
//
// The caller then flushes the queue, on every path and after its last
// write: an event is not sent before its call's Flush or FlushLater, and
// the events queued behind one that is never flushed wait with it.
func (q *Queue) Push(parent *kernel.Call, at clock.Instant, e Event) *Queued {
	item := &Queued{parent: parent, at: at, event: e, sent: make(chan struct{})}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pending = append(q.pending, item)
	return item
}

// Flush sends the queue up to and including last, the last event its
// caller pushed, then returns, so a handler answers after its own events
// are on the bus. When another drainer holds the queue it waits for last
// instead; whatever follows last is left to tracked work. A nil last does
// nothing.
//
// The caller holds no cell lock and makes no further write before Flush
// returns. A caller whose ctx ends while another drainer holds the queue
// stops waiting, and its events are still sent. A caller that is the
// drainer sends on its own ctx: when that ends during a latency hold, the
// event being sent and the events up to last behind it are lost, other
// calls' included. An event sent during a later write of its call is lost
// too.
func (q *Queue) Flush(ctx context.Context, last *Queued) {
	if last == nil {
		return
	}
	if !q.release(last.parent) {
		select {
		case <-last.sent:
		case <-ctx.Done():
		}
		return
	}
	q.drain(ctx, last)
}

// FlushLater has tracked work send the queue, for a timer handler, which
// must not wait on EventBridge. last is the last event the handler pushed;
// a nil last does nothing.
func (q *Queue) FlushLater(last *Queued) {
	if last == nil || !q.release(last.parent) {
		return
	}
	q.k.Go(kernel.DeliveryAttempt, func(ctx context.Context) { q.drain(ctx, nil) })
}

// Withdraw drops the events queued for the scopes covers reports true, the
// one being sent included unless it has reached the bus, so a reset or a
// snapshot load takes them with the resources they report. The caller runs
// under the kernel gate's exclusive side, as Stateful.Reset and Import do,
// so an event is either on the bus before Withdraw or never on it.
func (q *Queue) Withdraw(covers func(aws.Scope) bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, item := range q.pending {
		if covers(item.event.Scope) {
			item.withdrawn.Store(true)
		}
	}
}

// release marks the events queued for parent as flushed, so the drainer
// may send them, and makes the caller the drainer or reports that another
// is.
func (q *Queue) release(parent *kernel.Call) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, item := range q.pending {
		if item.parent == parent {
			item.flushed = true
		}
	}
	q.flushed.Broadcast()
	if q.draining {
		return false
	}
	q.draining = true
	return true
}

// drain sends queued events in order until the queue is empty or, with
// stop non-nil, until stop has been sent; what remains then goes on to
// tracked work, which keeps the drainer's claim. It waits at an event its
// call has not flushed yet.
func (q *Queue) drain(ctx context.Context, stop *Queued) {
	for {
		q.mu.Lock()
		for len(q.pending) > 0 && !q.pending[0].flushed {
			q.flushed.Wait()
		}
		if len(q.pending) == 0 {
			q.draining = false
			q.mu.Unlock()
			return
		}
		item := q.pending[0]
		q.mu.Unlock()
		q.send(ctx, item)
		q.mu.Lock()
		q.pending = q.pending[1:]
		rest := len(q.pending)
		if item == stop && rest == 0 {
			q.draining = false
		}
		q.mu.Unlock()
		close(item.sent)
		if item != stop {
			continue
		}
		if rest > 0 {
			q.k.Go(kernel.DeliveryAttempt, func(ctx context.Context) { q.drain(ctx, nil) }) //nolint:contextcheck // the rest is tracked work that outlives the request which drained up to its own event
		}
		return
	}
}

// send puts item's event on the default bus of its scope as its service
// principal, on behalf of its call, which has flushed it and so holds no
// cell lock. A kernel without EventBridge, or a failed send, loses the
// event; it is not retried. A withdrawn event is not sent, or stopped where
// it is held (kernel.Target.Withdrawn), and is not reported as lost.
func (q *Queue) send(ctx context.Context, item *Queued) {
	if item.withdrawn.Load() {
		return
	}
	e := &item.event
	if _, bound := q.k.Bindings().Status(eventbridgeapi.OpPutServiceEventInternal.Descriptor()).(kernel.Bound); !bound {
		q.lost(ctx, e, "this kernel has no EventBridge PutServiceEventInternal")
		return
	}
	t := kernel.Target{Scope: e.Scope, As: kernel.AsPlatform{Name: e.Principal}, Via: e.Via, At: item.at, Withdrawn: item.withdrawn.Load}
	in := &eventbridgeapi.PutServiceEventInternalInput{Source: e.Source, DetailType: e.DetailType, Resources: e.Resources}
	if e.Sensitive {
		in.SensitiveDetail = &e.Detail
	} else {
		in.Detail = &e.Detail
	}
	if _, err := kernel.Invoke(ctx, q.k, item.parent, eventbridgeapi.OpPutServiceEventInternal, t, in); err != nil && !item.withdrawn.Load() {
		q.lost(ctx, e, why(err.AsError()))
	}
}

// why says what failed in a send: an internal failure by its cause, which
// its message leaves out for clients, and any other error by its code and
// message.
func why(err error) string {
	if cause := errors.Unwrap(err); cause != nil {
		return cause.Error()
	}
	return err.Error()
}
