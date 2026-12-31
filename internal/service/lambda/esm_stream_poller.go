package lambda

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/service/lambda/esm"
	"github.com/sustinbebustin/understudy/internal/shardlog"
	"github.com/sustinbebustin/understudy/internal/store"
)

// A stream mapping's reader (lambda-stream-sources.md 12.5):
// the poller of a mapping on a DynamoDB or Kinesis stream, which reads
// either through its esm.StreamSource and holds no kind-specific code
// (12.1 item 4). It shares the SQS poller's lifecycle
// (esm_runtime.go): an idle reader waits on shardlog.WaitKey of its stream
// and steps when an append wakes it, so a quiet stream never holds a
// settle.
//
// Each shard of the stream is read and batched on its own: it has its
// checkpoint, its batching window and its failed batch waiting for a
// retry, so a batch that keeps failing pauses its own shard and no other
// (aws-doc 4.3, 5.1; 12.5 item 9), and a shard's records are always
// invoked in order. A step visits the shards in turn, starting after the
// shard the last step invoked, so no shard waits behind another's backlog.
// It reads a shard from the mapping's checkpoint through an
// esm.StreamSource as the execution role, gathering records into one
// batch until BatchSize, until the next record would take the serialized
// event past 6 MB, or until the shard's batching window closes. The
// window opens when the reader starts and again when each invocation of
// the shard's batch ends (aws-doc 4.2; kept per shard by inference from
// 4.3, as no AWS text says it and no Kinesis mapping is recorded). The
// step invokes the function synchronously on the first shard with a batch
// that is due and on success moves that shard's checkpoint past the
// batch; the next step goes on with the other shards. So the shards'
// invocations run one at a time, where AWS runs one per shard at once
// (aws-doc 4.3, "With more shards, there are more batches being processed
// at once"): an invocation in flight delays the other shards until it
// returns, which the CreateEventSourceMapping note states. A failed
// invocation retries the same batch after lambda.esm-stream.retry-delay
// (inferred, ESMS-06); under ReportBatchItemFailures a partial failure
// moves the checkpoint to just before the lowest reported record and
// retries from it (5.5). A mapping without a checkpoint on a shard reads
// from TRIM_HORIZON, or under LATEST from the shard's tip, which it saves
// as its checkpoint at once. A shard found with nothing to read, or
// waiting for its window or its retry, is not read again before that
// instant unless a record arrives on it (12.5 item 1): the reader waits
// on each shard's shardlog.ShardWaitKey, which tells a step the stream's
// wake asked for which shards to read. A wake that names no shard, as a
// DynamoDB stream's or a deleted stream's does, and a change to the
// mappings have every shard read again. A read that fails, other than by
// finding the stream gone, pauses its shard as a failing batch does: the
// shard is read again after a backoff of its own, from a second to five
// minutes of emulator time, and the others are read meanwhile.
//
// Every checkpoint move is journaled on the mapping's ARN as a StateChange
// between positions (TRIM_HORIZON, LATEST, AFTER <seq>, AT <seq>). A
// stream that is gone stops the reader with a StateChange from Polling to
// StreamGone, and a DynamoDB stream whose shards are all closed and read
// to their end, as a deleted table's are, with one from Polling to
// StreamClosed. The mapping stays Enabled; a DynamoDB mapping disables
// itself esm.DynamoDBClosedDelay later with AWS's reason (recorded, 7.3,
// the delay inferred from one sample) and journals Enabled to Disabled. A
// Kinesis mapping stays Enabled (unrecorded). A checkpoint, or
// the oldest record of a batch being retried, that falls behind the
// stream's retention drops the lost records without an on-failure record
// (inferred, UNVERIFIED), journals Polling to RecordsTrimmed and back, and
// resumes at TRIM_HORIZON (aws-doc 5.1, 5.3). Record age and retention
// are measured from the stored arrival, which GetRecords answers a
// mapping's read unfloored (dynamodb streamread.go creationExact).
//
// MaximumRetryAttempts discards a batch once that many retries have failed
// (5.2), and MaximumRecordAgeInSeconds discards each record past its age
// before an invocation (5.3); both move the checkpoint past what they
// discard. An invocation that does not reach the function is not counted
// (5.1). A discarded batch, or each record past its age, sends an
// on-failure record to the mapping's destination through the outbox, as
// the execution role (5.6). The invocation hangs from the step's poll: the
// stream does not report the events of the writes that appended its
// records.
//
// The reader's end is the whole stream's: a stream that is gone ends it
// whichever shard's read finds out, and a closed stream only once every
// shard is closed and read to its end.

// The stream reader's journal states, recorded on the mapping's ARN.
const (
	pollerStreamGone     journal.ResourceState = "StreamGone"
	pollerStreamClosed   journal.ResourceState = "StreamClosed"
	pollerRecordsTrimmed journal.ResourceState = "RecordsTrimmed"
)

// streamHeld is what a stream reader keeps between its steps; only the
// running step touches it.
type streamHeld struct {
	// stream is the mapping's source.
	stream aws.ARN
	// started is when the reader's first step ran, which opens every
	// shard's first batching window; zero before.
	started clock.Instant
	// shards are the stream's shards in the order its source lists them,
	// listed at the first step that can read the stream; nil before.
	shards []shardHeld
	// turn is the index in shards of the shard the next step visits first:
	// the one after the shard the last step invoked.
	turn int
	// ended is when a read found the stream gone, or closed with nothing
	// left to read; zero before. The reader then reads nothing until a load
	// or reset replaces the mapping's state, or the mapping is disabled and
	// enabled again, which starts a new reader.
	ended clock.Instant
}

// shardHeld is what a stream reader keeps of one shard between its steps.
type shardHeld struct {
	id string
	// retry is the shard's failed batch waiting for its retry; nil when
	// none is. Until it is invoked again or discarded the shard reads
	// nothing more.
	retry *streamRetry
	// window is when the shard's batching window opened: the reader's
	// first step, then the end of each invocation of a batch of the shard.
	window clock.Instant
	// rest is what the last visit left the shard waiting for, a shardWaits
	// or a shardEmpty, kept until a step that was asked for (woke): only a
	// record's arrival or a change of the mapping gives the shard something
	// to do sooner. Nil when the next step must visit the shard.
	rest shardNext
	// arrival is the reader's wait on the shard's shardlog.ShardWaitKey,
	// begun before the read that rest remembers: closed once a record has
	// arrived that the read may not have seen.
	arrival <-chan struct{}
	// failed is the wait after the shard's next failed read: zero until a
	// read of the shard fails, and again once one succeeds.
	failed time.Duration
}

// woke follows a request for a step, by the stream's wake or a change to
// the mappings, and forgets what the shards it concerns were left waiting
// for, so they are visited again, by this step or, when this one cannot
// read the stream, by the first that can. The stream's wake concerns the
// shards a record arrived on, each waited on again through wait before it
// is read. When it names none, as a DynamoDB stream's or a deleted
// stream's does, and when the mappings changed, every shard is concerned.
// A step asked for earlier that begins between a put's wake of the shard
// and its wake of the stream reads that shard, and the step the stream's
// wake then asks for finds none named and reads them all, one backing off
// from a failed read included: more reads than needed, never fewer.
func (sh *streamHeld) woke(by woken, wait func(store.WaitKey) <-chan struct{}) {
	arrived := false
	for i := range sh.shards {
		s := &sh.shards[i]
		select {
		case <-s.arrival:
			s.arrival, s.rest, arrived = wait(shardlog.ShardWaitKey(sh.stream, s.id)), nil, true
		default:
		}
	}
	if arrived && by != wokenByMappings {
		return
	}
	for i := range sh.shards {
		sh.shards[i].rest = nil
	}
}

// rests reports whether s has nothing to do at now, by what its last
// visit left.
func (s *shardHeld) rests(now clock.Instant) bool {
	switch rest := s.rest.(type) {
	case shardWaits:
		return now.Before(rest.at)
	case shardEmpty:
		return true
	case shardWorked, shardFailed, nil:
	}
	return false
}

// shardNext is what a visit to one shard leaves its reader to do.
//
//sumtype:decl
type shardNext interface{ isShardNext() }

// shardWorked invoked the function on a batch of the shard or discarded
// records of it: the reader steps again at once, the next shard first.
type shardWorked struct{}

// shardWaits has nothing to do for the shard before at, when its retry
// is due or its batching window closes.
type shardWaits struct{ at clock.Instant }

// shardEmpty found no record past the shard's checkpoint; closed when the
// shard is closed too, so none will follow.
type shardEmpty struct{ closed bool }

// shardFailed could not read the shard, for err.
type shardFailed struct{ err error }

func (shardWorked) isShardNext() {}
func (shardWaits) isShardNext()  {}
func (shardEmpty) isShardNext()  {}
func (shardFailed) isShardNext() {}

// streamRetry is a failed batch and when it is retried.
type streamRetry struct {
	batch esm.Batch[esm.StreamRecord]
	at    clock.Instant
	// attempts counts the batch's invocations that reached the function;
	// those that did not (a throttle, a missing function) are not attempts
	// (aws-doc, lambda-stream-sources.md 5.1).
	attempts int
	// request is the request id of the last of those invocations, which an
	// on-failure record names (5.6); empty before the first.
	request ids.LambdaRequestID
}

// newStreamPoller is the poller of mapping uuid, whose source is a
// DynamoDB or Kinesis stream; false when the stream ARN is not one this
// emulator can address.
func newStreamPoller(scope aws.Scope, uuid string, m Mapping) (*poller, bool) {
	stream, err := aws.ParseARN(m.Source)
	if err != nil {
		return nil, false
	}
	streamScope, serr := aws.ScopeOf(stream)
	if serr != nil {
		return nil, false
	}
	arn := aws.ARN{Partition: scope.Partition.String(), Service: "lambda", Region: scope.Region.String(), Account: scope.Account.String(), Resource: "event-source-mapping:" + uuid}
	return &poller{arn: arn, id: arn.String(), scope: scope, uuid: uuid, queueScope: streamScope, stream: &streamHeld{stream: stream}}, true
}

// streamStep runs one step of the stream reader pl on behalf of the
// timer's call c: once the mapping, its function and the stream's shards
// are known, it gives the shards their turns (visitShards). by is step's.
func (p *pollers) streamStep(ctx context.Context, c *kernel.Call, pl *poller, by woken) pollNext {
	sh := pl.stream
	if p.replaced(pl) {
		// The shards' waits end at their next wake or with the poller.
		*sh = streamHeld{stream: sh.stream}
	}
	if by != wokenByTimer {
		sh.woke(by, pl.wait)
	}
	m, ok := p.mapping(pl)
	switch {
	case !ok:
		return pollStop{}
	case m.Transition != nil && (m.Transition.State == MappingCreating || m.Transition.State == MappingEnabling):
		return pollAt{at: m.Transition.Settles}
	case !sh.ended.IsZero():
		return p.afterEnd(ctx, c, pl, m)
	}
	kind := m.SourceKind
	if _, _, ok := esm.StreamOf(kind); !ok {
		return pollStop{}
	}
	now := p.x.k.Clock().Now()
	if sh.started.IsZero() {
		sh.started = now
	}
	t, err := p.x.resolve(functionRef{scope: pl.scope, name: m.Function, qualifier: m.Qualifier})
	if err != nil {
		p.unavailable(ctx, c, pl, err)
		return pollAt{at: now.Add(pl.held.backoff())}
	}
	p.available(ctx, c, pl)
	target, ok := streamTarget(sh.stream, t.role)
	if !ok {
		return pollStop{}
	}
	src := newStreamSource(p.x.k, c, kind, target, sh.stream, t.role)
	if sh.shards == nil {
		shards, rerr := src.Shards(ctx)
		if rerr != nil {
			return p.readFailed(ctx, c, pl, kind, rerr)
		}
		for _, id := range shards {
			sh.shards = append(sh.shards, shardHeld{id: id, window: sh.started, arrival: pl.wait(shardlog.ShardWaitKey(sh.stream, id))})
		}
	}
	return p.visitShards(ctx, c, pl, t, m, kind, src, now)
}

// visitShards gives the shards of pl's stream their turns at now, from
// the reader's turn on, until one invokes the function or discards
// records, or a read finds the stream gone. A shard whose read fails
// otherwise waits its own backoff (failedRead) and the visit goes on.
// When every shard rests, the reader steps at the earliest instant one
// waits for, waits to be woken when none waits, or ends once every shard
// is closed and read to its end.
func (p *pollers) visitShards(ctx context.Context, c *kernel.Call, pl *poller, t target, m Mapping, kind esm.EventSourceKind, src esm.StreamSource, now clock.Instant) pollNext {
	sh := pl.stream
	// wake is the earliest instant a shard waits for, zero when none does;
	// closed is whether every shard is closed and read to its end.
	var wake clock.Instant
	closed := len(sh.shards) > 0
	for i := range sh.shards {
		at := (sh.turn + i) % len(sh.shards)
		s := &sh.shards[at]
		if !s.rests(now) {
			s.rest = p.visitShard(ctx, c, pl, t, m, kind, src, s, now)
		}
		if failed, ok := s.rest.(shardFailed); ok {
			var ends pollNext
			if s.rest, ends = p.failedRead(ctx, c, pl, kind, s, failed.err, now); ends != nil {
				sh.turn = (at + 1) % len(sh.shards)
				return ends
			}
		}
		switch next := s.rest.(type) {
		case shardWorked:
			s.rest, sh.turn = nil, (at+1)%len(sh.shards)
			return pollAgain{}
		case shardFailed:
			// failedRead replaced it above.
		case shardWaits:
			closed = false
			if wake.IsZero() || next.at.Before(wake) {
				wake = next.at
			}
		case shardEmpty:
			closed = closed && next.closed
		}
	}
	switch {
	case closed:
		return p.readFailed(ctx, c, pl, kind, errStreamClosed)
	case !wake.IsZero():
		return pollAt{at: wake}
	}
	return pollIdle{}
}

// visitShard gives the shard s of pl's stream its turn at now: it invokes
// the shard's failed batch again once its retry is due, or else reads the
// shard from its checkpoint and invokes the batch unless the shard's
// batching window still gathers records for it.
func (p *pollers) visitShard(ctx context.Context, c *kernel.Call, pl *poller, t target, m Mapping, kind esm.EventSourceKind, src esm.StreamSource, s *shardHeld, now clock.Instant) shardNext {
	if r := s.retry; r != nil {
		if now.Before(r.at) {
			return shardWaits{at: r.at}
		}
		// The retention is the stream's current one: fixed for DynamoDB, the
		// RetentionPeriodHours DescribeStreamSummary answers for Kinesis.
		// A failed read keeps the batch for its retry.
		retention, err := src.Retention(ctx)
		if err != nil {
			return shardFailed{err: err}
		}
		s.retry = nil
		if oldest := r.batch.Records()[0].Arrival; oldest.Compare(now.Add(-retention)) <= 0 {
			p.dropTrimmed(ctx, c, pl, s.id, "the oldest record of the batch being retried is past the stream's retention")
			return shardWorked{}
		}
		return p.expireAndInvoke(ctx, c, pl, t, m, kind, s, r.batch, r.attempts, r.request)
	}
	start, _, _ := esm.StreamOf(kind)
	from, err := p.checkpoint(ctx, c, pl, src, s.id, start)
	if err != nil {
		return shardFailed{err: err}
	}
	b, cut, closed, err := p.readShard(ctx, pl, src, s, from, int(m.BatchSize))
	switch {
	case err != nil:
		return shardFailed{err: err}
	case b.Len() == 0:
		return shardEmpty{closed: closed}
	}
	if m.Window > 0 && b.Len() < int(m.BatchSize) && !cut {
		if closes := s.window.Add(time.Duration(m.Window) * time.Second); now.Before(closes) {
			// The records stay in the stream; the step at closes, or one an
			// append wakes sooner, reads them again.
			return shardWaits{at: closes}
		}
	}
	return p.expireAndInvoke(ctx, c, pl, t, m, kind, s, b, 0, "")
}

// expireAndInvoke discards the records of b, read from the shard s, past
// their age, then invokes the function on the rest; attempts counts b's
// earlier invocations that reached the function. A record already past
// its age when read reports one invocation (recorded,
// lambda-stream-sources.md 5.3); one that passed it while being retried
// reports the invocations made (recorded approximateInvokeCount 8, 5.3).
// request is the last of those invocations' request id, empty before the
// first.
func (p *pollers) expireAndInvoke(ctx context.Context, c *kernel.Call, pl *poller, t target, m Mapping, kind esm.EventSourceKind, s *shardHeld, b esm.Batch[esm.StreamRecord], attempts int, request ids.LambdaRequestID) shardNext {
	rest, err := p.expireStream(ctx, c, pl, t, kind, s.id, b, attempts, request)
	switch {
	case err != nil:
		return shardFailed{err: err}
	case rest.Len() == 0:
		return shardWorked{}
	}
	return p.invokeStream(ctx, c, pl, t, m, kind, s, rest, attempts, request)
}

// expireStream discards the records of b, read from shard, whose age
// (now minus their arrival in the stream) exceeds the settings' limit,
// each on its own with RecordAgeExceeded (recorded batchSize 1,
// lambda-stream-sources.md 5.3; age measured from the arrival and one
// record each, inferred, ESMS-09), and returns the rest. Each record's
// approximateInvokeCount is the batch's attempts, at least 1, and its
// requestId the last invocation's, or a new one when none was made.
// Arrivals do not decrease within a shard, so the expired
// records lead the batch.
func (p *pollers) expireStream(ctx context.Context, c *kernel.Call, pl *poller, t target, kind esm.EventSourceKind, shard string, b esm.Batch[esm.StreamRecord], attempts int, request ids.LambdaRequestID) (esm.Batch[esm.StreamRecord], error) {
	limit, ok := streamSettingsOf(kind).RecordAge.(esm.MaxAge)
	if !ok {
		return b, nil
	}
	oldest := p.x.k.Clock().Now().Add(-time.Duration(limit.Seconds) * time.Second)
	records := b.Records()
	n := 0
	for n < len(records) && records[n].Arrival.Before(oldest) {
		n++
	}
	if n == 0 {
		return b, nil
	}
	failed := make([]esm.FailedBatch, n)
	for i := range failed {
		id := request
		if attempts == 0 {
			id = p.x.k.IDs().LambdaRequestID()
		}
		failed[i] = p.failedBatch(pl, t, shard, records[i:i+1], esm.RecordAgeExceeded{}, max(attempts, 1), id)
	}
	p.discardStream(ctx, c, pl, t, kind, shard, failed)
	return batchOf(records[n:])
}

// streamSettingsOf is a stream kind's settings; the zero settings for an
// SQS kind, which the stream reader never holds.
func streamSettingsOf(kind esm.EventSourceKind) esm.StreamSettings {
	_, settings, _ := esm.StreamOf(kind)
	return settings
}

// failedBatch is what an on-failure record reports of records, read from
// shard and discarded now for cond after count invocations, the last
// numbered request (lambda-stream-sources.md 5.6).
func (p *pollers) failedBatch(pl *poller, t target, shard string, records []esm.StreamRecord, cond esm.FailCondition, count int, request ids.LambdaRequestID) esm.FailedBatch {
	return esm.FailedBatch{
		RequestID:   string(request),
		FunctionARN: t.invoked.String(),
		Condition:   cond,
		InvokeCount: count,
		Timestamp:   p.x.k.Clock().Now(),
		Stream:      pl.stream.stream,
		Shard:       shard,
		First:       records[0],
		Last:        records[len(records)-1],
		Size:        len(records),
	}
}

// batchOf batches records, part of a batch that fit, so they fit.
func batchOf(records []esm.StreamRecord) (esm.Batch[esm.StreamRecord], error) {
	var b esm.Batch[esm.StreamRecord]
	for _, r := range records {
		if _, err := b.Add(r); err != nil {
			return esm.Batch[esm.StreamRecord]{}, err
		}
	}
	return b, nil
}

// discardStream discards the failed batches of shard, in sequence order
// ("Lambda discards the records and continues", aws-doc,
// lambda-stream-sources.md 5.1), and moves the checkpoint past the last.
// With an on-failure destination in kind's settings, the same write hands
// the outbox one on-failure record per batch in kind's form (5.6), sent
// once as the execution role t runs as: a destination that is
// missing or refuses it is journaled as a failed delivery, and the batch
// stays discarded. Without one, the log says what was lost.
func (p *pollers) discardStream(ctx context.Context, c *kernel.Call, pl *poller, t target, kind esm.EventSourceKind, shard string, failed []esm.FailedBatch) {
	dest := streamSettingsOf(kind).OnFailure
	var sends []delivery.Request
	for i := range failed {
		f := &failed[i]
		if req, ok := onFailureDelivery(dest, pl.arn, t.role, esm.FailureRecord(kind, *f)); ok {
			sends = append(sends, req)
		} else {
			p.x.k.Log().LogAttrs(ctx, slog.LevelWarn, "an event source mapping discarded stream records its retry limit or record age ended; the mapping has no on-failure destination, and it continues after them",
				pl.attrs(slog.String("condition", conditionName(f.Condition)), slog.String("shard", shard), slog.String("first", string(f.First.Seq)), slog.String("last", string(f.Last.Seq)),
					slog.Int("records", f.Size), slog.Int("approximate_invoke_count", f.InvokeCount))...)
		}
	}
	last := failed[len(failed)-1].Last.Seq
	if err := p.moveCheckpoint(c, pl, shard, shardlog.After{Seq: last}, false, sends); err != nil {
		p.x.k.Log().LogAttrs(ctx, slog.LevelError, "an event source mapping could not move its stream checkpoint past discarded records or hand their on-failure records to the outbox; the records may be read and delivered again",
			pl.attrs(slog.String("shard", shard), slog.String("error", err.Message))...)
	}
}

// conditionName is cond's name in an on-failure record and the log.
func conditionName(cond esm.FailCondition) string {
	switch cond.(type) {
	case esm.RetryAttemptsExhausted:
		return "RetryAttemptsExhausted"
	case esm.RecordAgeExceeded:
		return "RecordAgeExceeded"
	}
	return ""
}

// onFailureDelivery is the outbox request that sends record, an on-failure
// record of the mapping source, to dest as role: SendMessage to a queue,
// or Publish to a topic with no subject and no attributes
// (lambda-stream-sources.md 5.6), each attempted once. A
// failed send counts as a destination record's failure
// (delivery.DestinationRecord). False when dest is no destination.
func onFailureDelivery(dest esm.OnFailure, source, role aws.ARN, record []byte) (delivery.Request, bool) {
	req := delivery.Request{Source: source, Policy: delivery.None{}, Sender: &delivery.LambdaSender{Role: role, Carries: delivery.DestinationRecord}}
	switch d := dest.(type) {
	case esm.QueueDestination:
		req.Mechanism, req.Target = delivery.ESMToSQS, delivery.SQSQueue{ARN: d.ARN, Body: string(record)}
	case esm.TopicDestination:
		req.Mechanism, req.Target = delivery.ESMToSNS, delivery.SNSTopic{ARN: d.ARN, Message: string(record)}
	case esm.NoDestination, nil:
		return delivery.Request{}, false
	}
	return req, true
}

// errStreamClosed is a stream whose shards are all closed and read to
// their end, as a deleted table's or a disabled stream's are.
var errStreamClosed = errors.New("every shard of the stream is closed and read to its end")

// readShard batches the records of the shard s from from, page after
// page, until the batch holds limit records, the next record would not
// fit in its 6 MB (cut), or the shard has no more; closed reports an empty
// batch from a closed shard, which has nothing past from. A read that
// succeeds ends the backoff of the shard's earlier failures, and of the
// reader's. A read that fails after earlier pages filled part of the
// batch ends the filling: the batch goes on, and the next step meets the
// error.
func (p *pollers) readShard(ctx context.Context, pl *poller, src esm.StreamSource, s *shardHeld, from shardlog.Position, limit int) (b esm.Batch[esm.StreamRecord], cut, closed bool, err error) {
	for b.Len() < limit {
		page, err := src.Read(ctx, s.id, from, limit-b.Len())
		switch {
		case err != nil && b.Len() > 0:
			return b, false, false, nil
		case err != nil:
			return b, false, false, err
		}
		pl.held.retry, s.failed = 0, 0
		for _, r := range page.Records {
			added, err := b.Add(r)
			if err != nil {
				return esm.Batch[esm.StreamRecord]{}, false, false, err
			}
			if !added {
				return b, true, false, nil
			}
		}
		if len(page.Records) == 0 || page.Closed {
			return b, false, page.Closed && b.Len() == 0, nil
		}
		from = page.Next
	}
	return b, false, false, nil
}

// failedRead follows a read of the shard s of pl's stream, of kind, that
// failed for err at now. It returns how the step ends when the failure is
// not the shard's to wait out: a stream that is gone ends the reader
// (readFailed), and a checkpoint behind the trim horizon drops the lost
// records, resumes at TRIM_HORIZON and steps again
// (lambda-stream-sources.md 5.1, 5.3). Any other failure is logged and
// pauses that shard alone, as a failing batch does (5.1): it returns what
// the shard waits for, its own backoff, which only a read of the shard
// that succeeds ends, and the step goes on with the other shards.
func (p *pollers) failedRead(ctx context.Context, c *kernel.Call, pl *poller, kind esm.EventSourceKind, s *shardHeld, err error, now clock.Instant) (rest shardNext, ends pollNext) {
	if _, gone := errors.AsType[*esm.GoneError](err); gone {
		return nil, p.readFailed(ctx, c, pl, kind, err)
	}
	if trimmed, ok := errors.AsType[*shardlog.TrimmedError](err); ok {
		if _, horizon := trimmed.From.(shardlog.TrimHorizon); !horizon {
			p.dropTrimmed(ctx, c, pl, trimmed.Shard, "the checkpoint is past the stream's retention")
			return nil, pollAgain{}
		}
	}
	p.x.k.Log().LogAttrs(ctx, slog.LevelWarn, "an event source mapping could not read a shard of its stream; it reads the stream's other shards meanwhile and tries this one again, backing off from a second to five minutes of emulator time, or at once when a record arrives on the shard or the mapping changes",
		pl.attrs(slog.String("shard", s.id), slog.String("error", err.Error()))...)
	return shardWaits{at: now.Add(backoff(&s.failed))}, nil
}

// readFailed follows a failure to read pl's stream, of kind, as a whole.
// A stream that is gone, or for a kind with a esm.ClosedDelay closed and
// read to its end, ends the reader (streamEnded); any other failure, of
// listing the shards, is logged and backs off.
func (p *pollers) readFailed(ctx context.Context, c *kernel.Call, pl *poller, kind esm.EventSourceKind, err error) pollNext {
	if gone, ok := errors.AsType[*esm.GoneError](err); ok {
		return p.streamEnded(ctx, c, pl, kind, pollerStreamGone, gone.Reason)
	}
	if errors.Is(err, errStreamClosed) {
		if _, disables := esm.ClosedDelay(kind); !disables {
			return pollIdle{}
		}
		return p.streamEnded(ctx, c, pl, kind, pollerStreamClosed, err.Error())
	}
	p.x.k.Log().LogAttrs(ctx, slog.LevelWarn, "an event source mapping could not list its stream's shards; it tries again, backing off from a second to five minutes of emulator time, or at once when the stream receives a record",
		pl.attrs(slog.String("error", err.Error()))...)
	return pollAt{at: p.x.k.Clock().Now().Add(pl.held.backoff())}
}

// streamEnded stops pl's reader, whose stream of kind a read found ended
// for reason, journaling the change from Polling to state. A kind with a
// esm.ClosedDelay steps again once the delay has passed, to disable the
// mapping (afterEnd); any other kind's mapping stays Enabled, reading
// nothing.
func (p *pollers) streamEnded(ctx context.Context, c *kernel.Call, pl *poller, kind esm.EventSourceKind, state journal.ResourceState, reason string) pollNext {
	now := p.x.k.Clock().Now()
	pl.stream.ended = now
	p.record(ctx, c, pl, pollerPolling, state)
	delay, disables := esm.ClosedDelay(kind)
	if !disables {
		p.x.k.Log().LogAttrs(ctx, slog.LevelWarn, "an event source mapping's stream is gone; its reader stops and the mapping stays Enabled, which on AWS is unrecorded for this kind of stream. Delete the mapping, or create one on a new stream",
			pl.attrs(slog.String("reason", reason))...)
		return pollIdle{}
	}
	p.x.k.Log().LogAttrs(ctx, slog.LevelWarn, "an event source mapping's stream is closed or gone; its reader stops and the mapping disables itself once the delay has passed, as on AWS. Delete the mapping, or create one on the table's new stream",
		pl.attrs(slog.String("reason", reason), slog.Duration("delay", delay))...)
	return pollAt{at: now.Add(delay)}
}

// afterEnd is a step of pl's reader after its stream ended: a mapping m
// whose kind has a esm.ClosedDelay disables itself once that delay from
// the end has passed (disableClosed); any other waits, reading nothing.
func (p *pollers) afterEnd(ctx context.Context, c *kernel.Call, pl *poller, m Mapping) pollNext {
	delay, disables := esm.ClosedDelay(m.SourceKind)
	switch {
	case !disables:
		return pollIdle{}
	case m.Transition != nil:
		return pollAt{at: m.Transition.Settles}
	}
	if at := pl.stream.ended.Add(delay); p.x.k.Clock().Now().Before(at) {
		return pollAt{at: at}
	}
	return p.disableClosed(ctx, c, pl)
}

// disableClosed disables pl's mapping because its stream closed or is
// gone, reporting AWS's reason (ESMS-14 11), and journals the change from
// Enabled to Disabled on the mapping's ARN. It settles at once: AWS's
// reads two seconds apart showed no Disabling between. LastModified is
// unchanged (inferred: the capture does not report it). A mapping that
// changed since the step read it is read again.
func (p *pollers) disableClosed(ctx context.Context, c *kernel.Call, pl *poller) pollNext {
	disabled, err := write(p.x.svc, c, pl.scope, func(st *State, _ clock.Instant, tx *kernel.Tx) (bool, *awserr.Error) {
		m, ok := st.Mappings[pl.uuid]
		if !ok || m.Source != pl.source().String() || !m.polled() || m.Transition != nil {
			tx.Unchanged()
			return false, nil
		}
		m.Enabled, m.StreamClosed = false, true
		st.Mappings[pl.uuid] = m
		tx.Wake(mappingsChanged)
		return true, nil
	})
	switch {
	case err != nil:
		p.x.k.Log().LogAttrs(ctx, slog.LevelError, "an event source mapping whose stream is closed could not disable itself; it stays Enabled, reading nothing, and tries again",
			pl.attrs(slog.String("error", err.Message))...)
		return pollAt{at: p.x.k.Clock().Now().Add(pl.held.backoff())}
	case !disabled:
		return pollAgain{}
	}
	p.record(ctx, c, pl, journal.ResourceState(MappingEnabled), journal.ResourceState(MappingDisabled))
	p.x.k.Log().LogAttrs(ctx, slog.LevelWarn, "an event source mapping disabled itself because its stream is closed, as on AWS; enabling it again reads the stream again",
		pl.attrs()...)
	return pollStop{}
}

// dropTrimmed drops the records of shard that pl lost to the stream's
// retention, without an on-failure record (inferred, UNVERIFIED; the
// CreateEventSourceMapping note says so), and moves its checkpoint to
// TRIM_HORIZON, journaling both edges of the RecordsTrimmed state.
func (p *pollers) dropTrimmed(ctx context.Context, c *kernel.Call, pl *poller, shard, why string) {
	p.record(ctx, c, pl, pollerPolling, pollerRecordsTrimmed)
	p.x.k.Log().LogAttrs(ctx, slog.LevelWarn, "an event source mapping lost records to its stream's retention; it drops them without an on-failure record and resumes at TRIM_HORIZON",
		pl.attrs(slog.String("shard", shard), slog.String("reason", why))...)
	p.saveCheckpoint(ctx, c, pl, shard, shardlog.TrimHorizon{}, false)
	p.record(ctx, c, pl, pollerRecordsTrimmed, pollerPolling)
}

// checkpoint is where pl reads shard from: its checkpoint, else
// TRIM_HORIZON, or under LATEST the shard's tip, resolved now and saved
// as the checkpoint so the records that arrive after it are read. A
// mapping created under the create-instant anchor already has that
// checkpoint; this resolves it under first-read, and for a mapping loaded
// from a version 2 snapshot, which saved none.
func (p *pollers) checkpoint(ctx context.Context, c *kernel.Call, pl *poller, src esm.StreamSource, shard string, start esm.StreamStart) (shardlog.Position, error) {
	pos, _ := store.View2(p.x.svc.cells, pl.scope, func(st *State) (shardlog.Position, *awserr.Error) {
		return st.checkpoint(pl.uuid, shard), nil
	})
	if pos != nil {
		return pos, nil
	}
	if _, latest := start.(esm.Latest); !latest {
		return shardlog.TrimHorizon{}, nil
	}
	tip, err := shardTip(ctx, src, shard)
	if err != nil {
		return nil, err
	}
	p.saveCheckpoint(ctx, c, pl, shard, tip, false)
	return tip, nil
}

// saveCheckpoint moves pl's checkpoint of shard to next, journaling the
// move on the mapping's ARN, and marks the mapping
// processed when a batch succeeded. A shard without a checkpoint moves
// from the mapping's starting position. A failed save is logged: the
// records after the old checkpoint may be delivered again.
func (p *pollers) saveCheckpoint(ctx context.Context, c *kernel.Call, pl *poller, shard string, next shardlog.Position, processed bool) {
	if werr := p.moveCheckpoint(c, pl, shard, next, processed, nil); werr != nil {
		p.x.k.Log().LogAttrs(ctx, slog.LevelError, "an event source mapping could not save its stream checkpoint; the records after its previous checkpoint may be delivered again",
			pl.attrs(slog.String("error", werr.Message))...)
	}
}

// moveCheckpoint is saveCheckpoint's write, which also hands sends to the
// outbox once it commits.
func (p *pollers) moveCheckpoint(c *kernel.Call, pl *poller, shard string, next shardlog.Position, processed bool, sends []delivery.Request) *awserr.Error {
	_, werr := write(p.x.svc, c, pl.scope, func(st *State, _ clock.Instant, tx *kernel.Tx) (struct{}, *awserr.Error) {
		for i := range sends {
			tx.Deliver(sends[i])
		}
		m, ok := st.Mappings[pl.uuid]
		if !ok {
			tx.Unchanged()
			return struct{}{}, nil
		}
		from := checkpointState(st.checkpoint(pl.uuid, shard))
		if start, _, ok := esm.StreamOf(m.SourceKind); ok && from == "" {
			from = journal.ResourceState(esm.StreamStartName(start))
		}
		if to := checkpointState(next); to != from {
			tx.Record(pl.scope, journal.StateChange{Resource: pl.arn, From: from, To: to})
		}
		st.setCheckpoint(pl.uuid, shard, next)
		if processed {
			m.Processed = true
			st.Mappings[pl.uuid] = m
		}
		return struct{}{}, nil
	})
	return werr
}

// checkpointState names a checkpoint in the journal:
// TRIM_HORIZON, LATEST, AFTER <seq> or AT <seq>; "" for none.
func checkpointState(p shardlog.Position) journal.ResourceState {
	switch p := p.(type) {
	case shardlog.TrimHorizon:
		return "TRIM_HORIZON"
	case shardlog.Latest:
		return "LATEST"
	case shardlog.After:
		return journal.ResourceState("AFTER " + string(p.Seq))
	case shardlog.At:
		return journal.ResourceState("AT " + string(p.Seq))
	case shardlog.AtTime:
		return journal.ResourceState("AT_TIMESTAMP " + p.At.String())
	}
	return ""
}

// invokeStream runs the function synchronously on b, read from the shard
// s, as Lambda on its own behalf (as for SQS, esm_batch.go); attempts
// counts the batch's earlier invocations that reached the function. The
// shard's batching window opens again when the invocation ends. A success
// moves the checkpoint past b and marks the mapping processed. An
// invocation that did not reach the function is retried without counting
// (lambda-stream-sources.md 5.1). A failure counts and goes to
// failStream. Under ReportBatchItemFailures, a partial failure first
// moves the checkpoint to just before the lowest reported record and
// keeps only the records from it (5.5); when that leaves out records, the
// rest is a new batch whose count lambda.esm-stream.partial-resend-budget
// restarts or continues (inferred, ESMS-08). request is the last earlier
// invocation's request id; the invocation made here replaces it.
func (p *pollers) invokeStream(ctx context.Context, c *kernel.Call, pl *poller, t target, m Mapping, kind esm.EventSourceKind, s *shardHeld, b esm.Batch[esm.StreamRecord], attempts int, request ids.LambdaRequestID) shardNext {
	fn := kernel.Target{Scope: pl.scope, As: kernel.AsPlatform{Name: lambdaService}, Via: ref.LambdaESM}
	var invoked ids.LambdaRequestID
	out, err := kernel.Invoke(withInvokedRequest(ctx, &invoked), p.x.k, c, lambdaapi.OpInvoke, fn, &lambdaapi.InvokeInput{
		FunctionName: t.invoked.String(), InvocationType: new(lambdaapi.InvocationTypeRequestResponse), Payload: b.Event(),
	})
	s.window = p.x.k.Clock().Now()
	if err != nil {
		p.x.k.Log().LogAttrs(ctx, slog.LevelInfo, "an event source mapping's stream batch did not reach its function; it is retried with the same records and the attempt is not counted",
			pl.attrs(slog.String("shard", s.id), slog.Int("records", b.Len()), slog.String("reason", err.Message))...)
		p.retryStream(kind, s, b, attempts, request)
		return shardWorked{}
	}
	attempts++
	request = invoked
	fail := func(rest esm.Batch[esm.StreamRecord], attempts int, response esm.RetryAttemptsExhausted) shardNext {
		p.failStream(ctx, c, pl, t, kind, s, rest, attempts, request, response)
		return shardWorked{}
	}
	records := b.Records()
	seqs := make([]string, len(records))
	for i, r := range records {
		seqs[i] = string(r.Seq)
	}
	response := esm.RetryAttemptsExhausted{StatusCode: int(out.StatusCode), ExecutedVersion: smithy.Deref(out.ExecutedVersion), FunctionError: smithy.Deref(out.FunctionError)}
	switch v := streamVerdict(out, m.ReportFailures, seqs).(type) {
	case esm.Failed:
		p.x.k.Log().LogAttrs(ctx, slog.LevelInfo, "an event source mapping's stream batch failed",
			pl.attrs(slog.String("shard", s.id), slog.Int("records", b.Len()), slog.Int("attempts", attempts), slog.String("reason", v.Reason))...)
		return fail(b, attempts, response)
	case esm.PartiallyFailed:
		lowest := slices.Index(seqs, v.IDs[0])
		p.x.k.Log().LogAttrs(ctx, slog.LevelInfo, "an event source mapping's stream batch partially failed; it is retried from the lowest reported record",
			pl.attrs(slog.String("shard", s.id), slog.Int("records", b.Len()), slog.Int("attempts", attempts), slog.String("lowest", v.IDs[0]))...)
		if lowest == 0 {
			return fail(b, attempts, response)
		}
		p.saveCheckpoint(ctx, c, pl, s.id, shardlog.After{Seq: records[lowest-1].Seq}, false)
		rest, err := batchOf(records[lowest:])
		if err != nil {
			return shardFailed{err: err}
		}
		if p.x.svc.opts.Streams.ResendBudget == esm.ResendRestart {
			attempts = 0
		}
		return fail(rest, attempts, response)
	case esm.Succeeded:
	}
	p.saveCheckpoint(ctx, c, pl, s.id, shardlog.After{Seq: records[len(records)-1].Seq}, true)
	return shardWorked{}
}

// streamVerdict reads an invocation that reached the function: a function
// error is complete failure; under report the response is read as
// lambda-stream-sources.md 5.5 records; otherwise any result is success.
func streamVerdict(out *lambdaapi.InvokeOutput, report bool, seqs []string) esm.Verdict {
	switch {
	case out.FunctionError != nil:
		return esm.Failed{Reason: "the function failed: " + *out.FunctionError}
	case report:
		return esm.ReadStreamResponse(out.Payload, seqs)
	}
	return esm.Succeeded{}
}

// failStream follows a failed invocation of b, read from the shard s, the
// batch's attempts-th: once MaximumRetryAttempts + 1 invocations have
// failed, b is discarded with RetryAttemptsExhausted and response, the
// last invocation's (recorded, lambda-stream-sources.md 5.2); otherwise b
// is kept for its retry. A batch whose last retry fails is reported so
// even when its records have also passed their age (inferred, ESMS-09).
// The record names request, the last invocation's id. Once understudy is
// stopping no batch is discarded, since the function may have failed on a
// call understudy no longer serves: the checkpoint stays before b, which
// the next start reads and invokes again (ADR 0023).
func (p *pollers) failStream(ctx context.Context, c *kernel.Call, pl *poller, t target, kind esm.EventSourceKind, s *shardHeld, b esm.Batch[esm.StreamRecord], attempts int, request ids.LambdaRequestID, response esm.RetryAttemptsExhausted) {
	limit, limited := streamSettingsOf(kind).Retries.(esm.Attempts)
	switch {
	case p.x.k.Stopping():
		p.x.k.Log().LogAttrs(ctx, slog.LevelInfo, "an event source mapping keeps the stream batch that failed while understudy was stopping; a restart with --persist reads it again from the mapping's checkpoint",
			pl.attrs(slog.String("shard", s.id), slog.Int("records", b.Len()))...)
	case limited && attempts > int(limit.N):
		p.discardStream(ctx, c, pl, t, kind, s.id, []esm.FailedBatch{p.failedBatch(pl, t, s.id, b.Records(), response, attempts, request)})
		return
	}
	p.retryStream(kind, s, b, attempts, request)
}

// retryStream keeps b, read from the shard s after attempts counted
// invocations, the last numbered request, as the shard's retry after
// lambda.esm-stream.retry-delay: under poll-interval, kind's documented
// polling interval (lambda-stream-sources.md 4.1). Only that shard waits
// for it (aws-doc 5.1).
func (p *pollers) retryStream(kind esm.EventSourceKind, s *shardHeld, b esm.Batch[esm.StreamRecord], attempts int, request ids.LambdaRequestID) {
	at := p.x.k.Clock().Now()
	if p.x.svc.opts.Streams.RetryDelay == esm.RetryAfterPollInterval {
		at = at.Add(esm.PollInterval(kind))
	}
	s.retry = &streamRetry{batch: b, at: at, attempts: attempts, request: request}
}
