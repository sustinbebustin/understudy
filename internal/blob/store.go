package blob

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
)

// DefaultSpillAbove is the size above which a memory-mode store keeps a blob
// on disk instead of in memory.
const DefaultSpillAbove int64 = 8 << 20

// MaxSpillAbove is the largest spill threshold NewMemory accepts. A larger
// one would let a single in-memory body grow without a useful bound.
const MaxSpillAbove int64 = 1 << 30

const (
	blobDir = "sha256"
	tmpDir  = "tmp"
)

// Store holds content-addressed blobs with reference counts. A disk store
// keeps every blob under its root; a memory store keeps blobs up to its spill
// threshold in memory and larger ones in a private temporary directory.
//
// A disk store's Put does not wait for the disk: the blobs it publishes are
// flushed in the background, and Sync waits for them. So until a Sync returns,
// a power loss can leave a name under sha256/ on missing or partial bytes; the
// caller persists the name only after a Sync, and drops blobs nothing persisted
// names when it opens the store again (NewDisk). At most maxUnflushed blobs of
// at most flushInPut bytes wait for the disk at once: a Put past that, or of a
// larger blob, flushes its blob itself before it publishes it.
//
// Store's mutex is held over no other lock but the flusher's, which is a leaf.
// The bytes of a Put are written to tmp/ before it is taken; under it run only
// the file operations that must be atomic with the index: the rename that
// publishes a blob or replaces one whose flush failed, the rename that detaches
// a deleted blob from sha256/ into tmp/ (Release or Prune), and the open in
// Open and Range. So a concurrent Put or Import of the same bytes never renames
// onto a file being removed and an open never races the removal of its blob. No
// flush and no unlink runs under it, and detached blobs and duplicate temporary
// files are deleted after unlocking, so Pin and Retain, which run under the
// snapshot gate and cell locks, never wait on a disk flush or on unlinking a
// large file.
type Store struct {
	root *os.Root
	mode storeMode
	// flush hands an open file's bytes to the disk: flushFile, or a test's.
	flush func(*os.File) error

	mu      sync.Mutex
	entries map[Ref]*entry
}

// storeMode says where a store keeps blobs and who owns its root.
//
//sumtype:decl
type storeMode interface{ isStoreMode() }

// memoryMode keeps blobs of at most limit bytes in memory and larger ones
// under dir, a temporary directory the store owns and Close removes.
type memoryMode struct {
	limit int64
	dir   string
}

// diskMode keeps every blob under a root the caller owns, and flushes them.
type diskMode struct{ flusher *flusher }

func (memoryMode) isStoreMode() {}
func (diskMode) isStoreMode()   {}

type entry struct {
	refs  int
	size  int64
	place placement
}

// placement says where a blob's bytes live.
//
//sumtype:decl
type placement interface{ isPlacement() }

type inMemory struct{ b []byte }

type onDisk struct{}

func (inMemory) isPlacement() {}
func (onDisk) isPlacement()   {}

// NewMemory returns a store that keeps blobs of at most spillAbove bytes in
// memory and larger ones in a new temporary directory under spillDir (the
// system temp directory when empty). A spillAbove of zero or less means
// DefaultSpillAbove; one above MaxSpillAbove is refused with
// *SpillAboveError. Close removes the temporary directory.
func NewMemory(spillDir string, spillAbove int64) (*Store, error) {
	switch {
	case spillAbove <= 0:
		spillAbove = DefaultSpillAbove
	case spillAbove > MaxSpillAbove:
		return nil, &SpillAboveError{Value: spillAbove}
	}
	dir, err := os.MkdirTemp(spillDir, "understudy-blobs-")
	if err != nil {
		return nil, fmt.Errorf("create blob spill directory under %q: %w", spillDir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open blob spill directory %q: %w", dir, err), os.RemoveAll(dir))
	}
	if err := initLayout(root); err != nil {
		return nil, errors.Join(err, root.Close(), os.RemoveAll(dir))
	}
	return &Store{root: root, mode: memoryMode{limit: spillAbove, dir: dir}, flush: flushFile, entries: map[Ref]*entry{}}, nil
}

// NewDisk returns a store that keeps every blob under root as sha256/<hex>.
// Blobs already there (a persisted data directory) are indexed with no
// references, without re-hashing. After a power loss one that no Sync covered
// may hold partial bytes, so before the first Put or Import the caller retains
// the blobs its persisted state names, which a Sync made durable before that
// state was, and calls Prune to delete the rest. A Put before that could take
// partial bytes for its own. Leftover temporary files from an interrupted Put
// are removed. log hears of a blob the disk refused after its Put returned. The
// caller owns root and closes it after Close.
func NewDisk(root *os.Root, log *slog.Logger) (*Store, error) {
	if err := root.RemoveAll(tmpDir); err != nil {
		return nil, fmt.Errorf("clear temporary blobs in %q: %w", root.Name(), err)
	}
	if err := initLayout(root); err != nil {
		return nil, err
	}
	if err := syncDir(root, "."); err != nil {
		return nil, fmt.Errorf("sync blob directory %q: %w", root.Name(), err)
	}
	s := &Store{root: root, flush: flushFile, entries: map[Ref]*entry{}}
	s.mode = diskMode{flusher: newFlusher(maxUnflushed, log, s.flushBlob)}
	existing, err := fs.ReadDir(root.FS(), blobDir)
	if err != nil {
		return nil, fmt.Errorf("list blobs in %q: %w", root.Name(), err)
	}
	for _, de := range existing {
		ref, err := ParseRef(de.Name())
		if err != nil || !de.Type().IsRegular() {
			return nil, &UnexpectedFileError{Name: blobDir + "/" + de.Name()}
		}
		info, err := de.Info()
		if err != nil {
			return nil, fmt.Errorf("stat blob %s in %q: %w", ref, root.Name(), err)
		}
		s.entries[ref] = &entry{size: info.Size(), place: onDisk{}}
	}
	return s, nil
}

// Put stores the bytes of r and returns their Ref and size, holding one
// reference for the caller. The digest is computed while the bytes are
// written, so memory stays bounded whatever the size. sizeHint is the
// expected size, or negative when unknown; it only steers where the bytes are
// buffered and is never trusted as the real size.
//
// In a disk store the bytes may not be on disk when Put returns: Sync makes
// them durable. When the disk refuses them after that, the store logs it and
// Sync writes them again, and fails if the disk refuses them once more. Until
// a Sync has, every Put of new bytes flushes its own blob, and fails when the
// disk refuses that one.
func (s *Store) Put(ctx context.Context, r io.Reader, sizeHint int64) (Ref, int64, error) {
	b, err := s.stage(ctx, r, sizeHint)
	if err != nil {
		return Ref{}, 0, err
	}
	if err := s.publish(b); err != nil {
		return Ref{}, 0, err
	}
	return b.ref, b.size, nil
}

// Open returns a reader over the whole blob.
func (s *Store) Open(ref Ref) (io.ReadSeekCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[ref]
	if !ok {
		return nil, &NotFoundError{Ref: ref}
	}
	return s.openLocked(ref, e)
}

// Range returns a reader over length bytes of the blob starting at offset.
// The range must lie within the blob (*RangeError otherwise); resolving
// HTTP range semantics is the caller's job.
func (s *Store) Range(ref Ref, offset, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[ref]
	if !ok {
		return nil, &NotFoundError{Ref: ref}
	}
	if offset < 0 || length < 0 || offset > e.size || length > e.size-offset {
		return nil, &RangeError{Ref: ref, Offset: offset, Length: length, Size: e.size}
	}
	br, err := s.openLocked(ref, e)
	if err != nil {
		return nil, err
	}
	return readCloser{Reader: io.NewSectionReader(br, offset, length), Closer: br}, nil
}

// Size returns the blob's size in bytes.
func (s *Store) Size(ref Ref) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[ref]
	if !ok {
		return 0, &NotFoundError{Ref: ref}
	}
	return e.size, nil
}

// Retain adds a reference to a stored blob.
func (s *Store) Retain(ref Ref) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[ref]
	if !ok {
		return &NotFoundError{Ref: ref}
	}
	e.refs++
	return nil
}

// Release drops a reference. The last release deletes the blob.
func (s *Store) Release(ref Ref) error {
	return s.detaching(func() ([]detached, error) {
		e, ok := s.entries[ref]
		switch {
		case !ok:
			return nil, &NotFoundError{Ref: ref}
		case e.refs == 0:
			return nil, &NotRetainedError{Ref: ref}
		}
		e.refs--
		if e.refs > 0 {
			return nil, nil
		}
		return s.detachLocked(ref, e)
	})
}

// Prune deletes every blob with no references: the blobs NewDisk indexed
// that no loaded state retained. Nothing else leaves a blob without one: Put
// and Import store a blob with a reference and the last Release deletes it.
// The snapshot load and the --persist startup call it once they have
// retained every blob the loaded state names; calling it before that retain
// pass ends deletes blobs the state still needs.
func (s *Store) Prune() error {
	return s.detaching(func() ([]detached, error) {
		var ds []detached
		var errs []error
		for ref, e := range s.entries {
			if e.refs == 0 {
				d, err := s.detachLocked(ref, e)
				ds = append(ds, d...)
				errs = append(errs, err)
			}
		}
		return ds, errors.Join(errs...)
	})
}

// Pin retains every ref at once, all or nothing, and returns the function
// that releases them. The snapshot cut pins the blobs its sections name so
// they outlive concurrent deletes until the archive is written. Pin does no
// I/O and the store's mutex is never held across a sync, so it is safe under
// the gate; unpin may delete files and is called after the gate is released.
// Calling unpin again does nothing.
func (s *Store) Pin(refs []Ref) (unpin func() error, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ref := range refs {
		if _, ok := s.entries[ref]; !ok {
			return nil, &NotFoundError{Ref: ref}
		}
	}
	for _, ref := range refs {
		s.entries[ref].refs++
	}
	return s.unpinner(slices.Clone(refs)), nil
}

// Sync makes a disk store durable: every blob published, and every blob
// deleted, before Sync was called survives a crash or power loss. It waits for
// the background flushes of those blobs, at most maxUnflushed, then syncs
// sha256/. A deleted blob's file may outlive a crash in tmp/, which NewDisk
// clears. The --persist checkpoint calls it after releasing the gate and before
// renaming the archive into place, so every blob the archive names is durable
// before the archive is.
//
// A blob whose flush failed is written again to a new file. Flushing the first
// one again would prove nothing: once Linux has reported a failed write-back it
// can take the lost pages for written, and the next fsync succeeds. When the
// new file fails too, Sync fails, and the next one tries again.
//
// Sync takes the store's mutex only to put such a new file in place. A memory
// store's blobs do not outlive the process, so Sync does nothing there.
func (s *Store) Sync() error {
	switch m := s.mode.(type) {
	case memoryMode:
		return nil
	case diskMode:
		m.flusher.syncing.Lock()
		defer m.flusher.syncing.Unlock()
		var errs []error
		for ref := range m.flusher.await() {
			if err := s.rewrite(ref); err != nil {
				m.flusher.fail(ref)
				errs = append(errs, fmt.Errorf("blob %s did not reach the disk: %w", ref, err))
			}
		}
		if err := errors.Join(errs...); err != nil {
			return fmt.Errorf("sync blobs in %q: %w; blobs stored since the last sync may not survive a crash", s.root.Name(), err)
		}
		if err := syncDir(s.root, blobDir); err != nil {
			return fmt.Errorf("sync blob directory %q: %w; blobs stored since the last sync may not survive a crash", s.root.Name()+"/"+blobDir, err)
		}
		return nil
	}
	return nil
}

// Refs returns every stored blob, sorted.
func (s *Store) Refs() []Ref {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.SortedFunc(maps.Keys(s.entries), func(a, b Ref) int { return strings.Compare(a.hex, b.hex) })
}

// Import copies every sha256/<hex> blob in src into the store and holds one
// reference to each for the caller, taken as the blob is stored or, when the
// store already has it, found: from then on no Release by anyone else
// deletes it. Loading state retains the blobs it uses and then calls unpin,
// which drops the holds and with them every blob nothing else references;
// calling unpin again does nothing. Each file is re-hashed, and one whose
// bytes do not match its name is refused with *CorruptBlobError without
// being stored. A src with no sha256 directory (a snapshot whose state holds
// no blobs) imports nothing. An Import that fails has dropped the holds it
// took, so it leaves every blob that had a reference with the count it had
// and none of the blobs it stored. A hold is a reference, so dropping it,
// here as in unpin, deletes a blob the import found with none: one NewDisk
// indexed that no load has retained yet, which Prune would delete too.
func (s *Store) Import(ctx context.Context, src fs.FS) (unpin func() error, err error) {
	des, err := fs.ReadDir(src, blobDir)
	if errors.Is(err, fs.ErrNotExist) {
		return func() error { return nil }, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list blobs to import: %w", err)
	}
	held := make([]Ref, 0, len(des))
	for _, de := range des {
		ref, err := s.importOne(ctx, src, de)
		if err != nil {
			return nil, errors.Join(err, s.unpinner(held)())
		}
		held = append(held, ref)
	}
	return s.unpinner(held), nil
}

// Export returns a reader over the whole blob for the snapshot writer.
func (s *Store) Export(ref Ref) (io.ReadCloser, error) {
	return s.Open(ref)
}

// Close removes a memory store's temporary directory and every blob in it.
// A memory store is unusable afterwards. Closing a disk store waits for its
// background flushes, so its root's owner can close the root; blobs stored
// since the last Sync are not durable.
func (s *Store) Close() error {
	switch m := s.mode.(type) {
	case memoryMode:
		return errors.Join(s.root.Close(), os.RemoveAll(m.dir))
	case diskMode:
		m.flusher.syncing.Lock()
		defer m.flusher.syncing.Unlock()
		for ref := range m.flusher.await() {
			m.flusher.fail(ref)
		}
		return nil
	}
	return nil
}

// unpinner returns the unpin of a Pin or an Import: it releases one reference
// to each of held, and calling it again does nothing.
func (s *Store) unpinner(held []Ref) func() error {
	return sync.OnceValue(func() error {
		errs := make([]error, 0, len(held))
		for _, ref := range held {
			errs = append(errs, s.Release(ref))
		}
		return errors.Join(errs...)
	})
}

// importOne stores the blob file de of src's sha256 directory, whose name
// must be the Ref of its bytes, with one reference, and returns that Ref.
func (s *Store) importOne(ctx context.Context, src fs.FS, de fs.DirEntry) (Ref, error) {
	name := blobDir + "/" + de.Name()
	want, err := ParseRef(de.Name())
	if err != nil || !de.Type().IsRegular() {
		return Ref{}, &UnexpectedFileError{Name: name}
	}
	f, err := src.Open(name)
	if err != nil {
		return Ref{}, fmt.Errorf("open blob %s to import: %w", name, err)
	}
	defer f.Close()
	hint := int64(-1)
	if info, err := f.Stat(); err == nil {
		hint = info.Size()
	}
	b, err := s.stage(ctx, f, hint)
	if err != nil {
		return Ref{}, fmt.Errorf("import blob %s: %w", name, err)
	}
	if b.ref != want {
		// Never published, so a stored blob that holds these bytes under
		// their own name keeps its bytes and its reference count.
		return Ref{}, errors.Join(&CorruptBlobError{Name: name, Got: b.ref}, s.discard(b))
	}
	if err := s.publish(b); err != nil {
		return Ref{}, fmt.Errorf("import blob %s: %w", name, err)
	}
	return want, nil
}

// staged is a body read and hashed but not yet in the index, so nothing can
// open it: publish stores it and discard drops it.
type staged struct {
	ref  Ref
	size int64
	at   staging
}

// staging says where a staged body's bytes wait.
//
//sumtype:decl
type staging interface{ isStaging() }

type stagedInMemory struct{ b []byte }

// stagedInFile names the file under tmp/ that holds the bytes.
type stagedInFile struct{ name string }

func (stagedInMemory) isStaging() {}
func (stagedInFile) isStaging()   {}

// stage reads r to the end, hashing it, into memory or a file under tmp/.
func (s *Store) stage(ctx context.Context, r io.Reader, sizeHint int64) (staged, error) {
	h := sha256.New()
	src := io.TeeReader(ctxReader{ctx: ctx, r: r}, h)
	var head [][]byte
	if m, ok := s.mode.(memoryMode); ok && sizeHint <= m.limit {
		chunks, n, complete, err := spool(src, m.limit, sizeHint)
		if err != nil {
			return staged{}, err
		}
		if complete {
			return staged{ref: refOf(h), size: n, at: stagedInMemory{b: join(chunks)}}, nil
		}
		head = chunks
	}
	tmp, n, err := s.writeTemp(head, src)
	if err != nil {
		return staged{}, err
	}
	return staged{ref: refOf(h), size: n, at: stagedInFile{name: tmp}}, nil
}

// publish stores b with one reference, or adds one to the blob that already
// holds its bytes. Storing or finding the blob and taking the reference are
// one step under the mutex, so no Release comes between them.
func (s *Store) publish(b staged) error {
	switch at := b.at.(type) {
	case stagedInMemory:
		s.mu.Lock()
		defer s.mu.Unlock()
		if e, ok := s.entries[b.ref]; ok {
			e.refs++
			return nil
		}
		s.entries[b.ref] = &entry{refs: 1, size: b.size, place: inMemory(at)}
		return nil
	case stagedInFile:
		switch m := s.mode.(type) {
		case memoryMode:
			_, err := s.publishFile(b.ref, b.size, at.name, func(Ref) {})
			return err
		case diskMode:
			return s.publishFlushed(m.flusher, b.ref, b.size, at.name)
		}
	}
	return nil
}

// discard drops a staged body that is not to be stored.
func (s *Store) discard(b staged) error {
	switch at := b.at.(type) {
	case stagedInMemory:
		return nil
	case stagedInFile:
		if err := s.root.Remove(at.name); err != nil {
			return fmt.Errorf("discard temporary blob file of %s: %w", b.ref, err)
		}
		return nil
	}
	return nil
}

// publishFlushed is publishFile for a disk store. It leaves the file to the
// background flusher. A large one it flushes first, and so it does when the
// flusher does not admit the blob: a caller that stores blobs faster than the
// background flushes them then waits for the disk, each for its own blob, so
// callers in parallel share the file system's commits; and one that stores a
// blob while the disk refuses them hears of it. Bytes already stored cost no
// flush and wait for none.
func (s *Store) publishFlushed(f *flusher, ref Ref, size int64, tmp string) error {
	if s.addRef(ref) {
		return s.discardDuplicate(ref, tmp)
	}
	if size > flushInPut || !f.admit() {
		if err := s.flushPath(tmp); err != nil {
			return errors.Join(fmt.Errorf("sync temporary blob file: %w", err), s.root.Remove(tmp))
		}
		_, err := s.publishFile(ref, size, tmp, func(Ref) {})
		return err
	}
	created, err := s.publishFile(ref, size, tmp, f.add)
	if !created {
		f.release()
	}
	return err
}

// addRef adds a reference to a blob when it is stored, and reports whether
// it is.
func (s *Store) addRef(ref Ref) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[ref]
	if ok {
		e.refs++
	}
	return ok
}

// flushBlob flushes a published blob's file. One deleted since has nothing to
// keep.
func (s *Store) flushBlob(ref Ref) error {
	if err := s.flushPath(ref.path()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Store) flushPath(name string) error {
	f, err := s.root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(s.flush(f), f.Close())
}

// rewrite replaces the file of a blob whose flush failed with a flushed copy
// of its bytes, once they are shown to be still the blob's. A blob deleted
// since needs nothing.
func (s *Store) rewrite(ref Ref) error {
	src, err := s.root.Open(ref.path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open it to write it again: %w", err)
	}
	h := sha256.New()
	tmp, _, err := s.writeTemp(nil, io.TeeReader(src, h))
	if err := errors.Join(err, src.Close()); err != nil {
		return fmt.Errorf("write it again: %w", err)
	}
	if got := refOf(h); got != ref {
		return errors.Join(fmt.Errorf("its bytes were lost: they now hash to %s; delete what holds it and store it again", got), s.root.Remove(tmp))
	}
	if err := s.flushPath(tmp); err != nil {
		return errors.Join(fmt.Errorf("sync the copy written again: %w", err), s.root.Remove(tmp))
	}
	replaced, err := func() (bool, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.entries[ref]; !ok {
			return false, nil
		}
		return true, s.root.Rename(tmp, ref.path())
	}()
	if err != nil || !replaced {
		return errors.Join(err, s.root.Remove(tmp))
	}
	return nil
}

// writeTemp writes head then the rest of src to a new file under tmp/.
func (s *Store) writeTemp(head [][]byte, src io.Reader) (name string, size int64, err error) {
	name = tmpDir + "/" + rand.Text()
	f, err := s.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, fmt.Errorf("create temporary blob file: %w", err)
	}
	size, err = writeAll(f, head, src)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("close temporary blob file: %w", cerr)
	}
	if err != nil {
		return "", 0, errors.Join(err, s.root.Remove(name))
	}
	return name, size, nil
}

// publishFile renames tmp into place with one reference, or adds one to the
// stored blob and discards tmp when the bytes are already stored. It reports
// whether it created the entry, and calls published under the mutex when it
// did, before anyone else can name the blob. The rename is made durable by
// Sync, not here, so no sync runs under the mutex; a discarded duplicate,
// which nothing else names, is deleted after unlocking.
func (s *Store) publishFile(ref Ref, size int64, tmp string, published func(Ref)) (created bool, err error) {
	created, err = func() (bool, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if e, ok := s.entries[ref]; ok {
			e.refs++
			return false, nil
		}
		if err := s.root.Rename(tmp, ref.path()); err != nil {
			return false, fmt.Errorf("publish blob %s: %w", ref, err)
		}
		s.entries[ref] = &entry{refs: 1, size: size, place: onDisk{}}
		published(ref)
		return true, nil
	}()
	switch {
	case err != nil:
		return false, errors.Join(err, s.root.Remove(tmp))
	case created:
		return true, nil
	}
	return false, s.discardDuplicate(ref, tmp)
}

// discardDuplicate deletes the file of bytes already stored, for which a
// reference was added. When it cannot, the Put or Import fails, so it must
// not keep that reference.
func (s *Store) discardDuplicate(ref Ref, tmp string) error {
	if err := s.root.Remove(tmp); err != nil {
		return errors.Join(fmt.Errorf("discard duplicate temporary blob for %s: %w", ref, err), s.Release(ref))
	}
	return nil
}

// detached is a blob file moved from sha256/ to tmp/ under s.mu, to be deleted
// once the mutex is released.
type detached struct {
	ref  Ref
	name string
}

// detaching runs f under s.mu and then, without the mutex, deletes the files f
// detached. Unlinking a multi-GiB file can take long enough to stall Pin and
// Retain, which run under the snapshot gate and cell locks; the rename that
// detaches it is a quick metadata operation that still orders against a
// concurrent Put publishing the same bytes.
func (s *Store) detaching(f func() ([]detached, error)) error {
	ds, err := func() ([]detached, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return f()
	}()
	errs := []error{err}
	for _, d := range ds {
		if rerr := s.root.Remove(d.name); rerr != nil {
			errs = append(errs, fmt.Errorf("delete blob %s from %s: %w; the file stays there until the store is next opened or closed", d.ref, d.name, rerr))
		}
	}
	return errors.Join(errs...)
}

// detachLocked forgets a blob and moves its file, if it has one, to tmp/ for
// detaching to delete. The caller holds s.mu.
func (s *Store) detachLocked(ref Ref, e *entry) ([]detached, error) {
	delete(s.entries, ref)
	switch e.place.(type) {
	case inMemory:
		return nil, nil
	case onDisk:
		d := detached{ref: ref, name: tmpDir + "/" + rand.Text()}
		if err := s.root.Rename(ref.path(), d.name); err != nil {
			return nil, fmt.Errorf("delete blob %s: %w; the file is left behind but no longer indexed", ref, err)
		}
		return []detached{d}, nil
	}
	return nil, nil
}

func (s *Store) openLocked(ref Ref, e *entry) (blobReader, error) {
	switch p := e.place.(type) {
	case inMemory:
		return nopCloser{bytes.NewReader(p.b)}, nil
	case onDisk:
		f, err := s.root.Open(ref.path())
		if err != nil {
			return nil, fmt.Errorf("open blob %s: %w", ref, err)
		}
		return f, nil
	}
	return nil, &NotFoundError{Ref: ref}
}

func initLayout(root *os.Root) error {
	for _, dir := range []string{blobDir, tmpDir} {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create %s in blob directory %q: %w", dir, root.Name(), err)
		}
	}
	return nil
}

// syncDir flushes the directory name under root, making the entries created
// or renamed in it durable.
func syncDir(root *os.Root, name string) error {
	d, err := root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// writeAll writes head then the rest of src to w. Errors come back already
// labelled: tempWriter labels write failures and ctxReader labels read ones.
func writeAll(w io.Writer, head [][]byte, src io.Reader) (int64, error) {
	dst := tempWriter{w: w}
	var n int64
	for _, c := range head {
		k, err := dst.Write(c)
		n += int64(k)
		if err != nil {
			return n, err
		}
	}
	k, err := io.Copy(dst, src)
	return n + k, err
}

// tempWriter labels write failures, so a full disk reads differently from a
// body that could not be read, which io.Copy would otherwise return alike.
type tempWriter struct{ w io.Writer }

func (t tempWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil {
		return n, fmt.Errorf("write temporary blob file: %w", err)
	}
	return n, nil
}

type ctxReader struct {
	ctx context.Context //nolint:containedctx // a reader that honours cancellation between reads has to carry it
	r   io.Reader
}

// Read labels every failure as a body read, so a client that disconnects or a
// cancelled request is never reported as a failure to write the blob. io.EOF
// stays unwrapped: io.Copy and spool compare against it to see the body end.
func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, fmt.Errorf("read blob body: %w", err)
	}
	n, err := c.r.Read(p)
	if err != nil && err != io.EOF {
		return n, fmt.Errorf("read blob body: %w", err)
	}
	return n, err
}

type nopCloser struct{ *bytes.Reader }

func (nopCloser) Close() error { return nil }

type readCloser struct {
	io.Reader
	io.Closer
}

// blobReader is what both placements open to: *os.File and nopCloser.
type blobReader interface {
	io.ReadSeekCloser
	io.ReaderAt
}
