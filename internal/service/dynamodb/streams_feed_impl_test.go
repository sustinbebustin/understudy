package dynamodb_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/dynamodb"
)

// drainedTables are the tables whose Local stream the feed asked for an
// iterator, in request order.
func (h *streamsHarness) drainedTables() []string {
	h.Helper()
	var out []string
	for _, f := range h.local.requests() {
		if f.Op != streamsTarget+"GetShardIterator" {
			continue
		}
		var in struct{ StreamArn string }
		if err := json.Unmarshal([]byte(f.Body), &in); err != nil {
			h.Fatal(err)
		}
		_, resource, _ := strings.Cut(in.StreamArn, ":table/")
		table, _, _ := strings.Cut(resource, "/")
		out = append(out, table)
	}
	return out
}

// stateChanges are the journaled stream state changes of arn, as
// "From->To".
func (h *streamsHarness) stateChanges(arn string) []string {
	var out []string
	events := h.Journal.Query(journal.Filter{Kind: journal.KindStateChange}).Events
	for i := range events {
		if sc, ok := events[i].Detail.(journal.StateChange); ok && sc.Resource.String() == arn {
			out = append(out, string(sc.From)+"->"+string(sc.To))
		}
	}
	return out
}

// While drains keep failing, every write's records stay in Local; the
// drain that finally succeeds stamps them with the first failed write's
// instant, since Local's records do not say which write made them, and
// journals the stream back to Draining (dynamodb-streams.md 11.1 item 3).
// The emulator-clock retry that fails again re-arms itself.
func TestConsecutiveFailedDrainsKeepTheFirstInstant(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.ls.setFail(true)
		t1 := h.Clock.Now()
		h.put("Orders", "a")
		h.advance(2 * time.Second)
		h.settle()
		h.put("Orders", "b")
		h.ls.setFail(false)
		h.advance(5 * time.Second)
		h.settle()
		t3 := h.Clock.Now()
		h.put("Orders", "c")
		got := h.allRecords(arn)
		if len(got) != 3 {
			h.Fatalf("%d records, want 3", len(got))
		}
		for i, at := range []clock.Instant{t1, t1, t3} {
			if want := big.NewRat(at.Wire().Unix(), 1); epochSeconds(got[i].Dynamodb.ApproximateCreationDateTime).Cmp(want) != 0 {
				h.Errorf("record %d at %s, want %s", i, got[i].Dynamodb.ApproximateCreationDateTime, want.FloatString(0))
			}
		}
		changes := h.stateChanges(arn)
		if len(changes) == 0 || changes[len(changes)-1] != "DrainFailed->Draining" || !slices.Contains(changes, "Draining->DrainFailed") {
			h.Errorf("journaled changes %v, want failures then DrainFailed->Draining last", changes)
		}
	})
}

// Disabling the stream, or deleting the table, while a failed drain is
// pending drains it first: the record stays readable on the closed shard
// with its write's instant, as AWS keeps a disabled or deleted table's
// records for 24 hours (dynamodb-streams.md 5.3, 5.4, 11.1 item 3: nothing
// is dropped).
func TestClosingAStreamDrainsAPendingFailedDrain(t *testing.T) {
	for _, closing := range []struct {
		name, op, body string
	}{
		{"disable", "UpdateTable", `{"TableName":"Orders","StreamSpecification":{"StreamEnabled":false}}`},
		{"delete table", "DeleteTable", `{"TableName":"Orders"}`},
	} {
		t.Run(closing.name, func(t *testing.T) {
			runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
				arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
				h.ls.setFail(true)
				at := h.Clock.Now()
				h.put("Orders", "a")
				h.ls.setFail(false)
				h.mustCall(closing.op, closing.body)
				if d := h.describe(arn); d.StreamStatus != "DISABLED" {
					h.Errorf("StreamStatus = %s, want DISABLED", d.StreamStatus)
				}
				got := h.allRecords(arn)
				if len(got) != 1 {
					h.Fatalf("%d records on the closed shard, want the failed drain's 1", len(got))
				}
				if want := big.NewRat(at.Wire().Unix(), 1); epochSeconds(got[0].Dynamodb.ApproximateCreationDateTime).Cmp(want) != 0 {
					h.Errorf("record at %s, want its write's %s", got[0].Dynamodb.ApproximateCreationDateTime, want.FloatString(0))
				}
			})
		})
	}
}

// Drains that keep failing journal one change to DrainFailed, not one per
// retry: a retry that fails again changes no state.
func TestRepeatedDrainFailuresJournalOneChange(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.ls.setFail(true)
		h.put("Orders", "a")
		h.advance(3 * time.Second)
		h.settle()
		h.put("Orders", "b")
		h.ls.setFail(false)
		h.put("Orders", "c")
		if got, want := h.stateChanges(arn), []string{"Draining->DrainFailed", "DrainFailed->Draining"}; !slices.Equal(got, want) {
			h.Errorf("journaled changes %v, want %v", got, want)
		}
	})
}

// A disable that cannot drain a pending failed drain is refused with a 500
// before it reaches Local, and the stream stays enabled with its record
// still to come, rather than closing a shard that lacks it.
func TestDisableRefusedWhileTheDrainStillFails(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.ls.setFail(true)
		h.put("Orders", "a")
		updates := h.localSaw("UpdateTable")
		if r := h.setStream(""); r.Status != http.StatusInternalServerError || !strings.Contains(r.Body, "table and stream are unchanged") {
			h.Errorf("disable = %d %s, want 500 saying the table and stream are unchanged", r.Status, r.Body)
		}
		if n := h.localSaw("UpdateTable"); n != updates {
			h.Errorf("Local saw %d UpdateTable calls, want %d: the refused disable must not reach it", n, updates)
		}
		h.ls.setFail(false)
		if d := h.describe(arn); d.StreamStatus != "ENABLED" {
			h.Errorf("StreamStatus = %s, want ENABLED", d.StreamStatus)
		}
		h.mustCall("UpdateTable", `{"TableName":"Orders","StreamSpecification":{"StreamEnabled":false}}`)
		if got := h.allRecords(arn); len(got) != 1 {
			h.Errorf("%d records after the retried disable, want 1", len(got))
		}
	})
}

// recordsOf requires arn's stream to hold one record for each of at, in
// order, stamped with those instants floored to the second.
func (h *streamsHarness) recordsOf(arn string, at ...clock.Instant) {
	h.Helper()
	got := h.allRecords(arn)
	if len(got) != len(at) {
		h.Fatalf("%d records in the stream, want %d", len(got), len(at))
	}
	for i, instant := range at {
		created, want := got[i].Dynamodb.ApproximateCreationDateTime, big.NewRat(instant.Wire().Unix(), 1)
		if epochSeconds(created).Cmp(want) != 0 {
			h.Errorf("record %d at %s, want its write's instant %s", i, created, want.FloatString(0))
		}
	}
}

// abandon sends op from a client that goes away once Local has the
// request, and returns the channel its answer, which nobody reads, comes
// on. Local's round trip of op is paced by trip.
func (h *streamsHarness) abandon(op, body string, trip slowTrip) <-chan response {
	h.Helper()
	h.local.pace(op, trip)
	ctx, leave := context.WithCancel(h.Context())
	done := make(chan response, 1)
	go func() { done <- h.postUntil(ctx, target(op), body, defaultCaller()) }()
	synctest.Wait()
	leave()
	synctest.Wait()
	return done
}

const putA = `{"TableName":"Orders","Item":{"id":{"S":"a"},"v":{"S":"1"}}}`

// A write DynamoDB carries out is in the stream whether or not its client
// waited for the answer: "Whenever an application creates, updates, or
// deletes items in the table, DynamoDB Streams writes a stream record"
// (dynamodb-streams.md 11.1 item 3). The record carries the abandoned
// write's own instant, not that of the write after it, whether Local
// committed before or after the client left.
func TestWriteWhoseClientLeavesKeepsItsRecord(t *testing.T) {
	for _, w := range []struct{ op, body string }{
		{"PutItem", putA},
		{"UpdateItem", `{"TableName":"Orders","Key":{"id":{"S":"seed"}},"UpdateExpression":"SET #v = :v","ExpressionAttributeNames":{"#v":"v"},"ExpressionAttributeValues":{":v":{"S":"2"}}}`},
		{"DeleteItem", `{"TableName":"Orders","Key":{"id":{"S":"seed"}}}`},
		{"BatchWriteItem", `{"RequestItems":{"Orders":[{"PutRequest":{"Item":{"id":{"S":"a"}}}}]}}`},
		{"TransactWriteItems", `{"TransactItems":[{"Put":{"TableName":"Orders","Item":{"id":{"S":"a"}}}}]}`},
		{"ExecuteStatement", `{"Statement":"INSERT INTO \"Orders\" VALUE {'id': 'a'}"}`},
	} {
		for _, commitsFirst := range []bool{true, false} {
			name := w.op + "/Local commits after the client left"
			if commitsFirst {
				name = w.op + "/Local commits before the client left"
			}
			t.Run(name, func(t *testing.T) {
				runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
					h.ls.statement = func(string) (string, item) { return "Orders", item{"id": json.RawMessage(`{"S":"a"}`)} }
					arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
					seeded := h.Clock.Now()
					h.put("Orders", "seed")
					h.advance(10 * time.Second)
					abandoned := h.Clock.Now()
					release := make(chan struct{})
					trip := slowTrip{commit: release}
					if commitsFirst {
						trip = slowTrip{answer: release}
					}
					done := h.abandon(w.op, w.body, trip)
					h.advance(10 * time.Second)
					close(release)
					if r := <-done; r.Status != http.StatusOK {
						h.Errorf("the abandoned %s ended as %d %s, want Local's 200", w.op, r.Status, r.Body)
					}
					synctest.Wait()
					h.recordsOf(arn, seeded, abandoned)

					h.local.pace(w.op, slowTrip{})
					h.advance(10 * time.Second)
					next := h.Clock.Now()
					h.put("Orders", "b")
					h.recordsOf(arn, seeded, abandoned, next)
				})
			})
		}
	}
}

// Disabling the stream or deleting the table while an abandoned write is
// still with Local waits for it, so the closed shard has its record
// (dynamodb-streams.md 5.3, 5.4, 11.1 item 3).
func TestClosingAStreamWaitsForAnAbortedWrite(t *testing.T) {
	for _, closing := range []struct{ name, op, body string }{
		{"disable", "UpdateTable", `{"TableName":"Orders","StreamSpecification":{"StreamEnabled":false}}`},
		{"delete table", "DeleteTable", `{"TableName":"Orders"}`},
	} {
		t.Run(closing.name, func(t *testing.T) {
			runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
				arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
				at := h.Clock.Now()
				answer := make(chan struct{})
				done := h.abandon("PutItem", putA, slowTrip{answer: answer})
				closed := make(chan response, 1)
				go func() { closed <- h.call(closing.op, closing.body) }()
				close(answer)
				<-done
				if r := <-closed; r.Status != http.StatusOK {
					h.Fatalf("%s = %d %s, want 200", closing.op, r.Status, r.Body)
				}
				if d := h.describe(arn); d.StreamStatus != "DISABLED" {
					h.Errorf("StreamStatus = %s, want DISABLED", d.StreamStatus)
				}
				h.recordsOf(arn, at)
			})
		})
	}
}

// A Local that does not answer once the client left is given 3 s, so it
// cannot hold the table's other writes for good. The log says that the
// drain is owed, and what Local commits before the retry reads its stream
// is copied then, with the write's own instant.
func TestLocalSilentAfterTheClientLeft(t *testing.T) {
	var logs bytes.Buffer
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		at := h.Clock.Now()
		commit := make(chan struct{})
		began := time.Now()
		done := h.abandon("PutItem", putA, slowTrip{commit: commit})
		r := <-done
		if waited := time.Since(began); waited != 3*time.Second {
			h.Errorf("the write held the stream lock for %s after its client left, want 3s", waited)
		}
		if e := h.errorOf(r, http.StatusBadRequest); !strings.Contains(e.Type, "RequestAbortedException") {
			h.Errorf("the abandoned write ended as %+v, want RequestAbortedException", e)
		}
		if got := logs.String(); strings.Count(got, "level=WARN") != 1 || !strings.Contains(got, "did not answer within 3s") || !strings.Contains(got, arn) {
			h.Errorf("logged %q, want one warning that Local did not answer a write to %s within 3s", got, arn)
		}
		close(commit)
		synctest.Wait()
		h.advance(2 * time.Second)
		h.settle()
		h.recordsOf(arn, at)
		if got, want := h.stateChanges(arn), []string{"Draining->DrainFailed", "DrainFailed->Draining"}; !slices.Equal(got, want) {
			h.Errorf("journaled changes %v, want %v", got, want)
		}
	}, kerneltest.Log(slog.New(slog.NewTextHandler(&logs, nil))))
}

// A retry that meets a Local still silent gives up after the same 3 s as
// the write that owed it, so it does not hold the table's stream lock for
// good; the next retry copies the record.
func TestDrainRetryGivesUpOnASilentLocal(t *testing.T) {
	var logs bytes.Buffer
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		at := h.Clock.Now()
		silent := make(chan struct{})
		h.local.pace(streamsTarget+"DescribeStream", slowTrip{commit: silent})
		<-h.abandon("PutItem", putA, slowTrip{commit: silent})
		h.advance(time.Second)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if n := strings.Count(logs.String(), "did not answer within 3s"); n != 2 {
			h.Errorf("%d warnings of a silent Local 3s after the retry began, want the write's and the retry's:\n%s", n, logs.String())
		}
		close(silent)
		synctest.Wait()
		h.advance(time.Second)
		h.settle()
		h.recordsOf(arn, at)
	}, kerneltest.Log(slog.New(slog.NewTextHandler(&logs, nil))))
}

// A write whose answer is lost on the way from a Local that still runs may
// have been committed, so its drain is owed and the retry copies its
// record. When Local's container is gone there is nothing to read: no drain
// is owed, since one that can only fail would keep the stream from closing.
func TestLostAnswerOwesTheDrain(t *testing.T) {
	lost := errors.New("read tcp 172.17.0.1:50000->172.17.0.2:8000: connection reset by peer")
	t.Run("Local still runs", func(t *testing.T) {
		runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
			arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
			at := h.Clock.Now()
			h.local.pace("PutItem", slowTrip{err: lost})
			h.errorOf(h.call("PutItem", putA), http.StatusInternalServerError)
			h.advance(2 * time.Second)
			h.settle()
			h.recordsOf(arn, at)
		})
	})
	t.Run("Local is gone", func(t *testing.T) {
		runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
			arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
			h.local.dies = true
			h.local.pace("PutItem", slowTrip{err: lost})
			h.errorOf(h.call("PutItem", putA), http.StatusInternalServerError)
			if got := h.stateChanges(arn); len(got) != 0 {
				h.Errorf("journaled changes %v, want none: no Local is left to drain", got)
			}
		})
	})
}

// A client that left before its write was sent gets nothing written for
// it, though a write on its way to Local outlives its client.
func TestClientGoneBeforeTheWriteIsSent(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		ctx, leave := context.WithCancel(h.Context())
		leave()
		h.postUntil(ctx, target("PutItem"), putA, defaultCaller())
		if n := h.localSaw("PutItem"); n != 0 {
			h.Errorf("Local received %d PutItem calls, want none", n)
		}
		if got := h.stateChanges(arn); len(got) != 0 {
			h.Errorf("journaled changes %v, want none: nothing was sent", got)
		}
		h.recordsOf(arn)
	})
}

// A BatchWriteItem drains only the tables of the call that have an enabled
// stream (dynamodb-streams.md 11.1 item 2).
func TestBatchWriteDrainsOnlyStreamedTables(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		a, _ := latest(h.createStreamTable("Alpha", "KEYS_ONLY"))
		h.mustCall("CreateTable", `{"TableName":"Plain","AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],`+
			`"KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST"}`)
		h.mustCall("BatchWriteItem", `{"RequestItems":{"Alpha":[{"PutRequest":{"Item":{"id":{"S":"1"}}}}],"Plain":[{"PutRequest":{"Item":{"id":{"S":"2"}}}}]}}`)
		if got := h.drainedTables(); !slices.Equal(got, []string{"Alpha"}) {
			h.Errorf("drained %v, want only Alpha", got)
		}
		if got := h.allRecords(a); len(got) != 1 {
			h.Errorf("Alpha's stream has %d records, want 1", len(got))
		}
	})
}

// A PartiQL call drains every stream-enabled table of the scope, including
// those its statement does not name: the statement is never parsed
// (dynamodb-streams.md 11.1 item 2).
func TestPartiQLDrainsEveryStreamedTable(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		h.createStreamTable("Alpha", "KEYS_ONLY")
		h.createStreamTable("Bravo", "KEYS_ONLY")
		h.ls.statement = func(string) (string, item) { return "Bravo", item{"id": json.RawMessage(`{"S":"5"}`)} }
		h.mustCall("ExecuteStatement", `{"Statement":"INSERT INTO \"Bravo\" VALUE {'id': '5'}"}`)
		if got := h.drainedTables(); !slices.Equal(got, []string{"Alpha", "Bravo"}) {
			h.Errorf("drained %v, want Alpha and Bravo in name order", got)
		}
	})
}
