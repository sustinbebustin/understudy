# ADR 0009: Snapshot format and opt-in persistence

Status: accepted, 2026-10-08.

## Context

understudy needs a versioned, deterministic file for the whole emulator state and opt-in persistence across restarts. LocalStack pickled object graphs and broke compatibility across releases; MiniStack restored event source mappings that were listed enabled but never polled, and added a downgrade guard that refuses files from newer binaries. DynamoDB Local's SQLite files cannot be copied safely while running (`dynamodb-local.md` Implications 11).

## Decision

- One uncompressed POSIX tar (`archive/tar`), entries sorted, mtime 0, uid and gid 0, mode 0644, optional gzip with an empty name and zero mtime. Same state and understudy version give the same bytes.
- Layout: `manifest.json` (format version, writer version, model pin, clock mode and time, seed and per-kind stream positions, next journal id, section list with schema versions and sha256), `faults.json`, one canonical JSON document per cell under `services/<svc>/<account>/<region>.json` (S3: `index.json` plus `buckets/<bucket>.json`), DynamoDB shim state plus per-table NDJSON item exports, content-addressed `blobs/sha256/<hex>`, optional `journal.ndjson`.
- The state structs are the schema: every persisted field carries a `json` tag, each service declares `const stateVersion = N`, a change bumps it and adds a migration with a golden fixture for every past version. A newer format or section schema is refused with a message naming both versions. (The amendment of 2026-10-08 keeps the format at `0`, with no migrations, until the first release.)
- Timers are never stored. Every service implements `Rearm(now)` that rebuilds visibility expiries, pollers, `nextFireAt`, TTL sweeps, deletion windows and pending deliveries from state. A restart test asserts every re-armable thing fires after load.
- Load is reset-then-import under the gate's write side; save waits up to 5 s (wall) for in-flight deliveries and names what was not captured. (Reworked by the amendments of 2026-10-08 and 2026-10-13: save is two-phase, and the wait is for pending effects.)
- DynamoDB is exported through the proxy (`DescribeTable` plus paginated `Scan`) and imported into a fresh `-inMemory` Local with `CreateTable` and `BatchWriteItem`. (Superseded by the amendment of 2026-10-08: tables are recreated in the running container.)
- Persistence: `--persist <dir>` loads at start, saves atomically (temp file and rename) on graceful shutdown and every 30 s of wall time while dirty; blobs live in `<dir>/blobs` and the archive references them; the directory is `flock`ed. There is no write-ahead log; a crash loses at most 30 s.
- `understudy snapshot diff a b` compares archives section by section.

## Alternatives considered

- A separate DTO layer per service: doubles every type while the format is young; per-struct versions with migrations give the same guarantee.
- Serializing scheduler tasks: duplicates state that already implies them and reintroduces the MiniStack bug class when state and timers disagree.
- Copying DynamoDB Local's SQLite files or using `-dbPath` snapshots: copy-while-running safety is unverified and the files are Local's, not ours.
- A write-ahead log: correct for crash safety, but a 30 s loss is honest for a dev tool and the format is versioned so a WAL can be added later.

## Consequences

- Snapshots are committable test fixtures and a regression tool.
- Every service pays a round-trip test and a `Rearm` implementation; `Partitioned` supplies `Export`, `Import` and `Reset`.
- Seed positions and the journal counter in the manifest make a seeded run reproducible after a load.

## Amendment 2026-10-08: two-phase save, format 0 before the first release, DynamoDB persistence

- Save is two-phase: under the gate's write side every `kernel.Stateful` exports to in-memory `store.Section` values and pins its blobs (the consistent cut); the gate is released; `kernel.Late` exporters (DynamoDB items, sent to Local directly, outside the pipeline) run; then the tar is written. Load mirrors it: `Late` imports first, then reset-then-import under the gate, then `Rearm`. Nothing does I/O or runs the pipeline under the gate. `Stateful.Export` takes no writer.
- Until the first tagged release the archive `format` is `0` and a section whose version differs from the running binary's is refused with a message naming both versions and the writing binary; migrations with golden fixtures become mandatory from the first release (superseded by the amendment of 2026-11-10: from 1.0). The newer-format refusal stays.
- Sealed sums in state serialize through one tagged-union convention in `jsonx` (`{"kind": "<variant>", ...}`) with a per-sum table and a rapid round-trip property per sum.
- Accepted deliveries are outbox state (ADR 0015), so a save never names deliveries as not captured; the 5 s settle wait is gone. (The second amendment of 2026-10-13 restores a wait, for pending effects.)
- DynamoDB persistence has one source of truth per mode: under `--persist` Local runs with `-dbPath <dir>/dynamodb` and owns item data while the periodic archive carries shim state only; an explicit `snapshot save` exports items as `Late` sections; `snapshot load` and `reset` delete the tables in the running container and recreate them from the sections. A fresh `-inMemory` container is never started for a load. Local-minted stream labels change across a load and are listed as `aws-differs: dynamodb-local`. (Superseded by the amendment of 2026-10-27: labels survive a load.)
- `snapshot diff --normalize` applies the closed normalizer set of ADR 0018.

## Amendment 2026-10-13: the clock on a restart under `--persist`

- A restart under `--persist` resumes the clock from the checkpoint by mode. A Running clock resumes at wall time, or at its saved instant when that is later, so emulator time never trails wall time and never moves back. The manifest records no offset from wall time, so an advance ahead of wall time that is shorter than the downtime is absorbed. A Frozen clock holds its instant. A Scaled clock resumes from its saved instant, since its time across the downtime is undefined. An explicit `snapshot load` keeps the archive's instant in every mode. Keeping an advanced offset exactly would need the manifest to record the wall time of the cut, a format change. (Superseded for a Running clock by the amendment of 2026-11-11: a checkpoint records the wall time of its cut, and the advance survives.)

## Amendment 2026-10-13: a cut waits for pending effects; load order

- The 2026-10-08 amendment's "the 5 s settle wait is gone" no longer holds. A committed write hands its deliveries to the outbox after the gate is released, so a cut taken in between would hold the write's state change without its delivery. Before taking the gate, a cut waits up to 5 s of wall time (`snapshot.EffectsWait`) for the kernel's count of committed writes' effects (wakes and deliveries) to reach zero, then cuts. A cut taken at the timeout reports the count (`Cut.PendingEffects`): `snapshot save` returns it as `pendingEffects` and logs it at Warn, and a `--persist` checkpoint logs it at Warn. The manifest does not carry it, so the archive format is unchanged.
- Load restores the clock first, then, under the gate, the rest of the runtime head (identifier positions, the journal counter, fault rules), after the export that collects the blobs being replaced and before the reset. If that export fails, nothing under the gate has changed.

## Amendment 2026-10-27: DynamoDB Streams and Lambda stream mappings in state

- DynamoDB's state version 4 carries each scope's streams (label, view type, status, the deleted table's delete instant, the shard with its untrimmed records, the feed's place in Local's stream) and the scope's iterator key. A load maps each re-created table's new Local stream to the restored stream at the new stream's tip, so labels, records and iterators issued before the save survive and the load's own writes emit nothing. The 2026-10-08 amendment's "Local-minted stream labels change across a load" no longer holds.
- Exception to "refused, not migrated": DynamoDB reads a version 3 section, which is a version 4 section without streams, so snapshots saved before streams were kept still load. A stream-enabled table in one gets a fresh stream labeled at the import instant.
- Lambda's state version 4 saves each stream mapping's checkpoints (one resume position per shard), so a loaded mapping resumes after the last record it processed, and moves an SQS mapping's scaling into its source kind, so a stream mapping cannot hold one. A second exception to "refused, not migrated": Lambda reads a version 3 section (the layer store) by moving each SQS mapping's scaling into its kind; any stream mappings in it, saved without checkpoints, read again from their StartingPosition. Version 1 and 2 sections are still refused.
## Amendment 2026-11-10: format 0 until 1.0

- The amendment of 2026-10-08 made migrations mandatory "from the first release". The first releases (v0.1.0 to v0.1.2) shipped with `snapshot.Format` still `0`, so that rule moves to 1.0: while understudy is pre-1.0 the archive `format` stays `0`, and a section whose version differs from the running binary's is refused with a message naming both versions and the writing binary.
- The exceptions that already migrate (the amendment of 2026-10-27) keep migrating.
- From 1.0 the format becomes `1`, and every state version change adds a migration with a golden fixture for every past version.

## Amendment 2026-11-11: a running clock keeps its advance across a restart

- Supersedes the first amendment of 2026-10-13 for a Running clock, whose advance shorter than the downtime was absorbed. A `--persist` checkpoint records in the manifest the wall instant at which its cut was taken (`cutWall`, optional). A restart resumes a Running clock with it at `wall now + (saved instant - cutWall)`, never earlier than the saved instant, so an advance ahead of wall time survives any downtime. The instant is read just after the cut, so the kept offset errs short by the cut's export time, never ahead.
- An archive without `cutWall` resumes a Running clock as the 2026-10-13 amendment says. Frozen and Scaled clocks resume as before, and an explicit `snapshot load` keeps the archive's instant in every mode.
- An explicit `snapshot save` never records `cutWall`, so its bytes still depend only on state and version (ARCHITECTURE.md 13). The checkpoint digest leaves it out, so an idle server still writes nothing.
- The format stays `0` (the amendment of 2026-11-10); the field is optional, so an archive without it still reads.

## Amendment 2026-11-13: Lambda keeps deleted functions' version numbers

- Lambda's state version 5 adds each scope's retired version numbers: the highest version number published under the name of each deleted function, which a function created again under the name publishes after, as AWS does.
- A third exception to "refused, not migrated": Lambda reads a version 4 section as it is, with no numbers kept for functions deleted before the save, and still migrates a version 3 section. A function in either keeps its own numbering.

## Amendment 2026-11-13: Lambda state version 6 records layer policy history and sizes

- Lambda's state version 6 adds whether a layer version ever had a policy and each layer statement's size as AWS's policy limit measures it. Both fields are optional, so Lambda's `Import` reads a version 5 section, and a version 4 section as the amendment above allows, as version 6, with every layer version as never having had a policy and each statement measured at its rendered length. A version 3 section is still migrated. Like the version 3 migration, this runs only once a section reaches `Import`: the coordinator's schema check still refuses a section whose version differs from the running one.

## Amendment 2026-11-13: Lambda records the kind of an image's digest

- Lambda's state version 7 records with each image function's digest whether it is a repository digest or a local build's image ID, so invoke resolves only that reference and never sends a local build's ID to the registry as `repository@<image ID>` (ARCHITECTURE.md 14.3).
- The field is optional, so Lambda's `Import` reads a version 6 section as it is. Its image functions' kinds are unrecorded, and invoke tries both references for them, the repository digest first, as before. Version 5, 4 and 3 sections read as the amendments above say, their image functions' kinds unrecorded too.

## Amendment 2026-11-13: Lambda state version 8 records a stream mapping's self-disable

- Lambda's state version 8 adds whether a stream mapping disabled itself because its stream closed, which sets its `StateTransitionReason` and `LastProcessingResult` (`lambda-stream-sources.md` 7.3). The field is optional, so Lambda's `Import` reads a version 7 section, and a version 6, 5 or 4 section as the amendments above allow, as version 8, with no mapping disabled that way. A version 3 section is still migrated, under the same coordinator limit as above.

## Amendment 2026-11-13: declared readable versions pass the load check

- The exceptions above ran only when a service's import was called directly: the load check refused every section whose version differed from the running one, so `snapshot load` and a `--persist` restart refused them, the coordinator limit the version 6 and 8 amendments name. A service now declares the oldest section version its import reads (`snapshot.OlderReader`), and the load check accepts any version from it to the running one. DynamoDB declares 3 and Lambda 3.
- A service that declares nothing keeps the exact-match refusal, and a newer section is refused as before. The refusal names the section's version, the running version, the readable range when one is declared, and the writing binary.

## Amendment 2026-11-13: Lambda state version 9 adds directory code

- Lambda's state version 9 adds directory code, the code a function created from the `hot-reload` bucket stores (ADR 0010, amendment 2026-11-13): a third variant of a version's code, holding the directory's resolved path. A version 8 section holds none, so Lambda's `Import` reads it as version 9 unchanged, as it reads versions 7 to 4 under the amendments above; a version 3 section is still migrated. Lambda's oldest readable version stays 3, so a snapshot load accepts versions 3 to 9. A binary before version 9 refuses a version 9 section by its version, rather than failing on a code variant it does not know.

## Amendment 2026-12-26: SES state version 5 adds a domain's DKIM key lengths

- SES's state version 5 adds the Easy DKIM key length a domain was created with and the last one asked for (`ses.md` 5.4). Both fields are optional, and an absent one means the default the older versions answered, so SES's `Import` reads a version 4 section as version 5. SES declares 4 as its oldest readable version. Versions 1 to 3 are still refused; releases since 0.2.0 write version 4.

## Amendment 2026-12-28: blobs reach the disk in the background and are durable at the checkpoint

- What a crash can lose is unchanged. Under `--persist` each put of a blob waited for its own fsync, one after another within a request, so a Kinesis PutRecords of 500 records took seconds. That flush protected nothing: a blob is reachable after a crash only through an archive, and a start deletes the blobs its archive does not name.
- A put now writes the file, names it and leaves the flush to the background, where up to 64 run at once and share the file system's commits. `blob.Store.Sync` waits for every blob published before the call, then syncs the directory; the archive is written and moved into place only after it succeeded, so an archive never names a blob that is not on disk.
- The checkpoint at shutdown has to end well within the 10 s `docker stop` allows, of which requests in flight may take 5. So at most 512 blobs wait for the disk at a time, which the 500 records of the largest PutRecords fit in, and a put past that flushes its own blob before it names it, as every put did before. A blob over 128 KiB is always flushed by its own put. That leaves a checkpoint at most 512 flushes and 64 MiB, whatever was written before it.
- A put past the bound flushes rather than waits for a place, so the flushes that share a commit grow with the clients that write at once. With waiting, 64 flushes at a time were all the disk ever got, and 256 clients storing 1 KiB objects without pause stored two to three times fewer than with a flush in each put. Now they store about 5% fewer, and 512 clients about 14% fewer, on ext4; 8 clients store eight times more.
- The bound is a count, not a time. On ext4 on an NVMe drive the flushes share commits, and 512 of them take about 0.1 s. A file system that commits them strictly one after another needs 512 times one flush: 2.6 s at 5 ms each. Only ext4 was measured; macOS and the bind mounts of Docker Desktop were not.
- A blob whose flush failed is logged, copied to a new file at the next checkpoint, checked against its digest and flushed there, since a second fsync of the first file can succeed after its pages were lost. If that fails too the checkpoint fails and the previous archive stays. Until it is repaired every put flushes its own blob, so a client hears of a failing disk.
- The background flush opens the file anew. An error the kernel met writing the pages back before that is still reported: "If there is an unseen error in eseq, the caller of this function will see it the next time it checks for an error" (`errseq_sample`, the kernel's core-api/errseq). It would be lost only if the kernel had also dropped the inode in between, within the moments a blob waits. Keeping up to 512 files open to close that gap was not worth the descriptors.
- After a power loss a file no archive names can hold partial bytes. The blob store does not re-hash what it finds, so the start deletes those files before it stores anything.
- On macOS a blob is flushed with fsync(2), and the directory sync's `F_FULLFSYNC`, which "acts as a barrier" for data fsync'd on the same device before (fcntl(2)), empties the drive's cache once for all of them.
- Rejected: flushing everything at the checkpoint, whose time then grows with what was written since the last one (3 to 4 s at shutdown after 3,400 blobs); one `syncfs(2)` of the file system, which also waits for what other processes wrote and does not exist on macOS; parallel flushes inside the request, which keep every request waiting for the disk.
- A write-ahead log would make blobs reachable between checkpoints. It has to wait for the blobs a record names before the record is durable.

## Amendment 2026-12-28: SES state version 6 numbers templates and configuration sets

- SES's state version 6 adds a creation sequence to each template and configuration set, and to the scope the last one handed out. The listings of both page by it, so a page's token names an item and not a position (`ses.md` 11.4, `ses.list.paging`). The creation instant cannot be that key: resources created at one instant of a frozen clock share it, and the listings keep creation order.
- A version 4 or 5 section holds its templates and configuration sets in creation order without a sequence. SES's `Import` rewrites such a section before loading it: templates, then configuration sets, are numbered in the order the section holds them, so each listing keeps its order and resources created after the load number past the loaded ones. SES's oldest readable version stays 4.
- A version 6 section is refused, naming the template or configuration set, when one is not numbered above the one before it or is numbered past the scope's last sequence: the listings would page such a section wrongly, and `Export` never writes one.
- Unlike the amendments above, the older sections do not read as the new version unchanged: an absent sequence means nothing a listing could page by. So the version is bumped, and a binary before version 6 refuses a version 6 section by its version.

## Amendment 2026-12-28: DynamoDB state version 5 adds a table's on-demand maximums

- DynamoDB's state version 5 adds each table's own on-demand maximums, which DynamoDB Local drops on the next `UpdateTable` that does not name them (`dynamodb-local.md` 6.1). They cannot be put back in Local, which refuses an `UpdateTable` while an index it adds is `CREATING`, nor added to the forwarded request, which stays byte-exact (ADR 0014). The field is optional, so `Import` reads a version 4 section, and a version 3 section as the amendment of 2026-10-27 allows, as version 5. An older state section records no maximums, but the item section beside it re-creates the table in Local with them. A table whose record holds none is described with those Local has, and its next forwarded `UpdateTable` reads them from Local into the record first. If that read fails, the update goes on without them and Local drops them. DynamoDB's oldest readable version stays 3, and its item sections are written as before.

## Amendment 2026-12-30: a drain's hold ends before the services rearm

A snapshot load into a running server, and a reset that covers Lambda, first drain Lambda (`Execution.Drain`, `internal/service/lambda/invoke.go`): from that call no invocation of the scope starts until `RearmPollers` ends the hold. `RearmPollers` ran last, after every service's `Rearm`, and its comment and that of `PollerRearmer` (`internal/server/admin/hooks.go`) said so. But `Rearm` starts work that invokes: SQS wakes the pollers of queues that hold a visible message, Step Functions invokes again each Lambda task in flight, and the asynchronous queue runs its due events. That work ran into the hold. A loaded message was received and its invocation refused, so with `maxReceiveCount` 1 it went to the dead-letter queue without the function running, and a Step Functions execution without a matching `Retry` or `Catch` failed. The load order of the amendments of 2026-10-08 and 2026-10-13 stays: the clock, the import under the gate, then `Rearm`. The hold now ends between the last two. That reverses the order those two comments stated; no ADR stated it.

- `RearmPollers` (`internal/service/lambda/esm_runtime.go`) runs once the state and the clock are the new ones and the scheduler is cleared, and before any service's `Rearm`. A load takes it as `snapshot.LoadOptions.BeforeRearm`, which `Coordinator.LoadWith` calls after the import, with the gate released (`internal/snapshot/coordinator.go`). A reset calls it at the same point (`resetState`, `internal/server/admin/reset.go`). It stays whole: `syncCode` binds the hot-reload directories the new state stores as code, then the hold ends, then the pollers' supervisor is woken.
- A poller starts no step while a drain holds its function's invocations: `onPoll` returns when `running.holds` the mapping's scope. The supervisor's pass that `RearmPollers` wakes asks every poller for a step, so a request dropped under the hold is made again.
- `BeforeRearm` does not run for a load that fails before the hook, and the handler closes the bracket itself (`loadState`, `internal/server/admin/snapshots.go`). A load that replaced nothing, such as one whose blob import failed, leaves the state whole, and its answer says so: the handler ends the hold, then rearms, as after a load that succeeded. A load that failed part way (`*snapshot.LoadError`) keeps the old order, the rearm and then the end of the hold: it leaves no complete state whose work must run, and its answer says to reset and load again. (Changed 2027-01-01. This amendment first kept the old order for both, on a reason that holds only for the second.)

Rejected:

- Ending only the hold in `BeforeRearm` and reconciling the pollers last: it needs a second hook, and an invocation could start before `syncCode` has bound the loaded state's code.
- The new order without the poller's own check, which looks redundant beside it. A poller working through a backlog of the replaced state goes on receiving until the hold ends, and can take a loaded message just before that. A probe test that is not kept lost the message in 3 of 1500 loads with GOMAXPROCS 1 and in 0 of 1500 with 2, 4 and 24; with the check, in 0 of 1500 with GOMAXPROCS 1. Without the check a failed load, or a reset of Lambda alone, also spends the receives of the backlog it leaves in the queue. `TestADrainedMappingLeavesItsMessagesInTheQueue` (`internal/service/lambda/snapshot_load_test.go`) fails without it.
- Having the poller retry a refused invocation without giving the message back: the receive is already counted by then.

Consequences:

- The pollers' first steps can run beside the services' `Rearm`, as a client's calls may. They read cells, which are whole by then, and no `Rearm` changes a cell a poller reads: a `Rearm` arms timers and wakes waiters, and those of EventBridge rules (ADR 0006) and EventBridge Scheduler also move a next fire that was missed, and Scheduler's deletes a schedule that this leaves with no invocation under `ActionAfterCompletion` `DELETE`.
- `Drain` does not wait for a poller's step already under way. What that step receives under the hold is refused and returns to its queue when its visibility timeout ends, so a reset of Lambda alone sent together with a message to a mapped queue can still cost that message a receive, as before. Closing that would have the drain wait for the steps under way and let each finish its invocation, which changes what a drain is. Such a step could also receive after a load has replaced the state; no run showed it.
- After a load that failed part way the handler's rearm still runs under the hold, so a Step Functions task or an asynchronous event it starts can be refused.
- A load at start, under `--persist` or `--load-snapshot`, drains nothing and has no poller running: `Coordinator.Load` passes no hook.
