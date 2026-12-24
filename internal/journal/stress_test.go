package journal

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/ref"
)

// stressWrite records rounds nested calls and timer events from each of
// writers goroutines, three events a round, and returns each inner call's
// id with its outer call's.
func stressWrite(t *testing.T, j *Journal, writers, rounds int) map[ref.EventID]ref.EventID {
	t.Helper()
	var (
		mu      sync.Mutex
		parents = map[ref.EventID]ref.EventID{}
		wg      sync.WaitGroup
	)
	for range writers {
		wg.Go(func() {
			for range rounds {
				parent, err := j.Begin(callEvent(0))
				if err != nil {
					t.Error(err)
					return
				}
				child, err := j.Begin(callEvent(parent))
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := j.Append(timerEvent()); err != nil {
					t.Error(err)
					return
				}
				if err := j.End(child, OK{}, time.Millisecond); err != nil {
					t.Error(err)
					return
				}
				if err := j.End(parent, OK{}, time.Millisecond); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				parents[child] = parent
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return parents
}

// follow reads ch until it has accounted for total events, the Gap events'
// Missed included, and returns the ids received and how many were missed.
func follow(t *testing.T, ch <-chan Event, total uint64) (got []ref.EventID, missed uint64) {
	t.Helper()
	for uint64(len(got))+missed < total {
		select {
		case e, ok := <-ch:
			if !ok {
				t.Errorf("stream closed after %d events and %d missed, want %d", len(got), missed, total)
				return got, missed
			}
			if gap, isGap := e.Detail.(Gap); isGap {
				missed += gap.Missed
				continue
			}
			got = append(got, e.ID)
		case <-time.After(time.Minute):
			t.Errorf("stream delivered %d events and %d missed, want %d", len(got), missed, total)
			return got, missed
		}
	}
	return got, missed
}

// Under concurrent writers every stream delivers the same sequence, the
// recording order, with each event once and an inner call before the call
// that made it; a consumer that reconnects again and again, resuming after
// the last event it read, receives that same sequence with nothing lost
// and nothing repeated. Queries and traces read the journal meanwhile.
func TestStressStreamsAgreeOnRecordingOrderUnderConcurrentWriters(t *testing.T) {
	const writers, rounds, followers = 8, 120, 4
	const total = writers * rounds * 3
	synctest.Test(t, func(t *testing.T) {
		j := newTestJournal(t, Options{StreamBuffer: total})
		ctx, stop := context.WithCancel(t.Context())
		defer stop()

		seqs := make([][]ref.EventID, followers+1)
		var wg sync.WaitGroup
		for f := range followers {
			ch := j.Stream(ctx, Filter{}, 0)
			wg.Go(func() { seqs[f], _ = follow(t, ch, total) })
		}
		// The reconnecting consumer reads a few events per connection,
		// the first one live like the others.
		first, drop := context.WithCancel(ctx)
		live := j.Stream(first, Filter{}, 0)
		wg.Go(func() {
			got, missed := follow(t, live, 1)
			drop()
			for chunk := uint64(1); missed == 0 && len(got) > 0 && len(got) < total; chunk = chunk%7 + 1 {
				conn, hangUp := context.WithCancel(ctx)
				var part []ref.EventID
				part, missed = follow(t, j.Stream(conn, Filter{}, got[len(got)-1]), min(chunk, total-uint64(len(got))))
				hangUp()
				got = append(got, part...)
			}
			if missed > 0 {
				t.Errorf("a resumed stream missed %d events after reading %d", missed, len(got))
			}
			seqs[followers] = got
		})
		var writing atomic.Bool
		writing.Store(true)
		wg.Go(func() {
			for writing.Load() {
				page := j.Query(Filter{Limit: 50, Cursor: j.NextID() / 2})
				for i := range page.Events {
					j.Trace(page.Events[i].ID)
				}
				j.Tail(Filter{}, 20)
			}
		})

		parents := stressWrite(t, j, writers, rounds)
		writing.Store(false)
		wg.Wait()
		if t.Failed() {
			return
		}

		order := seqs[0]
		at := make(map[ref.EventID]int, total)
		for i, id := range order {
			if _, twice := at[id]; twice {
				t.Fatalf("event %d was streamed twice", id)
			}
			at[id] = i
		}
		for child, parent := range parents {
			if at[child] > at[parent] {
				t.Fatalf("call %d was streamed before its inner call %d, which ended first", parent, child)
			}
		}
		for f, seq := range seqs[1:] {
			if !slices.Equal(seq, order) {
				t.Fatalf("stream %d delivered a different sequence than stream 0 (%d and %d events)", f+1, len(seq), len(order))
			}
		}
		recorded := eventIDs(j.Query(Filter{Limit: total + 1}).Events)
		sorted := slices.Sorted(slices.Values(order))
		if !slices.Equal(recorded, sorted) {
			t.Fatalf("the journal holds %d events and the streams delivered %d different ones", len(recorded), len(sorted))
		}
		// Every stream is caught up: nothing more arrives.
		assertIdle(t, j.Stream(ctx, Filter{}, order[total-1]))
	})
}

// A stream whose consumer falls behind concurrent writers loses events
// only where a Gap says how many: the events delivered and the events the
// gaps count add up to every event recorded, none delivered twice.
func TestStressSlowStreamsAccountForEveryEventInGaps(t *testing.T) {
	const writers, rounds, followers = 8, 120, 4
	const total = writers * rounds * 3
	synctest.Test(t, func(t *testing.T) {
		j := newTestJournal(t, Options{StreamBuffer: 8})
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		var wg sync.WaitGroup
		for range followers {
			ch := j.Stream(ctx, Filter{}, 0)
			wg.Go(func() {
				got, missed := follow(t, ch, total)
				if uint64(len(got))+missed != total {
					t.Errorf("stream delivered %d events and counted %d missed, want %d in all", len(got), missed, total)
				}
				seen := make(map[ref.EventID]bool, len(got))
				for _, id := range got {
					if seen[id] {
						t.Errorf("event %d was streamed twice", id)
					}
					seen[id] = true
				}
			})
		}
		stressWrite(t, j, writers, rounds)
		wg.Wait()
	})
}
