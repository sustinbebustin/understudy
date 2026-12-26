package outbox

import (
	"fmt"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/store"
)

// Name returns "outbox", its directory in snapshot archives.
func (o *Outbox) Name() ref.ServiceID { return "outbox" }

// SchemaVersion returns the version of State.
func (o *Outbox) SchemaVersion() int { return stateVersion }

// Export serializes every scope with pending deliveries to one section.
func (o *Outbox) Export() ([]store.Section, error) {
	e := o.e.Load()
	if e == nil {
		return nil, &UnboundError{}
	}
	return e.cells.Export(store.ScopeKeys(), stateVersion)
}

// Import loads sections written by Export of this schema version and
// raises the Seq counter and the kernel's order counter past every loaded
// entry's, so entries accepted after the load order after them. Rearm then
// arms their attempts.
//
// A snapshot load calls it under the gate's exclusive side, where reading a
// cell would wait on the gate the load itself holds (store.Gate), so the
// loaded entries' numbers are read from the sections, not from the cells
// they became. A cell Import does not replace holds only entries this
// outbox numbered itself, which the counters are already past.
func (o *Outbox) Import(ss []store.Section) error {
	e := o.e.Load()
	if e == nil {
		return &UnboundError{}
	}
	if err := e.cells.Import(store.ScopeKeys(), stateVersion, ss); err != nil {
		return err
	}
	last, lastOrder, err := lastNumbers(ss)
	if err != nil {
		return err
	}
	e.k.RaiseOrder(lastOrder)
	for {
		cur := e.seq.Load()
		if cur >= last || e.seq.CompareAndSwap(cur, last) {
			return nil
		}
	}
}

// lastNumbers returns the greatest Seq and the greatest Order of the
// entries in ss, 0 for none. A failure is a bug in this package: the
// sections decode as the Import before it just decoded them.
func lastNumbers(ss []store.Section) (seq, order uint64, err error) {
	c := codec()
	for _, sec := range ss {
		st := newState(aws.Scope{})
		if err := c.Unmarshal(sec.Data, &st); err != nil {
			return 0, 0, fmt.Errorf("outbox: section %q is loaded, but the Seq and Order of its deliveries could not be read, so deliveries accepted from now on may order before them: %w", sec.Path, err)
		}
		seq = max(seq, st.lastSeq())
		order = max(order, st.lastOrder())
	}
	return seq, order, nil
}

// Reset drops the pending deliveries into the scopes rs covers. Their armed
// attempts find nothing when they fire, and their attempts already claimed,
// queued on the sequencer or waiting out a delay, make no call
// (attempt.overtaken).
func (o *Outbox) Reset(rs kernel.ResetScope) {
	if e := o.e.Load(); e != nil {
		e.cells.Reset(func(k aws.Scope) bool { return !rs.Covers(k) })
	}
}

// Rearm arms the next attempt of every pending delivery outside a FIFO lane
// and of the head of each lane, in acceptance order; an attempt already due
// on the emulator clock fires at once, stamped with its own due instant.
func (o *Outbox) Rearm(clock.Instant) {
	e := o.e.Load()
	if e == nil {
		return
	}
	sched := e.k.Timers().Scheduler()
	for _, scope := range e.cells.Keys(store.ScopeKeys()) {
		cell, ok := e.cells.Lookup(scope)
		if !ok {
			continue
		}
		// Armed under the cell lock, where Enqueue arms, so a concurrent
		// write either commits first and is read here, or commits after
		// and its own arm replaces this one.
		store.Read(cell, func(st *State) struct{} {
			for _, en := range st.armable() {
				sched.Arm(e.attempt.Key(timerID(scope, en.ID)), en.NextAt)
			}
			return struct{}{}
		})
	}
}

// Scopes lists the scopes the outbox holds a cell for, whether or not any
// delivery is pending there; nil before Bind.
func (o *Outbox) Scopes() []aws.Scope {
	e := o.e.Load()
	if e == nil {
		return nil
	}
	return e.cells.Keys(store.ScopeKeys())
}

// Resources lists the deliveries pending into scope, oldest first, each by
// the resource it lands in (deliveredTo). A delivery to an HTTP endpoint,
// which has no ARN, is listed by its source, its summary naming the
// endpoint.
func (o *Outbox) Resources(scope aws.Scope) []kernel.Resource {
	e := o.e.Load()
	if e == nil {
		return nil
	}
	cell, ok := e.cells.Lookup(scope)
	if !ok {
		return nil
	}
	return store.Read(cell, func(st *State) []kernel.Resource {
		out := make([]kernel.Resource, 0, len(st.Entries))
		for _, en := range st.sorted() {
			req := en.Request
			res := kernel.Resource{
				ARN: deliveredTo(req),
				Summary: fmt.Sprintf("pending %s delivery %s from %s: attempt %d due %s",
					req.Mechanism, en.ID, req.Source, en.Attempt+1, en.NextAt),
			}
			if endpoint := endpointOf(req.Target); endpoint != "" {
				res.ARN = req.Source
				res.Summary = fmt.Sprintf("pending %s delivery %s from %s to %s: attempt %d due %s",
					req.Mechanism, en.ID, req.Source, endpoint, en.Attempt+1, en.NextAt)
			}
			out = append(out, res)
		}
		return out
	})
}
