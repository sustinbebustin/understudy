package lambda_test

import (
	"encoding/json"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/api/kinesisapi"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/service/lambda/esm"
	"github.com/sustinbebustin/understudy/internal/service/lambda/runtimeapi"
)

// A Kinesis mapping on a stream with several shards reads and batches each
// shard on its own (lambda-stream-sources.md 4.3, 5.1, 12.5 item 9). No
// Kinesis mapping is recorded: each expectation cites AWS's documentation
// through the research note and says where it is inferred.

// lowHash and highHash are the two ends of the hash key space, which a
// stream of several shards gives to its first and its last shard
// (kinesis.md 3.3).
const (
	lowHash  = "0"
	highHash = "340282366920938463463374607431768211455"
)

// failPoison makes every invocation whose batch holds a record with the
// data "poison" fail with an unhandled error; any other succeeds.
func (h *realKinesisHarness) failPoison() {
	h.Helper()
	h.rec.setAnswer(func(records []json.RawMessage) runtimeapi.Outcome {
		for _, raw := range records {
			if dataOf(h, raw) == "poison" {
				return failWith(records)
			}
		}
		return runtimeapi.Success{Payload: []byte("null")}
	})
}

// setEnabled enables or disables the mapping uuid and lets its reader
// follow.
func (h *realKinesisHarness) setEnabled(uuid string, enabled bool) {
	h.Helper()
	call(h.harness, lambdaapi.OpUpdateEventSourceMapping, &lambdaapi.UpdateEventSourceMappingInput{UUID: uuid, Enabled: new(enabled)})
	h.quiesce()
}

// A batch that keeps failing pauses its own shard only: "To ensure
// in-order processing, the event source mapping pauses processing for the
// affected shard until the error is resolved" (aws-doc,
// lambda-stream-sources.md 5.1) and "It stops processing additional
// records in a shard if your function returns an error" (aws-doc, 4.3).
// With the default MaximumRetryAttempts of -1 the failing batch is retried
// once per retry delay while the other shard's records are delivered once
// each, in order, whichever shard fails.
func TestKinesisMappingFailingShardDoesNotBlockTheOthers(t *testing.T) {
	for _, c := range []struct{ name, failing, healthy string }{
		{"the first shard fails", lowHash, highHash},
		{"the last shard fails", highHash, lowHash},
	} {
		t.Run(c.name, func(t *testing.T) {
			runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
				h.failPoison()
				h.createStream(2)
				h.mapStream(lambdaapi.CreateEventSourceMappingInput{})
				h.start()
				h.put("a", c.failing, "poison")
				h.quiesce()
				h.put("b", c.healthy, "good-1")
				h.quiesce()
				for range 3 {
					h.advancePolled(esm.KinesisRetryDelay)
				}
				h.put("b", c.healthy, "good-2")
				h.quiesce()
				var good []string
				poison := 0
				for _, batch := range h.invocations() {
					if slices.Contains(batch, "poison") {
						poison++
						continue
					}
					good = append(good, batch...)
				}
				if want := []string{"good-1", "good-2"}; !slices.Equal(good, want) {
					h.Errorf("the healthy shard delivered %v while the other shard's batch fails, want %v", good, want)
				}
				if poison != 4 {
					h.Errorf("the failing batch was invoked %d times, want 4: once, then once per retry delay", poison)
				}
			})
		})
	}
}

// Each shard has its own batching window: "the next window begins as soon
// as the previous function invocation completes" (aws-doc,
// lambda-stream-sources.md 4.2) for a reader that "processes one batch of
// records at a time from each shard" (aws-doc, 4.3). That the window is
// kept per shard is inferred from those two: no AWS text says it and no
// Kinesis mapping is recorded (the CreateEventSourceMapping note's
// UNVERIFIED clause). So an invocation of one shard's batch does not
// reopen the other shard's window, and a short batch is invoked when its
// own shard's window closes.
func TestKinesisMappingBatchingWindowIsPerShard(t *testing.T) {
	runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
		const window = 5 * time.Second
		h.createStream(2)
		h.mapStream(lambdaapi.CreateEventSourceMappingInput{BatchSize: new(int32(10)), MaximumBatchingWindowInSeconds: new(int32(5))})
		h.start()
		// Both shards' first windows, opened when the reader started, close.
		h.advancePolled(window)
		h.put("a", lowHash, "a-1")
		h.quiesce()
		if got, want := h.invocations(), [][]string{{"a-1"}}; !slices.EqualFunc(got, want, slices.Equal) {
			h.Fatalf("invocations %v once the first windows have closed, want %v", got, want)
		}
		h.advancePolled(time.Second)
		h.put("b", highHash, "b-1")
		h.put("a", lowHash, "a-2")
		h.quiesce()
		if got, want := h.invocations(), [][]string{{"a-1"}, {"b-1"}}; !slices.EqualFunc(got, want, slices.Equal) {
			h.Fatalf("invocations %v, want %v: a-1's invocation reopened its own shard's window, not b-1's shard's", got, want)
		}
		h.advancePolled(window - time.Second - time.Nanosecond)
		if n := h.rec.count(); n != 2 {
			h.Fatalf("%d invocations 1ns before a-2's shard's window closes, want 2", n)
		}
		h.advancePolled(time.Nanosecond)
		if got, want := h.invocations(), [][]string{{"a-1"}, {"b-1"}, {"a-2"}}; !slices.EqualFunc(got, want, slices.Equal) {
			h.Fatalf("invocations %v, want %v: b-1's invocation did not reopen a-2's shard's window", got, want)
		}
		// b-1's invocation, a second after a-1's, opened its shard's window.
		h.put("b", highHash, "b-2")
		h.advancePolled(time.Second - time.Nanosecond)
		if n := h.rec.count(); n != 3 {
			h.Fatalf("%d invocations 1ns before b-2's shard's window closes, want 3", n)
		}
		h.advancePolled(time.Nanosecond)
		if got, want := h.invocations(), [][]string{{"a-1"}, {"b-1"}, {"a-2"}, {"b-2"}}; !slices.EqualFunc(got, want, slices.Equal) {
			h.Errorf("invocations %v, want %v", got, want)
		}
	})
}

// A backlog on one shard does not hold back another: Lambda "processes
// one batch of records at a time from each shard", and "With more shards,
// there are more batches being processed at once" (aws-doc with-kinesis,
// lambda-stream-sources.md 4.3). AWS runs the shards' batches side by
// side; understudy invokes them in turn, so the lone record of the other
// shard is in the first two invocations instead of behind the backlog,
// and each shard's records arrive in order (aws-doc, 4.3).
func TestKinesisMappingBusyShardDoesNotStarveTheOthers(t *testing.T) {
	runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
		h.createStream(2)
		backlog := []string{"a-1", "a-2", "a-3", "a-4"}
		for _, d := range backlog {
			h.put("a", lowHash, d)
		}
		h.put("b", highHash, "b-1")
		h.mapStream(lambdaapi.CreateEventSourceMappingInput{BatchSize: new(int32(1))})
		h.start()
		got := h.data()
		if at := slices.Index(got, "b-1"); at < 0 || at > 1 {
			h.Errorf("delivered %v, want b-1 within the first two invocations, not behind the other shard's backlog", got)
		}
		if busy := slices.DeleteFunc(slices.Clone(got), func(d string) bool { return !strings.HasPrefix(d, "a-") }); !slices.Equal(busy, backlog) {
			h.Errorf("the busy shard delivered %v, want %v in order", busy, backlog)
		}
	})
}

// Disabling the mapping stops every shard, the one retrying a failed
// batch included, and enabling it again resumes each shard at its own
// checkpoint: the failed batch is invoked again and the other shard's new
// record is delivered once (resume at the checkpoint is inferred for
// Kinesis, ESMS-13; lambda-stream-sources.md 7.1).
func TestKinesisMappingDisableStopsEveryShard(t *testing.T) {
	runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
		h.failPoison()
		h.createStream(2)
		m := h.mapStream(lambdaapi.CreateEventSourceMappingInput{})
		h.start()
		h.put("a", lowHash, "poison")
		h.put("b", highHash, "good-1")
		h.quiesce()
		h.setEnabled(*m.UUID, false)
		before := h.invocations()
		h.put("b", highHash, "good-2")
		h.advancePolled(5 * esm.KinesisRetryDelay)
		if got := h.invocations(); len(got) != len(before) {
			h.Fatalf("invocations %v while the mapping is disabled, want none after %v", got[len(before):], before)
		}
		h.setEnabled(*m.UUID, true)
		after := h.invocations()[len(before):]
		slices.SortFunc(after, slices.Compare)
		if want := [][]string{{"good-2"}, {"poison"}}; !slices.EqualFunc(after, want, slices.Equal) {
			h.Errorf("invocations after enabling again %v (sorted), want %v", after, want)
		}
		if n := strings.Count(strings.Join(h.data(), " "), "good-1"); n != 1 {
			h.Errorf("good-1 delivered %d times, want once: its shard resumes after it", n)
		}
	})
}

// A deleted stream ends the whole reader, whatever its shards were doing:
// one StreamGone entry, the failed batch of one shard is retried no more,
// and the mapping stays Enabled (what AWS does to a Kinesis mapping is
// unrecorded, lambda-stream-sources.md 7.3).
func TestKinesisMappingStreamGoneStopsEveryShard(t *testing.T) {
	runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
		h.failPoison()
		h.createStream(2)
		m := h.mapStream(lambdaapi.CreateEventSourceMappingInput{})
		h.start()
		h.put("a", lowHash, "poison")
		h.put("b", highHash, "good")
		h.quiesce()
		call(h.harness, kinesisapi.OpDeleteStream, &kinesisapi.DeleteStreamInput{StreamName: new("orders")})
		h.advancePolled(esm.KinesisRetryDelay)
		before := h.rec.count()
		h.createStream(2)
		h.put("b", highHash, "later")
		h.advancePolled(5 * esm.KinesisRetryDelay)
		if n := h.rec.count(); n != before {
			h.Errorf("%d invocations after the stream was deleted, want none: a stopped reader reads nothing more", n-before)
		}
		gone := 0
		for _, c := range h.mappingChanges(*m.EventSourceMappingArn) {
			if c == "Polling->StreamGone" {
				gone++
			}
		}
		if gone != 1 {
			h.Errorf("%d Polling->StreamGone entries, want 1 for the whole stream", gone)
		}
		if got := call(h.harness, lambdaapi.OpGetEventSourceMapping, &lambdaapi.GetEventSourceMappingInput{UUID: *m.UUID}); derefAny(got.State) != "Enabled" {
			h.Errorf("State = %v, want Enabled", derefAny(got.State))
		}
	})
}

// A reader reads a shard when a record arrives, not on a timer
// (lambda-stream-sources.md 12.5 item 1), so the shards with nothing to
// read are not read again while another shard's failed batch is retried:
// the retries add no GetRecords call to the journal.
func TestKinesisMappingIdleShardsAreNotReadWhileAnotherRetries(t *testing.T) {
	runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
		h.failPoison()
		h.createStream(4)
		h.mapStream(lambdaapi.CreateEventSourceMappingInput{})
		h.start()
		h.put("a", lowHash, "poison")
		h.quiesce()
		reads := func() int {
			return len(h.Journal.Query(journal.Filter{Operation: kinesisapi.OpGetRecords.Descriptor().ID, Limit: 10000}).Events)
		}
		before := reads()
		for range 5 {
			h.advancePolled(esm.KinesisRetryDelay)
		}
		if n := h.rec.count(); n != 6 {
			h.Fatalf("%d invocations, want 6: the failure and five retries", n)
		}
		if after := reads(); after != before {
			h.Errorf("%d GetRecords calls while only a retry was pending, want none", after-before)
		}
	})
}

// A record's arrival has the reader read the shard that received it, not
// the stream's other shards (lambda-stream-sources.md 12.5 item 1): the
// puts cost a stream of four shards the GetRecords calls they cost a
// stream of one, whether the batch waits for its window or is invoked at
// once. Reading every shard at each arrival would fill the journal, and
// `understudy iam`'s account of the execution role, in proportion to the
// shard count.
func TestKinesisMappingArrivalReadsItsOwnShardOnly(t *testing.T) {
	for _, c := range []struct {
		name    string
		mapping lambdaapi.CreateEventSourceMappingInput
	}{
		{"a batch waiting for its window", lambdaapi.CreateEventSourceMappingInput{BatchSize: new(int32(100)), MaximumBatchingWindowInSeconds: new(int32(60))}},
		{"a batch invoked at once", lambdaapi.CreateEventSourceMappingInput{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// reads is the GetRecords calls that three puts to one shard add
			// on a stream of shards shards, once its reader has read them all.
			reads := func(shards int32, hash string) (n int) {
				runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
					count := func() int {
						return len(h.Journal.Query(journal.Filter{Operation: kinesisapi.OpGetRecords.Descriptor().ID, Limit: 10000}).Events)
					}
					h.createStream(shards)
					h.mapStream(c.mapping)
					h.start()
					before := count()
					for _, d := range []string{"r-1", "r-2", "r-3"} {
						h.put("k", hash, d)
						h.quiesce()
					}
					n = count() - before
				})
				return n
			}
			want := reads(1, lowHash)
			if want == 0 {
				t.Fatal("no GetRecords call on a stream of one shard, want the arrivals read")
			}
			for _, hash := range []string{lowHash, highHash} {
				if got := reads(4, hash); got != want {
					t.Errorf("%d GetRecords calls for three puts to one of four shards (hash key %s), want the %d a stream of one shard takes", got, hash, want)
				}
			}
		})
	}
}

// A change to the mapping reaches every shard, not only one a record has
// just arrived on: with a short batch waiting for its window on each of
// two shards, an update that ends the window invokes both, though a
// record arrived on one of them alone since.
func TestKinesisMappingUpdateReachesEveryShard(t *testing.T) {
	runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
		h.createStream(2)
		m := h.mapStream(lambdaapi.CreateEventSourceMappingInput{BatchSize: new(int32(10)), MaximumBatchingWindowInSeconds: new(int32(60))})
		h.start()
		h.put("a", lowHash, "a-1")
		h.put("b", highHash, "b-1")
		h.quiesce()
		if n := h.rec.count(); n != 0 {
			h.Fatalf("%d invocations while both shards' windows are open, want none", n)
		}
		// The arrival and the update ask for the same step.
		h.put("a", lowHash, "a-2")
		call(h.harness, lambdaapi.OpUpdateEventSourceMapping, &lambdaapi.UpdateEventSourceMappingInput{UUID: *m.UUID, MaximumBatchingWindowInSeconds: new(int32(0))})
		h.quiesce()
		got := h.invocations()
		slices.SortFunc(got, slices.Compare)
		if want := [][]string{{"a-1", "a-2"}, {"b-1"}}; !slices.EqualFunc(got, want, slices.Equal) {
			h.Errorf("invocations %v (sorted) once the window is 0, want %v", got, want)
		}
	})
}

// A read that fails holds back the shard it read and no other: Lambda
// "polls each shard" (aws-doc, lambda-stream-sources.md 4.1). A throttle
// injected into the reader's next GetRecords, as the streams guide
// suggests for a shard's read limit, lands on the first shard's read; the
// other shard's record is delivered at once, and the throttled shard's
// when its read is tried again, which understudy does a second later.
// Both records are in the stream before the reader starts, so its first
// step meets them and the throttle together: a wake that names no shard
// would have every shard read again, the throttled one included.
func TestKinesisMappingFailedReadPausesItsShardOnly(t *testing.T) {
	runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
		h.createStream(2)
		h.mapStream(lambdaapi.CreateEventSourceMappingInput{})
		h.put("a", lowHash, "a-1")
		h.put("b", highHash, "b-1")
		h.faultESM(kinesisapi.OpGetRecords.Descriptor().ID, fault.Throttle{})
		h.start()
		if got, want := h.data(), []string{"b-1"}; !slices.Equal(got, want) {
			h.Fatalf("delivered %v while the first shard's read is backing off, want %v", got, want)
		}
		h.advancePolled(time.Second - time.Nanosecond)
		if got, want := h.data(), []string{"b-1"}; !slices.Equal(got, want) {
			h.Fatalf("delivered %v 1ns before the throttled read is tried again, want %v", got, want)
		}
		h.advancePolled(time.Nanosecond)
		if got, want := h.data(), []string{"b-1", "a-1"}; !slices.Equal(got, want) {
			h.Errorf("delivered %v once the throttled read was tried again, want %v", got, want)
		}
	})
}

// shardOp is one step of a script against a stream mapping.
type shardOp struct {
	// kind is "put", "settle", "advance", "update", "throttle", "disable"
	// or "enable".
	kind string
	// shard is a put's shard, and bad whether the function fails on its
	// record until the script's end.
	shard int
	bad   bool
	// advance is how far an advance moves the clock; batch and window are
	// an update's BatchSize and MaximumBatchingWindowInSeconds.
	advance       time.Duration
	batch, window int32
	// read is the operation whose next call by the reader a throttle
	// fails.
	read ref.OperationID
}

func genShardOp(shards int) *rapid.Generator[shardOp] {
	reads := []ref.OperationID{
		kinesisapi.OpListShards.Descriptor().ID, kinesisapi.OpDescribeStreamSummary.Descriptor().ID,
		kinesisapi.OpGetShardIterator.Descriptor().ID, kinesisapi.OpGetRecords.Descriptor().ID,
	}
	return rapid.Custom(func(t *rapid.T) shardOp {
		op := shardOp{kind: rapid.SampledFrom([]string{"put", "put", "put", "put", "settle", "advance", "advance", "update", "throttle", "disable", "enable"}).Draw(t, "kind")}
		switch op.kind {
		case "put":
			op.shard, op.bad = rapid.IntRange(0, shards-1).Draw(t, "shard"), rapid.IntRange(0, 4).Draw(t, "bad") == 0
		case "advance":
			op.advance = rapid.SampledFrom([]time.Duration{500 * time.Millisecond, time.Second, 3 * time.Second}).Draw(t, "advance")
		case "update":
			op.batch, op.window = rapid.Int32Range(1, 4).Draw(t, "batch"), rapid.SampledFrom([]int32{0, 2}).Draw(t, "window")
		case "throttle":
			op.read = rapid.SampledFrom(reads).Draw(t, "read")
		}
		return op
	})
}

// Whatever arrives where, fails in the function or in a read, waits for a
// window, or changes on the mapping, every invocation holds the next
// records of one shard in the order they were put ("Lambda processes
// records in each shard in order. It stops processing additional records
// in a shard if your function returns an error", "Each batch contains
// records from a single shard/data stream", aws-doc,
// lambda-stream-sources.md 4.3), and once the function stops failing every
// record of every shard is delivered with no further arrival or change to
// prompt the reader. understudy delivers a record again only after an
// invocation holding it failed; AWS promises at least once (4.2).
func TestKinesisMappingEveryShardInOrderProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		shards := rapid.Int32Range(1, 4).Draw(rt, "shards")
		batch := rapid.Int32Range(1, 4).Draw(rt, "batchSize")
		window := rapid.SampledFrom([]int32{0, 2}).Draw(rt, "window")
		script := rapid.SliceOfN(genShardOp(int(shards)), 1, 30).Draw(rt, "script")
		// puts are the records put to each shard, in order; batches and oks
		// are each invocation's records and whether it succeeded.
		puts := map[string][]string{}
		shardOf := map[string]string{}
		var batches [][]string
		var oks []bool
		runRealKinesis(t, esm.StreamFidelity{}, func(h *realKinesisHarness) {
			answer := func(healed bool) func([]json.RawMessage) runtimeapi.Outcome {
				return func(records []json.RawMessage) runtimeapi.Outcome {
					for _, raw := range records {
						if !healed && strings.HasSuffix(dataOf(h, raw), "!") {
							oks = append(oks, false)
							return failWith(records)
						}
					}
					oks = append(oks, true)
					return runtimeapi.Success{Payload: []byte("null")}
				}
			}
			h.rec.setAnswer(answer(false))
			h.createStream(shards)
			m := h.mapStream(lambdaapi.CreateEventSourceMappingInput{BatchSize: new(batch), MaximumBatchingWindowInSeconds: new(window)})
			h.start()
			// The middle of each shard's share of the hash key space
			// (kinesis.md 3.3).
			share := new(big.Int).Div(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(int64(shards)))
			enabled := true
			for i, op := range script {
				switch op.kind {
				case "put":
					data := strconv.Itoa(i)
					if op.bad {
						data += "!"
					}
					hash := new(big.Int).Mul(share, big.NewInt(int64(op.shard)))
					hash.Add(hash, new(big.Int).Rsh(share, 1))
					id := h.put("k", hash.String(), data).ShardId
					puts[id], shardOf[data] = append(puts[id], data), id
				case "settle":
					h.quiesce()
				case "advance":
					h.advancePolled(op.advance)
				case "update":
					call(h.harness, lambdaapi.OpUpdateEventSourceMapping, &lambdaapi.UpdateEventSourceMappingInput{UUID: *m.UUID, BatchSize: new(op.batch), MaximumBatchingWindowInSeconds: new(op.window)})
				case "throttle":
					h.faultESM(op.read, fault.Throttle{})
				case "disable", "enable":
					if want := op.kind == "enable"; want != enabled {
						enabled = want
						h.setEnabled(*m.UUID, enabled)
					}
				}
			}
			if !enabled {
				h.setEnabled(*m.UUID, true)
			}
			h.quiesce()
			h.rec.setAnswer(answer(true))
			// Only the clock moves from here, a round by the longest wait a
			// reader has, five minutes after failed reads in a row: each
			// retry and each backoff comes due and each window closes, one
			// batch of each shard per round at least.
			for range len(script) + 2 {
				h.advancePolled(5 * time.Minute)
			}
			batches = h.invocations()
		})
		if len(oks) != len(batches) {
			rt.Fatalf("%d outcomes for %d invocations", len(oks), len(batches))
		}
		delivered := map[string]int{}
		for i, got := range batches {
			shard := shardOf[got[0]]
			rest := puts[shard][delivered[shard]:]
			if len(got) > len(rest) || !slices.Equal(got, rest[:len(got)]) {
				rt.Fatalf("invocation %d holds %v, want the next records of %s, which are %v", i, got, shard, rest)
			}
			if oks[i] {
				delivered[shard] += len(got)
			}
		}
		for shard, want := range puts {
			if n := delivered[shard]; n != len(want) {
				rt.Fatalf("%s delivered %d of its %d records %v, want all once the function stopped failing", shard, n, len(want), want)
			}
		}
	})
}
