package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
}

func (d *fakeDisk) flush(f *os.File) error {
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
	s, err := NewDisk(root)
	if err != nil {
		t.Fatal(err)
	}
	d.holds = map[Ref]int{}
	s.flush = d.flush
	s.mode = diskMode{flusher: newFlusher(limit, s.flushBlob)}
	return s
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
// that never waited for it. The test stops a Put between the two by holding the
// flusher's mutex, which only code that holds the store's may then wait for.
func TestABlobIsQueuedBeforeItCanBeFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDisk{gate: make(chan struct{})}
		s := diskOver(t, d, 1)
		m, ok := s.mode.(diskMode)
		if !ok {
			t.Fatalf("mode = %T", s.mode)
		}
		// The first blob fills the flusher, so the second Put waits for a place.
		mustPut(t, s, "first")
		h := sha256.New()
		h.Write([]byte("second"))
		second := refOf(h)
		put := make(chan error, 1)
		go func() {
			_, _, err := s.Put(context.Background(), strings.NewReader("second"), 6)
			put <- err
		}()
		synctest.Wait()

		m.flusher.mu.Lock()
		<-m.flusher.slots // the first blob's place, given back below
		for {
			if _, err := s.root.Stat(second.path()); err == nil {
				break
			}
			runtime.Gosched()
		}
		for range 10_000 {
			if s.mu.TryLock() {
				_, found := s.entries[second]
				s.mu.Unlock()
				if found {
					t.Error("a blob can be found before it is queued for the disk")
					break
				}
			}
			runtime.Gosched()
		}
		m.flusher.mu.Unlock()
		close(d.gate)
		m.flusher.slots <- struct{}{}
		if err := <-put; err != nil {
			t.Fatal(err)
		}
		if err := s.Sync(); err != nil {
			t.Fatal(err)
		}
	})
}

// The set of blobs waiting for the disk is what the checkpoint at shutdown has
// to flush within a container's stop grace, so it is bounded: a Put past the
// bound waits for the disk, and gives up with its request.
func TestPutWaitsWhenTheDiskFallsBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &fakeDisk{gate: make(chan struct{})}
		s := diskOver(t, d, 2)
		mustPut(t, s, "one")
		mustPut(t, s, "two")

		ctx, cancel := context.WithCancel(t.Context())
		gaveUp, stored := make(chan error, 1), make(chan error, 1)
		go func() {
			_, _, err := s.Put(ctx, strings.NewReader("three"), 5)
			gaveUp <- err
		}()
		go func() {
			_, _, err := s.Put(context.WithoutCancel(ctx), strings.NewReader("four"), 4)
			stored <- err
		}()
		synctest.Wait()
		if len(gaveUp)+len(stored) != 0 {
			t.Fatal("a third Put returned while two blobs waited for a disk that takes two")
		}
		cancel()
		if err := <-gaveUp; !errors.Is(err, context.Canceled) {
			t.Errorf("Put of a cancelled request = %v, want context.Canceled", err)
		}
		close(d.gate)
		if err := <-stored; err != nil {
			t.Errorf("Put once the disk caught up = %v", err)
		}
		if err := s.Sync(); err != nil {
			t.Fatal(err)
		}
		if got := len(s.Refs()); got != 3 {
			t.Errorf("the store holds %d blobs, want 3: the cancelled Put stores nothing", got)
		}
		if n := temporaries(t, s); n != 0 {
			t.Errorf("%d temporary files are left", n)
		}
		synctest.Wait()
		if m, ok := s.mode.(diskMode); !ok || len(m.flusher.slots) != 0 {
			t.Errorf("places are still taken with nothing left to flush: %+v", s.mode)
		}
	})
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
