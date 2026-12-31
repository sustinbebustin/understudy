// Package blob stores content-addressed bytes in memory or on disk under
// os.Root, with reference counts. Keys never map to paths outside the root.
//
// A blob is named by the lowercase hex sha256 of its bytes (Ref) and lives at
// sha256/<hex> under the store's root; Put writes to tmp/<random> first and
// renames into place once the digest is known. Ref is the only name that
// becomes a path component, so no caller-supplied string (an S3 key, a file
// name in a zip) ever reaches the file system.
//
// Reference counts: Put and Retain add one, Release removes one and the last
// Release deletes the blob. A snapshot section lists one entry per reference
// its state holds, so on load the snapshot layer calls Import, which stores
// each blob the store lacks and holds one reference to every blob for the
// load, taken as the blob is stored or found, so that no concurrent Release
// deletes one the load needs. The load then Retains each listed entry,
// rebuilding the live counts, and drops its holds, which deletes what
// nothing retained. NewDisk indexes the blobs already under its root with no
// references, without re-hashing them, for the --persist startup's load to
// retain. After the retain pass a load calls Prune, which deletes every blob
// still at zero references: the indexed blobs no loaded state names, such as
// those Put after the last checkpoint before a crash.
//
// A disk store's Put does not wait for the disk, except that it flushes a large
// blob, and one past the bounded number that may wait, itself. The other blobs
// are flushed in the background, and Sync waits for those and makes the names
// durable. So whoever persists state that names
// blobs calls Sync before making that state durable, and after a crash drops
// the blobs no persisted state names before storing anything: those may hold
// partial bytes (ADR 0009, amendment 2026-12-28).
//
// A memory store keeps blobs of at most its spill threshold in memory and
// streams larger ones to a private temporary directory that Close removes.
// Put never buffers more than the threshold, whatever the body's size, except
// that a body of unknown length within the threshold briefly holds up to
// twice its size while its chunks are joined; a Put given its exact size
// reads the body into one buffer and never copies it.
package blob
