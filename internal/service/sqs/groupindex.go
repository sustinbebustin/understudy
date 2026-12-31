package sqs

import (
	"cmp"
	"container/heap"
	"iter"
	"slices"

	"github.com/sustinbebustin/understudy/internal/clock"
)

// position is a message's place in its queue: a later message has a higher
// one, and no other message of the queue ever gets it again. Unlike an
// index it stays when messages before it leave.
type position uint64

// groupIndex finds the messages of each message group of a FIFO queue, so a
// receive looks at the groups it offers from and not at the backlog
// (planner.fifo). It is derived from the messages and never persisted.
//
// A group is open or closed. The first receive to find an open group's first
// message hidden closes it, and later ones pass it unseen until that message
// can be visible again. Open only means unknown: it is always safe.
//
// Unlike the messages it is changed in place, under the cell's lock, and
// the working copies of a queue share it. revision tells a working copy
// that was stored back from one that was dropped: the index describes only
// the Messages that hold its current revision, and any other builds a new
// one (Messages.receivableGroups). Every change to the messages moves the
// revision on. Opening and closing groups does not, as all that hold the
// revision hold the same messages.
type groupIndex struct {
	groups map[string]*messageGroup
	// open lists the open groups by their first message's position, the
	// order a receive offers them in.
	open     []*messageGroup
	closed   closedGroups
	revision uint64
}

// messageGroup is the positions of one group's messages, ascending and
// never empty.
type messageGroup struct {
	at []position
	// until is when a receive looks at a closed group again.
	until clock.Instant
	// slot is a closed group's index in groupIndex.closed, isOpen for an
	// open one.
	slot int
}

const isOpen = -1

func byFirst(g *messageGroup, p position) int { return cmp.Compare(g.at[0], p) }

// add adds m, the newest message of the queue.
func (x *groupIndex) add(m *Message) {
	x.revision++
	if g, ok := x.groups[m.GroupID]; ok {
		g.at = append(g.at, m.pos)
		return
	}
	g := &messageGroup{at: []position{m.pos}, slot: isOpen}
	x.groups[m.GroupID] = g
	x.open = append(x.open, g)
}

// change notes that m, which is in the index, is about to change.
func (x *groupIndex) change(m *Message) {
	x.revision++
	if g := x.groups[m.GroupID]; g.at[0] == m.pos && g.slot != isOpen {
		x.lookAgain(g)
	}
}

// remove takes m, which is in the index, out of it. An open group that
// loses its first message moves back in the order to where its next one
// puts it.
func (x *groupIndex) remove(m *Message) {
	x.revision++
	g := x.groups[m.GroupID]
	first := g.at[0]
	i, _ := slices.BinarySearch(g.at, m.pos)
	if i > 0 {
		g.at = cutNearFront(g.at, i)
		return
	}
	from := 0
	if g.slot == isOpen {
		from, _ = slices.BinarySearchFunc(x.open, first, byFirst)
	}
	g.at = cutNearFront(g.at, 0)
	empty := len(g.at) == 0
	if empty {
		delete(x.groups, m.GroupID)
	}
	switch {
	case g.slot != isOpen && empty:
		heap.Remove(&x.closed, g.slot)
	case g.slot != isOpen:
		x.lookAgain(g)
	case empty:
		x.open = cutNearFront(x.open, from)
	default:
		behind := x.open[from+1:]
		n, _ := slices.BinarySearchFunc(behind, g.at[0], byFirst)
		copy(x.open[from:], behind[:n])
		x.open[from+n] = g
	}
}

// lookAgain makes the next receive open g, a closed group. It leaves the
// opening to reopen, which puts any number of groups in order in one pass.
func (x *groupIndex) lookAgain(g *messageGroup) {
	g.until = clock.Instant{}
	heap.Fix(&x.closed, g.slot)
}

// receivable yields the groups whose first message is visible at now, in
// the order of those messages, and closes the open groups it passes whose
// first message is not. message returns the message at a position. The
// index must not change between steps.
func (x *groupIndex) receivable(now clock.Instant, message func(position) *Message) iter.Seq[*messageGroup] {
	return func(yield func(*messageGroup) bool) {
		x.reopen(now)
		read, hidden := 0, 0
		for more := true; more && read < len(x.open); read++ {
			g := x.open[read]
			if m := message(g.at[0]); !m.visible(now) {
				// A pinned message may be past its VisibleAt: each receive
				// then opens and closes its group again.
				g.until = m.VisibleAt
				heap.Push(&x.closed, g)
				hidden++
				continue
			}
			x.open[read-hidden] = g
			more = yield(g)
		}
		// The groups that stay open are few, as each filled a part of the
		// receive, so they move up to the ones not read.
		copy(x.open[hidden:read], x.open[:read-hidden])
		clear(x.open[:hidden])
		x.open = x.open[hidden:]
	}
}

// reopen opens the closed groups whose first message may be visible at now,
// merging them into the order from its end.
func (x *groupIndex) reopen(now clock.Instant) {
	var due []*messageGroup
	for x.closed.Len() > 0 && x.closed.groups[0].until.Compare(now) <= 0 {
		due = append(due, x.closed.groups[0])
		heap.Pop(&x.closed)
	}
	slices.SortFunc(due, func(a, b *messageGroup) int { return byFirst(a, b.at[0]) })
	left := len(x.open)
	x.open = append(x.open, due...)
	for to := len(x.open) - 1; len(due) > 0; to-- {
		last := due[len(due)-1]
		if left > 0 && byFirst(x.open[left-1], last.at[0]) > 0 {
			left--
			x.open[to] = x.open[left]
			continue
		}
		x.open[to] = last
		due = due[:len(due)-1]
	}
}

// cutNearFront removes element i of s in place by moving the elements
// before it, as messages mostly leave a queue near its front.
func cutNearFront[T any](s []T, i int) []T {
	copy(s[1:i+1], s[:i])
	clear(s[:1])
	return s[1:]
}

// closedGroups is a container/heap of closed groups, the one to look at
// again soonest first.
type closedGroups struct{ groups []*messageGroup }

// Len, Less, Swap, Push and Pop are for container/heap alone.
func (c *closedGroups) Len() int           { return len(c.groups) }
func (c *closedGroups) Less(i, j int) bool { return c.groups[i].until.Before(c.groups[j].until) }

func (c *closedGroups) Swap(i, j int) {
	c.groups[i], c.groups[j] = c.groups[j], c.groups[i]
	c.groups[i].slot, c.groups[j].slot = i, j
}

// Push adds g, a *messageGroup.
func (c *closedGroups) Push(g any) {
	group := g.(*messageGroup) //nolint:forcetypeassert,errcheck // only heap.Push calls it, in receivable, with a *messageGroup
	group.slot = len(c.groups)
	c.groups = append(c.groups, group)
}

// Pop removes the last group, which is then open.
func (c *closedGroups) Pop() any {
	last := len(c.groups) - 1
	g := c.groups[last]
	g.slot = isOpen
	c.groups[last] = nil
	c.groups = c.groups[:last]
	return g
}
