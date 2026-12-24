package sqs

import (
	"cmp"
	"slices"
)

// position is a message's place in its queue: a later message has a higher
// one, and no other message of the queue ever gets it again. Unlike an
// index it stays when messages before it leave.
type position uint64

// groupIndex finds the messages of each message group of a FIFO queue, so a
// receive looks at the groups it offers from and not at the backlog
// (planner.fifo). It is derived from the messages and never persisted.
//
// Unlike the messages it is changed in place, under the cell's lock, and
// the working copies of a queue share it. revision tells a working copy
// that was stored back from one that was dropped: the index describes only
// the Messages that hold its current revision, and any other builds a new
// one (Messages.byGroup).
type groupIndex struct {
	groups map[string]*messageGroup
	// order lists the groups by their first message's position, the order a
	// receive offers them in.
	order    []*messageGroup
	revision uint64
}

// messageGroup is the positions of one group's messages, ascending and
// never empty.
type messageGroup struct{ at []position }

func byFirst(g *messageGroup, p position) int { return cmp.Compare(g.at[0], p) }

// add adds m, the newest message of the queue.
func (x *groupIndex) add(m *Message) {
	x.revision++
	if g, ok := x.groups[m.GroupID]; ok {
		g.at = append(g.at, m.pos)
		return
	}
	g := &messageGroup{at: []position{m.pos}}
	x.groups[m.GroupID] = g
	x.order = append(x.order, g)
}

// remove takes m, which is in the index, out of it. A group that loses its
// first message moves back in the order to where its next one puts it.
func (x *groupIndex) remove(m *Message) {
	x.revision++
	g := x.groups[m.GroupID]
	from, _ := slices.BinarySearchFunc(x.order, g.at[0], byFirst)
	i, _ := slices.BinarySearch(g.at, m.pos)
	g.at = cutNearFront(g.at, i)
	switch {
	case len(g.at) == 0:
		delete(x.groups, m.GroupID)
		x.order = cutNearFront(x.order, from)
	case i == 0:
		behind := x.order[from+1:]
		n, _ := slices.BinarySearchFunc(behind, g.at[0], byFirst)
		copy(x.order[from:], behind[:n])
		x.order[from+n] = g
	}
}

// cutNearFront removes element i of s in place by moving the elements
// before it, as messages mostly leave a queue near its front.
func cutNearFront[T any](s []T, i int) []T {
	copy(s[1:i+1], s[:i])
	clear(s[:1])
	return s[1:]
}
