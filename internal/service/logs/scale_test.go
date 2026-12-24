package logs_test

import (
	"runtime"
	"strconv"
	"testing"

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

// lines is a batch of n events stamped ts.
func lines(n int, ts int64) []logsapi.InputLogEvent {
	batch := make([]logsapi.InputLogEvent, n)
	for i := range batch {
		batch[i] = event(ts, "line "+strconv.Itoa(i))
	}
	return batch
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
				var empty uint64
				for i := range sample {
					name := "empty-" + strconv.Itoa(i)
					h.stream("g", name)
					empty += allocated(func() { tt.put(h, name, ten) })
				}
				empty /= sample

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

				in := &logsapi.GetLogEventsInput{LogGroupName: new("g"), LogStreamName: "long", StartFromHead: new(true)}
				held := 0
				for page := h.get(in); len(page.Events) > 0; page = h.get(in) {
					held += len(page.Events)
					in.NextToken = page.NextForwardToken
				}
				if want := depth + sample*batch; held != want {
					h.Errorf("the stream holds %d events, want the %d put", held, want)
				}
			})
		})
	}
}
