package logs

import (
	"slices"
	"testing"

	"pgregory.net/rapid"
)

// merge lists the stored and the fresh events in position order and leaves
// the stored ones as they were, whether it appended the batch past their
// length or merged it into a new slice, so a slice read before the put
// still lists what it listed (State).
func TestMergeOrdersByPositionAndKeepsTheStoredEvents(t *testing.T) {
	t.Parallel()
	byPosition := func(a, b Event) int { return a.pos().compare(b.pos()) }
	rapid.Check(t, func(t *rapid.T) {
		var seq uint64
		ingest := func(timestamps []int64) []Event {
			out := make([]Event, len(timestamps))
			for i, ts := range timestamps {
				seq++
				out[i] = Event{Timestamp: ts, Seq: seq}
			}
			return out
		}
		timestamps := func(label string, lo int) []int64 {
			return rapid.SliceOfN(rapid.Int64Range(0, 9), lo, 8).Draw(t, label)
		}
		// Stored events are in position order, which earlier merged batches
		// leave out of ingestion order, with room to grow or without.
		stored := ingest(timestamps("stored", 0))
		slices.SortFunc(stored, byPosition)
		stored = slices.Grow(slices.Clip(stored), rapid.IntRange(0, 8).Draw(t, "spare"))
		// A batch is in timestamp order and ingested after every stored event.
		batch := timestamps("fresh", 1)
		slices.Sort(batch)
		fresh := ingest(batch)

		before := slices.Clone(stored)
		want := slices.Concat(before, fresh)
		slices.SortFunc(want, byPosition)
		got, moved := merge(stored, fresh)
		if !slices.Equal(got, want) {
			t.Fatalf("merge = %v, want %v", got, want)
		}
		if !slices.Equal(stored, before) {
			t.Fatalf("merge left the stored events as %v, want them unchanged: %v", stored, before)
		}
		// The events are in stored's array exactly when they start at its
		// first slot; fresh is never empty, so got has one.
		if inPlace := cap(stored) > 0 && &got[0] == &stored[:1][0]; moved == inPlace {
			t.Fatalf("merge reports moved = %t for events that share the stored array = %t", moved, inPlace)
		}
	})
}
