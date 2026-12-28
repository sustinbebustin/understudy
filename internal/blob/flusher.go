package blob

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
)

const (
	// maxUnflushed is how many published blobs may be waiting for the disk.
	// It bounds what a Sync, and so the checkpoint at shutdown, still has to
	// flush, and what a power loss can leave half written.
	maxUnflushed = 1024

	// maxFlushers is how many blobs are flushed at once. A journaling file
	// system commits the flushes that wait together in one go, so the time to
	// flush many blobs falls with their number.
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
	// slots holds one element per blob admitted and not yet flushed.
	slots chan struct{}
	// syncing is held through a Store.Sync, so a second one cannot return
	// while the first still repairs what both must report.
	syncing sync.Mutex

	mu      sync.Mutex
	queue   []unflushed
	running int
	// batch counts the blobs published since the last settle.
	batch *sync.WaitGroup
	// failed holds the blobs whose flush failed since the last settle.
	failed map[Ref]struct{}
}

// unflushed is a published blob whose bytes may not be on disk yet.
type unflushed struct {
	ref   Ref
	batch *sync.WaitGroup
}

func newFlusher(limit int, flush func(Ref) error) *flusher {
	return &flusher{flush: flush, slots: make(chan struct{}, limit), batch: new(sync.WaitGroup), failed: map[Ref]struct{}{}}
}

// admit waits until fewer than the limit of blobs wait for the disk and
// reserves a place for one more, which add takes or cancel gives back.
func (f *flusher) admit(ctx context.Context) error {
	select {
	case f.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for the disk to take the %d blobs stored before this one: %w", cap(f.slots), ctx.Err())
	}
}

func (f *flusher) cancel() { <-f.slots }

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
			f.fail(next.ref)
		}
		next.batch.Done()
		<-f.slots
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

// fail records a blob whose bytes the disk may not hold. The flush's error is
// not kept: settle's caller flushes the bytes again and reports what that says.
func (f *flusher) fail(ref Ref) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed[ref] = struct{}{}
}

// failing reports whether a blob waits for a Sync to repair it.
func (f *flusher) failing() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.failed) > 0
}

// settle waits until every blob added before the call was flushed and returns
// those whose flush failed, forgetting them.
func (f *flusher) settle() map[Ref]struct{} {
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
