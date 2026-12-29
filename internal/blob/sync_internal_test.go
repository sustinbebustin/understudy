package blob

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"testing"
	"time"
)

// The snapshot cut pins blobs under Gate.Exclusive and handlers retain them
// under cell locks, so neither may wait on the disk. Sync completing while the
// store's mutex is held shows that it flushes blobs and syncs the directory
// without that mutex, so Pin and Retain, which take only the mutex, never wait
// for either.
func TestSyncRunsWithoutTheStoreMutex(t *testing.T) {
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
	if _, _, err := s.Put(context.Background(), bytes.NewReader([]byte("body")), 4); err != nil {
		t.Fatal(err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- s.Sync() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Sync: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Sync waited for the store mutex")
	}
}
