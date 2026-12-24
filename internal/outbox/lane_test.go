package outbox

import (
	"maps"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/ids"
)

// groupEntry is a pending delivery to message group g of queue, taken
// seq-th and accepted at.
func groupEntry(id, queue string, seq uint64, at clock.Instant) Entry {
	return Entry{
		ID: ids.DeliveryID(id),
		Request: delivery.Request{
			Source:    aws.ARN{Partition: "aws", Service: "sns", Region: "us-east-1", Account: "000000000000", Resource: "orders.fifo"},
			Mechanism: delivery.SNSToSQS,
			Target:    delivery.SQSQueue{ARN: aws.ARN{Partition: "aws", Service: "sqs", Region: "us-east-1", Account: "000000000000", Resource: queue}, GroupID: "g"},
			Policy:    delivery.SNSManaged{},
		},
		NextAt:   at,
		Accepted: at,
		Seq:      seq,
	}
}

// armed returns the ids of st's armable entries, in order.
func armed(st *State) []ids.DeliveryID {
	armable := st.armable()
	out := make([]ids.DeliveryID, 0, len(armable))
	for _, en := range armable {
		out = append(out, en.ID)
	}
	return out
}

// A lane's head is the delivery the outbox took first, the one Enqueue
// armed, even when a delivery taken later was accepted earlier: a reload
// then rearms the delivery that was already in flight. A message group of
// a standard queue is no lane, so each of its deliveries is armed.
func TestLaneHeadIsTheFirstTaken(t *testing.T) {
	t0 := clock.FromWire(time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC))
	first := groupEntry("taken-first", "orders.fifo", 1, t0.Add(time.Millisecond))
	st := newState(aws.Scope{})
	for _, e := range []Entry{
		groupEntry("taken-second", "orders.fifo", 2, t0),
		first,
		groupEntry("std-1", "orders", 3, t0),
		groupEntry("std-2", "orders", 4, t0),
	} {
		st.put(e)
	}
	l, ok := laneOf(&first)
	if !ok {
		t.Fatal("a FIFO queue's message group forms no lane")
	}
	if head, ok := st.nextInLane(l); !ok || head.ID != first.ID {
		t.Errorf("nextInLane = %q, %v; want %q", head.ID, ok, first.ID)
	}
	if got, want := armed(&st), []ids.DeliveryID{"std-1", "std-2", "taken-first"}; !slices.Equal(got, want) {
		t.Errorf("armable = %v, want %v in acceptance order", got, want)
	}
}

// Whatever order deliveries are taken, retried and ended in, and across a
// snapshot load, each lane's head is the pending delivery of its group with
// the least Order, then Seq, as sorting every pending entry finds it, and
// exactly the heads and the entries outside a lane are armable.
func TestLaneHeadMatchesTheSortedEntries(t *testing.T) {
	t0 := clock.FromWire(time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC))
	c := codec()
	rapid.Check(t, func(t *rapid.T) {
		st := newState(aws.Scope{})
		pending := map[ids.DeliveryID]Entry{}
		var seq uint64
		one := func(t *rapid.T) Entry {
			if len(pending) == 0 {
				t.Skip("nothing pending")
			}
			return pending[rapid.SampledFrom(slices.Sorted(maps.Keys(pending))).Draw(t, "id")]
		}
		t.Repeat(map[string]func(*rapid.T){
			"put": func(t *rapid.T) {
				seq++
				queue := rapid.SampledFrom([]string{"a.fifo", "b.fifo", "std"}).Draw(t, "queue")
				e := groupEntry("d-"+strconv.FormatUint(seq, 10), queue, seq, t0)
				e.Order = rapid.Uint64Range(1, 20).Draw(t, "order")
				st.put(e)
				pending[e.ID] = e
			},
			"update": func(t *rapid.T) {
				e := one(t)
				e.Attempt++
				e.NextAt = e.NextAt.Add(time.Second)
				st.update(e)
				pending[e.ID] = e
			},
			"remove": func(t *rapid.T) {
				e := one(t)
				st.remove(e.ID)
				delete(pending, e.ID)
			},
			"reload": func(t *rapid.T) {
				data, err := c.Marshal(&st)
				if err != nil {
					t.Fatal(err)
				}
				back := newState(aws.Scope{})
				if err := c.Unmarshal(data, &back); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(back, st) {
					t.Fatalf("reloaded\n%+v\nwant\n%+v", back, st)
				}
				st = back
			},
			"": func(t *rapid.T) {
				if !maps.EqualFunc(st.entries, pending, func(a, b Entry) bool { return reflect.DeepEqual(a, b) }) {
					t.Fatalf("pending %+v, want %+v", st.entries, pending)
				}
				heads := map[string]Entry{}
				var free []ids.DeliveryID
				for id, e := range pending {
					target, ok := e.Request.Target.(delivery.SQSQueue)
					if !ok {
						t.Fatalf("target of %s = %T, want the delivery.SQSQueue put", id, e.Request.Target)
					}
					q := target.ARN.Resource
					if q == "std" {
						free = append(free, id)
						continue
					}
					if h, ok := heads[q]; !ok || e.Order < h.Order || e.Order == h.Order && e.Seq < h.Seq {
						heads[q] = e
					}
				}
				for _, h := range heads {
					l, _ := laneOf(&h)
					if got, ok := st.nextInLane(l); !ok || got.ID != h.ID {
						t.Fatalf("nextInLane(%s) = %q, %v; want %q", l.queue.Resource, got.ID, ok, h.ID)
					}
					free = append(free, h.ID)
				}
				if len(st.lanes) != len(heads) {
					t.Fatalf("%d lanes kept, want the %d with an entry", len(st.lanes), len(heads))
				}
				got := armed(&st)
				slices.Sort(got)
				slices.Sort(free)
				if !slices.Equal(got, free) {
					t.Fatalf("armable = %v, want %v", got, free)
				}
			},
		})
	})
}
