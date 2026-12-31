# ADR 0018: Seeded identifier streams and the determinism contract

Status: accepted, 2026-10-08.

## Context

Fault injection runs must be deterministic under a seed, and snapshots must be deterministic files. Message ids, receipt handles, request ids, upload ids, version ids, key ids and minted access keys all appear in journals, snapshots and client-visible responses. The stdlib `uuid` package draws from `crypto/rand` and cannot be seeded at runtime, and `uuid.NewV7` follows the `synctest` bubble clock, not the emulator clock (`go-toolchain.md 9.1`). KMS key material must never be predictable.

## Decision

- `internal/ids` owns every generated identifier. (Narrowed by the amendment of 2026-12-26.) The default source is `crypto/rand`. With `--seed N`, each generator kind (request id, SQS message id, receipt handle, SNS message id, Lambda request id, ESM UUID, upload id, version id, the ID of an S3 lifecycle rule sent without one, KMS key id, IAM `AROA`/`ANPA`/`AIDA` ids, minted access keys, API Gateway API ids, API Gateway route, integration and deployment ids, Step Functions execution names, revision ids, `States.UUID` values and unseeded `States.MathRandom` draws, EventBridge Scheduler execution ids, role session names and flexible-window offsets, fault streams, delivery jitter and the seed of each Step Functions execution's retry jitter) draws from its own ChaCha8 stream derived from `(seed, kind)`. UUIDs are formatted from the stream. Stream positions are recorded in the snapshot manifest and restored on load.
- KMS key material and SNS signing keys always come from `crypto/rand`, even when seeded.
- Map iteration for any output, wire or file, always sorts; snapshots use deterministic JSON.
- Timer firing order is `(due, seq)` (ADR 0006); fan-out order is creation order (ADR 0015).
- The contract, stated in the docs: same seed, same rule set and same call order give the same journal, the same fault hits and the same snapshot bytes. Concurrent clients make call order nondeterministic; the journal shows what happened either way. (Narrowed by the amendment of 2026-10-08.)

## Alternatives considered

- One global seeded stream: a new call site anywhere would shift every id after it; per-kind streams localize the effect.
- `testing/cryptotest.SetGlobalRandom`: test-only and not usable in parallel tests; it cannot seed a running emulator.
- Seeding everything including key material: predictable ciphertexts would make a seeded emulator a worse place to test crypto paths than a real one.

## Consequences

- The seed is logged at startup and recorded in snapshots.
- Every generator is a thin typed wrapper over `ids.Source`, so no package generates an identifier from `crypto/rand` or `uuid` directly. Key material, tokens and other secrets still come from `crypto/rand`. No lint rule enforces this.

## Amendment 2026-10-08: the contract is narrowed

The contract is narrowed. A single client still fans out into concurrent internal work, Lambda runs on wall time and DynamoDB Local stamps its own timestamps, so "byte-identical journals and snapshots" was overstated. What holds, and what the e2e suite and `understudytest` assert:

- Same seed, same rule set and same call order give the same fault hits.
- Snapshot state sections are byte-identical except a named, closed set of wall-domain fields (STS `Expiration`, Lambda REPORT durations, DynamoDB Local timestamps and stream labels); `snapshot diff --normalize` masks them.
- Journals are equal as canonical trace trees: children sorted by kind, operation and resource, ids replaced by tree positions, `Wall` and `Latency` ignored. Golden fixtures never contain raw event ids.
- SSE-KMS ETags and every other emulator-minted identifier come from the seeded source; only KMS key material and SNS signing keys do not.
- A `--deterministic` single-worker mode is not built; narrowing the contract was chosen instead.

## Amendment 2026-10-10: the `snapshot diff --normalize` set

The closed normalizer set of `snapshot diff --normalize` (`internal/snapshot` package doc, ARCHITECTURE.md 12 and 13) gained these entries:

- Account ids: minted access key ids (members whose name ends in `AccessKeyId` and whose value encodes an account, `ids.DecodeAccount`) are masked whole, since a key minted from the same seed differs between accounts only by that account. AWS documentation keys and other strings that do not decode stay visible.
- Wall-domain fields: STS expiry is masked under `Expiration` (the wire name) and `expiry` (the name identity's export persists).
- Member-name rules do not apply inside user-keyed maps of strings persisted as `Tags`, `Variables` or `Metadata` (any case); their values are still normalized as text. An object under one of those names that holds anything other than strings is a record keyed by a user-chosen name and keeps every rule.
- Normalizing never reorders arrays. State sorted by a masked value sorts by what the mask keeps: identity's export orders keys with `ids.CompareAccessKeys`, which ignores the account bits.

## Amendment 2026-10-13: delivery attempts run in timer order

- Internal delivery calls follow clock firing order: the outbox runs delivery attempts one at a time, in the order their timers fire, so the request-phase fault rules and seeded ids of their target calls (SQS `SendMessage`, SNS `Publish`, Lambda `Invoke` with `Event`) follow that order however goroutines are scheduled (`internal/outbox` package doc).
- Two kinds of attempt run outside that order, on their own goroutine: an attempt a Delivery-phase latency rule delays, whose order against the others already depends on wall time, and a `RequestResponse` Lambda invoke, which waits for the function. Their target calls draw ids and fault hits in wall-time order.
- A request-phase latency rule matching an attempt's target call still holds the whole sequencer for its wall time, because `kernel.Invoke` evaluates it and waits before returning. Closing that needs the kernel to report the request-phase decision before it waits (`internal/outbox` package doc).

## Amendment 2026-10-13: drawing from an undeclared kind panics

- Drawing from an undeclared `ids.Kind`, which only a `Kind(n)` conversion can make, panics on both the seeded and the random source. It is a precondition failure, not an error value: no caller can recover from it, and an error on every generator would put an impossible failure on every write path. Such precondition panics are marked with a line-scoped `//nolint:forbidigo` that names the precondition, never with a path exclusion. The kernel's recovery turns one reached in a request into `Internal`.

## Amendment 2026-11-11: a request-phase latency releases the sequencer

- The gap the first 2026-10-13 amendment names is closed. `kernel.Invoke` signals a request-phase latency decision through `kernel.Target.OnLatency`, after it has evaluated every request-phase rule and journaled their hits and before it waits out the latency. The outbox sets the hook on each call of an attempt on its sequencer, its target call and its dead letter alike, and on the signal starts the next attempt while the held one finishes on its own goroutine (`internal/outbox` package doc).
- Fault draws keep sequencer order, because evaluation precedes the signal. The ids the target handler draws after the latency fall in wall-time order: the trade-off this ADR already accepts for an attempt a Delivery-phase latency delays.
- A direct call has no hook and waits as before. A throttled SNS HTTP subscription's own sequencer does not release, so it keeps journaling its attempts in the order they start, as it does through a Delivery-phase delay.

## Amendment 2026-11-13: `cutWall` joins the `snapshot diff --normalize` set

- The closed normalizer set gains one wall-domain field: the manifest's `cutWall`, the wall instant at which a `--persist` checkpoint's cut was taken (ADR 0009 amendment 2026-11-11). It is a wall reading in every clock mode, so it is masked whatever the mode, unlike the clock's own time, which is masked only for a Running or Scaled clock. Two checkpoints of one state written at different wall instants then compare equal.
- Only a value is masked. An archive that records `cutWall` still differs from one that does not, such as a checkpoint against an explicit `snapshot save`, which never records it; that difference says how each archive was written, not when.

## Amendment 2026-12-26: the ID of a lifecycle rule sent without one is drawn from its own stream

`PutBucketLifecycleConfiguration` stores a rule sent without an `ID` under a generated one (`s3.md 4.2.8`). S3 already filled in one missing configuration id, the `Id` of a notification configuration sent without one, and that one is a digest, not a draw. The two now differ on purpose.

- The lifecycle rule's ID is drawn: a kind of its own, `ids.KindLifecycleRuleID` (`s3-lifecycle-rule-id`), minted by `ids.Source.LifecycleRuleID` as the base64 of a version 4 UUID's text, the form of the `Id` S3 generated for a notification configuration (`testdata/parity/s3/IAM-ENF/21-config.json`). The decision's list of kinds names it.
- The draw happens inside the bucket's write, after every check has passed (`withRuleIDs` in `internal/service/s3/subresources.go`), so a refused put does not move the kind's stream. A minted ID that another rule of the request already has is drawn again.
- Every put draws new IDs for its rules without one. A put replaces the whole configuration, and nothing is matched against the rules it replaces. Whether S3 keeps the IDs over a second put is unrecorded (`s3.md 4.2.8`).
- An empty `<ID></ID>` is not a missing one: the put is refused with `MalformedXML`, and what AWS answers is unrecorded (`s3.md 4.2.8`). The cost is that Terraform's deprecated `lifecycle_rule` block of `aws_s3_bucket`, which sends the empty element when it sets no `id`, fails to apply (`docs/guide/differences.md`).
- The notification `Id` stays a digest: `notify.generatedID` (`internal/service/s3/notify/config.go`) is the base64 of a UUID-shaped SHA-256 of the bucket, the configuration's kind and position, and its destination. It draws nothing, so it has no stream and no stream position in a snapshot, and a second put of the same configuration gets the same `Id`. This narrows the decision's "`internal/ids` owns every generated identifier": an id computed from what understudy already holds is made outside it. The notification `Id` is not the only one: an adopted DynamoDB table's `TableId` (`internal/service/dynamodb/table.go`) and an alarm's generated metric id (`internal/service/cloudwatch/alarm/payload.go`) are digests too.
- Rejected for the lifecycle rule: a digest of the rule. Two rules without an ID and with the same content pass the checks, so the digest would need the rule's position as a tiebreak, and the ID would then change whenever the rule's content or position does: a stability that looks meaningful and is not.
- Rejected: keeping generated IDs over a second put by matching against the stored rules. It needs a definition of "the same rule" that AWS is not known to have.
- Rejected: a readable ID such as `rule-1`. A test could come to depend on a form AWS is not known to produce.
- Consequences: the manifest of a snapshot saved under `--seed` records the new stream's position under its name, so a binary without the kind refuses that snapshot; a snapshot written before the kind existed loads and the stream starts at zero. The ID's form is inferred and held by the fidelity switch `s3.lifecycle.generated-rule-id`; if a recording shows another form the minter changes, and IDs already stored stay as they are, which is harmless for an opaque ID.

## Amendment 2026-12-28: request ids leave the contract

- Client calls, the outbox's target calls and every fired timer draw request ids from one stream while they run concurrently. The ids drawn are the same in every seeded run; which call gets which is not. This narrows the decision's list, which names request ids among the seeded kinds, and the first 2026-10-13 amendment, whose "seeded ids of their target calls" follow timer order except for the request id.
- The same race reaches any kind of id a client call and a delivery both mint, such as an SQS message id, and any id derived from a request id: a secret's ARN suffix, a DynamoDB `TableId`, a function URL's id, the `x-amz-request-id` in an S3 notification. A client that settles between its calls gets the same ids in every run; one that does not may not.
- The canonical tree drops `APICall.RequestID` before the hash that orders tied siblings, masks the request id that a failure's text quotes (`Failed.Message`, `Dropped.Reason`, a dead letter's `ERROR_MESSAGE` in a call's input) with the `request-id` normalizer, and drops an HTTP exchange's `Duration`, a wall time like `Latency`.
- What still differs between two seeded, frozen, settled runs: values the client makes up (an SDK's idempotency tokens, the AWS CLI's session id in its user agent), an SNS notification's signature and certificate URL, a fault rule id the server chose, the id in the key of a `lambda.async` timer whose invocation a delivery queued, and ids drawn in wall-time order (concurrent Lambda functions, attempts a latency rule holds).
- Rejected: a request id stream of its own for timers. Client calls would still share theirs with internal deliveries, and it adds a persisted stream position and shifts every seeded request id, for an id no client flow depends on.

## Amendment 2026-12-30: EC2 ids, minted and derived

- Two kinds join the streams: EC2 security group ids (`sg-`) and security group rule ids (`sgr-`). Nothing else in EC2 is created through the API, so nothing else draws.
- Objects that exist without being created have derived ids: the default VPC of each account and Region, its subnets, and the default security group, default rules and CIDR association of every VPC, declared ones included. Such an id is a prefix and digits of the SHA-256 of the account, the Region and the object's name (`ids.PredefinedEC2ID`). It draws from no stream, so it is the same in every run, with or without `--seed`, and a configuration may hold it as a literal.
- A minted id would not do: it would be drawn on first use, so it would differ between unseeded runs and depend on call order in seeded ones. KMS's AWS managed keys, the earlier objects of this sort, mint theirs on first use, as AWS creates the key then; a default VPC exists before any call.
