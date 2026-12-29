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
// id with its outer call's. A writer calls pace, when it is not nil, before
// each round.
func stressWrite(t *testing.T, j *Journal, writers, rounds int, pace func()) map[ref.EventID]ref.EventID {
	t.Helper()
	var (
		mu      sync.Mutex
		parents = map[ref.EventID]ref.EventID{}
		wg      sync.WaitGroup
	)
	for range writers {
		wg.Go(func() {
			for range rounds {
				if pace != nil {
					pace()
				}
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

// resuming starts a consumer of j that reconnects again and again: the
// returned func reads one event from a stream that is live from now, then a
// few events per connection, each resumed after the last event read, until
// it has total, and returns their ids. Before each connection it tells
// want, when not nil, how many events it will have read once that
// connection has brought its share.
func resuming(ctx context.Context, t *testing.T, j *Journal, total uint64, want func(events uint64)) func() []ref.EventID {
	t.Helper()
	first, drop := context.WithCancel(ctx)
	live := j.Stream(first, Filter{}, 0)
	return func() []ref.EventID {
		if want != nil {
			want(1)
		}
		got, missed := follow(t, live, 1)
		drop()
		for chunk := uint64(1); missed == 0 && len(got) > 0 && uint64(len(got)) < total && !t.Failed(); chunk = chunk%7 + 1 {
			n := min(chunk, total-uint64(len(got)))
			if want != nil {
				want(uint64(len(got)) + n)
			}
			conn, hangUp := context.WithCancel(ctx)
			var part []ref.EventID
			part, missed = follow(t, j.Stream(conn, Filter{}, got[len(got)-1]), n)
			hangUp()
			got = append(got, part...)
		}
		if missed > 0 {
			t.Errorf("a resumed stream missed %d events after reading %d", missed, len(got))
		}
		return got
	}
}

// Under concurrent writers every stream delivers the same sequence, the
// recording order, with each event once and an inner call before the call
// that made it; a consumer that reconnects again and again, resuming after
// the last event it read, receives that same sequence with nothing lost
// and nothing repeated. Queries and traces read the journal meanwhile. The
// writers run far ahead of the reconnecting consumer here, so its resumes
// replay; TestStressResumedStreamsLoseNothingBesideWriters has them land
// beside the writers.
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
		reconnecting := resuming(ctx, t, j, total, nil)
		wg.Go(func() { seqs[followers] = reconnecting() })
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

		parents := stressWrite(t, j, writers, rounds, nil)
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
		stressWrite(t, j, writers, rounds, nil)
		wg.Wait()
	})
}

// Consumers that reconnect again and again while the writers record,
// resuming after the last event they read, receive the recording order
// with nothing lost and nothing repeated. The writers are paced by the
// first consumer: they record the events a connection of its will read
// only once it is about to connect, so each resume replays little and
// subscribes beside the writers. An event recorded between a resume's
// replay and its subscription would be lost there. Readers keep the
// journal's lock busy around each connection: a resume that let go of the
// lock between the two would then stand in line for it behind a writer.
func TestStressResumedStreamsLoseNothingBesideWriters(t *testing.T) {
	const writers, rounds, consumers, readers, reads = 4, 120, 3, 4, 200
	const total = writers * rounds * 3
	synctest.Test(t, func(t *testing.T) {
		j := newTestJournal(t, Options{StreamBuffer: total})
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		// A credit lets a writer record one round of three events, and has
		// each reader take the journal's lock reads times. Before each
		// connection the first consumer grants the rounds that hold the
		// events it will read; once it ends, the writers run free. Readers
		// wait for a credit, not spin, so the bubble's clock can still run
		// out a stream that stalls.
		credits := make(chan struct{}, total)
		busy := make(chan struct{}, readers*total)
		defer close(busy)
		for range readers {
			go func() {
				for range busy {
					for range reads {
						j.NextID()
					}
				}
			}()
		}
		granted := uint64(0)
		grant := func(events uint64) {
			for range readers {
				busy <- struct{}{}
			}
			for ; 3*granted < events; granted++ {
				credits <- struct{}{}
			}
		}
		seqs := make([][]ref.EventID, consumers+1)
		var wg sync.WaitGroup
		reference := j.Stream(ctx, Filter{}, 0)
		wg.Go(func() { seqs[consumers], _ = follow(t, reference, total) })
		for c := range consumers {
			if c > 0 {
				consume := resuming(ctx, t, j, total, nil)
				wg.Go(func() { seqs[c] = consume() })
				continue
			}
			consume := resuming(ctx, t, j, total, grant)
			wg.Go(func() {
				defer close(credits)
				seqs[c] = consume()
			})
		}
		stressWrite(t, j, writers, rounds, func() { <-credits })
		wg.Wait()
		if t.Failed() {
			return
		}
		order := seqs[consumers]
		for c, seq := range seqs[:consumers] {
			if !slices.Equal(seq, order) {
				t.Fatalf("resuming consumer %d read a different sequence than a stream that never reconnected (%d and %d events)", c, len(seq), len(order))
			}
		}
	})
}
