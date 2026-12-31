package dynamodb

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/dynamodbstreamsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/shardlog"
	"github.com/sustinbebustin/understudy/internal/store"
)

// The feed (dynamodb-streams.md 11.1 items 2-3; ADR 0014 amendment of
// 2026-10-26): after a write to a table with an enabled stream, and before
// the write is answered, the records DynamoDB Local appended to its own
// stream of the table are copied into understudy's log, stamped with the
// write's admission instant. The table's stream lock is held from before
// the forward until the drain ends, so each record is attributed to the
// write that made it.

// feedLocks are the stream locks, one per table.
type feedLocks struct {
	mu    sync.Mutex
	locks map[tableKey]*sync.Mutex
}

// lock takes the locks of tables in scope, in sorted name order so two
// writes never wait on each other, and returns their release.
func (f *feedLocks) lock(scope aws.Scope, tables []string) func() {
	f.mu.Lock()
	if f.locks == nil {
		f.locks = map[tableKey]*sync.Mutex{}
	}
	held := make([]*sync.Mutex, 0, len(tables))
	for _, t := range slices.Sorted(slices.Values(tables)) {
		k := tableKey{scope: scope, table: t}
		m, ok := f.locks[k]
		if !ok {
			m = &sync.Mutex{}
			f.locks[k] = m
		}
		held = append(held, m)
	}
	f.mu.Unlock()
	for _, m := range held {
		m.Lock()
	}
	return func() {
		for _, m := range slices.Backward(held) {
			m.Unlock()
		}
	}
}

// fed is passthrough with the feed, for a write whose tables names lists:
// PutItem, UpdateItem, DeleteItem, BatchWriteItem and TransactWriteItems
// (dynamodb-streams.md 11.1 item 2).
func fed[In any, P serializable[In]](s *Service, names func(*In) []string, a func(*In) answer) kernel.RawHandler[In] {
	return func(ctx context.Context, c *kernel.Call, in *In, w kernel.Wire) (kernel.RawResponse, *awserr.Error) {
		wanted := names(in)
		streamed := s.streamedTables(c.Scope(), func(t string) bool {
			return slices.ContainsFunc(wanted, func(n string) bool { return tableName(n) == t })
		})
		return s.feeding(ctx, c, P(in), w, a(in), wanted, streamed)
	}
}

// fedScope is passthrough with the feed, for a PartiQL call, whose tables
// are inside its statements: every table of the caller's scope with an
// enabled stream is locked and drained, so no statement is parsed
// (dynamodb-streams.md 11.1 item 2).
func fedScope[In any, P serializable[In]](s *Service) kernel.RawHandler[In] {
	return func(ctx context.Context, c *kernel.Call, in *In, w kernel.Wire) (kernel.RawResponse, *awserr.Error) {
		streamed := s.streamedTables(c.Scope(), func(string) bool { return true })
		return s.feeding(ctx, c, P(in), w, plainAnswer(in), noTables(in), streamed)
	}
}

// feeding is forward for a write to the tables streamed, under their stream
// locks, taken in sorted name order so writes to overlapping tables never
// deadlock. A table whose last drain failed is drained first, so its
// records keep the failed write's instant; once Local has answered,
// success or failure, each table is drained with c's. A call understudy
// refused before Local saw it drains nothing after it.
//
// Local carries out a write it received whether or not the caller waits, so
// a write once sent outlives its client by up to AnswerWait: Local's answer
// is what says its records are readable (dynamodb-streams.md 8.2), where a
// drain made as the client leaves can come before the commit and find
// nothing. When no answer comes, Local may have carried out the write, or
// may yet, so the drain is owed.
func (s *Service) feeding(ctx context.Context, c *kernel.Call, in smithy.Serializable, w kernel.Wire, a answer, addressed, streamed []string) (kernel.RawResponse, *awserr.Error) {
	if len(streamed) == 0 {
		return s.forward(ctx, c, in, w, a, addressed)
	}
	scope := c.Scope()
	defer s.feedLocks.lock(scope, streamed)()
	// A failed drain is kept pending, retried and journaled by drain; the
	// write's answer stays as it was (dynamodb-streams.md 11.1 item 3).
	for _, t := range streamed {
		s.drainFailed(ctx, c, scope, t)
	}
	o, err := s.prepare(ctx, c, in, w, a, addressed)
	if err != nil {
		return kernel.RawResponse{}, err
	}
	if ctx.Err() != nil {
		return kernel.RawResponse{}, awserr.RequestAborted()
	}
	settled, cancel := outliving(ctx, AnswerWait)
	defer cancel()
	local, err := s.send(settled, o.endpoint, exchangeOf(c), o.body)
	if err != nil {
		s.oweDrains(ctx, c, o.endpoint, streamed, unanswered(settled, err.AsError()))
		return kernel.RawResponse{}, err
	}
	for _, t := range streamed {
		s.drain(settled, c, scope, t, stampOf(c))
	}
	return rewrite(c, a, local)
}

// AnswerWait is how long a write sent to Local waits for its answer and its
// drain once its client has left, and how long a drain's retry waits for
// Local. A shutdown ends the calls in flight as clients that leave do, so
// it is shorter than the time the server then gives them to finish: a Local
// that never answers does not make the shutdown cut the write off. A write
// whose client still waits has no bound.
const AnswerWait = 3 * time.Second

// errSilent is the cause of a context that ended because Local took longer
// than AnswerWait.
var errSilent = errors.New("DynamoDB Local did not answer within " + AnswerWait.String())

// unanswered is why a request to Local on ctx failed with err: ctx's cause
// once it has ended, since err then says that a client left, which a retry
// does not have.
func unanswered(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// outliving is a context that ends wait after ctx does, with errSilent, or
// when cancelled.
func outliving(ctx context.Context, wait time.Duration) (context.Context, context.CancelFunc) {
	out, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		grace, done := context.WithTimeout(out, wait)
		defer done()
		<-grace.Done()
		cancel(errSilent)
	})
	return out, func() {
		stop()
		cancel(nil)
	}
}

// oweDrains marks a drain owed on each of streamed, and logs it, after c was
// sent to Local at endpoint and cause came instead of an answer. It does not
// read Local's stream now: a read before Local commits finds nothing and
// clears the mark, as the retry's does when Local commits later still. The
// record then waits for the next write to the table, takes that write's
// stamp, and is lost when the stream closes first: Local's stream does not
// tell a write not committed yet from one that changed nothing.
//
// A Local gone since the send owes nothing: an in-memory one took its
// records with it, and a drain that can only fail would refuse every call
// that closes the stream (closingStream). One that kept them on disk gives
// them to the next write's drain.
func (s *Service) oweDrains(ctx context.Context, c *kernel.Call, endpoint *url.URL, streamed []string, cause error) {
	if now, ok := s.local.Endpoint(); !ok || now.String() != endpoint.String() {
		return
	}
	for _, name := range streamed {
		if t, ok := s.enabledStream(c.Scope(), name); ok && s.oweDrain(ctx, c, c.Scope(), name, t, stampOf(c)) {
			s.kernel.Log().LogAttrs(ctx, slog.LevelWarn, "DynamoDB Local never answered a write it was sent; the write's stream record, if Local makes one, is read at the next write to the table or a second of emulator time later",
				slog.String("stream", t.arn.String()), slog.String("operation", c.Op().ID.Name), slog.String("error", cause.Error()))
		}
	}
}

// streamedTables are the tables of scope with an enabled stream that
// wanted keeps, in name order.
func (s *Service) streamedTables(scope aws.Scope, wanted func(table string) bool) []string {
	cell, ok := s.cells.Lookup(scope)
	if !ok {
		return nil
	}
	return store.Read(cell, func(st *State) []string {
		var out []string
		for _, l := range st.Streams {
			if l.Enabled && l.TableDeleted == nil && wanted(l.Table) && !slices.Contains(out, l.Table) {
				out = append(out, l.Table)
			}
		}
		slices.Sort(out)
		return out
	})
}

// writeStamp is what a write gives the records it made: its admission
// instant, and whether it was the TTL sweeper's delete, whose record
// carries userIdentity (dynamodb-streams.md 7.5, 11.1 item 4).
type writeStamp struct {
	at  clock.Instant
	ttl bool
}

// stampOf is c's writeStamp.
func stampOf(c *kernel.Call) writeStamp {
	o, isInternal := c.Origin().(ref.Internal)
	return writeStamp{at: c.Admitted(), ttl: isInternal && o.Via == ref.DynamoDBTTL}
}

// drainTimer is the kind of the timers that retry a failed drain.
const drainTimer kernel.TimerKind = "dynamodb.stream-drain"

// drainRetry is how long after a failed drain it is retried without a
// write: a short emulator-clock timer (dynamodb-streams.md 11.1 item 3).
const drainRetry = time.Second

// onDrainRetry is the retry timer's handler: it drains the table under its
// stream lock as tracked work, which never blocks the clock, for at most
// AnswerWait, so a silent Local does not keep the lock from other calls.
func (s *Service) onDrainRetry(c *kernel.Call, key clock.TimerKey, _ clock.Instant) {
	k, err := parseTableKey(key.ID)
	if err != nil {
		s.kernel.Log().LogAttrs(context.Background(), slog.LevelError, "dropped a DynamoDB stream drain timer", slog.String("error", err.Error()))
		return
	}
	s.kernel.Go(kernel.InvocationRunning, func(ctx context.Context) {
		defer s.feedLocks.lock(k.scope, []string{k.table})()
		bounded, cancel := context.WithTimeoutCause(ctx, AnswerWait, errSilent)
		defer cancel()
		// A drain that fails again arms the next retry itself.
		s.drainFailed(bounded, c, k.scope, k.table)
	})
}

// drainFailed drains table's stream when its last drain failed; the
// records take the failed write's stamp. It reports whether the log caught
// up, as drain does.
func (s *Service) drainFailed(ctx context.Context, c *kernel.Call, scope aws.Scope, table string) (caughtUp bool) {
	if t, ok := s.enabledStream(scope, table); ok && t.feed.failed != nil {
		return s.drain(ctx, c, scope, table, *t.feed.failed)
	}
	return true
}

// closingStream takes table's stream lock for a call that closes its
// stream, an UpdateTable disabling it or a DeleteTable, and first drains a
// pending failed drain: with the lock held no write is between its forward
// and its drain, so once the drain succeeds Local holds no record the log
// lacks, and closing the shard drops nothing (dynamodb-streams.md 11.1
// item 3). The caller holds the lock until the stream is closed in the
// state. A drain that fails again refuses the call before it reaches
// Local, as the closed shard would otherwise lack those records; the
// table, its stream and the pending records are unchanged.
func (s *Service) closingStream(ctx context.Context, c *kernel.Call, table string) (release func(), err *awserr.Error) {
	scope := c.Scope()
	if _, ok := s.enabledStream(scope, table); !ok {
		return func() {}, nil
	}
	release = s.feedLocks.lock(scope, []string{table})
	if !s.drainFailed(ctx, c, scope, table) {
		release()
		return nil, errLocalUnavailable("copy the stream records DynamoDB Local still holds for table "+table+" before closing its stream, so the call was not sent and the table and stream are unchanged", errDrainFailed)
	}
	return release, nil
}

// errDrainFailed is a drain that failed; drain logs its cause.
var errDrainFailed = errors.New("reading DynamoDB Local's stream failed (the server log has the cause)")

// feedTarget is what a drain needs of a table's enabled stream, copied out
// of the state: its label, which with the table names it, its ARN, the ARN
// of Local's stream, and the feed's position.
type feedTarget struct {
	label    clock.Instant
	arn      aws.ARN
	localARN string
	feed     localFeed
}

// enabledStream is the enabled stream of table in scope as a feedTarget.
func (s *Service) enabledStream(scope aws.Scope, table string) (feedTarget, bool) {
	cell, ok := s.cells.Lookup(scope)
	if !ok {
		return feedTarget{}, false
	}
	type found struct {
		t   feedTarget
		arn string
		ok  bool
	}
	f := store.Read(cell, func(st *State) found {
		l, ok := st.latestStream(table)
		if !ok || !l.Enabled {
			return found{}
		}
		return found{t: feedTarget{label: l.Label, localARN: l.localARN(), feed: l.log.feed}, arn: l.arn(scope), ok: true}
	})
	if !f.ok {
		return feedTarget{}, false
	}
	arn, err := aws.ParseARN(f.arn)
	if err != nil {
		return feedTarget{}, false
	}
	f.t.arn = arn
	return f.t, true
}

// fedLog is the log of t, table's enabled stream, while Local's stream that
// t names feeds it. It is false once the stream is no longer enabled or no
// longer in the state, and once Local's stream was replaced, as by a
// snapshot load or a reset: the stream then in the state can have t's label,
// which a load restores and a table created again on a frozen clock mints
// anew, but not t's Local label, which is the wall time at which Local made
// its stream and the only thing that tells Local's own stream ARNs apart.
func (st *State) fedLog(table string, t feedTarget) (*streamLog, bool) {
	l, ok := st.latestStream(table)
	if !ok || !l.Enabled || l.Label.Compare(t.label) != 0 || l.log.feed.label != t.feed.label {
		return nil, false
	}
	return l.log, true
}

// drain copies the records Local appended to its stream of table in scope
// since the feed's saved position into the log, each stamped with stamp's
// instant, a new eventID and, for a TTL sweeper's delete, userIdentity
// (dynamodb-streams.md 11.1 item 4, 7.5), and wakes the stream's readers.
// The caller holds the table's stream lock.
//
// A drain that fails appends nothing, keeps the stamp of the first write
// whose records it left in Local, is logged, journaled as the stream moving
// from Draining to DrainFailed, and is retried at the next write to the
// table or drainRetry later (dynamodb-streams.md 11.1 item 3); the write's
// answer stays as it was. While a failed drain is pending, every drain
// stamps with the failed write's stamp: Local's records carry nothing that
// tells which of several writes made them. A failed drain made good after
// Local's retention has passed is logged once more, as the records it owed
// may be gone (trimmedOwed). drain reports whether the log caught up: false
// only for a failed drain, true when it appended, or when the table has no
// enabled stream. A drain whose stream was replaced under it changes nothing
// and owes nothing, however it ended (fedLog): the records it was to copy
// went with the replaced table.
func (s *Service) drain(ctx context.Context, c *kernel.Call, scope aws.Scope, table string, stamp writeStamp) (caughtUp bool) {
	t, ok := s.enabledStream(scope, table)
	if !ok {
		return true
	}
	if t.feed.failed != nil {
		stamp = *t.feed.failed
	}
	replaced := false
	p, err := s.pull(ctx, c.Admitted(), scope, t.localARN, t.feed)
	if err == nil {
		replaced, err = s.appendPulled(c, scope, table, t, p, stamp)
	}
	if err != nil {
		if !s.oweDrain(ctx, c, scope, table, t, stamp) {
			return true
		}
		s.kernel.Log().LogAttrs(ctx, slog.LevelWarn, "draining DynamoDB Local's stream failed; its records stay in Local and are drained at the next write to the table or a second of emulator time later",
			slog.String("stream", t.arn.String()), slog.String("error", unanswered(ctx, err).Error()))
		return false
	}
	if t.feed.failed != nil && !replaced {
		c.Record(ctx, scope, journal.StateChange{Resource: t.arn, From: "DrainFailed", To: "Draining"})
		if trimmedOwed(t.feed, p, s.localWall()) {
			s.kernel.Log().LogAttrs(ctx, slog.LevelWarn, "DynamoDB Local trimmed its stream while a drain of it had been failing for 24 hours; any record Local made that long ago that understudy had not copied is gone and missing from the stream, and later records are unaffected",
				slog.String("stream", t.arn.String()), slog.Time("failing_since", t.feed.failedSince))
		}
	}
	return true
}

// oweDrain leaves a drain of t, table's enabled stream, pending with stamp:
// it is retried at the next write to the table or drainRetry later, and
// journaled as the stream moving from Draining to DrainFailed. It reports
// whether the drain is owed: not when t was replaced since it was read.
func (s *Service) oweDrain(ctx context.Context, c *kernel.Call, scope aws.Scope, table string, t feedTarget, stamp writeStamp) (owed bool) {
	if replaced := s.failDrain(c, scope, table, t, stamp); replaced {
		return false
	}
	s.kernel.Timers().Scheduler().Arm(s.drains.Key(tableKey{scope: scope, table: table}.path()), s.kernel.Clock().Now().Add(drainRetry))
	if t.feed.failed == nil {
		// Only the first failure is a change of state; a retry that fails
		// again leaves the stream DrainFailed.
		c.Record(ctx, scope, journal.StateChange{Resource: t.arn, From: "Draining", To: "DrainFailed"})
	}
	return true
}

// appendPulled appends p's records to the log of t, table's enabled
// stream, stamped with stamp, moves the feed's saved position past them and
// clears a pending failed drain, after applying the stream lifetimes
// (State.expire). A stream no longer enabled, or fed by another stream of
// Local's than the one p was read from, as after a snapshot load or a reset,
// takes nothing (fedLog): a load maps its restored stream to the tip of the
// table's new Local stream, whose shard is not p's. It reports whether t was
// so replaced.
func (s *Service) appendPulled(c *kernel.Call, scope aws.Scope, table string, t feedTarget, p pulled, stamp writeStamp) (replaced bool, err error) {
	replaced, werr := kernel.Write(c, s.cells, scope, func(state *State, now clock.Instant, tx *kernel.Tx) (bool, *awserr.Error) {
		expired := state.expire(now)
		log, ok := state.fedLog(table, t)
		if !ok || len(p.records) == 0 {
			if ok {
				log.feed.shard, log.feed.failed = p.shard, nil
			}
			if !expired {
				tx.Unchanged()
			}
			return !ok, nil
		}
		// An enabled stream's shard is open (disableStream and
		// tableDeleted close it as they disable it), so Append cannot
		// refuse; log.feed.last follows each record appended.
		log.feed.shard = p.shard
		for _, r := range p.records {
			v := r.value
			v.EventID = s.kernel.IDs().StreamEventID()
			v.TTL = stamp.ttl
			if _, err := log.shard.Append(stamp.at, v); err != nil {
				return false, awserr.Internalf(err)
			}
			log.feed.last = r.seq
		}
		log.feed.failed = nil
		tx.Wake(shardlog.WaitKey(t.arn))
		return false, nil
	})
	if werr != nil {
		return false, werr.AsError()
	}
	return replaced, nil
}

// failDrain keeps stamp as the pending failed drain of t, table's enabled
// stream, unless an earlier one is pending. It reports whether t was
// replaced since it was read (fedLog), which leaves nothing to drain.
func (s *Service) failDrain(c *kernel.Call, scope aws.Scope, table string, t feedTarget, stamp writeStamp) (replaced bool) {
	// A pending failed drain is not saved state, so the write changes
	// nothing a snapshot holds; it only needs the cell's lock. One the
	// kernel refuses leaves replaced false: the drain is still owed.
	replaced, _ = kernel.Write(c, s.cells, scope, func(state *State, _ clock.Instant, tx *kernel.Tx) (bool, *awserr.Error) {
		tx.Unchanged()
		log, ok := state.fedLog(table, t)
		if ok && log.feed.failed == nil {
			log.feed.failed, log.feed.failedSince = &stamp, s.localWall()
		}
		return !ok, nil
	})
	return replaced
}

// pulled is what one drain read from Local's stream.
type pulled struct {
	shard   string
	records []pulledRecord
	// trimmed is whether Local refused the feed's position as trimmed
	// (pullEach).
	trimmed bool
}

// pulledRecord is one of Local's records: its number in Local's stream
// and what the log keeps of it.
type pulledRecord struct {
	seq   string
	value streamRecord
}

// drainPage is GetRecords' largest Limit, so a drain takes as few calls as
// it can (dynamodb-streams.md 6.4).
const drainPage = 1000

// pull reads Local's stream localARN after feed's position, with requests
// stamped at (pullEach). A remembered shard that Local answers does not
// exist is forgotten and asked for again: a --persist directory written by
// 0.3.0 or earlier can name the shard of a stream that a snapshot load
// replaced, and only another load corrects it otherwise. Such a directory
// can also hold the replaced stream's last record number, when that version
// copied a record from it after the load. Local refuses that position as
// invalid, every drain fails, and only another load mends it: a read from
// TRIM_HORIZON would pass on the first load's own writes.
func (s *Service) pull(ctx context.Context, at clock.Instant, scope aws.Scope, localARN string, feed localFeed) (pulled, error) {
	var records []pulledRecord
	shard, trimmed, err := s.pullEach(ctx, at, scope, localARN, feed, func(r *localPageRecord) error {
		v, err := r.value()
		if err != nil {
			return err
		}
		records = append(records, pulledRecord{seq: r.Dynamodb.SequenceNumber, value: v})
		return nil
	})
	if feed.shard != "" && isLocalNotFound(err) {
		feed.shard = ""
		return s.pull(ctx, at, scope, localARN, feed)
	}
	if err != nil {
		return pulled{}, err
	}
	return pulled{shard: shard, records: records, trimmed: trimmed}, nil
}

// localStreamCall sends Local one DynamoDB Streams operation
// (callLocalStreams).
type localStreamCall func(op *registry.Operation, in, out any) error

// pullEach passes each record of Local's stream localARN numbered above
// feed's position to each, once and in order, and returns the stream's
// shard id: DescribeStream once to learn the shard, then a read after the
// saved number, or from TRIM_HORIZON before the first record.
//
// Local trims its own stream on the wall clock: a read is refused with
// TrimmedDataAccessException when the shard holds no record under 24 hours
// old, or when the position is below the oldest that is
// (dynamodb-streams.md 8.4). The saved position is below it once the last
// copied record is a day old and another table took a number of the
// counter all tables share (8.3 row 7). A refused position is therefore
// read again from TRIM_HORIZON, and trimmed reports it. That read asks
// Local for the shard again rather than trust the remembered id: Local's
// jar carries a shard rollover that nothing in a server run starts (8.4),
// and this costs one call where the position was already refused. A
// TRIM_HORIZON read refused the same way is a stream with nothing to
// read, not a failure. Records Local trimmed before any read reached them
// are gone.
//
// One refusal of a TRIM_HORIZON read is not that: Local issues the iterator
// at its oldest record under 24 hours old, and refuses the read when that
// record has passed 24 hours by then, although younger ones follow (8.4).
// Only a failed drain pending for a day leaves a record uncopied that long,
// so with one pending the read is asked once more, and the drain does not
// end with records still in Local. Without one the position stays where it
// was and the next drain reads them.
func (s *Service) pullEach(ctx context.Context, at clock.Instant, scope aws.Scope, localARN string, feed localFeed, each func(*localPageRecord) error) (shard string, trimmed bool, err error) {
	endpoint, ok := s.local.Endpoint()
	if !ok {
		return "", false, errStopped
	}
	call := func(op *registry.Operation, in, out any) error {
		return s.callLocalStreams(ctx, at, scope, endpoint, op, in, out)
	}
	shard = feed.shard
	if shard == "" {
		if shard, err = localShard(call, localARN); err != nil {
			return "", false, err
		}
	}
	// copied is the number of the last record each took. The read from
	// TRIM_HORIZON starts wherever Local's retention then begins, so it
	// passes on only what is above copied: no record is taken twice.
	copied := feed.last
	above := func(r *localPageRecord) error {
		if copied != "" && !localSeqAbove(r.Dynamodb.SequenceNumber, copied) {
			return nil
		}
		if err := each(r); err != nil {
			return err
		}
		copied = r.Dynamodb.SequenceNumber
		return nil
	}
	err = readLocalShard(call, localARN, shard, copied, above)
	if !isLocalTrimmed(err) {
		return shard, false, err
	}
	if feed.last != "" {
		if shard, err = localShard(call, localARN); err != nil {
			return "", false, err
		}
		if err = readLocalShard(call, localARN, shard, "", above); !isLocalTrimmed(err) {
			return shard, true, err
		}
	}
	if feed.failed != nil {
		if err = readLocalShard(call, localARN, shard, "", above); !isLocalTrimmed(err) {
			return shard, true, err
		}
	}
	return shard, true, nil
}

// localShard asks Local for the shard of its stream localARN: the last it
// lists, as Local keeps one shard per stream (dynamodb-streams.md 5.6).
func localShard(call localStreamCall, localARN string) (string, error) {
	var d struct {
		StreamDescription struct {
			Shards []struct {
				ShardID string `json:"ShardId"`
			}
		}
	}
	if err := call(dynamodbstreamsapi.OpDescribeStream.Descriptor(), map[string]string{"StreamArn": localARN}, &d); err != nil {
		return "", err
	}
	shards := d.StreamDescription.Shards
	if len(shards) == 0 {
		return "", &AnswerError{Op: dynamodbstreamsapi.OpDescribeStream.Descriptor().ID, Reason: "the stream " + localARN + " has no shard"}
	}
	return shards[len(shards)-1].ShardID, nil
}

// readLocalShard passes each record of shard of Local's stream localARN
// after the record numbered after, or from TRIM_HORIZON when after is
// empty, to each: GetShardIterator, then GetRecords until a page is empty.
func readLocalShard(call localStreamCall, localARN, shard, after string, each func(*localPageRecord) error) error {
	type iteratorIn struct {
		StreamArn         string
		ShardID           string `json:"ShardId"`
		ShardIteratorType string
		SequenceNumber    string `json:",omitempty"`
	}
	in := iteratorIn{StreamArn: localARN, ShardID: shard, ShardIteratorType: "TRIM_HORIZON"}
	if after != "" {
		in.ShardIteratorType, in.SequenceNumber = "AFTER_SEQUENCE_NUMBER", after
	}
	var it struct{ ShardIterator *string }
	if err := call(dynamodbstreamsapi.OpGetShardIterator.Descriptor(), in, &it); err != nil {
		return err
	}
	for next := it.ShardIterator; next != nil; {
		type recordsIn struct {
			ShardIterator string
			Limit         int
		}
		var page localPage
		if err := call(dynamodbstreamsapi.OpGetRecords.Descriptor(), recordsIn{ShardIterator: *next, Limit: drainPage}, &page); err != nil {
			return err
		}
		if len(page.Records) == 0 {
			break
		}
		for i := range page.Records {
			if err := each(&page.Records[i]); err != nil {
				return err
			}
		}
		next = page.NextShardIterator
	}
	return nil
}

// isLocalTrimmed reports whether err is Local refusing a read as behind
// its retention (dynamodb-streams.md 8.4).
func isLocalTrimmed(err error) bool {
	refused, ok := errors.AsType[*LocalError](err)
	return ok && refused.is("TrimmedDataAccessException")
}

// isLocalNotFound reports whether err is Local answering that the stream or
// the shard of a read does not exist.
func isLocalNotFound(err error) bool {
	refused, ok := errors.AsType[*LocalError](err)
	return ok && refused.is("ResourceNotFoundException")
}

// localRetention is how long Local keeps a stream record, on its wall clock
// (dynamodb-streams.md 8.4).
const localRetention = 24 * time.Hour

// drainFailMargin allows for the wall time between Local making a record
// and the drain of it being marked failed, which a slow Local stretches. It
// is a guess at an upper bound, not something Local states.
const drainFailMargin = 5 * time.Minute

// localWall is the wall time to compare with Local's, which stamps and
// trims its stream records on the host's wall clock: without the monotonic
// reading, which stops while the machine sleeps and Local's clock does not.
func (s *Service) localWall() time.Time { return s.kernel.Clock().Wall().Round(0) }

// trimmedOwed reports whether Local may have trimmed a record owed to feed,
// whose pending failed drain the read p made good at the wall time now. A
// record is trimmed by its own age, so that takes a drain failing for
// localRetention, less drainFailMargin: a failed drain alone, or a position
// refused because the last record copied is old, loses nothing. The read
// must also have started behind Local's retention or at TRIM_HORIZON, which
// Local answers from its oldest young record without saying what it
// dropped; a position Local still serves has every record after it. The
// answer is "may": a write that made no record can have failed the drain,
// and Local's shared numbers do not show a gap to be this table's (8.4).
func trimmedOwed(feed localFeed, p pulled, now time.Time) bool {
	if feed.failed == nil || now.Sub(feed.failedSince) < localRetention-drainFailMargin {
		return false
	}
	return p.trimmed || feed.last == ""
}

// localSeqAbove reports whether Local's sequence number a is above b. Both
// are decimal digits, which Local pads with zeros to 21 (dynamodb-streams.md
// 4.3); they compare as numbers whatever their padding.
func localSeqAbove(a, b string) bool {
	return shardlog.Seq(strings.TrimLeft(a, "0")).Compare(shardlog.Seq(strings.TrimLeft(b, "0"))) > 0
}

// localTip is feed moved to the end of Local's stream localARN: its shard
// and the number of its last record, which Local's stream may not have
// yet (an empty last then reads from TRIM_HORIZON). A snapshot load maps a
// restored stream to the tip of the table's new Local stream, so the
// load's own writes emit nothing (ADR 0009 amendment of 2026-10-27).
func (s *Service) localTip(ctx context.Context, at clock.Instant, scope aws.Scope, localARN string, feed localFeed) (localFeed, error) {
	shard, _, err := s.pullEach(ctx, at, scope, localARN, feed, func(r *localPageRecord) error {
		feed.last = r.Dynamodb.SequenceNumber
		return nil
	})
	if err != nil {
		return localFeed{}, err
	}
	feed.shard = shard
	return feed, nil
}

// localPage is a GetRecords answer of Local's, with the images as Local
// wrote them.
type localPage struct {
	Records           []localPageRecord
	NextShardIterator *string
}

// localPageRecord is one record of a localPage.
type localPageRecord struct {
	EventName string `json:"eventName"`
	Dynamodb  struct {
		Keys           image
		NewImage       image
		OldImage       image
		SequenceNumber string
		SizeBytes      int64
	} `json:"dynamodb"`
}

// value is what the log keeps of r, once every image parses.
func (r *localPageRecord) value() (streamRecord, error) {
	for _, im := range []image{r.Dynamodb.Keys, r.Dynamodb.NewImage, r.Dynamodb.OldImage} {
		if _, err := im.typed(); err != nil {
			return streamRecord{}, err
		}
	}
	d := r.Dynamodb
	return streamRecord{EventName: r.EventName, Keys: d.Keys, NewImage: d.NewImage, OldImage: d.OldImage, SizeBytes: d.SizeBytes}, nil
}

// callLocalStreams sends Local the DynamoDB Streams operation op with in
// as its body, under scope's credential signed at at, and decodes its
// answer into out: an error answer is a *LocalError, one that does not
// decode an *AnswerError. The feed's reads are understudy reading its own
// backend, not a principal's call, so they skip the pipeline.
func (s *Service) callLocalStreams(ctx context.Context, at clock.Instant, scope aws.Scope, endpoint *url.URL, op *registry.Operation, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, aerr := s.send(ctx, endpoint, exchange{scope: scope, op: op.ID, at: at}, body)
	if aerr != nil {
		return aerr.AsError()
	}
	if resp.Status != http.StatusOK {
		return localError(op, resp)
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return &AnswerError{Op: op.ID, Reason: err.Error()}
	}
	return nil
}
