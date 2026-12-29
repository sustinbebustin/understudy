package kinesis_test

import (
	"math/big"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/kinesisapi"
	"github.com/sustinbebustin/understudy/internal/service/kinesis"
)

// seqLess orders two sequence numbers as the integers they are
// (kinesis.md 3.4).
func seqLess(tb testing.TB, a, b string) bool {
	tb.Helper()
	x, okX := new(big.Int).SetString(a, 10)
	y, okY := new(big.Int).SetString(b, 10)
	if !okX || !okY {
		tb.Fatalf("sequence numbers %q and %q are not decimal integers", a, b)
	}
	return x.Cmp(y) < 0
}

// Producers that put to a stream at once, one record or a batch at a time,
// while consumers follow each shard and snapshots are exported, lose and
// repeat nothing: every consumer of a shard reads exactly the records put
// to it, under strictly increasing sequence numbers ("Sequence numbers
// increase over time and are specific to a shard", kinesis.md 3.4), each
// with the sequence number its put answered, and one producer's records
// for a key in the order it put them (kinesis.md 5.1). Deleting the stream
// then leaves no record data behind.
func TestStressShardsKeepEveryRecordInOrderUnderConcurrentProducers(t *testing.T) {
	const shards, producers, perProducer, consumersPerShard = 4, 8, 120, 2
	run(t, kinesis.Options{}, func(h *harness) {
		h.create("s", shards)

		// put is one record as its put answered it.
		type put struct{ shard, seq string }
		var (
			mu   sync.Mutex
			puts = map[string]put{} // by data
		)
		record := func(data string, shard, seq *string) {
			if shard == nil || seq == nil {
				h.Errorf("the put of %s answered no shard or sequence number", data)
				return
			}
			mu.Lock()
			puts[data] = put{shard: *shard, seq: *seq}
			mu.Unlock()
		}
		var producing sync.WaitGroup
		for p := range producers {
			producing.Go(func() {
				key := "key-" + strconv.Itoa(p)
				for i := 0; i < perProducer; {
					data := func(i int) string { return strconv.Itoa(p) + "-" + strconv.Itoa(i) }
					if i%10 != 5 {
						in := &kinesisapi.PutRecordInput{StreamName: new("s"), PartitionKey: new(key), Data: []byte(data(i))}
						out, err := h.Invoke(h.Context(), kinesisapi.OpPutRecord, in)
						if err != nil {
							h.Errorf("PutRecord = %s: %s", err.ID.JSONType, err.Message)
							return
						}
						record(data(i), &out.ShardId, &out.SequenceNumber)
						i++
						continue
					}
					entries := make([]kinesisapi.PutRecordsRequestEntry, 5)
					for k := range entries {
						entries[k] = kinesisapi.PutRecordsRequestEntry{PartitionKey: new(key), Data: []byte(data(i + k))}
					}
					out, err := h.Invoke(h.Context(), kinesisapi.OpPutRecords, &kinesisapi.PutRecordsInput{StreamName: new("s"), Records: entries})
					if err != nil || len(out.Records) != len(entries) {
						h.Errorf("PutRecords = %+v, %v", out, err)
						return
					}
					for k, r := range out.Records {
						record(data(i+k), r.ShardId, r.SequenceNumber)
					}
					i += len(entries)
				}
			})
		}

		var (
			done      atomic.Bool
			consuming sync.WaitGroup
			read      [shards][consumersPerShard][]kinesisapi.Record
		)
		for s := range shards {
			for c := range int32(consumersPerShard) {
				it := h.iterator("s", shardID(s), kinesisapi.ShardIteratorTypeTrimHorizon, "")
				consuming.Go(func() {
					for last := false; ; {
						out, err := h.Invoke(h.Context(), kinesisapi.OpGetRecords, &kinesisapi.GetRecordsInput{ShardIterator: it, Limit: new(7 + 10*c)})
						if err != nil || out.NextShardIterator == nil {
							h.Errorf("GetRecords = %+v, %v", out, err)
							return
						}
						read[s][c] = append(read[s][c], out.Records...)
						it = *out.NextShardIterator
						if len(read[s][c]) > producers*perProducer {
							// An iterator that does not advance would never
							// reach an empty page.
							h.Errorf("%s consumer %d read %d records, more than the %d put to the whole stream", shardID(s), c, len(read[s][c]), producers*perProducer)
							return
						}
						if len(out.Records) > 0 {
							continue
						}
						// The page was empty: stop once a page read after
						// the last put is.
						if last {
							return
						}
						last = done.Load()
					}
				})
			}
		}
		consuming.Go(func() {
			for range 20 {
				if _, err := h.svc.Export(); err != nil {
					h.Errorf("Export = %v", err)
					return
				}
			}
		})
		producing.Wait()
		done.Store(true)
		consuming.Wait()
		if h.Failed() {
			return
		}

		if len(puts) != producers*perProducer {
			h.Fatalf("%d puts were answered, want %d", len(puts), producers*perProducer)
		}
		total := 0
		for s := range shards {
			total += len(read[s][0])
			for c := range consumersPerShard {
				next := map[string]int{} // by producer, the index it put next
				for i, r := range read[s][c] {
					data := string(r.Data)
					want, known := puts[data]
					if !known || want.shard != shardID(s) || want.seq != r.SequenceNumber {
						h.Fatalf("%s consumer %d read %s at %s, which its put answered as %+v", shardID(s), c, data, r.SequenceNumber, want)
					}
					if i > 0 && !seqLess(h, read[s][c][i-1].SequenceNumber, r.SequenceNumber) {
						h.Fatalf("%s consumer %d read %s after %s: not increasing", shardID(s), c, r.SequenceNumber, read[s][c][i-1].SequenceNumber)
					}
					producer, index, _ := strings.Cut(data, "-")
					if index != strconv.Itoa(next[producer]) {
						h.Fatalf("%s consumer %d read %s where producer %s's record %d belongs", shardID(s), c, data, producer, next[producer])
					}
					next[producer]++
				}
				if len(read[s][c]) != len(read[s][0]) {
					h.Fatalf("%s consumers read %d and %d records", shardID(s), len(read[s][0]), len(read[s][c]))
				}
			}
		}
		if total != producers*perProducer {
			h.Fatalf("the consumers read %d records, want the %d put", total, producers*perProducer)
		}
		// Every record's data differs, so each is a blob of its own.
		if n := h.heldBlobs(); n != total {
			h.Errorf("a snapshot holds %d records' data, want %d", n, total)
		}
		if n := len(h.blobs.Refs()); n != total {
			h.Errorf("the blob store holds %d blobs, want one for each of the %d records", n, total)
		}
		call(h, kinesisapi.OpDeleteStream, &kinesisapi.DeleteStreamInput{StreamName: new("s")})
		if refs := h.blobs.Refs(); len(refs) != 0 {
			h.Errorf("after DeleteStream the blob store still holds %d blobs, want none: the stream's records, the readers' pins and the snapshots' are all released", len(refs))
		}
	})
}
