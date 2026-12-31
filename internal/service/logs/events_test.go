package logs_test

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/api/logsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/service/logs"
)

const day = 24 * time.Hour

func (h *harness) get(in *logsapi.GetLogEventsInput) *logsapi.GetLogEventsOutput {
	h.Helper()
	return must(h, logsapi.OpGetLogEvents, in)
}

// all reads a stream from the head in one page.
func (h *harness) all(group, stream string) []string {
	h.Helper()
	return messages(h.get(&logsapi.GetLogEventsInput{LogGroupName: new(group), LogStreamName: stream, StartFromHead: new(true)}).Events)
}

func TestPutLogEventsStoresEventsInTimestampOrder(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g")
		h.stream("g", "s")
		now := h.now()
		first := h.put("g", "s", event(now-10, "b"), event(now, "d"))
		if val(first.NextSequenceToken) == "<nil>" || len(*first.NextSequenceToken) != 56 {
			h.Errorf("nextSequenceToken = %q, want 56 digits", val(first.NextSequenceToken))
		}
		if first.RejectedLogEventsInfo != nil {
			h.Errorf("rejectedLogEventsInfo = %+v for a valid batch", first.RejectedLogEventsInfo)
		}
		// A later batch may hold earlier events; reads follow timestamps. The
		// sequence token sent is ignored (secrets-logs-events-alarms.md 3.3).
		must(h, logsapi.OpPutLogEvents, &logsapi.PutLogEventsInput{
			LogGroupName: "g", LogStreamName: "s", SequenceToken: new("stale"),
			LogEvents: []logsapi.InputLogEvent{event(now-20, "a"), event(now-5, "c")},
		})
		if got := h.all("g", "s"); strings.Join(got, "") != "abcd" {
			h.Errorf("events = %v, want a b c d", got)
		}
		s := must(h, logsapi.OpDescribeLogStreams, &logsapi.DescribeLogStreamsInput{LogGroupName: new("g")}).LogStreams[0]
		if *s.FirstEventTimestamp != now-20 || *s.LastEventTimestamp != now || *s.LastIngestionTime != now {
			h.Errorf("stream times = first %d last %d ingestion %d", *s.FirstEventTimestamp, *s.LastEventTimestamp, *s.LastIngestionTime)
		}
	})
}

// reload takes the service through a snapshot round trip: export, reset,
// import and re-arming the retention timers.
func (h *harness) reload() {
	h.Helper()
	sections, err := h.svc.Export()
	if err != nil {
		h.Fatal(err)
	}
	h.Kernel.Timers().Scheduler().Clear()
	h.svc.Reset(kernel.ResetScope{})
	if err := h.svc.Import(sections); err != nil {
		h.Fatal(err)
	}
	h.svc.Rearm(h.Clock.Now())
}

// Reads list events by timestamp, then by ingestion, however the events
// were stored: a batch that sorts after its stream's newest event is
// appended to the stream and one that sorts into it is merged, while
// retention trims the streams and a snapshot reloads them in between.
// After every step GetLogEvents, FilterLogEvents and each stream's first
// and last event timestamps agree with the events put and not yet expired.
func TestReadsFollowPositionAcrossPutsExpiryAndReload(t *testing.T) {
	run(t, func(h *harness) {
		groups := 0
		streams := []string{"a", "b"}
		rapid.Check(bubbleTB{h.T}, func(t *rapid.T) {
			groups++
			f := pagingFixture{group: fmt.Sprintf("g-%d", groups)}
			h.group(f.group)
			for _, s := range streams {
				h.stream(f.group, s)
			}
			must(h, logsapi.OpPutRetentionPolicy, &logsapi.PutRetentionPolicyInput{LogGroupName: f.group, RetentionInDays: 1})
			put := 0
			for range rapid.IntRange(1, 12).Draw(t, "steps") {
				switch step := rapid.SampledFrom([]string{"append", "merge", "merge", "advance", "reload"}).Draw(t, "step"); step {
				case "append", "merge":
					stream := rapid.SampledFrom(streams).Draw(t, "stream")
					// An appended batch is stamped now, after every stored
					// event; a merged one anywhere in the last 15 ms.
					offsets := rapid.SliceOfN(rapid.Int64Range(0, 15), 1, 6).Draw(t, "offsets")
					slices.Sort(offsets)
					now := h.now()
					batch := make([]logsapi.InputLogEvent, len(offsets))
					for i, off := range offsets {
						e := stored{stream: stream, ts: now - 15 + off, message: fmt.Sprintf("e%d", put), order: put}
						if step == "append" {
							e.ts = now
						}
						put++
						f.events = append(f.events, e)
						batch[i] = event(e.ts, e.message)
					}
					if out := h.put(f.group, stream, batch...); out.RejectedLogEventsInfo != nil {
						t.Fatalf("PutLogEvents rejected events of a batch inside the windows: %+v", out.RejectedLogEventsInfo)
					}
				case "advance":
					h.advance(rapid.SampledFrom([]time.Duration{time.Millisecond, 8 * time.Millisecond, day - 8*time.Millisecond, day}).Draw(t, "by"))
					now := h.now()
					f.events = slices.DeleteFunc(f.events, func(e stored) bool { return e.ts+day.Milliseconds() <= now })
				case "reload":
					h.reload()
				}

				all := must(h, logsapi.OpFilterLogEvents, &logsapi.FilterLogEventsInput{LogGroupName: new(f.group)})
				if got, want := filteredMessages(all.Events), f.listing(func(stored) bool { return true }); !slices.Equal(got, want) {
					t.Fatalf("FilterLogEvents = %v, want %v", got, want)
				}
				described := must(h, logsapi.OpDescribeLogStreams, &logsapi.DescribeLogStreamsInput{LogGroupName: new(f.group)}).LogStreams
				for i, s := range streams {
					want := f.listing(func(e stored) bool { return e.stream == s })
					if got := h.all(f.group, s); !slices.Equal(got, want) {
						t.Fatalf("GetLogEvents of stream %s = %v, want %v", s, got, want)
					}
					var first, last *int64
					if held := slices.DeleteFunc(slices.Clone(f.events), func(e stored) bool { return e.stream != s }); len(held) > 0 {
						byTime := func(a, b stored) int { return cmp.Compare(a.ts, b.ts) }
						first, last = new(slices.MinFunc(held, byTime).ts), new(slices.MaxFunc(held, byTime).ts)
					}
					if got := described[i]; !equalMillis(got.FirstEventTimestamp, first) || !equalMillis(got.LastEventTimestamp, last) {
						t.Fatalf("stream %s spans %s to %s, want %s to %s", s, millisText(got.FirstEventTimestamp), millisText(got.LastEventTimestamp), millisText(first), millisText(last))
					}
				}
			}
		})
	})
}

// equalMillis reports whether two optional timestamps agree.
func equalMillis(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// millisText reads an optional timestamp as "<nil>" when it is absent.
func millisText(p *int64) string {
	if p == nil {
		return "<nil>"
	}
	return strconv.FormatInt(*p, 10)
}

func TestPutLogEventsBatchRules(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g")
		h.stream("g", "s")
		now := h.now()
		// AWS's recorded input: the order check fires although the second
		// event is also outside a window.
		_, err := call(h, logsapi.OpPutLogEvents, &logsapi.PutLogEventsInput{
			LogGroupName: "g", LogStreamName: "s", LogEvents: []logsapi.InputLogEvent{event(now, "a"), event(now-int64(2*day/time.Millisecond), "b")},
		})
		wantError(h.T, err, "InvalidParameterException", "Log events in a single PutLogEvents request must be in chronological order.")

		_, err = call(h, logsapi.OpPutLogEvents, &logsapi.PutLogEventsInput{
			LogGroupName: "g", LogStreamName: "s", LogEvents: []logsapi.InputLogEvent{event(now-int64(25*time.Hour/time.Millisecond), "a"), event(now, "b")},
		})
		wantError(h.T, err, "InvalidParameterException", "The batch of log events in a single PutLogEvents request cannot span more than 24 hours.")

		big := strings.Repeat("x", 1_048_576-26)
		_, err = call(h, logsapi.OpPutLogEvents, &logsapi.PutLogEventsInput{
			LogGroupName: "g", LogStreamName: "s", LogEvents: []logsapi.InputLogEvent{event(now, big), event(now, "y")},
		})
		wantError(h.T, err, "InvalidParameterException", "Upload too large: 1048603 bytes exceeds limit of 1048576")
		h.put("g", "s", event(now, big))

		_, err = call(h, logsapi.OpPutLogEvents, &logsapi.PutLogEventsInput{LogGroupName: "g", LogStreamName: "missing", LogEvents: []logsapi.InputLogEvent{event(now, "a")}})
		wantError(h.T, err, "ResourceNotFoundException", "The specified log stream does not exist.")
		_, err = call(h, logsapi.OpPutLogEvents, &logsapi.PutLogEventsInput{LogGroupName: "missing", LogStreamName: "s", LogEvents: []logsapi.InputLogEvent{event(now, "a")}})
		wantError(h.T, err, "ResourceNotFoundException", "The specified log group does not exist.")
	})
}

// Rejected events are reported by index and the rest stored: too old is an
// exclusive end index, too new an inclusive start index
// (secrets-logs-events-alarms.md 3.3).
func TestPutLogEventsReportsRejectedEvents(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g")
		h.stream("g", "s")
		now := h.now()
		ms := func(d time.Duration) int64 { return int64(d / time.Millisecond) }
		out := h.put("g", "s",
			event(now-ms(30*day), "old"),
			event(now-ms(15*day), "old"),
			event(now, "kept"),
			event(now+ms(3*time.Hour), "new"),
		)
		info := out.RejectedLogEventsInfo
		switch {
		case info == nil:
			h.Fatal("no rejectedLogEventsInfo")
		case info.TooOldLogEventEndIndex == nil || *info.TooOldLogEventEndIndex != 2:
			h.Errorf("tooOldLogEventEndIndex = %v, want 2", info.TooOldLogEventEndIndex)
		case info.TooNewLogEventStartIndex == nil || *info.TooNewLogEventStartIndex != 3:
			h.Errorf("tooNewLogEventStartIndex = %v, want 3", info.TooNewLogEventStartIndex)
		case info.ExpiredLogEventEndIndex != nil:
			h.Errorf("expiredLogEventEndIndex = %d without a retention policy", *info.ExpiredLogEventEndIndex)
		}
		if got := h.all("g", "s"); !slices.Equal(got, []string{"kept"}) {
			h.Errorf("stored = %v, want only the valid event", got)
		}

		// An event exactly one day old has outlived a 1-day retention; the
		// batch spans 24 hours, which the span rule still admits.
		must(h, logsapi.OpPutRetentionPolicy, &logsapi.PutRetentionPolicyInput{LogGroupName: "g", RetentionInDays: 1})
		out = h.put("g", "s", event(now-ms(day), "expired"), event(now, "kept"))
		if info := out.RejectedLogEventsInfo; info == nil || info.ExpiredLogEventEndIndex == nil || *info.ExpiredLogEventEndIndex != 1 {
			h.Errorf("rejectedLogEventsInfo = %+v, want expiredLogEventEndIndex 1", info)
		}
	})
}

// The 24-hour span covers every event inside the 14-day and 2-hour windows
// (PutLogEvents documentation), so an event retention would expire still
// widens it, and the batch fails whole.
func TestPutLogEventsSpanCountsRetentionExpiredEvents(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g")
		h.stream("g", "s")
		must(h, logsapi.OpPutRetentionPolicy, &logsapi.PutRetentionPolicyInput{LogGroupName: "g", RetentionInDays: 1})
		now := h.now()
		_, err := call(h, logsapi.OpPutLogEvents, &logsapi.PutLogEventsInput{
			LogGroupName: "g", LogStreamName: "s", LogEvents: []logsapi.InputLogEvent{event(now-int64(3*day/time.Millisecond), "expired"), event(now, "valid")},
		})
		wantError(h.T, err, "InvalidParameterException", "The batch of log events in a single PutLogEvents request cannot span more than 24 hours.")
		if got := h.all("g", "s"); len(got) != 0 {
			h.Errorf("stored after a refused batch = %v", got)
		}
	})
}

// GetLogEvents and FilterLogEvents are not supported on INFREQUENT_ACCESS
// groups (CloudWatch_Logs_Log_Classes.html); events still arrive.
func TestInfrequentAccessGroupsRefuseEventReads(t *testing.T) {
	run(t, func(h *harness) {
		must(h, logsapi.OpCreateLogGroup, &logsapi.CreateLogGroupInput{LogGroupName: "ia", LogGroupClass: new(logsapi.LogGroupClassInfrequentAccess)})
		h.stream("ia", "s")
		h.put("ia", "s", event(h.now(), "stored"))

		_, err := call(h, logsapi.OpGetLogEvents, &logsapi.GetLogEventsInput{LogGroupName: new("ia"), LogStreamName: "s"})
		wantError(h.T, err, "InvalidParameterException", "GetLogEvents is not supported for log groups in the INFREQUENT_ACCESS log class. Use CloudWatch Logs Insights instead.")
		_, err = call(h, logsapi.OpFilterLogEvents, &logsapi.FilterLogEventsInput{LogGroupName: new("ia")})
		wantError(h.T, err, "InvalidParameterException", "FilterLogEvents is not supported for log groups in the INFREQUENT_ACCESS log class. Use CloudWatch Logs Insights instead.")
	})
}

// The 2-hour and 14-day windows judge a timestamp that containers stamp with
// wall time, so an event inside them by either clock is stored
// (lambda-runtime-contract.md 3).
func TestWindowsAcceptAnEventValidByEitherClock(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g")
		h.stream("g", "s")
		wall := h.now()
		h.advance(30 * day)
		emu := h.now()
		// Valid against the emulator clock, 30 days ahead of wall time.
		if out := h.put("g", "s", event(emu, "emulator")); out.RejectedLogEventsInfo != nil {
			h.Errorf("an event at emulator now was rejected: %+v", out.RejectedLogEventsInfo)
		}
		// Valid against wall time, 30 days behind the emulator clock.
		if out := h.put("g", "s", event(wall, "wall")); out.RejectedLogEventsInfo != nil {
			h.Errorf("an event at wall now was rejected: %+v", out.RejectedLogEventsInfo)
		}
		// Too new by both.
		if out := h.put("g", "s", event(emu+int64(3*time.Hour/time.Millisecond), "x")); out.RejectedLogEventsInfo == nil {
			h.Error("an event 3 hours past both clocks was stored")
		}
		// Between the two windows: too new by wall time, too old by the
		// emulator clock, so valid by neither.
		out := h.put("g", "s", event(wall+int64(10*day/time.Millisecond), "gap"))
		if info := out.RejectedLogEventsInfo; info == nil || info.TooOldLogEventEndIndex == nil || *info.TooOldLogEventEndIndex != 1 {
			h.Errorf("an event 10 days past wall time, 20 days before the emulator clock: rejected = %+v, want tooOldLogEventEndIndex 1", out.RejectedLogEventsInfo)
		}
		if got := h.all("g", "s"); !slices.Equal(got, []string{"wall", "emulator"}) {
			h.Errorf("stored = %v", got)
		}
	})
}

// The reads name the group they address, by name or by ARN, as the call's
// resource, so the journal, fault rules and the access recorder see it:
// GetLogEvents its stream, FilterLogEvents, DescribeLogStreams and
// ListTagsForResource the group.
func TestReadsNameTheirGroupAsTheCallResource(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g")
		h.stream("g", "s")
		const group = "arn:aws:logs:us-east-1:000000000000:log-group:g"
		must(h, logsapi.OpGetLogEvents, &logsapi.GetLogEventsInput{LogGroupName: new("g"), LogStreamName: "s"})
		must(h, logsapi.OpFilterLogEvents, &logsapi.FilterLogEventsInput{LogGroupIdentifier: new(group)})
		must(h, logsapi.OpDescribeLogStreams, &logsapi.DescribeLogStreamsInput{LogGroupName: new("g")})
		must(h, logsapi.OpListTagsForResource, &logsapi.ListTagsForResourceInput{ResourceArn: group})
		for _, c := range []struct {
			op       ref.OperationID
			resource string
		}{
			{logsapi.OpGetLogEvents.Descriptor().ID, group + ":log-stream:s"},
			{logsapi.OpFilterLogEvents.Descriptor().ID, group},
			{logsapi.OpDescribeLogStreams.Descriptor().ID, group},
			{logsapi.OpListTagsForResource.Descriptor().ID, group},
		} {
			if n := len(h.Journal.Query(journal.Filter{Operation: c.op, ResourceGlob: c.resource}).Events); n != 1 {
				t.Errorf("%d %s calls name %s, want 1", n, c.op.Name, c.resource)
			}
		}
	})
}

// Retention expires events on the emulator clock: advancing past an event's
// timestamp plus the retention period removes it.
func TestRetentionExpiresEventsUnderAdvance(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g")
		h.stream("g", "s")
		start := h.now()
		h.put("g", "s", event(start, "first"))
		must(h, logsapi.OpPutRetentionPolicy, &logsapi.PutRetentionPolicyInput{LogGroupName: "g", RetentionInDays: 1})
		h.advance(12 * time.Hour)
		h.put("g", "s", event(h.now(), "second"))

		h.advance(12*time.Hour - time.Millisecond)
		if got := h.all("g", "s"); !slices.Equal(got, []string{"first", "second"}) {
			h.Errorf("just before expiry = %v", got)
		}
		h.advance(time.Millisecond)
		if got := h.all("g", "s"); !slices.Equal(got, []string{"second"}) {
			h.Errorf("at the first expiry = %v", got)
		}
		h.advance(12 * time.Hour)
		if got := h.all("g", "s"); len(got) != 0 {
			h.Errorf("after the second expiry = %v", got)
		}
		if armed := retentionTimers(h); len(armed) != 0 {
			h.Errorf("a group without events keeps retention timers %v", armed)
		}

		// Clearing the policy disarms the timer; nothing expires.
		h.put("g", "s", event(h.now(), "kept"))
		must(h, logsapi.OpDeleteRetentionPolicy, &logsapi.DeleteRetentionPolicyInput{LogGroupName: "g"})
		h.advance(10 * day)
		if got := h.all("g", "s"); !slices.Equal(got, []string{"kept"}) {
			h.Errorf("without retention = %v", got)
		}
	})
}

// A snapshot round trip keeps retention: Rearm rebuilds the timer from the
// stored events.
func TestRearmRebuildsRetentionTimers(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g")
		h.stream("g", "s")
		h.put("g", "s", event(h.now(), "e"))
		must(h, logsapi.OpPutRetentionPolicy, &logsapi.PutRetentionPolicyInput{LogGroupName: "g", RetentionInDays: 3})
		want := retentionTimers(h)
		h.reload()
		if got := retentionTimers(h); !slices.Equal(got, want) || len(got) != 1 {
			h.Errorf("after Rearm = %v, want %v", got, want)
		}
		h.advance(3 * day)
		if got := h.all("g", "s"); len(got) != 0 {
			h.Errorf("after expiry = %v", got)
		}
	})
}

func retentionTimers(h *harness) []clock.Armed {
	var out []clock.Armed
	for _, a := range h.Kernel.Timers().Scheduler().Snapshot() {
		if a.Key.Kind == logs.TimerRetention {
			out = append(out, a)
		}
	}
	return out
}

// PutLogEventsInternal stores the emulator's own lines without the client
// windows (ARCHITECTURE.md 14.6).
func TestPutLogEventsInternalBypassesTheWindows(t *testing.T) {
	run(t, func(h *harness) {
		h.group("/aws/lambda/fn")
		h.stream("/aws/lambda/fn", "2000/01/01/[$LATEST]abc")
		old := h.now() - int64(20*day/time.Millisecond)
		h.feed("/aws/lambda/fn", "2000/01/01/[$LATEST]abc", event(old, "START"))
		if got := h.all("/aws/lambda/fn", "2000/01/01/[$LATEST]abc"); !slices.Equal(got, []string{"START"}) {
			h.Errorf("stored = %v", got)
		}
	})
}

func TestGetLogEventsTokens(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g")
		h.stream("g", "s")
		now := h.now()
		h.put("g", "s", event(now-3, "a"), event(now-2, "b"), event(now-1, "c"))

		// The default reads the newest events, in ascending order.
		tail := h.get(&logsapi.GetLogEventsInput{LogGroupName: new("g"), LogStreamName: "s", Limit: new(int32(2))})
		if got := messages(tail.Events); !slices.Equal(got, []string{"b", "c"}) {
			h.Errorf("default page = %v, want the newest two", got)
		}
		for _, tok := range []*string{tail.NextForwardToken, tail.NextBackwardToken} {
			dir, digits, ok := strings.Cut(val(tok), "/")
			if !ok || dir != "f" && dir != "b" || len(digits) != 96 || strings.Trim(digits, "0123456789") != "" {
				h.Errorf("token = %s, want f/ or b/, the 56-digit position, the 20-digit listing fingerprint and the 20-digit issue stamp", val(tok))
			}
		}
		// Past the end a new token comes back, then that same token
		// (testdata/parity/logs/R10/05-get-page-4.json, -5.json).
		end := h.get(&logsapi.GetLogEventsInput{LogGroupName: new("g"), LogStreamName: "s", NextToken: tail.NextForwardToken, StartFromHead: new(true)})
		if len(end.Events) != 0 || end.NextForwardToken == nil || *end.NextForwardToken == val(tail.NextForwardToken) {
			h.Errorf("past the end = %v, token %s, want none and a token other than %s", messages(end.Events), val(end.NextForwardToken), val(tail.NextForwardToken))
		}
		settled := h.get(&logsapi.GetLogEventsInput{LogGroupName: new("g"), LogStreamName: "s", NextToken: end.NextForwardToken, StartFromHead: new(true)})
		if len(settled.Events) != 0 || val(settled.NextForwardToken) != val(end.NextForwardToken) {
			h.Errorf("at the end = %v, token %s, want none and %s", messages(settled.Events), val(settled.NextForwardToken), val(end.NextForwardToken))
		}
		// endTime is exclusive, startTime inclusive.
		mid := h.get(&logsapi.GetLogEventsInput{LogGroupName: new("g"), LogStreamName: "s", StartTime: new(now - 2), EndTime: new(now - 1), StartFromHead: new(true)})
		if got := messages(mid.Events); !slices.Equal(got, []string{"b"}) {
			h.Errorf("[now-2, now-1) = %v, want b", got)
		}
		_, err := call(h, logsapi.OpGetLogEvents, &logsapi.GetLogEventsInput{LogGroupName: new("g"), LogStreamName: "s", NextToken: new("f/123")})
		wantError(h.T, err, "InvalidParameterException", "The specified nextToken is invalid.")
		_, err = call(h, logsapi.OpGetLogEvents, &logsapi.GetLogEventsInput{LogGroupName: new("g"), LogStreamName: "s", Limit: new(int32(10001))})
		wantError(h.T, err, "InvalidParameterException", "1 validation error detected: Value '10001' at 'limit' failed to satisfy constraint: Member must have value less than or equal to 10000")
		_, err = call(h, logsapi.OpGetLogEvents, &logsapi.GetLogEventsInput{LogGroupName: new("g"), LogStreamName: "missing"})
		wantError(h.T, err, "ResourceNotFoundException", "The specified log stream does not exist.")
	})
}

// Tailing a stream that starts empty: the forward token of the default read
// returns the events that arrive after it.
func TestGetLogEventsForwardTokenOfAnEmptyStreamTails(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g")
		h.stream("g", "s")
		empty := h.get(&logsapi.GetLogEventsInput{LogGroupName: new("g"), LogStreamName: "s"})
		if len(empty.Events) != 0 {
			h.Fatalf("empty stream page = %v", messages(empty.Events))
		}
		h.put("g", "s", event(h.now(), "first"))
		next := h.get(&logsapi.GetLogEventsInput{LogGroupName: new("g"), LogStreamName: "s", NextToken: empty.NextForwardToken, StartFromHead: new(true)})
		if got := messages(next.Events); !slices.Equal(got, []string{"first"}) {
			h.Errorf("following the empty page's forward token = %v, want [first]", got)
		}
	})
}

// FilterLogEvents with startFromHead=false and no startTime returns the
// newest matching events first, as AWS's "most recent events in reverse
// order" example does; only a startTime before 2024-01-01 is refused.
func TestFilterLogEventsReadsBackwardWithoutAStartTime(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g")
		h.stream("g", "s")
		now := h.now()
		h.put("g", "s", event(now-3, "ERROR a"), event(now-2, "INFO b"), event(now-1, "ERROR c"))

		out := must(h, logsapi.OpFilterLogEvents, &logsapi.FilterLogEventsInput{
			LogGroupName: new("g"), FilterPattern: new("ERROR"), StartFromHead: new(false), Limit: new(int32(100)),
		})
		if got := filteredMessages(out.Events); !slices.Equal(got, []string{"ERROR c", "ERROR a"}) {
			h.Errorf("backward without startTime = %v, want the newest first", got)
		}

		floor := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
		must(h, logsapi.OpFilterLogEvents, &logsapi.FilterLogEventsInput{LogGroupName: new("g"), StartFromHead: new(false), StartTime: new(floor)})
		_, err := call(h, logsapi.OpFilterLogEvents, &logsapi.FilterLogEventsInput{LogGroupName: new("g"), StartFromHead: new(false), StartTime: new(floor - 1)})
		wantError(h.T, err, "InvalidParameterException", "startFromHead=false does not accept a startTime before 2024-01-01T00:00:00Z.")
	}, kerneltest.Mode(clock.Frozen{At: clock.FromWire(backwardEra)}))
}

// Every paging token expires 24 hours after it is issued on the emulator
// clock, as AWS documents for GetLogEvents and FilterLogEvents tokens: until
// then it reads the next page, from then on it is refused as invalid.
func TestPagingTokensExpireAfter24Hours(t *testing.T) {
	run(t, func(h *harness) {
		h.group("g1")
		h.group("g2")
		h.stream("g1", "a")
		h.stream("g1", "b")
		now := h.now()
		h.put("g1", "a", event(now-2, "x"), event(now-1, "y"))

		// Each pager reads one item per page and returns the next token.
		one := new(int32(1))
		pagers := map[string]func(token *string) (*string, *awserr.Error){
			"GetLogEvents": func(token *string) (*string, *awserr.Error) {
				out, err := call(h, logsapi.OpGetLogEvents, &logsapi.GetLogEventsInput{LogGroupName: new("g1"), LogStreamName: "a", StartFromHead: new(true), Limit: one, NextToken: token})
				if err != nil {
					return nil, err
				}
				return out.NextForwardToken, nil
			},
			"FilterLogEvents": func(token *string) (*string, *awserr.Error) {
				out, err := call(h, logsapi.OpFilterLogEvents, &logsapi.FilterLogEventsInput{LogGroupName: new("g1"), Limit: one, NextToken: token})
				if err != nil {
					return nil, err
				}
				return out.NextToken, nil
			},
			"DescribeLogGroups": func(token *string) (*string, *awserr.Error) {
				out, err := call(h, logsapi.OpDescribeLogGroups, &logsapi.DescribeLogGroupsInput{Limit: one, NextToken: token})
				if err != nil {
					return nil, err
				}
				return out.NextToken, nil
			},
			"DescribeLogStreams": func(token *string) (*string, *awserr.Error) {
				out, err := call(h, logsapi.OpDescribeLogStreams, &logsapi.DescribeLogStreamsInput{LogGroupName: new("g1"), Limit: one, NextToken: token})
				if err != nil {
					return nil, err
				}
				return out.NextToken, nil
			},
		}
		issued := map[string]*string{}
		for name, page := range pagers {
			next, err := page(nil)
			if err != nil || next == nil {
				h.Fatalf("%s first page: token %s, error %v; want a token", name, val(next), err)
			}
			issued[name] = next
		}

		h.advance(day - time.Millisecond)
		for name, page := range pagers {
			if _, err := page(issued[name]); err != nil {
				h.Errorf("%s token just before 24 hours = %s %q, want the next page", name, err.ID.JSONType, err.Message)
			}
		}
		h.advance(time.Millisecond)
		for name, page := range pagers {
			_, err := page(issued[name])
			if err == nil || err.ID.JSONType != "InvalidParameterException" || err.Message != "The specified nextToken is invalid." {
				h.Errorf("%s token at 24 hours = %v, want InvalidParameterException \"The specified nextToken is invalid.\"", name, err)
			}
		}
	}, kerneltest.Mode(clock.Frozen{At: clock.FromWire(backwardEra)}))
}

// A paging token reads only the listing that issued it. AWS refuses a token
// from another operation, group, stream or account with "The specified
// nextToken is invalid." (test_get_log_events_invalid_token,
// test_filter_log_events_unknown_token), so a client that mixes tokens up
// fails here as it does on AWS instead of reading a wrong page.
func TestPagingTokensReadOnlyTheirOwnListing(t *testing.T) {
	run(t, func(h *harness) {
		populate := func() {
			h.Helper()
			now := h.now()
			for _, g := range []string{"g1", "g2"} {
				h.group(g)
				h.stream(g, "a")
				h.stream(g, "b")
				h.put(g, "a", event(now-2, "x"), event(now-1, "y"))
			}
		}
		one := new(int32(1))
		type pager func(token *string) (*string, *awserr.Error)
		get := func(group, stream string) pager {
			return func(token *string) (*string, *awserr.Error) {
				out, err := call(h, logsapi.OpGetLogEvents, &logsapi.GetLogEventsInput{LogGroupName: new(group), LogStreamName: stream, StartFromHead: new(true), Limit: one, NextToken: token})
				if err != nil {
					return nil, err
				}
				return out.NextForwardToken, nil
			}
		}
		filter := func(group string) pager {
			return func(token *string) (*string, *awserr.Error) {
				out, err := call(h, logsapi.OpFilterLogEvents, &logsapi.FilterLogEventsInput{LogGroupName: new(group), Limit: one, NextToken: token})
				if err != nil {
					return nil, err
				}
				return out.NextToken, nil
			}
		}
		streams := func(group string) pager {
			return func(token *string) (*string, *awserr.Error) {
				out, err := call(h, logsapi.OpDescribeLogStreams, &logsapi.DescribeLogStreamsInput{LogGroupName: new(group), Limit: one, NextToken: token})
				if err != nil {
					return nil, err
				}
				return out.NextToken, nil
			}
		}
		pagers := map[string]pager{
			"GetLogEvents g1/a":     get("g1", "a"),
			"GetLogEvents g1/b":     get("g1", "b"),
			"GetLogEvents g2/a":     get("g2", "a"),
			"FilterLogEvents g1":    filter("g1"),
			"FilterLogEvents g2":    filter("g2"),
			"DescribeLogStreams g1": streams("g1"),
			"DescribeLogStreams g2": streams("g2"),
			"DescribeLogGroups": func(token *string) (*string, *awserr.Error) {
				out, err := call(h, logsapi.OpDescribeLogGroups, &logsapi.DescribeLogGroupsInput{Limit: one, NextToken: token})
				if err != nil {
					return nil, err
				}
				return out.NextToken, nil
			},
		}
		wantInvalid := func(what string, err *awserr.Error) {
			h.Helper()
			if err == nil || err.ID.JSONType != "InvalidParameterException" || err.Message != "The specified nextToken is invalid." {
				h.Errorf("%s = %v, want InvalidParameterException \"The specified nextToken is invalid.\"", what, err)
			}
		}

		populate()
		issued := map[string]*string{}
		for name, page := range pagers {
			next, err := page(nil)
			if err != nil || next == nil {
				h.Fatalf("%s first page: token %s, error %v; want a token", name, val(next), err)
			}
			issued[name] = next
		}
		for from, token := range issued {
			for to, page := range pagers {
				_, err := page(token)
				switch {
				case from == to && err != nil:
					h.Errorf("%s with its own token = %s %q, want the next page", to, err.ID.JSONType, err.Message)
				case from != to:
					wantInvalid(to+" with a token of "+from, err)
				}
			}
		}

		// The same names in another account are another listing.
		other, perr := aws.ParseAccountID("111111111111")
		if perr != nil {
			h.Fatal(perr)
		}
		h.Scope.Account = other
		populate()
		for name, page := range pagers {
			_, err := page(issued[name])
			wantInvalid(name+" in another account with the default account's token", err)
		}
	})
}
