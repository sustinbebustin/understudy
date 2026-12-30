package dynamodb_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/dynamodb"
	"github.com/sustinbebustin/understudy/internal/store"
)

// Local trims its own stream after 24 hours of its wall clock, which the
// emulator clock does not move (dynamodb-streams.md 8.4). No test can wait
// that day against the pinned image, and the image's server takes no
// retention or clock setting, so these tests run on the fake, which answers
// as the image was observed to once its records were aged
// (localStreams.age). TestStreamsFeedPastLocalRetentionDocker puts the image
// itself through the same day by ageing its database.

// idOf is the S value of an item's id attribute.
func idOf(keys item) string {
	var v struct{ S string }
	if err := json.Unmarshal(keys["id"], &v); err != nil {
		return "unreadable id " + string(keys["id"])
	}
	return v.S
}

// streamIDs are the ids of the records understudy's stream arn holds, in
// order.
func (h *streamsHarness) streamIDs(arn string) []string {
	h.Helper()
	records := h.allRecords(arn)
	out := make([]string, len(records))
	for i := range records {
		out[i] = idOf(records[i].Dynamodb.Keys)
	}
	return out
}

// horizon reads the fake Local's own stream of table from TRIM_HORIZON, as
// a client of Local does: each record as "<id> <sequence number>", or the
// short name of the error Local answered.
func (h *streamsHarness) horizon(table string) (records []string, refused string) {
	h.Helper()
	h.ls.mu.Lock()
	s := h.ls.current[table]
	h.ls.mu.Unlock()
	if s == nil {
		h.Fatalf("Local has no stream of table %s", table)
	}
	short := func(r reply) string {
		var e awsError
		if err := json.Unmarshal([]byte(r.Body), &e); err != nil {
			h.Fatalf("Local's answer %s: %v", r.Body, err)
		}
		_, name, _ := strings.Cut(e.Type, "#")
		return name
	}
	got := h.ls.serve(streamsTarget+"GetShardIterator", `{"StreamArn":"`+s.arn+`","ShardId":"`+s.shard+`","ShardIteratorType":"TRIM_HORIZON"}`)
	if got.Status != 200 {
		return nil, short(got)
	}
	var it struct{ ShardIterator string }
	if err := json.Unmarshal([]byte(got.Body), &it); err != nil {
		h.Fatal(err)
	}
	got = h.ls.serve(streamsTarget+"GetRecords", `{"ShardIterator":"`+it.ShardIterator+`"}`)
	if got.Status != 200 {
		return nil, short(got)
	}
	var page struct {
		Records []struct {
			Dynamodb struct {
				Keys           item
				SequenceNumber string
			} `json:"dynamodb"`
		}
	}
	if err := json.Unmarshal([]byte(got.Body), &page); err != nil {
		h.Fatal(err)
	}
	for _, r := range page.Records {
		records = append(records, idOf(r.Dynamodb.Keys)+" "+r.Dynamodb.SequenceNumber)
	}
	return records, ""
}

// drainFailures counts the drains of arn journaled as failed.
func (h *streamsHarness) drainFailures(arn string) int {
	n := 0
	for _, c := range h.stateChanges(arn) {
		if c == "Draining->DrainFailed" {
			n++
		}
	}
	return n
}

// The fake answers a read of a day-old stream as the pinned image was
// observed to on 2026-12-29, its records aged 25 hours (dynamodb-streams.md
// 8.4): TRIM_HORIZON is refused with TrimmedDataAccessException while no
// record is under 24 hours old, and afterwards returns the new records
// only, numbered from the counter every table shares.
func TestFakeLocalTrimsAsThePinnedImage(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		h.createStreamTable("Alpha", "KEYS_ONLY")
		h.createStreamTable("Bravo", "KEYS_ONLY")
		h.put("Alpha", "day1")
		h.put("Bravo", "day1")
		h.ls.age()
		if got, refused := h.horizon("Alpha"); refused != "TrimmedDataAccessException" {
			h.Errorf("a day later, before any write: TRIM_HORIZON = %v %q, want TrimmedDataAccessException", got, refused)
		}
		// Written directly, so that no drain of understudy's is involved.
		for _, table := range []string{"Bravo", "Alpha"} {
			if r := h.ls.serve("PutItem", `{"TableName":"`+table+`","Item":{"id":{"S":"day2"}}}`); r.Status != 200 {
				h.Fatalf("PutItem %s = %d %s", table, r.Status, r.Body)
			}
		}
		for table, want := range map[string]string{"Bravo": "day2 000000000000000000003", "Alpha": "day2 000000000000000000004"} {
			if got, refused := h.horizon(table); refused != "" || !slices.Equal(got, []string{want}) {
				h.Errorf("%s after its write: TRIM_HORIZON = %v %q, want only %q", table, got, refused, want)
			}
		}
	})
}

// A stream whose last copied record is over a day old still takes its
// table's next write when another streamed table was written in between:
// Local numbers both tables from one counter, so the new record is not
// last + 1, Local refuses the feed's position as trimmed, and the feed
// reads from TRIM_HORIZON instead (dynamodb-streams.md 8.4). AWS writes a
// record for every modification, each exactly once, however old the last
// one is (7.7, aws-doc), and a call that closes the stream has no such
// precondition.
func TestDrainReadsPastALocalTrim(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		alpha, _ := latest(h.createStreamTable("Alpha", "KEYS_ONLY"))
		bravo, _ := latest(h.createStreamTable("Bravo", "KEYS_ONLY"))
		h.put("Alpha", "day1")
		h.put("Bravo", "day1")
		h.ls.age()
		// Bravo's record is its last + 1; Alpha's is two above its last.
		h.put("Bravo", "day2")
		described := h.localSaw(streamsTarget + "DescribeStream")
		h.put("Alpha", "day2")
		// A refused position is read again on the shard Local reports then,
		// not on the one the feed remembered.
		if n := h.localSaw(streamsTarget+"DescribeStream") - described; n != 1 {
			h.Errorf("the drain past the trim asked Local for its shard %d times, want once", n)
		}
		for _, arn := range []string{alpha, bravo} {
			if got, want := h.streamIDs(arn), []string{"day1", "day2"}; !slices.Equal(got, want) {
				h.Errorf("%s holds %v, want %v", arn, got, want)
			}
			if n := h.drainFailures(arn); n != 0 {
				h.Errorf("%s: %d drains journaled as failed, want none", arn, n)
			}
		}
		// The feed's position is past the trim again: the next write is read
		// from it.
		h.put("Alpha", "day2-b")
		if got, want := h.streamIDs(alpha), []string{"day1", "day2", "day2-b"}; !slices.Equal(got, want) {
			h.Errorf("%s holds %v, want %v", alpha, got, want)
		}
		h.mustCall("UpdateTable", `{"TableName":"Alpha","StreamSpecification":{"StreamEnabled":false}}`)
		h.mustCall("DeleteTable", `{"TableName":"Bravo"}`)
	})
}

// A lone streamed table whose next call a day later is a changing write
// was never stuck: the new record is last + 1, which Local still serves
// (dynamodb-streams.md 8.4).
func TestLoneDayOldStreamTakesItsNextWrite(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.put("Orders", "day1")
		h.ls.age()
		h.put("Orders", "day2")
		if got, want := h.streamIDs(arn), []string{"day1", "day2"}; !slices.Equal(got, want) {
			h.Errorf("stream holds %v, want %v", got, want)
		}
	})
}

// A day-old stream whose table's next call makes no record finds Local
// holding nothing under 24 hours old: TRIM_HORIZON is refused as trimmed
// too, which is an empty read, not a failed drain (dynamodb-streams.md
// 8.4). So the stream can still be disabled and the table deleted, which on
// AWS no age of the stream prevents.
func TestDrainOfADayOldStreamWithNothingNew(t *testing.T) {
	for _, quiet := range []struct {
		name string
		call func(h *streamsHarness)
	}{
		// The fake makes no record for a put that changes nothing, as Local
		// (7.6); a refused conditional write reads the same.
		{"a write that changes nothing", func(h *streamsHarness) { h.put("Orders", "day1") }},
		// A PartiQL call drains every streamed table of the scope (11.1
		// item 2).
		{"a PartiQL call on another table", func(h *streamsHarness) {
			h.ls.statement = func(string) (string, item) { return "Other", item{"id": json.RawMessage(`{"S":"x"}`)} }
			h.mustCall("ExecuteStatement", `{"Statement":"INSERT INTO \"Other\" VALUE {'id': 'x'}"}`)
		}},
	} {
		for _, closing := range []struct{ name, op, body string }{
			{"disable", "UpdateTable", `{"TableName":"Orders","StreamSpecification":{"StreamEnabled":false}}`},
			{"delete table", "DeleteTable", `{"TableName":"Orders"}`},
		} {
			t.Run(quiet.name+", then "+closing.name, func(t *testing.T) {
				runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
					arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
					h.mustCall("CreateTable", `{"TableName":"Other","AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],`+
						`"KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST"}`)
					h.put("Orders", "day1")
					h.ls.age()
					quiet.call(h)
					if n := h.drainFailures(arn); n != 0 {
						h.Errorf("%d drains journaled as failed, want none", n)
					}
					h.mustCall(closing.op, closing.body)
					if got, want := h.streamIDs(arn), []string{"day1"}; !slices.Equal(got, want) {
						h.Errorf("closed stream holds %v, want %v", got, want)
					}
				})
			})
		}
	}
}

// The read from TRIM_HORIZON skips every record numbered at or below the
// last one copied, so no record enters the stream twice ("Each stream
// record appears exactly once in the stream", dynamodb-streams.md 7.7).
// The pinned image returns such a record only when its wall clock is set
// back between the refused read and the next (8.4), which the fake does
// here.
func TestDrainCopiesNoRecordTwiceAfterATrim(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		orders, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.createStreamTable("Other", "KEYS_ONLY")
		h.put("Orders", "day1-a")
		h.put("Orders", "day1-b")
		h.ls.age()
		h.put("Other", "day2")
		h.ls.mu.Lock()
		h.ls.clockStepsBack = true
		h.ls.mu.Unlock()
		h.put("Orders", "day2")
		if got, want := h.streamIDs(orders), []string{"day1-a", "day1-b", "day2"}; !slices.Equal(got, want) {
			h.Errorf("stream holds %v, want %v", got, want)
		}
	})
}

// A snapshot load reads the table's new Local stream to its tip through
// the same read as a drain (localTip), so a TRIM_HORIZON read refused as
// trimmed is an empty stream there too, not a failed load
// (dynamodb-streams.md 8.4). Local reaches that answer during a load only
// if the import's own writes are a day old when the load reads them, which
// the fake arranges; the restored stream then takes the next write alone.
func TestLoadReadsATrimmedLocalStreamAsEmpty(t *testing.T) {
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.put("Orders", "saved")
		h.ls.mu.Lock()
		h.ls.bornOld = true
		h.ls.mu.Unlock()
		h.saveLoad(func(*store.Section) {})
		h.ls.mu.Lock()
		h.ls.bornOld = false
		h.ls.mu.Unlock()
		h.put("Orders", "after")
		if got, want := h.streamIDs(arn), []string{"saved", "after"}; !slices.Equal(got, want) {
			h.Errorf("restored stream holds %v, want %v", got, want)
		}
	})
}

// warnings sends the server log's warnings to logs.
func warnings(logs *bytes.Buffer) kerneltest.Option {
	return kerneltest.Log(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
}

// wantLossWarnings fails unless logs holds want warnings that Local trimmed
// records the feed had not copied, each naming the stream arn.
func (h *streamsHarness) wantLossWarnings(logs *bytes.Buffer, arn string, want int) {
	h.Helper()
	n := 0
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "DynamoDB Local trimmed") && strings.Contains(line, "stream="+arn) {
			n++
		}
	}
	if n != want {
		h.Errorf("%d warnings of trimmed records naming %s, want %d; the log:\n%s", n, arn, want, logs.String())
	}
}

// A drain that kept failing until its records were a day old cannot be
// made good: Local has trimmed them, and understudy invents none
// (dynamodb-streams.md 11.8). The drain then ends, so the stream is usable
// again, and the server log says which stream may lack records (8.4).
func TestTrimmedFailedDrainIsLogged(t *testing.T) {
	var logs bytes.Buffer
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.put("Orders", "copied")
		h.ls.setFail(true)
		h.put("Orders", "lost")
		h.ls.setFail(false)
		h.ls.age()
		h.put("Orders", "next")
		if got, want := h.streamIDs(arn), []string{"copied", "next"}; !slices.Equal(got, want) {
			h.Errorf("stream holds %v, want %v", got, want)
		}
		if got, want := h.stateChanges(arn), []string{"Draining->DrainFailed", "DrainFailed->Draining"}; !slices.Equal(got, want) {
			h.Errorf("journaled changes %v, want %v", got, want)
		}
		h.wantLossWarnings(&logs, arn, 1)
	}, warnings(&logs))
}

// A stream no record of which was copied yet is read from TRIM_HORIZON,
// which Local answers from its oldest record under 24 hours old without a
// word about older ones (dynamodb-streams.md 8.4). A drain of it that kept
// failing for a day has lost its first records all the same, and the server
// log says so.
func TestDayLongFailedDrainOfANewStreamIsLogged(t *testing.T) {
	var logs bytes.Buffer
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.ls.setFail(true)
		h.put("Orders", "lost")
		h.ls.age()
		h.put("Orders", "young")
		h.ls.setFail(false)
		h.put("Orders", "next")
		if got, want := h.streamIDs(arn), []string{"young", "next"}; !slices.Equal(got, want) {
			h.Errorf("stream holds %v, want %v", got, want)
		}
		h.wantLossWarnings(&logs, arn, 1)
	}, warnings(&logs))
}

// Local trims a record by that record's own age, so a drain that failed for
// less than 24 hours of wall clock has lost nothing, however old the last
// record copied before it is. That age gets the feed's position refused as
// trimmed once another table took a number (dynamodb-streams.md 8.4), which
// is not a loss and is not logged as one.
func TestShortFailedDrainAtATrimmedPositionIsNoLoss(t *testing.T) {
	for _, failing := range []time.Duration{0, 23 * time.Hour} {
		t.Run("failing for "+failing.String(), func(t *testing.T) {
			var logs bytes.Buffer
			runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
				arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
				h.createStreamTable("Other", "KEYS_ONLY")
				h.put("Orders", "day1")
				h.ls.age()
				h.put("Other", "day2")
				h.ls.setFail(true)
				h.put("Orders", "day2")
				time.Sleep(failing)
				h.ls.setFail(false)
				h.put("Orders", "day2-b")
				if got, want := h.streamIDs(arn), []string{"day1", "day2", "day2-b"}; !slices.Equal(got, want) {
					h.Errorf("stream holds %v, want %v", got, want)
				}
				if got, want := h.stateChanges(arn), []string{"Draining->DrainFailed", "DrainFailed->Draining"}; !slices.Equal(got, want) {
					h.Errorf("journaled changes %v, want %v", got, want)
				}
				h.wantLossWarnings(&logs, arn, 0)
			}, warnings(&logs))
		})
	}
}

// A position Local still serves has every record after it, so a drain made
// good there lost nothing, however long it had been failing: here it first
// failed after a write that changed nothing, and the one record owed is
// last + 1 and under 24 hours old (dynamodb-streams.md 8.4).
func TestDayLongFailedDrainAtAServedPositionIsNoLoss(t *testing.T) {
	var logs bytes.Buffer
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.put("Orders", "day1")
		h.ls.setFail(true)
		h.put("Orders", "day1")
		h.ls.age()
		h.put("Orders", "day2")
		h.ls.setFail(false)
		h.put("Orders", "day2-b")
		if got, want := h.streamIDs(arn), []string{"day1", "day2", "day2-b"}; !slices.Equal(got, want) {
			h.Errorf("stream holds %v, want %v", got, want)
		}
		h.wantLossWarnings(&logs, arn, 0)
	}, warnings(&logs))
}

// Local issues a TRIM_HORIZON iterator at its oldest record under 24 hours
// old and refuses the read when that record has passed 24 hours by then,
// although younger records follow it (dynamodb-streams.md 8.4). Only a drain
// that has been failing for a day leaves a record uncopied that long; it
// asks again and reads the younger records, so a call that closes the stream
// does not leave them in Local, and the record that aged out is logged as
// lost.
func TestDrainReadsPastARecordThatAgesOutMidRead(t *testing.T) {
	var logs bytes.Buffer
	runStreams(t, dynamodb.Options{}, func(h *streamsHarness) {
		arn, _ := latest(h.createStreamTable("Orders", "KEYS_ONLY"))
		h.ls.setFail(true)
		h.put("Orders", "aged")
		time.Sleep(24*time.Hour - time.Second)
		h.put("Orders", "young")
		h.ls.setFail(false)
		h.ls.mu.Lock()
		h.ls.agesAtHorizon = true
		h.ls.mu.Unlock()
		h.mustCall("UpdateTable", `{"TableName":"Orders","StreamSpecification":{"StreamEnabled":false}}`)
		if got, want := h.streamIDs(arn), []string{"young"}; !slices.Equal(got, want) {
			h.Errorf("closed stream holds %v, want %v", got, want)
		}
		h.wantLossWarnings(&logs, arn, 1)
	}, warnings(&logs))
}
