# ADR 0014: DynamoDB Local as a raw proxy behind the pipeline

Status: accepted, 2026-10-08. The licence reading is settled by the first amendment of 2026-10-14, which removes the licence gate.

## Context

understudy proxies DynamoDB to an understudy-managed DynamoDB Local container, pulled at runtime and never bundled, with shims for what Local lacks. Local's licence is proprietary, forbids bundling, modification and redistribution, and requires an AWS account in good standing; telemetry is disabled only by `-disableTelemetry` or `DDB_LOCAL_TELEMETRY=0` (the literal `0`) (`dynamodb-local.md 2`, `dynamodb-local-terms.md 1, 2`). Local partitions by the credential's access key and region, hard-codes `ddblocal`/`000000000000` in ARNs, drops tags, has no PITR, omits `WarmThroughput` (which hangs Terraform for 2.5 minutes), is case-insensitive on table names, sweeps TTL on the wall clock with a malformed stream record, and answers generic errors differently from real DynamoDB (`dynamodb-local.md 4 to 7`, `error-matrix.md` finding 6).

## Decision

- One `amazon/dynamodb-local` container pinned by digest (`sha256:ff89bd48ff32cd8d9be5fee8873b65b8854dc408f1afe881be6eb00247bc0dab`, 3.3.1), ECR Public as a fallback registry with the same digest, never re-tagged, saved or patched; `-inMemory` by default, `-dbPath` under `--persist`; both telemetry opt-outs; published on `127.0.0.1:0` (only where the host cannot route to container addresses, since the second amendment of 2026-10-14); labeled and memory-bounded; a permanent egress test.
- Licence gate (superseded by the first amendment of 2026-10-14, which removes the gate): the pull happens only after `--accept-dynamodb-local-license` or `UNDERSTUDY_ACCEPT_DDB_LOCAL_LICENSE=1`; otherwise DynamoDB calls answer 501 with the notice text and the flag name while every other service runs. The CLI never prompts. The README states that understudy is Apache-2.0 and that the DynamoDB service uses a proprietary component with account terms.
- Partitioning by credential rewrite: `Credential=<account>/<date>/<region>/dynamodb/aws4_request`, regions only from understudy's validated table.
- The service binds its operations with `RawHandler`s: the pipeline decodes and validates the typed input (journal, faults, access recorder, Coral-grammar validation and the generic-error checks run before forwarding), then the original request bytes are forwarded and Local's response is written verbatim unless rewriting is needed (ARNs, `awsRegion`, injected `WarmThroughput`, `TableClassSummary`, `SSEDescription`, `TableId`, `message` casing), in which case `x-amz-crc32` is recomputed. Internal callers (the TTL sweeper) reach the proxy through typed `Op`s; the kernel encodes and decodes with the awsjson codec.
- Shim-owned state per `(account, region, table)`: tags, TTL spec (never forwarded, so Local's sweeper stays off), PITR, table class, SSE, table id; `UpdateTable` with only shim fields answered locally; `DeleteTable` reports `DELETING`.
- TTL sweep on the emulator clock: `Scan` with `#ttl <= :now` following `LastEvaluatedKey`, `DeleteItem` conditioned on still-expired; admin hook to run it now; TTL deletes tagged for stream `userIdentity`.
- Case-sensitive table identity: a stable escaped internal name per table, rewritten in both directions. (Withdrawn by the amendment of 2026-10-08: names are forwarded verbatim.)
- Known gaps are coverage entries marked `aws-differs: dynamodb-local`.

## Alternatives considered

- Reimplementing DynamoDB: out of scope, and a roadmap option if AWS withdraws the image.
- One Local container per `(account, region)`: unnecessary; credential rewrite gives native isolation.
- Decoding and re-encoding every request and response through generated types: loses byte identity and the pass-through checksum, and any lenient-decode drop changes semantics; typed rewriting is used only where a rewrite is needed.
- `-sharedDb` with table-name mapping: loses Local's native isolation for no gain.
- An interactive licence prompt: a CLI that never prompts is simpler for agents and CI.

## Consequences

- understudy otherwise needs no AWS account; the DynamoDB service is the stated exception, since Local's terms require one.
- A DynamoDB failure (image withdrawn, or the service turned off) leaves every other service working.
- Snapshots of DynamoDB are replay dumps through the proxy (ADR 0009).

## Amendment 2026-10-08: verbatim table names, translated messages, shim timestamps and persistence

- Table names are forwarded verbatim; the escaped-name mapping is withdrawn. The shim rejects a `CreateTable` whose name collides case-insensitively with an existing table in the same scope with `ResourceInUseException`, listed in coverage as `aws-differs: dynamodb-local`. Passthrough stays byte-exact for every operation, PartiQL included. (With one exception since the amendment of 2026-12-31: an `UpdateTable` that takes an on-demand table back to `PROVISIONED`.)
- Local's message texts that clients match are translated through a small table before `x-amz-crc32` is recomputed, starting with `ResourceNotFoundException` ("Cannot do operations on a non-existent table" becomes AWS's "Requested resource not found: Table: <name> not found"), which Terraform keys on for `DeleteTable`.
- Local's wall-clock timestamps (`CreationDateTime`, `LastUpdateToPayPerRequestDateTime`, stream `ApproximateCreationDateTime`) are replaced from instants the shim stores on the emulator clock. Stream labels are Local's and change across a snapshot load; listed as a deviation. (Superseded by the amendment of 2026-10-26: understudy mints the labels and they survive a load.)
- Persistence: under `--persist` Local runs with `-dbPath` and owns item data; explicit `snapshot save` scans items; `snapshot load` and `reset` delete and recreate tables in the running container (ADR 0009). Export, import and reset run outside the pipeline against Local, never match fault rules and write no journal events of their own. The admin action that triggered them is journaled once by the admin handler (`AdminAction`; ADR 0007, amendment 2026-10-13), which replaced the per-service summary event first planned here.
- When the topology is `InContainer`, Local attaches to understudy's network and is addressed by container IP.
- The config state is `Disabled | AwaitingLicence | Accepted{Digest}`; the 501 text, the startup banner and `understudy env` all print the exact flag and environment variable. (Superseded by the first amendment of 2026-10-14: the state is `Enabled | Disabled`.)
- The licence reading was left open here for counsel before the first release; the first amendment of 2026-10-14 settles it. If AWS objects, the fallback is a native lock-table subset (`CreateTable`, `PutItem`, `GetItem`, `DeleteItem`, `UpdateItem`, `Query` with condition expressions, TTL) behind the same generated API and `RawHandler` seam. It is not built.

## Amendment 2026-10-11: Local at its bridge address until ports can be published; buffered raw bodies

- Until `internal/docker` carries port bindings (`Config.ExposedPorts`, `HostConfig.PortBindings`, `NetworkSettings.Ports`), the Manager reaches DynamoDB Local at its default-bridge address instead of a port published on `127.0.0.1:0`. That address is routable from a Linux host only, so DynamoDB is unsupported under Docker Desktop until then; `ddblocal.NotReadyError` says so. The second amendment of 2026-10-14 closes this.
- The edge buffers a client's body for every operation bound with `kernel.BindRaw` and passes it as the `FromClient` wire, so the passthrough is byte-exact through the front door, as the amendment of 2026-10-08 requires. (The amendment of 2026-12-31 names the one request changed after that.)

## Amendment 2026-10-14: the licence gate is removed

The owner settled the licence questions without counsel, on the precedent and reading below: whether understudy may pull and proxy DynamoDB Local for its users, and whether the project's CI may run it.

- **Proxying DynamoDB Local.** understudy keeps pulling and proxying DynamoDB Local. AWS's own DynamoDB MCP server, testcontainers and AWS Powertools start the same image for their users with no licence gate. No AWS objection to tools that fetch AWS software for a user was found. The account and use conditions bind the user, who is the licensee. understudy is an HTTP client of an unmodified program on the user's own Docker daemon.
- **The licence gate is removed.** This supersedes the "Licence gate" decision and the `Disabled | AwaitingLicence | Accepted{Digest}` state of the 2026-10-08 amendment. DynamoDB runs by default and starts on first use. When DynamoDB Local first starts, understudy logs one line: DynamoDB is served by Amazon DynamoDB Local under Amazon's licence terms, with the licence URL (`ddblocal.Notice`). The configuration state is `Enabled | Disabled`. The existing `dynamodb.enabled: false` file key is the off switch, and its 501 names that setting. `--accept-dynamodb-local-license`, `UNDERSTUDY_ACCEPT_DDB_LOCAL_LICENSE` and the file key `acceptDynamodbLocalLicense` are removed, not deprecated. No release ever shipped them, and understudy refuses any unknown flag, variable or key, so a stale one fails loudly and names itself. Acceptance records written under `<data>/dynamodb-local/licence-accepted/` are no longer read.
- **CI.** The project's CI runs DynamoDB Local in `test-docker` and in every conformance suite, including on fork PRs. The trigger stays `pull_request`, never `pull_request_target`, so fork runs get no secrets and a read-only token. The repository owner, who holds an AWS account in good standing, is the licensee for the workflow. If that account lapses, CI sets `CONFORMANCE_DYNAMODB=0` again until it is restored.
- **Constraints that keep this reading.**
  - Never bundle, mirror, re-tag, `docker save`, push or patch the image, and never touch Local's files or classes. Pull it by the pinned digest only.
  - Never put the image in `actions/cache` or any registry, and never upload Local's files as CI artifacts.
  - Never offer understudy as a hosted multi-user service with Local behind it.
  - Keep both telemetry opt-outs and the egress test.
- **If AWS objects.** On any request from AWS, a patch release turns DynamoDB off by default and the native lock-table fallback gets built.

## Amendment 2026-10-14: Local's port is published where the host cannot route to containers

This closes the deviation of the 2026-10-11 amendment. `internal/docker` carries `Config.ExposedPorts`, `HostConfig.PortBindings` and `NetworkSettings.Ports`, written in-repo because the dependency policy kept the Docker client in-repo (ADR 0016, amendment 2026-10-14).

- Where the host cannot route to container addresses (Docker Desktop, rootless Docker, rootless Podman), the Manager publishes `8000/tcp` on `127.0.0.1` with host port `0` and reaches Local at the host port the daemon reports. DynamoDB works under Docker Desktop: on the macOS Docker Desktop run of 2026-11-06 (Docker Desktop 4.98.0), `serve` logged `DynamoDB Local is ready` at `http://127.0.0.1:<ephemeral port>` and `ListTables` answered from the host.
- On a Linux bridge and rootful Podman the Manager keeps reaching Local at its default-bridge address and publishes no port. In the `InContainer` topology Local still attaches to understudy's network and is addressed by container IP.
- `ddblocal.Network` is `DefaultBridge | Published{HostIP} | Attached`; the server picks one from the detected topology.
- On a remote daemon reached over `tcp://` (topology `Remote`; ADR 0011, amendment 2026-10-14) Local is published on the daemon's own address rather than loopback, which is the daemon host's loopback there, and reached at that address and the read-back host port. The port is open to the daemon's network; for docker:dind that is the CI job's network.

## Amendment 2026-10-26: owned stream log

DynamoDB Streams is not proxied. Local's Streams API refuses ARNs rewritten to the caller's scope, expires iterators and keeps retention on the wall clock, numbers records with one counter shared by every table, and mints UUID event ids (`dynamodb-streams.md` 8.3 rows 1-9). Proxying it would break the one-clock rule and seeded ids (ADR 0006, ADR 0018) and lose stream contents on every snapshot load (`dynamodb-streams.md` 11.1, rejected alternative). This supersedes the 2026-10-08 amendment's sentence "Stream labels are Local's and change across a snapshot load; listed as a deviation", and makes the TTL decision's tagging concrete.

- **Owned log.** `service/dynamodb` keeps a stream log per `(account, region, table)` beside its table shim state, in DynamoDB's snapshot section, and serves the four DynamoDB Streams operations from it as a second registry service on the signing name `dynamodb` (ADR 0019), wired with the built DynamoDB service. Local supplies change data (keys, images, `SizeBytes`, `eventName`) and nothing else.
- **Labels on the emulator clock.** A stream's label is minted at the CreateTable or UpdateTable admission instant on the emulator clock as `yyyy-MM-ddTHH:mm:ss.SSS` UTC, plus 1 ms on a same-table collision. `LatestStreamArn` and `LatestStreamLabel` are rewritten from Local's to understudy's in CreateTable, UpdateTable and DescribeTable, and the label survives snapshot load and reset (`dynamodb-streams.md` 4.1, 11.1 items 6-7).
- **The drain.** After every forwarded write to a stream-enabled table (PutItem, UpdateItem, DeleteItem, BatchWriteItem, TransactWriteItems, the PartiQL writes, the TTL sweeper's DeleteItem) the shim drains Local's shard from its saved position before answering, holding that table's stream lock across forward and drain; multi-table writes lock in sorted table order, and PartiQL writes lock every stream-enabled table of the scope. Each record takes the write's admission instant, a per-shard sequence number and a seeded `eventID`. A failed drain keeps its instant, is retried at the next write or on an emulator-clock timer, and is journaled; nothing is dropped or invented. A snapshot import moves the saved position to Local's tip, so the import's own writes emit nothing (`dynamodb-streams.md` 11.1 items 2-3). (Extended by the amendment of 2026-12-29: a write sent to Local is waited for and drained after its client left. "Nothing is dropped" is narrowed twice: that amendment names a gap in which a record Local commits late takes a later write's instant or is lost, and by the amendment of 2026-12-30 a record Local trimmed before any drain copied it is lost.)
- **TTL `userIdentity`.** A record carries `userIdentity {PrincipalId: dynamodb.amazonaws.com, Type: Service}` only when its write's Origin is `Internal{Via: DynamoDBTTL}`, the sweeper's (`dynamodb-streams.md` 7.5). Local's own TTL stays off.
- **Single shard.** Each stream has one shard, which closes on disable and never splits or rolls over, as in Local; listed in coverage as `aws-differs` (`dynamodb-streams.md` 5.6).
- Iterators, trimming at 24 hours and deletion 24 hours after the table run on the emulator clock (`dynamodb-streams.md` 4.4, 5.4, 5.5).

## Amendment 2026-12-29: a write sent to DynamoDB Local outlives its client

The feed drained Local's stream only after Local had answered. When the client went away first, understudy cancelled its request to Local and drained nothing. Local can carry out a cancelled request all the same: on the pinned image, all 28 PutItems of one run whose client left 0.6 to 6 ms into the call were in the table (`dynamodb-streams.md` 11.1 item 3). The record then waited for the next write to the table and took that write's instant, or was lost if the stream closed first. This extends "The drain" of the 2026-10-26 amendment. Two cases still fall short of its "each record takes the write's admission instant" and "nothing is dropped"; the last two Consequences name them.

- Once a write to a stream-enabled table is sent to Local, its round trip and its drain run on a context detached from the client (`feeding` and `outliving`, `internal/service/dynamodb/streamfeed.go`). That context ends 3 seconds of real time after the client left (`AnswerWait`); the emulator clock does not stretch it. While the client waits there is no bound, as before. A PartiQL call, a read included, counts as a write to every streamed table of the scope, since the feed parses no statement.
- The table's stream lock is held throughout, so a following write, or a call that closes the stream, waits for the abandoned write. The record carries the abandoned write's own admission instant.
- `AnswerWait` is shorter than the 5 seconds a shutdown gives the calls it ends (`shutdownGrace`, `internal/server/server.go`; ADR 0023, step 2 of the order), so a silent Local does not make the shutdown cut the write off and fail. A test in `internal/server/containers_test.go` keeps at least 1 second between the two.
- When no answer comes, because the 3 seconds passed or the connection broke while Local still runs, the drain is logged and owed (`oweDrains`). It takes the failed drain's path with the write's instant: `Draining` to `DrainFailed` in the journal, a retry at the next write or a second of emulator time later, and a call that closes the stream drains first. It is not tried at once, because a read that comes before Local's commit finds nothing and clears the mark. The timer's retry waits for Local for `AnswerWait` at most, and one that fails arms the next (`onDrainRetry`).
- When the Local that was sent the write is gone, no drain is owed. One that can only fail would refuse every later disable or DeleteTable.
- A client that left before its write was sent, while the write waited for the lock or for Local to start, has nothing sent. The call ends as `RequestAborted`.

Alternatives considered:

- Drain at once, on a detached context, when the forward fails. The client can leave before Local commits, so the read can be empty and the record is orphaned again. It would need polling with a bound, and Local's stream does not tell a write not committed yet from one that changed nothing. Local's answer does.
- Mark every aborted write's drain as owed. It is less code, but the record comes up to a second of emulator time late, and under a frozen clock only with the next write or the call that closes the stream. A disable right after the abort can still read before the commit and close the shard without the record.
- Detach every forwarded call. Reads gain nothing for the stream, and a cancelled one should end at once (`TestClientLeavingMidForwardIsAborted`). Table calls are still cancelled with their client, as are writes to tables without a stream.

Consequences:

- A Local that hangs holds a table's stream lock for up to 3 seconds after the client left, where the lock was freed at once. A shutdown waits those seconds too.
- A write Local answers after its client left is journaled with Local's answer, not as `RequestAborted`.
- One gap remains. If Local commits only after the 3 seconds, and after a retry has read an empty stream, the record waits for the next write and takes its instant, or is lost if the stream closes first.
- Under `--persist`, a write Local committed just before its container died comes with the next write to the table, stamped with that write's instant.

## Amendment 2026-12-30: the feed reads past DynamoDB Local's own retention

The feed reads Local's stream after the number of the last record it copied. Local keeps its stream records for 24 hours of wall clock, and answers `TrimmedDataAccessException` when the shard holds no record that young or when the position is below the oldest that is (`dynamodb-streams.md` 8.4). Local numbers the records of all tables from one counter. So once a table's last copied record is a day old, its position is refused if another streamed table was written since, or if there is nothing new to read. The feed retried that position for ever: the table's writes answered 200 and reached no stream, and UpdateTable (disable) and DeleteTable answered 500.

This narrows the 2026-10-26 amendment, which says that a failed drain is retried and that "nothing is dropped or invented". The guarantee is now: understudy drops nothing Local still holds, apart from the gap the amendment of 2026-12-29 names, and invents nothing.

- A position Local refuses as trimmed is not a failed drain. The feed asks Local for the stream's shard again, reads it from `TRIM_HORIZON`, and passes over every record numbered at or below the last one it copied, compared as numbers, so none is copied twice (`pullEach`, `internal/service/dynamodb/streamfeed.go`).
- A `TRIM_HORIZON` read refused as trimmed is an empty read, and the saved position stays. With a failed drain pending it is asked once more first: Local issues the iterator at its oldest young record, and refuses the read if that record passed 24 hours in between, although younger ones follow (`dynamodb-streams.md` 8.4, read from the jar, not observed).
- `localTip`, a snapshot load's read of the new Local stream to its end, is the same read and takes the same answers.
- **The loss rule.** A pending failed drain that meets a trimmed position ends, and the stream is journaled back to `Draining`. What it owed is either copied by that read or was trimmed by Local, and then it is lost. That takes 24 hours of wall clock without one successful drain of the table.
- **The warning rule.** A failed drain keeps in memory the wall time at which it first failed. The server log gets one warning naming the stream when the drain is made good 24 hours or more after that, taken five minutes short, by a read whose position was refused or that had no position yet (`trimmedOwed`). A refused position alone is no loss: it follows from the age of the last record copied, not of the records owed. The five minutes are a guess at the time between Local making a record and its drain being marked failed. The warning says "any record", because the drain can have failed after a write that made none.
- That wall time is the DynamoDB service's first read of `Clock.Wall` (`localWall`), and ADR 0006's list of what reads wall time does not name it. It is wall time because Local trims on the host's clock: a frozen emulator clock would never reach 24 hours, and an advanced one would reach them at once. It decides a log line only, never an answer or a record.

Alternatives considered:

- Keep the drain failed, so that a loss is never silent. The stream stays dead and DeleteTable stays at 500 over records nobody can bring back.
- Forget the refused position and take everything from `TRIM_HORIZON`. It copies the same records as long as Local's clock only moves forward. If the wall clock is set back between the two reads, records already copied come again. The skip costs one comparison per record.
- Drain every streamed table on a wall-clock timer before 24 hours pass. It does nothing for `--persist` state opened a day later, and the position is still refused whenever Local holds no young record.
- Find the loss by a gap in Local's sequence numbers. The counter is shared, so a gap is as likely another table's record.
- Read every shard Local lists, in case it rolled one over. Nothing in a server run of the pinned image starts its rollover job (`dynamodb-streams.md` 8.4). Asking for the shard again is the part kept.

Consequences:

- A stream whose last record is a day old keeps feeding, and it can be disabled or its table deleted.
- A reader gets no error for a lost record. The GetRecords coverage note, `docs/guide/streams.md` and `docs/guide/differences.md` say so.
- A loss across a restart is silent. A pending failed drain is not saved state, so a server stopped before it copied a record, whose `--persist` state is opened more than a day later, logs nothing. Saving the mark would change the snapshot section and is not built.
- A drain that finds nothing new on a table quiet for a day makes five calls to Local instead of two, and seven with a failed drain pending, until the table gets a new record. A PartiQL call drains every streamed table of the scope, so it pays this for each quiet one.
- No test waits a real day. The package tests use a fake Local that answers as the image was observed to or as its jar reads, and the Docker test moves the stream times back in the database Local wrote under `-dbPath`, with the image's own `sqlite3`. That edits Local's data in a container of the unchanged image; the image's files, which the first amendment of 2026-10-14 says never to touch, stay as pulled. What only true elapsed time does inside Local is not exercised.

## Amendment 2026-12-31: one client request is not forwarded byte for byte

Local keeps a global secondary index's capacity while its table is on-demand. It describes that old capacity, where AWS describes 0 on both units, and it refuses an `UpdateTable` back to `PROVISIONED` that gives any index the capacity it stores: 400 "The requested throughput value equals the current value", with nothing changed (`dynamodb-local.md` 6.2). Terraform therefore planned the indexes again after every switch to on-demand. Describing 0 ends that plan but breaks the way back: the provider sends an update for every index whose described capacity differs from the configuration, so it then names them all, and Local refuses each one that returns to its old capacity.

This narrows the 2026-10-08 amendment's "Passthrough stays byte-exact for every operation".

- Every index of an on-demand table is described with a `ProvisionedThroughput` of 0 on both units, in all four operations that answer a table description. Local's own `BillingModeSummary` says which tables those are, so a table the shim does not record is described alike (`patchIndexes`, `internal/service/dynamodb/describe.go`; switch `dynamodb.on-demand-index.provisioned-throughput`, inferred).
- One request is changed: an `UpdateTable` with `BillingMode` `PROVISIONED` on a table the shim records as on-demand. understudy reads the capacities Local stores with a `DescribeTable` and leaves out each index `Update` that repeats one. The index then comes back at the stored capacity, which is the one asked for. What is left is the typed input encoded through the awsJson codec, as an internal caller's is (`forwardUpdate`, `internal/service/dynamodb/shims.go`).
- The exception is as narrow as Local's refusal. With nothing to leave out, the client's bytes are sent. An index the request names twice stays in, so Local still refuses the request, and a repeat on a table that is already `PROVISIONED` goes to Local and is refused.
- The shim records the client's request, not the forwarded one.

"Byte-exact" is said of a body Local can read. One in a `Content-Encoding` it does not read is encoded anew from the typed input too, and an empty body is sent as `{}` (`requestBody`, `internal/service/dynamodb/forward.go`). Neither is new here.

Alternatives considered:

- Describe 0 and leave the way back alone. Terraform's round trip at an unchanged capacity would always fail, where it failed only when some index kept its capacity.
- Rewrite the raw body through a `jsontext` tree instead of the typed input. It keeps the member order and any member the model lacks, but adds a second request rewriter for one case.
- Send Local the update with another capacity first, then the one asked for. That is two control-plane calls, and a table left at a capacity nobody asked for if the second fails.
- Clear the stored capacity when the table goes on-demand. Local has no call for it: an index capacity on an on-demand table answers 500.
- Read the stored capacity from the shim's record instead of Local. The shim holds only what it saw, so an index whose capacity it never saw would still be refused.
- Leave out every index update that comes with the switch and send them in a second `UpdateTable`. Local refuses a repeat there too, and the two calls are not atomic.

Consequences:

- Terraform and SDK clients can switch a table with indexes to on-demand and back, at the same capacity or another.
- A switch back that names an index costs one more `DescribeTable` to Local, beside the one that reads the maximums of a table whose record holds none (ADR 0009, amendment 2026-12-28).
- A changed request loses any member the pinned model lacks, silently, so a client newer than the model can lose one on this request.
- No recording shows that a switched table's answers read 0 at once, or that AWS takes the old capacity back. DDB-GSI-01 would settle both.
- Local's other answers here stay and are a coverage note: an index left out of the switch keeps its old capacity, one that never had a capacity makes the switch answer 500, and so does an index capacity on a table that stays on-demand.
