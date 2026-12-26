package logs_test

import (
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/logsapi"
)

// allocated is the heap bytes one call to fn allocates.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// inUse is the heap bytes still reachable after a collection.
func inUse() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// lines is a batch of n events stamped ts.
func lines(n int, ts int64) []logsapi.InputLogEvent {
	batch := make([]logsapi.InputLogEvent, n)
	for i := range batch {
		batch[i] = event(ts, "line "+strconv.Itoa(i))
	}
	return batch
}

// putToEmptyStreams is the heap bytes put allocates storing a batch in a
// new stream of group g, averaged over sample streams.
func putToEmptyStreams(h *harness, sample uint64, put func(stream string)) uint64 {
	h.Helper()
	var total uint64
	for i := range sample {
		name := "empty-" + strconv.FormatUint(i, 10)
		h.stream("g", name)
		total += allocated(func() { put(name) })
	}
	return total / sample
}

// count pages through a stream from the head and returns how many events
// it holds.
func (h *harness) count(group, stream string) int {
	h.Helper()
	in := &logsapi.GetLogEventsInput{LogGroupName: new(group), LogStreamName: stream, StartFromHead: new(true)}
	held := 0
	for page := h.get(in); len(page.Events) > 0; page = h.get(in) {
		held += len(page.Events)
		in.NextToken = page.NextForwardToken
	}
	return held
}

// A batch that sorts after the stream's newest event, the usual one, is
// appended: the put copies none of the events already stored, so a put to
// a long stream costs what a put to an empty one costs and filling a
// stream is linear. The events here share one timestamp, so they are in
// order by ingestion alone. A function's lines arrive the same way, a
// batch for each invocation of an environment. A copy of the stream per
// put would allocate about 500 KB here, 40 bytes an event, far past the 4x
// margin.
func TestPutCostDoesNotGrowWithTheStream(t *testing.T) {
	const depth, fill, batch, sample = 10_000, 1_000, 10, 500
	for _, tt := range []struct {
		name string
		put  func(h *harness, stream string, events []logsapi.InputLogEvent)
	}{
		{"PutLogEvents", func(h *harness, stream string, events []logsapi.InputLogEvent) { h.put("g", stream, events...) }},
		{"PutLogEventsInternal", func(h *harness, stream string, events []logsapi.InputLogEvent) { h.feed("g", stream, events...) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			run(t, func(h *harness) {
				h.group("g")
				now := h.now()
				ten := lines(batch, now)
				empty := putToEmptyStreams(h, sample, func(stream string) { tt.put(h, stream, ten) })

				h.stream("g", "long")
				for range depth / fill {
					tt.put(h, "long", lines(fill, now))
				}
				var long uint64
				for range sample {
					long += allocated(func() { tt.put(h, "long", ten) })
				}
				long /= sample
				if long > 4*empty {
					h.Errorf("a put of %d events to a stream of %d allocates %d bytes, one to an empty stream %d: puts copy the stream", batch, depth, long, empty)
				}
				if held, want := h.count("g", "long"), depth+sample*batch; held != want {
					h.Errorf("the stream holds %d events, want the %d put", held, want)
				}
			})
		})
	}
}

// A batch that sorts into the stream is merged into a new array, and that
// array has the room past its events that append leaves, so the in-order
// put that follows a late one appends instead of copying the stream a
// second time. Two writers of one stream whose clocks are a millisecond
// apart alternate like that.
func TestPutAfterALateBatchCopiesNothing(t *testing.T) {
	const depth, fill, batch, sample = 10_000, 1_000, 10, 200
	run(t, func(h *harness) {
		h.group("g")
		now := h.now()
		ten, late := lines(batch, now), lines(batch, now-1)
		empty := putToEmptyStreams(h, sample, func(stream string) { h.put("g", stream, ten...) })

		h.stream("g", "long")
		for range depth / fill {
			h.put("g", "long", lines(fill, now)...)
		}
		var inOrder uint64
		for range sample {
			h.put("g", "long", late...)
			inOrder += allocated(func() { h.put("g", "long", ten...) })
		}
		inOrder /= sample
		if inOrder > 4*empty {
			h.Errorf("a put of %d events in order, after a late batch to a stream of %d, allocates %d bytes, one to an empty stream %d: the put after a merge copies the stream", batch, depth, inOrder, empty)
		}
		if held, want := h.count("g", "long"), depth+2*sample*batch; held != want {
			h.Errorf("the stream holds %d events, want the %d put", held, want)
		}
	})
}

// Retention frees the events it drops as it drops them, with no put to
// follow: a stream's array is replaced once it holds as many dropped
// events as live ones, whether the events expire together, as when a test
// advances the clock, or a few at a sweep, as they do while the clock runs.
// So the heap falls by at least the message bytes of the events dropped,
// less one dropped event for each live one.
func TestRetentionFreesTheEventsItDrops(t *testing.T) {
	const batches, perBatch, size, few = 40, 250, 1000, 4
	for _, tt := range []struct {
		name string
		// expire advances the clock from the millisecond after the last
		// batch's until only live batches are left.
		expire func(h *harness)
		live   int
		// freed is the least the heap falls by, in bytes.
		freed uint64
	}{
		{"together", func(h *harness) { h.advance(day) }, 0, batches * perBatch * size},
		{"a few at a sweep", func(h *harness) {
			h.advance(day - batches*time.Millisecond)
			for range batches - few - 1 {
				h.advance(time.Millisecond)
			}
		}, few, (batches - 2*few) * perBatch * size},
	} {
		t.Run(tt.name, func(t *testing.T) {
			run(t, func(h *harness) {
				h.group("g")
				h.stream("g", "s")
				must(h, logsapi.OpPutRetentionPolicy, &logsapi.PutRetentionPolicyInput{LogGroupName: "g", RetentionInDays: 1})
				// A batch for each millisecond, so each expires alone.
				for b := range batches {
					now := h.now()
					events := make([]logsapi.InputLogEvent, perBatch)
					for i := range events {
						events[i] = event(now, strconv.Itoa(b*perBatch+i)+strings.Repeat("x", size))
					}
					h.put("g", "s", events...)
					h.advance(time.Millisecond)
				}
				full := inUse()
				tt.expire(h)
				after := inUse()

				if got, want := h.count("g", "s"), tt.live*perBatch; got != want {
					h.Fatalf("the stream holds %d events after expiry, want %d", got, want)
				}
				if after+tt.freed > full {
					h.Errorf("dropping %d of %d events took the heap from %d to %d bytes, want it at least %d lower: the stream keeps the events retention dropped", (batches-tt.live)*perBatch, batches*perBatch, full, after, tt.freed)
				}
			})
		})
	}
}
