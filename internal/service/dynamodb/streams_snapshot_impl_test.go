package dynamodb_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/service/dynamodb"
	"github.com/sustinbebustin/understudy/internal/store"
)

// savedService is what a snapshot save keeps of the service.
type savedService struct{ items, cells []store.Section }

// saveService saves svc as a snapshot save does (ARCHITECTURE.md 13).
func saveService(t *testing.T, svc *dynamodb.Service) savedService {
	t.Helper()
	items, err := svc.ExportLate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cells, err := svc.Export()
	if err != nil {
		t.Fatal(err)
	}
	return savedService{items: items, cells: cells}
}

// load loads s into svc in the order a snapshot load does: the items while
// calls still run against the old state, then the cells under k's gate
// (ARCHITECTURE.md 13).
func (s savedService) load(t *testing.T, k *kernel.Kernel, svc *dynamodb.Service) {
	t.Helper()
	if err := svc.ImportLate(t.Context(), s.items); err != nil {
		t.Fatal(err)
	}
	s.importCells(t, k, svc)
}

// importCells replaces svc's cells with s's under k's gate and leaves
// DynamoDB Local alone, as a start under --persist does.
func (s savedService) importCells(t *testing.T, k *kernel.Kernel, svc *dynamodb.Service) {
	t.Helper()
	release := k.Gate().Exclusive()
	svc.Reset(kernel.ResetScope{})
	err := svc.Import(s.cells)
	release()
	if err != nil {
		t.Fatal(err)
	}
	svc.Rearm(k.Clock().Now())
}

// saveLoad saves and loads the service, passing every saved section through
// edit in between.
func (h *streamsHarness) saveLoad(edit func(*store.Section)) {
	h.Helper()
	saved := saveService(h.T, h.svc)
	for _, ss := range [][]store.Section{saved.items, saved.cells} {
		for i := range ss {
			edit(&ss[i])
		}
	}
	saved.load(h.T, h.Kernel, h.svc)
	h.settle()
}

// savedFeed is a feed's place in Local's stream, as a snapshot holds it.
type savedFeed struct{ LocalLabel, LocalShard, LocalLast string }

// feed is the place of the feed of the one stream the service holds.
func (h *streamsHarness) feed() savedFeed {
	h.Helper()
	var cell struct{ Streams []savedFeed }
	cells, err := h.svc.Export()
	if err != nil || len(cells) != 1 {
		h.Fatalf("Export = %d sections, %v; want 1", len(cells), err)
	}
	if err := json.Unmarshal(cells[0].Data, &cell); err != nil || len(cell.Streams) != 1 {
		h.Fatalf("the section holds %d streams, %v; want 1", len(cell.Streams), err)
	}
	return cell.Streams[0]
}

func (h *streamsHarness) listStreams() []string {
	h.Helper()
	var out struct{ Streams []struct{ StreamArn string } }
	h.ok200(h.streamsCall("ListStreams", `{}`, defaultCaller()), &out)
	arns := make([]string, 0, len(out.Streams))
	for _, s := range out.Streams {
		arns = append(arns, s.StreamArn)
	}
	return arns
}

// A version 3 section, written before streams were saved, still loads: a
// stream-enabled table gets a fresh stream labeled at the import instant,
// empty, fed from the tip of its new Local stream, and the old label is
// gone (ADR 0009 amendment of 2026-10-27).
func TestSnapshotMigratesAVersion3Section(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		old, _ := latest(h.createStreamTable("Orders", "NEW_IMAGE"))
		h.put("Orders", "a")
		h.advance(time.Minute)
		loaded := h.Clock.Now()
		h.saveLoad(func(sec *store.Section) {
			sec.Version = 3
			var fields map[string]json.RawMessage
			if json.Unmarshal(sec.Data, &fields) != nil {
				return // an item section: written alike in both versions
			}
			delete(fields, "streams")
			delete(fields, "iteratorKey")
			data, err := json.Marshal(fields)
			if err != nil {
				h.Fatal(err)
			}
			sec.Data = data
		})
		arn, label := latest(h.mustCall("DescribeTable", `{"TableName":"Orders"}`))
		if want := labelOf(loaded); label != want || arn != streamARNOf(defaultCaller(), "Orders", want) {
			h.Errorf("after loading version 3 LatestStream = %s, %s; want a stream labeled %s", arn, label, want)
		}
		if got := h.listStreams(); !slices.Equal(got, []string{arn}) || arn == old {
			h.Errorf("ListStreams = %v, want only the fresh %s", got, arn)
		}
		if got := h.allRecords(arn); len(got) != 0 {
			h.Errorf("the fresh stream holds %d records, want none: the load's own writes emit nothing", len(got))
		}
		h.put("Orders", "b")
		got := h.allRecords(arn)
		if len(got) != 1 || got[0].EventName != "INSERT" || got[0].Dynamodb.Keys["id"] == nil {
			h.Fatalf("records after a write = %+v, want the one INSERT", got)
		}
		if id := string(got[0].Dynamodb.Keys["id"]); id != `{"S":"b"}` {
			h.Errorf("the record's key = %s, want b", id)
		}
	})
}

// A disabled stream and a deleted table's stream survive a load as they
// were: listed, DISABLED, with their records and closed shards, and the
// deleted table's stream still goes 24 hours after its delete
// (dynamodb-streams.md 5.3, 5.4; ADR 0009 amendment of 2026-10-27).
func TestSnapshotKeepsDisabledAndDeletedStreams(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		orders, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.put("Orders", "a")
		if r := h.setStream(""); r.Status != http.StatusOK {
			h.Fatalf("disable = %d %s", r.Status, r.Body)
		}
		other, _ := latest(h.createStreamTable("Other", "KEYS_ONLY"))
		h.put("Other", "x")
		h.mustCall("DeleteTable", `{"TableName":"Other"}`)
		deleted := h.Clock.Now()
		listed := h.listStreams()
		before := map[string]streamDescription{orders: h.describe(orders), other: h.describe(other)}
		h.saveLoad(func(*store.Section) {})
		if got := h.listStreams(); !slices.Equal(got, listed) {
			h.Errorf("ListStreams after the load = %v, want %v", got, listed)
		}
		for arn, want := range before {
			got := h.describe(arn)
			end := got.Shards[0].SequenceNumberRange.EndingSequenceNumber
			if got.StreamStatus != "DISABLED" || end == nil || *end != *want.Shards[0].SequenceNumberRange.EndingSequenceNumber {
				h.Errorf("%s after the load: %+v, want DISABLED and closed as before", arn, got)
			}
			if n := len(h.allRecords(arn)); n != 1 {
				h.Errorf("%s holds %d records after the load, want 1", arn, n)
			}
		}
		h.advance(deleted.Add(24 * time.Hour).Sub(h.Clock.Now()))
		if got := h.listStreams(); !slices.Equal(got, []string{orders}) {
			h.Errorf("ListStreams 24 hours after the delete = %v, want only %s", got, orders)
		}
	})
}

// A reset drops the streams with their tables (ARCHITECTURE.md 13): none is
// listed, and the table created again starts an empty stream.
func TestResetDropsStreams(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		h.createStreamTable("Orders", "KEYS_ONLY")
		h.put("Orders", "a")
		if err := h.svc.ResetLate(h.Context(), kernel.ResetScope{}); err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if got := h.listStreams(); len(got) != 0 {
			h.Errorf("ListStreams after a reset = %v, want none", got)
		}
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		if got := h.allRecords(arn); len(got) != 0 {
			h.Errorf("the re-created table's stream holds %d records, want none", len(got))
		}
	})
}

// staleDrains are the ways the drain of a write ends after the stream it
// read was replaced: the write of id made no record, made one, or Local's
// answer to the read was lost.
var staleDrains = []struct {
	name, id string
	lost     error
}{
	{"read nothing", "saved", nil},
	{"read a record", "late", nil},
	{"failed", "late", errors.New("read tcp 172.17.0.1:50000->172.17.0.2:8000: connection reset by peer")},
}

// holdDrain writes id to Orders and holds the write's drain once Local has
// read its stream for it, until release, which lets the read end with lost
// and requires the write's 200.
func (h *streamsHarness) holdDrain(id string, lost error) (release func()) {
	h.Helper()
	const read = streamsTarget + "GetRecords"
	held, done := make(chan struct{}), make(chan response, 1)
	h.local.pace(read, slowTrip{answer: held, err: lost})
	go func() {
		done <- h.call("PutItem", `{"TableName":"Orders","Item":{"id":{"S":"`+id+`"},"v":{"S":"1"}}}`)
	}()
	synctest.Wait()
	h.local.pace(read, slowTrip{})
	return func() {
		h.Helper()
		close(held)
		if r := <-done; r.Status != http.StatusOK {
			h.Errorf("the write whose drain was held = %d %s, want 200", r.Status, r.Body)
		}
	}
}

// A load maps a restored stream to the table's new Local stream, at its tip
// (dynamodb-streams.md 11.1 item 7). A drain that read the replaced Local
// stream and ends after the load leaves that feed as the load made it: it
// stores no shard, appends no record of the replaced state and owes no
// drain. So the next write is in the stream with its own instant, as
// "whenever an application creates, updates, or deletes items in the table,
// DynamoDB Streams writes a stream record" (11.1 item 3), and the table
// can be deleted.
func TestLoadIgnoresADrainOfTheReplacedStream(t *testing.T) {
	for _, stale := range staleDrains {
		t.Run(stale.name, func(t *testing.T) {
			var logs bytes.Buffer
			runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
				arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
				first := h.Clock.Now()
				h.put("Orders", "saved")
				archive := saveService(h.T, h.svc)
				release := h.holdDrain(stale.id, stale.lost)
				h.advance(10 * time.Second)
				archive.load(h.T, h.Kernel, h.svc)
				loaded := h.feed()
				release()
				if got := h.feed(); got != loaded {
					h.Errorf("the feed after the stale drain = %+v, want the load's %+v", got, loaded)
				}
				next := h.Clock.Now()
				h.put("Orders", "next")
				if got, want := h.streamIDs(arn), []string{"saved", "next"}; !slices.Equal(got, want) {
					h.Errorf("the stream holds %v, want %v", got, want)
				}
				h.recordsOf(arn, first, next)
				if got := h.stateChanges(arn); len(got) != 0 {
					h.Errorf("journaled changes %v, want none: no drain of the restored stream failed", got)
				}
				h.mustCall("DeleteTable", `{"TableName":"Orders"}`)
				if logs.Len() != 0 {
					h.Errorf("logged %s, want no warning", logs.String())
				}
			}, warnings(&logs))
		})
	}
}

// A load drops a pending failed drain with the stream it was of. A retry of
// it that read the replaced Local stream and ends after the load recovers
// nothing: it journals no return to Draining for the restored stream, whose
// ARN is the same, and logs no loss of its records, though the drain had
// been failing for longer than Local keeps them (dynamodb-streams.md 8.4).
func TestLoadIgnoresARetryOfTheReplacedStreamsDrain(t *testing.T) {
	var logs bytes.Buffer
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		archive := saveService(h.T, h.svc)
		h.ls.setFail(true)
		h.put("Orders", "replaced")
		h.ls.setFail(false)
		h.ls.age()
		release := h.holdDrain("next", nil)
		archive.load(h.T, h.Kernel, h.svc)
		release()
		if got, want := h.stateChanges(arn), []string{"Draining->DrainFailed"}; !slices.Equal(got, want) {
			h.Errorf("journaled changes %v, want only the replaced stream's failure %v", got, want)
		}
		h.wantLossWarnings(&logs, arn, 0)
		if got, want := h.streamIDs(arn), []string{"next"}; !slices.Equal(got, want) {
			h.Errorf("the stream holds %v, want %v", got, want)
		}
	}, warnings(&logs))
}

// A table created again after a reset can get its namesake's stream label,
// which follows the emulator clock (dynamodb-streams.md 11.1 item 6). A
// drain that read the deleted table's Local stream leaves the new table's
// feed alone all the same.
func TestResetIgnoresADrainOfTheReplacedStream(t *testing.T) {
	for _, stale := range staleDrains {
		t.Run(stale.name, func(t *testing.T) {
			runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
				old, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
				h.put("Orders", "saved")
				release := h.holdDrain(stale.id, stale.lost)
				if err := h.svc.ResetLate(h.Context(), kernel.ResetScope{}); err != nil {
					h.Fatal(err)
				}
				h.svc.Reset(kernel.ResetScope{})
				arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
				if arn != old {
					h.Fatalf("the table created again has the stream %s, want its namesake's %s", arn, old)
				}
				created := h.feed()
				release()
				if got := h.feed(); got != created {
					h.Errorf("the feed after the stale drain = %+v, want the new stream's %+v", got, created)
				}
				h.advance(500 * time.Millisecond)
				h.put("Orders", "next")
				if got, want := h.streamIDs(arn), []string{"next"}; !slices.Equal(got, want) {
					h.Errorf("the stream holds %v, want %v", got, want)
				}
				if got := h.stateChanges(arn); len(got) != 0 {
					h.Errorf("journaled changes %v, want none: no drain of the new stream failed", got)
				}
			})
		})
	}
}

// State a --persist directory restores names Local's stream and shard as
// they were saved, and nothing maps them again. A saved shard that Local's
// stream does not have, as 0.3.0 and earlier could leave behind when a client
// wrote during a snapshot load, is asked for again rather than refused for
// ever.
func TestFeedForgetsAShardLocalDoesNotHave(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.put("Orders", "saved")
		saved, shard := saveService(h.T, h.svc), h.feed().LocalShard
		for i := range saved.cells {
			sec := &saved.cells[i]
			sec.Data = bytes.ReplaceAll(sec.Data, []byte(shard), []byte("shardId-00000001798620119000-0badcafe"))
		}
		saved.importCells(h.T, h.Kernel, h.svc)
		if got := h.feed().LocalShard; got == shard {
			h.Fatalf("the restored feed names Local's own shard %s, want another", got)
		}
		h.put("Orders", "next")
		if got, want := h.streamIDs(arn), []string{"saved", "next"}; !slices.Equal(got, want) {
			h.Errorf("the stream holds %v, want %v", got, want)
		}
		if got := h.feed().LocalShard; got != shard {
			h.Errorf("the feed names the shard %s, want Local's %s", got, shard)
		}
		h.mustCall("DeleteTable", `{"TableName":"Orders"}`)
	})
}
