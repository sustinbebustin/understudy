package outbox

import (
	"cmp"
	"slices"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/ids"
)

// lane is one message group of a FIFO queue. SNS preserves the order of a
// FIFO topic's messages per subscription and group (sns.md 4.3), so the
// deliveries of a lane are attempted one at a time in the order their
// writes committed (place): only the first pending one is armed, a retry
// keeps the lane blocked, and a terminal outcome arms the next. A group of
// a standard queue is a fair queue's tenant label and promises no order
// (sqs.md 8.5), so it forms no lane.
type lane struct {
	queue aws.ARN
	group string
}

// laneOf returns the lane of e, false when e is not a delivery to a FIFO
// message group and so is attempted on its own.
func laneOf(e *Entry) (lane, bool) {
	q, ok := e.Request.Target.(delivery.SQSQueue)
	if !ok || q.GroupID == "" || !isFIFO(q.ARN) {
		return lane{}, false
	}
	return lane{queue: q.ARN, group: q.GroupID}, true
}

// place is where an entry stands in its lane: by order, the commit order of
// its write (Entry.Order), then by Entry.Seq. Neither changes while the
// entry is pending. The id only makes the order total: the outbox gives no
// two entries one Seq.
type place struct {
	order, seq uint64
	id         ids.DeliveryID
}

func placeOf(e *Entry) place { return place{order: e.Order, seq: e.Seq, id: e.ID} }

// compare orders p and q as their lane attempts them.
func (p place) compare(q place) int {
	return cmp.Or(cmp.Compare(p.order, q.order), cmp.Compare(p.seq, q.seq), cmp.Compare(p.id, q.id))
}

// put makes e pending, in place of any entry of its id. It moves the places
// behind e's in the lane. The outbox puts a delivery as it takes it, at the
// back of its lane, or near it when a delivery committed later arrived
// first, so the cost does not grow with the backlog; load is for entries in
// any other order.
func (s *State) put(e Entry) {
	s.remove(e.ID)
	s.entries[e.ID] = e
	if l, ok := laneOf(&e); ok {
		p := placeOf(&e)
		at, _ := slices.BinarySearchFunc(s.lanes[l], p, place.compare)
		s.lanes[l] = slices.Insert(s.lanes[l], at, p)
	}
}

// load makes entries, given in any order, pending. It sorts them by place
// first, in place, so each joins its lane at the back.
func (s *State) load(entries []Entry) {
	slices.SortFunc(entries, func(a, b Entry) int { return placeOf(&a).compare(placeOf(&b)) })
	for i := range entries {
		s.put(entries[i])
	}
}

// update records the progress of the pending entry e: its Attempt, NextAt
// or Running. Nothing else of an entry changes, so its place stands.
func (s *State) update(e Entry) { s.entries[e.ID] = e }

// remove drops the entry of id, if one is pending. An entry leaves its lane
// from the front, or near it when an earlier commit's delivery arrived
// during its attempt, so closing the gap from the front costs the same
// however long the lane is.
func (s *State) remove(id ids.DeliveryID) {
	e, ok := s.entries[id]
	if !ok {
		return
	}
	delete(s.entries, id)
	l, ok := laneOf(&e)
	if !ok {
		return
	}
	places := s.lanes[l]
	at, _ := slices.BinarySearchFunc(places, placeOf(&e), place.compare)
	copy(places[1:at+1], places[:at])
	places[0] = place{} // The array keeps the slot, so let its id go.
	if len(places) == 1 {
		delete(s.lanes, l)
		return
	}
	s.lanes[l] = places[1:]
}

// nextInLane returns the pending delivery of l whose write committed
// first, false when l has none.
func (s *State) nextInLane(l lane) (Entry, bool) {
	places := s.lanes[l]
	if len(places) == 0 {
		return Entry{}, false
	}
	return s.entries[places[0].id], true
}

// armable returns, in acceptance order, the entries whose attempt timer is
// armed while they are pending: every entry outside a lane and the head of
// each lane, the entry nextInLane names.
func (s *State) armable() []*Entry {
	return slices.DeleteFunc(s.sorted(), func(en *Entry) bool {
		l, ok := laneOf(en)
		return ok && s.lanes[l][0].id != en.ID
	})
}

// sorted returns a copy of every entry in acceptance order: by Accepted,
// then by Seq.
func (s *State) sorted() []*Entry {
	out := make([]*Entry, 0, len(s.entries))
	for id := range s.entries {
		en := s.entries[id]
		out = append(out, &en)
	}
	slices.SortFunc(out, func(a, b *Entry) int {
		return cmp.Or(a.Accepted.Compare(b.Accepted), cmp.Compare(a.Seq, b.Seq))
	})
	return out
}
