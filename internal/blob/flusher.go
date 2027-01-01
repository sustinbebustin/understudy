package blob

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"syscall"
)

const (
	// maxUnflushed is how many published blobs may be waiting for the disk.
	// It bounds what a Sync, and so the checkpoint at shutdown, still has to
	// flush, and what a power loss can leave half written. The largest Kinesis
	// PutRecords, 500 records, fits. A longer queue hardly raises what clients
	// that keep writing get, since a Put past it flushes its own blob, and
	// lengthens the shutdown in proportion.
	maxUnflushed = 512

	// maxFlushers is how many blobs are flushed at once in the background. A
	// journaling file system commits the flushes that wait together in one go,
	// so the time to flush many blobs falls with their number.
	maxFlushers = 64

	// flushInPut is the size above which a Put flushes its blob itself: the
	// cost is then mostly its bytes, and leaving them would let the bytes
	// waiting for the disk grow past maxUnflushed times this.
	flushInPut int64 = 128 << 10
)

// flusher hands the blobs a disk store publishes to the disk in the
// background, so a Put does not wait for the disk. Its goroutines run only
// while blobs wait.
//
// Its mutex is taken under the store's and never the other way round.
type flusher struct {
	// flush flushes the file of one blob; a blob deleted meanwhile is not an
	// error.
	flush func(Ref) error
	// limit is how many blobs may wait for the disk.
	limit int
	log   *slog.Logger
	// syncing is held through a Store.Sync, so a second one cannot return
	// while the first still repairs what both must report.
	syncing sync.Mutex

	mu sync.Mutex
	// places counts the blobs admitted and not yet flushed.
	places  int
	queue   []unflushed
	running int
	// batch counts the blobs published since the last await.
	batch *sync.WaitGroup
	// failed holds the blobs whose flush failed since the last await.
	failed map[Ref]struct{}
}

// unflushed is a published blob whose bytes may not be on disk yet.
type unflushed struct {
	ref   Ref
	batch *sync.WaitGroup
}

func newFlusher(limit int, log *slog.Logger, flush func(Ref) error) *flusher {
	return &flusher{flush: flush, limit: limit, log: log, batch: new(sync.WaitGroup), failed: map[Ref]struct{}{}}
}

// admit reserves a place for one more blob, held until release. It refuses
// when as many blobs as the limit wait for the disk, or when one waits for a
// Sync to repair it: the caller then flushes its blob itself.
func (f *flusher) admit() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.places >= f.limit || len(f.failed) > 0 {
		return false
	}
	f.places++
	return true
}

// release gives back a place admit reserved: once its blob was flushed, or
// when the blob was not published after all.
func (f *flusher) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.places--
}

// add queues an admitted blob. It does not block, so the store calls it under
// its mutex, in one step with publishing the blob: whoever can name the blob
// then calls Sync after it was queued.
func (f *flusher) add(ref Ref) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batch.Add(1)
	f.queue = append(f.queue, unflushed{ref: ref, batch: f.batch})
	if f.running < maxFlushers {
		f.running++
		go f.run()
	}
}

// run flushes queued blobs until none is left.
func (f *flusher) run() {
	for {
		next, ok := f.next()
		if !ok {
			return
		}
		if err := f.flush(next.ref); err != nil {
			f.log.LogAttrs(context.Background(), slog.LevelWarn, "a stored blob did not reach the disk; the next checkpoint writes it again to a new file",
				slog.String("blob", next.ref.String()), slog.String("error", err.Error()))
			f.fail(next.ref)
		}
		next.batch.Done()
		f.release()
	}
}

func (f *flusher) next() (unflushed, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) == 0 {
		f.running--
		return unflushed{}, false
	}
	next := f.queue[0]
	f.queue = f.queue[1:]
	return next, true
}

// fail records a blob whose bytes the disk may not hold.
func (f *flusher) fail(ref Ref) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed[ref] = struct{}{}
}

// await waits until every blob added before the call was flushed and returns
// those whose flush failed, forgetting them.
func (f *flusher) await() map[Ref]struct{} {
	f.mu.Lock()
	batch := f.batch
	f.batch = new(sync.WaitGroup)
	f.mu.Unlock()
	batch.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	failed := f.failed
	f.failed = map[Ref]struct{}{}
	return failed
}

// flushFile hands f's bytes to the disk with fsync(2). On Linux they are then
// durable. On macOS the drive may still hold them in its cache, which
// os.File.Sync empties with F_FULLFSYNC; Store.Sync does that once for all
// blobs when it syncs the directory, instead of once per blob.
func flushFile(f *os.File) error {
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var flushed error
	err = conn.Control(func(fd uintptr) {
		for {
			flushed = syscall.Fsync(int(fd))
			if !errors.Is(flushed, syscall.EINTR) {
				return
			}
		}
	})
	return errors.Join(err, os.NewSyscallError("fsync", flushed))
}
