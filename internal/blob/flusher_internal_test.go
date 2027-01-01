package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
)

// fakeDisk stands in for the disk's side of a flush.
type fakeDisk struct {
	mu sync.Mutex
	// holds are the digests of the bytes flushed.
	holds map[Ref]int
	// files are the files a flush was asked for, in order.
	files []os.FileInfo
	// refuse, when set, fails the flush of a file.
	refuse func(os.FileInfo) error
	// gate, when set, holds every flush until it is closed.
	gate chan struct{}
	// asked counts the flushes begun.
	asked int
	// log is what the store over the disk logged; read it after a Sync.
	log bytes.Buffer
}

func (d *fakeDisk) flush(f *os.File) error {
	d.mu.Lock()
	d.asked++
	d.mu.Unlock()
	if d.gate != nil {
		<-d.gate
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.files = append(d.files, info)
	if d.refuse != nil {
		if err := d.refuse(info); err != nil {
			return err
		}
	}
	d.holds[refOf(h)]++
	return nil
}

func (d *fakeDisk) flushed(ref Ref) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.holds[ref]
}

func (d *fakeDisk) flushes() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.files)
}

func (d *fakeDisk) begun() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.asked
}

func (d *fakeDisk) setRefuse(refuse func(os.FileInfo) error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refuse = refuse
}

// diskOver is a disk store whose flushes d answers, with room for limit
// blobs to wait for it.
func diskOver(t *testing.T, d *fakeDisk, limit int) *Store {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	log := slog.New(slog.NewTextHandler(&d.log, nil))
	s, err := NewDisk(root, log)
	if err != nil {
		t.Fatal(err)
	}
	d.holds = map[Ref]int{}
	s.flush = d.flush
	s.mode = diskMode{flusher: newFlusher(limit, log, s.flushBlob)}
	return s
}

// places is how many blobs wait for the disk.
func places(t *testing.T, s *Store) int {
	t.Helper()
	f := flusherOf(t, s)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.places
}

// failures are the blobs whose flush failed and that no Sync has repaired.
func failures(t *testing.T, s *Store) map[Ref]struct{} {
	t.Helper()
	f := flusherOf(t, s)
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.failed)
}

func flusherOf(t *testing.T, s *Store) *flusher {
	t.Helper()
	m, ok := s.mode.(diskMode)
	if !ok {
		t.Fatalf("mode = %T, want a disk store's", s.mode)
	}
	return m.flusher
}

func mustPut(t *testing.T, s *Store, body string) Ref {
	t.Helper()
	ref, _, err := s.Put(t.Context(), strings.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("Put(%.20q) = %v", body, err)
	}
	return ref
}

func temporaries(t *testing.T, s *Store) int {
	t.Helper()
	des, err := fs.ReadDir(s.root.FS(), tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	return len(des)
}

// A Put answers while the disk is still busy, and Sync does not return before
// the disk holds every blob stored until then: the checkpoint names them in an
// archive next (ADR 0009).
func TestSyncWaitsForEveryBlobStoredBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDisk{gate: make(chan struct{})}
		s := diskOver(t, d, maxUnflushed)
		refs := make([]Ref, maxFlushers+10)
		for i := range refs {
			refs[i] = mustPut(t, s, fmt.Sprint("body ", i))
		}
		done := make(chan error, 1)
		go func() { done <- s.Sync() }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("Sync = %v while the disk held none of the blobs", err)
		default:
		}
		close(d.gate)
		if err := <-done; err != nil {
			t.Fatalf("Sync = %v", err)
		}
		for i, ref := range refs {
			if d.flushed(ref) != 1 {
				t.Errorf("blob %d was flushed %d times before Sync returned, want once", i, d.flushed(ref))
			}
		}
	})
}

// The owner of a disk store's root closes the root once Close returns, so no
// flush may still be using a file under it. A blob whose flush failed stays
// recorded: Close repairs nothing.
func TestCloseWaitsForBackgroundFlushes(t *testing.T) {
	for _, tt := range []struct {
		name   string
		refuse func(os.FileInfo) error
		// failed is how many blobs Close leaves recorded as failed.
		failed int
	}{
		{name: "flushed"},
		{name: "refused", refuse: func(os.FileInfo) error { return syscall.EIO }, failed: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := &fakeDisk{gate: make(chan struct{}), refuse: tt.refuse}
				s := diskOver(t, d, 8)
				ref := mustPut(t, s, "body")
				closed := make(chan error, 1)
				go func() { closed <- s.Close() }()
				synctest.Wait()
				if len(closed) != 0 {
					t.Error("Close returned while a flush was running")
				}
				close(d.gate)
				if err := <-closed; err != nil {
					t.Errorf("Close = %v", err)
				}
				if n := d.flushes(); n != 1 {
					t.Errorf("the disk was asked for %d flushes before Close returned, want 1", n)
				}
				failed := failures(t, s)
				if _, ok := failed[ref]; len(failed) != tt.failed || ok != (tt.failed == 1) {
					t.Errorf("blobs recorded as failed after Close = %v, want %d", failed, tt.failed)
				}
			})
		})
	}
}

// Whoever holds a Ref can name it in an archive, also when another Put of the
// same bytes is the one that wrote the file.
func TestSyncCoversABlobAnotherPutPublished(t *testing.T) {
	t.Parallel()
	d := &fakeDisk{}
	s := diskOver(t, d, 8)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 25 {
				body := fmt.Sprint("shared body ", i)
				ref, _, err := s.Put(context.Background(), strings.NewReader(body), int64(len(body)))
				if err == nil {
					err = s.Sync()
				}
				if err != nil {
					t.Errorf("Put and Sync: %v", err)
					return
				}
				if d.flushed(ref) == 0 {
					t.Errorf("Sync returned before blob %d was flushed", i)
				}
			}
		})
	}
	wg.Wait()
}

// A blob is in the queue before anyone else can find it stored: a Put of the
// same bytes that found it earlier could name it in an archive after a Sync
// that never waited for it. The test stops a Put where it queues its blob, by
// holding the flusher's mutex: it must then hold the store's, which finding a
// blob takes. It is not parallel, so that no other test's Put is on the stacks
// it reads.
func TestABlobIsQueuedBeforeItCanBeFound(t *testing.T) {
	s := diskOver(t, &fakeDisk{}, 1)
	m, ok := s.mode.(diskMode)
	if !ok {
		t.Fatalf("mode = %T", s.mode)
	}
	put := make(chan error, 1)
	m.flusher.mu.Lock()
	go func() {
		_, _, err := s.Put(context.Background(), strings.NewReader("body"), 4)
		put <- err
	}()
	// Past admit the Put takes the store's mutex, so it stops there while the
	// flusher's is let go and taken again.
	waitForCall("(*flusher).admit(")
	s.mu.Lock()
	m.flusher.mu.Unlock()
	for places(t, s) == 0 {
		runtime.Gosched()
	}
	m.flusher.mu.Lock()
	s.mu.Unlock()
	waitForCall("(*flusher).add(")
	if s.mu.TryLock() {
		s.mu.Unlock()
		t.Error("a blob can be found before it is queued for the disk")
	}
	m.flusher.mu.Unlock()
	if err := <-put; err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(); err != nil {
		t.Fatal(err)
	}
}

// waitForCall waits until some goroutine is in a call of the function.
func waitForCall(function string) {
	stacks := make([]byte, 1<<20)
	for !bytes.Contains(stacks[:runtime.Stack(stacks, true)], []byte(function)) {
		runtime.Gosched()
	}
}

// The set of blobs waiting for the disk is what the checkpoint at shutdown has
// to flush within a container's stop grace, so it is bounded: a Put past the
// bound waits until the disk holds its blob. It flushes that itself, so as many
// clients as store blobs at once keep the disk busy, and a file system that
// commits flushes together takes them all in one go.
func TestPutWaitsForItsOwnBlobWhenTheDiskFallsBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit, writers = 2, 3 * maxFlushers
		d := &fakeDisk{gate: make(chan struct{})}
		s := diskOver(t, d, limit)
		mustPut(t, s, "one")
		mustPut(t, s, "two")

		type put struct {
			ref Ref
			err error
		}
		stored := make(chan put, writers)
		for i := range writers {
			go func() {
				ref, _, err := s.Put(context.Background(), strings.NewReader(fmt.Sprint("writer ", i)), -1)
				stored <- put{ref, err}
			}()
		}
		synctest.Wait()
		if len(stored) != 0 {
			t.Errorf("%d Puts returned with %d blobs waiting for a disk that takes none", len(stored), limit)
		}
		if n := places(t, s); n != limit {
			t.Errorf("%d blobs are left to a Sync, want %d", n, limit)
		}
		if n := d.begun(); n != limit+writers {
			t.Errorf("%d Puts past the bound keep the disk busy with %d flushes, want one each and the %d waiting", writers, n, limit)
		}
		close(d.gate)
		for range writers {
			p := <-stored
			if p.err != nil {
				t.Errorf("Put once the disk caught up = %v", p.err)
			} else if n := d.flushed(p.ref); n != 1 {
				t.Errorf("blob %s was flushed %d times when its Put returned, want once", p.ref, n)
			}
		}
		if err := s.Sync(); err != nil {
			t.Fatal(err)
		}
		if n := temporaries(t, s); n != 0 {
			t.Errorf("%d temporary files are left", n)
		}
		synctest.Wait()
		if n := places(t, s); n != 0 {
			t.Errorf("%d places are still taken with nothing left to flush", n)
		}
	})
}

// Bytes the store already holds need no flush, so their Put does not wait for
// one, however far behind the disk is.
func TestPutOfStoredBytesDoesNotWaitForTheDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDisk{gate: make(chan struct{})}
		s := diskOver(t, d, 1)
		first := mustPut(t, s, "body")
		again := make(chan Ref, 1)
		go func() {
			ref, _, err := s.Put(context.Background(), strings.NewReader("body"), 4)
			if err != nil {
				t.Errorf("Put of stored bytes = %v", err)
			}
			again <- ref
		}()
		synctest.Wait()
		if len(again) == 0 {
			t.Error("a Put of stored bytes waits for the disk")
		}
		close(d.gate)
		if ref := <-again; ref != first {
			t.Errorf("Put of stored bytes = %s, want %s", ref, first)
		}
		for range 2 {
			if err := s.Release(first); err != nil {
				t.Errorf("Release of one of two references = %v", err)
			}
		}
		if n := temporaries(t, s); n != 0 {
			t.Errorf("%d temporary files are left", n)
		}
	})
}

// A disk store flushes with fsync(2). A pipe has nothing to sync, and fsync(2)
// says so (EINVAL on Linux), which shows that the call was made.
func TestDiskStoreCallsFsync(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	s, err := NewDisk(root, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(r.Close(), w.Close()); err != nil {
			t.Error(err)
		}
	})
	if serr, ok := errors.AsType[*os.SyscallError](s.flush(w)); !ok || serr.Syscall != "fsync" {
		t.Errorf("flush of a pipe = %v, want the error of an fsync", serr)
	}
	f, err := root.Create("file")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.flush(f), f.Close()); err != nil {
		t.Errorf("flush of a file = %v", err)
	}
}

// Storing bytes the store already holds costs no flush, whatever their size.
func TestPutOfStoredBytesIsNotFlushedAgain(t *testing.T) {
	t.Parallel()
	for _, size := range []int64{100, flushInPut + 1} {
		d := &fakeDisk{}
		s := diskOver(t, d, 8)
		body := strings.Repeat("x", int(size))
		for range 5 {
			mustPut(t, s, body)
			if err := s.Sync(); err != nil {
				t.Fatal(err)
			}
		}
		if n := d.flushes(); n != 1 {
			t.Errorf("5 Puts of the same %d bytes made %d flushes, want 1", size, n)
		}
	}
}

// A large blob is on disk when its Put returns, so the bytes that wait for the
// disk stay bounded, and a disk that refuses it fails that Put.
func TestLargePutFlushesItsOwnBlob(t *testing.T) {
	t.Parallel()
	d := &fakeDisk{}
	s := diskOver(t, d, 8)
	ref := mustPut(t, s, strings.Repeat("x", int(flushInPut)+1))
	if d.flushed(ref) != 1 {
		t.Error("a large blob was not flushed when its Put returned")
	}
	d.setRefuse(func(os.FileInfo) error { return syscall.EIO })
	body := strings.Repeat("y", int(flushInPut)+1)
	if _, _, err := s.Put(t.Context(), strings.NewReader(body), int64(len(body))); !errors.Is(err, syscall.EIO) {
		t.Errorf("Put of a large blob the disk refused = %v, want EIO", err)
	}
	if got := len(s.Refs()); got != 1 || temporaries(t, s) != 0 {
		t.Errorf("the refused Put left %d blobs and %d temporary files, want 1 and 0", got, temporaries(t, s))
	}
}

// A blob the disk refused once is not on disk until its bytes were written to
// another file and that one was flushed: a second fsync of the first file can
// succeed although its pages were lost. Until then Sync fails, so no archive
// names the blob, and so do Puts, so that a client hears of the disk.
func TestSyncWritesABlobTheDiskRefusedAgain(t *testing.T) {
	t.Parallel()
	d := &fakeDisk{refuse: func(os.FileInfo) error { return syscall.EIO }}
	s := diskOver(t, d, 8)
	ref := mustPut(t, s, "body")
	for range 2 {
		if err := s.Sync(); !errors.Is(err, syscall.EIO) || !strings.Contains(err.Error(), ref.String()) {
			t.Fatalf("Sync with a disk that refuses the blob = %v, want EIO naming it", err)
		}
	}
	if _, _, err := s.Put(t.Context(), strings.NewReader("next"), 4); !errors.Is(err, syscall.EIO) {
		t.Errorf("Put after the disk refused a blob = %v, want EIO", err)
	}
	// The blob's first file still has its name, so no other can have its inode.
	first := d.files[0]
	d.setRefuse(func(f os.FileInfo) error {
		if os.SameFile(first, f) {
			return errors.New("the file the disk refused was flushed again")
		}
		return nil
	})
	if err := s.Sync(); err != nil {
		t.Fatalf("Sync once the disk recovered = %v", err)
	}
	if d.flushed(ref) != 1 {
		t.Errorf("the blob was flushed %d times once the disk recovered, want 1", d.flushed(ref))
	}
	// The repair leaves no other trace, so the log is where a failing disk shows.
	if log := d.log.String(); strings.Count(log, "level=WARN") != 1 || !strings.Contains(log, ref.String()) || !strings.Contains(log, syscall.EIO.Error()) {
		t.Errorf("the store logged %q, want one warning with the blob and the disk's error", log)
	}
	mustPut(t, s, "next")
	if err := s.Sync(); err != nil {
		t.Fatal(err)
	}
	r, err := s.Open(ref)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var got bytes.Buffer
	if _, err := got.ReadFrom(r); err != nil || got.String() != "body" {
		t.Errorf("the repaired blob reads %q, %v", got.String(), err)
	}
	if n := temporaries(t, s); n != 0 {
		t.Errorf("%d temporary files are left", n)
	}
}

// Bytes the disk lost for good fail every Sync that would let an archive name
// them, until the blob is deleted.
func TestSyncFailsWhileTheBytesOfABlobAreLost(t *testing.T) {
	t.Parallel()
	d := &fakeDisk{refuse: func(os.FileInfo) error { return syscall.EIO }}
	s := diskOver(t, d, 8)
	ref := mustPut(t, s, "body")
	if err := s.Sync(); err == nil {
		t.Fatal("Sync succeeded with a disk that refuses the blob")
	}
	d.setRefuse(nil)
	if err := s.root.WriteFile(ref.path(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.Sync(); err == nil || !strings.Contains(err.Error(), "bytes were lost") || !strings.Contains(err.Error(), ref.String()) {
			t.Fatalf("Sync of a blob whose bytes were lost = %v, want an error naming it", err)
		}
	}
	if err := s.Release(ref); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(); err != nil {
		t.Errorf("Sync after the lost blob was deleted = %v", err)
	}
	if n := temporaries(t, s); n != 0 {
		t.Errorf("%d temporary files are left", n)
	}
}
