package serviceevent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/serviceevent"
	"github.com/sustinbebustin/understudy/internal/store"
)

// rig is a queue, the default bus it sends to and the cells its calls
// write.
type rig struct {
	*kerneltest.K
	q     *serviceevent.Queue
	cells *store.Partitioned[string, int]
	// taking, when set, runs in the bus's handler before it takes an event.
	taking func(c *kernel.Call, detailType string) *awserr.Error

	mu   sync.Mutex
	bus  []string
	lost []string
}

// run runs fn against a queue whose kernel has a PutServiceEventInternal
// stub that records the detail-type of each event it takes. It fails the
// events named "refused", with an error, and "broken", with a bug.
func run(t *testing.T, fn func(r *rig)) {
	t.Helper()
	kerneltest.Run(t, func(k *kerneltest.K) {
		r := &rig{K: k}
		k.Stub(eventbridgeapi.OpPutServiceEventInternal, func(_ context.Context, c *kernel.Call, in *eventbridgeapi.PutServiceEventInternalInput) (*eventbridgeapi.PutServiceEventInternalOutput, *awserr.Error) {
			if r.taking != nil {
				if err := r.taking(c, in.DetailType); err != nil {
					return nil, err
				}
			}
			switch in.DetailType {
			case "refused":
				return nil, eventbridgeapi.ErrInternalException("the bus is closed")
			case "broken":
				return nil, awserr.Internalf(errBroken)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			r.bus = append(r.bus, in.DetailType)
			return &eventbridgeapi.PutServiceEventInternalOutput{}, nil
		})
		r.q = serviceevent.New(k.Kernel, func(_ context.Context, e *serviceevent.Event, why string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.lost = append(r.lost, e.DetailType+": "+why)
		})
		r.cells = store.NewPartitioned(k.Kernel.Gate(), store.Codec{Marshal: json.Marshal, Unmarshal: json.Unmarshal}, func(string) int { return 0 })
		fn(r)
	}, kerneltest.Services(eventbridgeapi.Service()))
}

// call is the call of a handler that changes a resource; which operation
// it runs does not matter to the queue.
func (r *rig) call() *kernel.Call {
	return r.Call(eventbridgeapi.OpPutRule.Descriptor())
}

func (r *rig) event(detailType string) serviceevent.Event {
	return serviceevent.Event{
		Scope: r.Scope, Principal: "ssm.amazonaws.com", Via: ref.SSMParameter,
		Source: "aws.ssm", DetailType: detailType, Detail: `{}`,
	}
}

// write commits a change to the cell key as c and queues the event named
// detailType under the cell's lock, as a handler does; inside runs there
// too, after the push.
func (r *rig) write(c *kernel.Call, key, detailType string, inside func()) *serviceevent.Queued {
	r.Helper()
	var queued *serviceevent.Queued
	_, err := kernel.Write(c, r.cells, key, func(n *int, _ clock.Instant, _ *kernel.Tx) (struct{}, *awserr.Error) {
		*n++
		queued = r.q.Push(c, clock.Instant{}, r.event(detailType))
		if inside != nil {
			inside()
		}
		return struct{}{}, nil
	})
	if err != nil {
		r.Errorf("write of %s: %v", key, err.AsError())
	}
	return queued
}

// took returns what the bus took and what was lost, so far.
func (r *rig) took() (bus, lost []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.bus), slices.Clone(r.lost)
}

// want checks that the bus took exactly these events, in this order, and
// that none was lost.
func (r *rig) want(events ...string) {
	r.Helper()
	bus, lost := r.took()
	if !slices.Equal(bus, events) {
		r.Errorf("the bus took %v, want %v", bus, events)
	}
	if len(lost) > 0 {
		r.Errorf("lost %d events, want none: %v", len(lost), lost)
	}
}

// A call's events wait for its Flush: another call's drainer must not send
// them on its behalf while it still holds a cell lock, in the write that
// queued them or in a later write of the same handler, since kernel.Invoke
// refuses a parent that holds one (ARCHITECTURE.md 8 rule 1) and a refused
// event is lost. The drainer waits instead, so the events still reach the
// bus in commit order.
func TestADrainerWaitsForTheCallAnEventIsSentFor(t *testing.T) {
	// busy runs with the first call in a write, after its event is queued,
	// while the second call flushes.
	for name, first := range map[string]func(r *rig, c *kernel.Call, busy func()) *serviceevent.Queued{
		"in the write that queued the event": func(r *rig, c *kernel.Call, busy func()) *serviceevent.Queued {
			return r.write(c, "a", "first", busy)
		},
		// CloudWatch writes an alarm's history between the write that
		// queues its event and the flush.
		"in a later write before its flush": func(r *rig, c *kernel.Call, busy func()) *serviceevent.Queued {
			queued := r.write(c, "a", "first", nil)
			if _, err := kernel.Write(c, r.cells, "history", func(n *int, _ clock.Instant, _ *kernel.Tx) (struct{}, *awserr.Error) {
				*n++
				busy()
				return struct{}{}, nil
			}); err != nil {
				r.Errorf("the later write: %v", err.AsError())
			}
			return queued
		},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(r *rig) {
				held, leave := make(chan struct{}), make(chan struct{})
				var calls sync.WaitGroup
				calls.Go(func() {
					c := r.call()
					r.q.Flush(r.Context(), first(r, c, func() {
						close(held)
						<-leave
					}))
				})
				<-held
				calls.Go(func() {
					c := r.call()
					r.q.Flush(r.Context(), r.write(c, "b", "second", nil))
				})
				// The second call is now the drainer, and the first call's
				// event heads the queue.
				synctest.Wait()
				r.want()
				close(leave)
				calls.Wait()
				r.want("first", "second")
			})
		})
	}
}

// Calls that write one cell at once lose no event, and the bus takes their
// events in the order of the writes (ADR 0018).
func TestConcurrentCallsLoseNoEventAndKeepCommitOrder(t *testing.T) {
	run(t, func(r *rig) {
		const workers, each = 16, 64
		var committed []string
		var calls sync.WaitGroup
		for w := range workers {
			calls.Go(func() {
				for i := range each {
					c := r.call()
					name := fmt.Sprintf("%d-%d", w, i)
					// Under the cell's lock, so in commit order.
					r.q.Flush(r.Context(), r.write(c, "shared", name, func() { committed = append(committed, name) }))
				}
			})
		}
		calls.Wait()
		r.want(committed...)
	})
}

// A handler's Flush returns once its own events are on the bus; several
// events of one write are all sent by the flush of the last.
func TestFlushSendsEveryEventOfTheCall(t *testing.T) {
	run(t, func(r *rig) {
		c := r.call()
		var last *serviceevent.Queued
		if _, err := kernel.Write(c, r.cells, "a", func(n *int, _ clock.Instant, _ *kernel.Tx) (struct{}, *awserr.Error) {
			*n++
			for _, name := range []string{"one", "two", "three"} {
				last = r.q.Push(c, clock.Instant{}, r.event(name))
			}
			return struct{}{}, nil
		}); err != nil {
			r.Fatal(err.AsError())
		}
		r.want()
		r.q.Flush(r.Context(), last)
		r.want("one", "two", "three")
		r.q.Flush(r.Context(), nil)
		r.want("one", "two", "three")
	})
}

// A timer handler's FlushLater does not wait: tracked work sends its
// events (ADR 0006).
func TestFlushLaterSendsFromTrackedWork(t *testing.T) {
	run(t, func(r *rig) {
		c := r.call()
		r.q.FlushLater(r.write(c, "a", "timer", nil))
		synctest.Wait()
		r.want("timer")
		r.q.FlushLater(nil)
		synctest.Wait()
		r.want("timer")
	})
}

// Withdraw drops the events of the scopes it covers, and no other: the one
// a call has not flushed yet, the one waiting behind another and the one
// already in EventBridge's handler, whose write the kernel then refuses
// (kernel.Target.Withdrawn). A dropped event is not lost, its call's Flush
// returns, and the queue goes on.
func TestWithdrawDropsTheEventsOfItsScopes(t *testing.T) {
	run(t, func(r *rig) {
		elsewhere := aws.Scope{Account: r.Scope.Account}
		// push queues an event of a call of its own.
		push := func(detailType string, scope aws.Scope) *serviceevent.Queued {
			e := r.event(detailType)
			e.Scope = scope
			return r.q.Push(r.call(), clock.Instant{}, e)
		}
		handling, release := make(chan struct{}), make(chan struct{})
		r.taking = func(c *kernel.Call, detailType string) *awserr.Error {
			if detailType == "in the handler" {
				close(handling)
				<-release
			}
			_, err := kernel.Write(c, r.cells, "bus", func(n *int, _ clock.Instant, _ *kernel.Tx) (struct{}, *awserr.Error) {
				*n++
				return struct{}{}, nil
			})
			return err
		}
		var calls sync.WaitGroup
		flush := func(last *serviceevent.Queued) {
			calls.Go(func() { r.q.Flush(r.Context(), last) })
		}
		flush(push("in the handler", r.Scope))
		<-handling
		flush(push("waiting", r.Scope))
		flush(push("elsewhere", elsewhere))
		unflushed := push("not flushed", r.Scope)
		synctest.Wait()

		r.q.Withdraw(func(s aws.Scope) bool { return s == r.Scope })
		close(release)
		r.q.Flush(r.Context(), unflushed)
		calls.Wait()
		r.q.Flush(r.Context(), push("pushed after", r.Scope))
		r.want("elsewhere", "pushed after")
	})
}

// errBroken stands for a bug inside EventBridge.
var errBroken = errors.New("the rule index is corrupt")

// A send EventBridge fails is lost, not retried, and reported with what
// failed: an error by its code and message, an internal failure by its
// cause, which its message to clients leaves out. The events behind a lost
// one are still sent.
func TestAFailedSendIsLostAndReportedWithWhatFailed(t *testing.T) {
	run(t, func(r *rig) {
		for _, name := range []string{"refused", "broken", "next"} {
			c := r.call()
			r.q.Flush(r.Context(), r.write(c, "a", name, nil))
		}
		bus, lost := r.took()
		if !slices.Equal(bus, []string{"next"}) {
			r.Errorf("the bus took %v, want only the event after the two that failed", bus)
		}
		if len(lost) != 2 {
			r.Fatalf("lost = %q, want the two events that failed", lost)
		}
		for _, want := range []string{"refused: ", "InternalException", "the bus is closed"} {
			if !strings.Contains(lost[0], want) {
				r.Errorf("lost[0] = %q, want it to contain %q", lost[0], want)
			}
		}
		for _, want := range []string{"broken: ", errBroken.Error()} {
			if !strings.Contains(lost[1], want) {
				r.Errorf("lost[1] = %q, want it to contain %q", lost[1], want)
			}
		}
	})
}
