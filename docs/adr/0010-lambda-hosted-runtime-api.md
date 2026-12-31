# ADR 0010: Lambda runs on an understudy-hosted Runtime API, not the RIE

Status: accepted, 2026-10-08. Confirmed by the amendment of 2026-10-13.

## Context

Functions were first planned to run in AWS's official Lambda base images with the Runtime Interface Emulator through the Docker Engine API. The RIE was measured (`containers.md 1, 4.3`, `lambda-api.md 12.1`): it never sets `X-Amz-Function-Error` (a handler error is a 200 text body), panics with a nil dereference on a second concurrent invoke, hard-codes the invoked ARN to `us-east-1:012345678912`, reports `Max Memory Used == Memory Size`, and returns timeouts as a 200 text body. Images built from non-AWS bases contain no RIE at all. `/lambda-entrypoint.sh` execs the runtime directly when `AWS_LAMBDA_RUNTIME_API` is set, and both Python 3.13 and a `provided.al2023` Go binary ran correctly against a stub Runtime API. LocalStack and Floci converged on the same design.

## Decision

understudy serves the Runtime API (`2018-06-01`) itself, one `net/http` listener per execution environment on an ephemeral port bound to the container-facing address, and sets `AWS_LAMBDA_RUNTIME_API` so the official entrypoint execs the official runtime interface client. The RIE is not on any execution path.

- Contract: always `Content-Type: application/json` on `/next`; `Lambda-Runtime-Deadline-Ms` is wall epoch ms (`dispatch + Timeout`); `/response` and `/error` answer 202 and read chunked bodies and trailers; every `/error` maps to `X-Amz-Function-Error: Unhandled`; `/init/error`, exit before the first `/next`, `die` and `oom` events map to AWS-shaped payloads; late replies get `400 InvalidInvocationId`. (Narrowed by the second amendment of 2026-12-28.)
- Concurrency: one in-flight invocation per environment, and more environments for more concurrency. The pool key hashes every spec-affecting field and updates bump a generation.
- Time: timeouts, durations and idle reaping use monotonic time. A timeout kills the container and the next invoke is cold.
- Logs: START, END and REPORT lines are synthesized with a settle barrier after `/response`.
- Hot reload is an execution-layer overlay (bind-mounted directory, mtime polling, generation bump) that leaves `CodeSha256` and `LastModified` unchanged, so a second `terraform plan` stays empty. It is enabled through the admin API, the config file or the `hot-reload` bucket convention.

## Alternatives considered

- Stock RIE with workarounds: serialize per container, infer function errors by parsing 200 bodies, detect timeouts by their text, accept the wrong ARN and memory figures, publish a port per container (impossible from a macOS host to a bridge IP). Rejected: it cannot meet the rule that nothing is silently faked.
- RIE as a documented fallback for images whose entrypoint is not `lambda-entrypoint.sh`-compatible: not built; such images must speak the Runtime API anyway.
- Host-process runtimes (MiniStack's default): user code would run outside the official image and OS.

## Consequences

- About 600 lines of HTTP handling owned by understudy against a stable spec, tested against the real Python RIC and aws-lambda-go in the Docker suite (the missing `Content-Type` regression is a mandatory test).
- No inbound path to containers is needed, which is what makes Docker Desktop viable (ADR 0011).
- Killing the container on timeout clears `/tmp`, a documented deviation from AWS's suppressed-init reset.
- The Extensions API is not implemented; extensions are declared unsupported.

## Amendment 2026-10-08: provisioning state, image pulls, hot-reload precedence and function logs

- Function `State` and `LastUpdateStatus` are final before the mutating call returns, in every clock mode, by default; `lambda.stateTransitions: clock` restores the clock-driven intermediates (ADR 0006).
- A failed image pull moves the function to `State: Failed` with a `StateReasonCode` and a message naming the image and the Docker error. Runtime base images are pinned per release (tag and digest) and `understudy images pull` pre-warms them.
- `Architectures` is honoured; an `exec format error` or exit 126 becomes a function error naming the declared and host architectures; `doctor` reports binfmt availability.
- An active hot-reload overlay wins over `UpdateFunctionCode` until it is removed; the update is stored and reported by the API, and the journal records an `Advisory` that it is shadowed. `doctor` and the banner check that hot-reload directories are inside shared paths on Docker Desktop and Colima.
- Function logs go through the overlay-declared internal operation `logs.PutLogEventsInternal` as `AsExecutionRole`, so the generated policy carries the basic-execution actions.
- Async `Event` invokes keep their queue in the Lambda cell; throttles and 5xx requeue with 1 s to 5 min backoff for up to 6 h. Containers are not paused between invocations; background work between invocations roots its own trace under the execution-role session. (The amendment of 2026-10-13 makes in-function calls children of the `Invoke` call, not of the `Invocation` event.)
- The function URL data plane is the raw operation `lambda.InvokeFunctionUrl` (ADR 0003), journaled and faultable.

## Amendment 2026-10-13: the design is confirmed; in-function calls are children of the `Invoke` call

- understudy's own Runtime API in place of the RIE is confirmed as the design. The Runtime Interface Emulator fakes function errors, the invoked ARN, memory figures and timeouts, and is absent from non-AWS base images, so it cannot meet the fidelity rule. What is promised: official base images and official runtime interface clients against understudy's Runtime API. An RIE fallback is not built.
- Calls made by function code, init phase included, are children of the `Invoke` call the invocation serves (the `Invocation` event's own parent). A call made between invocations roots its own trace, and its principal, the execution-role session named after the function, ties it to the function (ADR 0007, amendment 2026-10-13; ARCHITECTURE.md 10 and 14.7).

## Amendment 2026-11-13: the `hot-reload` bucket; who checks shared paths

- The `hot-reload` bucket convention is built. CreateFunction and UpdateFunctionCode with `S3Bucket` `hot-reload` store the directory `S3Key` names as the function's code, a third code variant beside zip and image code, and never read S3 for it. The function reports a placeholder `CodeSha256` derived from the path, so edits leave a second `terraform plan` empty, and runs under a hot-reload binding of the directory, bound again after a reset or snapshot load. An overlay bound through the admin API or the configuration still wins over it.
- The Lambda API may be reachable by more callers than the admin API, so the bucket's directory passes the admin binding's checks, `lambda.hotReloadRoots` included; a refused directory answers `InvalidParameterValueException` naming the check, and nothing is stored. AWS has no such bucket; it is understudy's extension, following LocalStack.
- Corrects the amendment of 2026-10-08: only `doctor` checks shared paths, and only on Docker Desktop, for the directories `lambda.hotReload` declares. The banner checks none, and Colima is not a detected topology (ARCHITECTURE.md 14.4).

## Amendment 2026-12-24: a stream mapping keeps its state per shard, in one step loop

A mapping on a stream has one poller, which runs one step at a time. Its reader held one failed batch and one batching window for the whole stream and read the shards from the first on. That fits a DynamoDB stream, which has one shard here. On a Kinesis stream a batch that kept failing stopped every shard, and a backlog on a low shard starved the higher ones. AWS documents that only the affected shard pauses and that the shards' batches are in flight side by side (`lambda-stream-sources.md 4.3, 5.1`). No Kinesis mapping has been recorded.

- One poller and one step loop per mapping stay; the reader's state moves to the shard (`shardHeld`, `internal/service/lambda/esm_stream_poller.go`): the failed batch waiting for its retry, when the batching window opened, what the last visit found and the backoff of a failed read. The checkpoint was already per shard.
- A step visits the shards in turn, starting after the one the last step invoked, and invokes the first batch that is due. With none due it sleeps until the earliest window or retry of any shard, or until it is woken.
- A shard with nothing to read, or waiting for its window or retry, is not read again before then unless a record arrives on it or the mappings change. A Kinesis put wakes the `shardlog.ShardWaitKey` of each shard it wrote to, then the stream's key, and the step reads the shards whose keys it finds woken. These per-shard flags are plain waits, not tracked work (ADR 0015, amendment 2026-12-28 on wakes). A wake that names no shard has every shard read, so a missing name costs reads and loses no record. A writer that names some of the shards it wrote to and not others would leave records unread, so it must name them all.
- A failed read pauses its own shard, with its own backoff. Two failures are not waited out: a checkpoint past the stream's retention resumes at `TRIM_HORIZON`, and a stream that is gone ends the whole reader. A stream is closed only once every shard is closed and read to its end, which ends a DynamoDB mapping's reader. A failure that is the whole stream's, such as a role that may not read it, is now one refused read per shard at each round of backoff, each in the journal.
- The batching window is per shard by inference: no AWS text says it (`lambda-stream-sources.md 4.2`). It has no fidelity switch. The other choice, one window for the stream, contradicts the documented per-shard batches, so nobody would select it. The coverage notes of the mapping operations list it as UNVERIFIED.
- What still differs from AWS: a mapping invokes one batch at a time, so a slow invocation delays the other shards until it returns, and throughput does not grow with the shard count.
- Rejected: one poller per shard, invoking side by side, which is AWS's shape. A mapping runs one step at a time, as the call of its one `lambda.esm-poll` timer (`internal/service/lambda/esm_runtime.go`), so each shard would need a timer and a call of its own. The mapping's transitions, the end of its stream and its self-disable would then have several pollers to agree between, and one mapping could start a container per shard at once. `ParallelizationFactor` above 1 needs the same change and still answers 501; the two are to be built together.
- Also rejected: one held batch for the stream that skips the failing shard, since two failing shards need two held batches and the window would stay shared; and reading every shard at every step, which turns one shard's retries into reads of the whole stream, each of them in the journal.

## Amendment 2026-12-26: an environment's credentials carry its execution role's unique id

AWS names a role session `<role id>:<session name>` in `GetCallerIdentity` (`iam-sts-kms.md 4.1`), and shows it again in SQS's `SenderId` (`sqs.md 3`), in S3's `principalId` after `AWS:` (recorded, `testdata/parity/sqs/R17/02-events-1.json`) and in `aws:userid` (`iam-evaluation.md 7.2`). Each execution environment has credentials of its own (ADR 0007, ADR 0012), but they were minted from the role's ARN, which does not carry the id. All four read `:<function>`, and under `enforce` a policy that admits `<role id>:*` refused the role's own function. This decides when the role is read and how long the credentials last.

- The role is read at a cold start only. An invocation first looks for a warm environment. Without one, Lambda reads the role through IAM's internal `ResolveRole`, as `AsPlatform{lambda.amazonaws.com}` with the `Via` `ref.LambdaRole` (`lambda-role`), holding no lock (`readRole`, `internal/service/lambda/execution_role.go`). It then takes the environments' lock and looks again: an environment that came free meanwhile is taken, and otherwise a session with the id is minted.
- The read continues the invocation's cause, so the journal shows it in the invocation's tree. Each attempt to start an environment reads the role, including one that fails or that the pool's global cap throttles.
- A role IAM does not hold gives no id, as ADR 0015 decided for Scheduler (amendment 2026-10-31), and the function runs. Any other failure of the read is logged as an error, and the function runs without the id.
- Credentials belong to one environment. They used to pass to the environment that replaced a removed one. Now the replacement is a new session, with the id the role has by then, and the old credentials are revoked at the latest when the new ones are minted. Credentials whose environment failed to start serve the next start while the role's id is the same, so a retry draws no new identifiers.
- A running environment keeps its id when its role is deleted and created again. What AWS does then, and what a function's own session looks like from inside, is unrecorded (`iam-sts-kms.md 4.2`).
- Lambda's own polls, sends and log writes keep the session `understudy` with no id (ADR 0015, amendment 2026-10-31).
- Stored sessions already had an optional role id, so no state version changes. An earlier build cannot read a journal file that holds `lambda-role`, as with every `Via` added.
- Rejected: reading the role at every invocation, a journal event each time for an id a session never changes; reading it under the environments' lock, which must stay a leaf; storing the id with the function, which goes stale when the role is created again; making up an id for a role IAM does not hold; and an existing `Via`, which would name the wrong mechanism.

## Amendment 2026-12-28: an invocation an exited runtime never took runs in another environment

A runtime can answer an invocation and then exit: aws-lambda-go does after a panic, Node.js after an uncaught exception (`lambda-api.md 9.6, 9.8`). Its environment looks warm until the container's exit arrives. An invocation leased to it in between waited for a `/next` that never came and failed with the dead process's `Runtime.ExitError`, though the function never saw the event. An SQS mapping dead-lettered good messages that way. AWS documents that the runtime starts again with the next invocation (9.6); no recording covers it. This narrows the Decision's mapping of `die` and `oom` events to payloads: an exit no longer fails an invocation that a runtime which ran earlier ones never took.

- `runtimeapi.Environment` answers `*runtimeapi.ExitedError` for an invocation its runtime never took, whether it was queued when the container ended or arrived after. Lambda leases another environment and runs it there (`execute`, `internal/service/lambda/invoke.go`). The first environment gets no log line and the journal no event of it.
- Only an environment whose runtime took an invocation before answers so. One that dies without taking any reports its exit as the outcome, so a function whose runtime always dies fails once instead of starting containers without end.
- `runtimeapi.Invocation` has a `Dispatched` hook, called when the runtime takes the invocation and before it has the event. A warm environment's START is written there. A cold start opens its log at once, ahead of what the runtime prints while it starts.
- The invocation keeps its place under the concurrency limits across leases. A new lease can still be throttled by the pool's global cap.
- The invocation after a crash is a cold start in a new environment: `/tmp` is empty and the log stream is new, where AWS documents a reset that keeps `/tmp`. That was already so when the exit arrived in time.
- Not covered: a runtime that answers and then neither polls nor exits within the function's timeout fails the next invocation with a 500 (`NeverRepolled`), without running it.
- Rejected: holding the answer until the runtime asks for the next event, which is nearest to AWS's text but delays every answer and has a hung runtime hold its caller until the timeout; returning the environment to the pool only then, which has a quick second invocation of a healthy function start a second container; retrying after any exit, which runs an event the function saw twice; a retry count, which can fail an invocation while warm environments that are dying remain, and which the rule on the first invocation makes unnecessary; and writing START at the lease and taking it back, since the line may already be delivered.

## Amendment 2026-12-28: an environment is killed before its Runtime API closes, and what it may still log

AWS freezes an idle environment and ends it with SIGKILL, so its runtime prints nothing (`lambda-api.md 9.7`). understudy does not freeze containers. It closed an environment's Runtime API while the runtime still ran, and the runtime printed that its `GET /next` failed. That text reached the function's log group and created the group again after a client had deleted it. Log batches are also written after their invocation ends, so lines could reach the state that a reset or snapshot load had just put in place.

- Removal is in three steps: kill the container (`pool.Launcher.Kill`, SIGKILL), close the listener, delete the container. The rule that a container is never deleted before its listener closes stands (ARCHITECTURE.md 14.2). A killed container's output is all the function's, so it is read to its end however late it arrives.
- When the kill fails the listener closes all the same, and the environment's log stream is muted first (`pool.Env.OnKillFailure`).
- This narrows the Decision's "late replies get `400 InvalidInvocationId`". A reply that names an invocation other than the running one still gets it. After a timeout, or an invocation its caller abandoned, the runtime's `/next` and replies get no answer until the listener closes, by when the runtime is dead (`complete`, `internal/service/lambda/runtimeapi/environment.go`). A runtime logs a 400 as an error of its own.
- Only an invocation's batch creates a log group or stream, or creates one again. A batch cut between invocations is written to a stream that exists or dropped.
- Log delivery belongs to one state of a scope. Before a reset of `lambda` or a snapshot load, `Execution.Drain` (`internal/service/lambda/invoke.go`) waits up to 10 s for the killed containers' output to end and up to 1 s for the batches to be written, then withdraws the rest and logs a warning. Every call of the delivery passes `kernel.Target.Withdrawn`, which a write asks under the gate, so none lands in the new state (ADR 0015, amendment 2026-12-24 on an attempt a reset or load overtook).
- `DeleteFunction` drains the environments of the function, or of the version it names, before it answers, so it takes as long as removing the idle ones. Environments retired together are removed up to 16 at once. An invocation that read the function before the delete can still start an environment, which stays until the idle timeout or the next reset or snapshot load that covers its account and Region, whose drain asks the pool for every environment of its scope (`pool.InScope`).
- Rejected: muting the stream when removal starts, which lost lines a function had printed when Docker delivered them after the settle barrier; `docker pause` before closing the listener, which needs the cgroup freezer and leaves a container to kill anyway; deleting the container before closing the listener, which reverses 14.2; comparing Docker's line timestamps with the instant of removal, since a daemon in a VM has its own clock; filtering the runtimes' messages by text, which differs per runtime and could hide a function's own line; dropping pending batches at a drain, which loses the last lines when only `lambda` is reset; and draining after `DeleteFunction` answers, which could take the environments of a function created again under the same name.

## Amendment 2026-12-29: `lambda.architecture`, an image function on the host's architecture

- The amendment of 2026-10-08 says `Architectures` is honoured. That stays the default, `lambda.architecture: strict`. This amendment exposes the switch as a setting, as ADR 0003 allows, with a second value, `host`: an image function whose image is present locally only for the Docker daemon's architecture runs on that image. The strict default with an opt-in leniency follows `s3.crossRegion` (ADR 0013): a mismatch AWS would refuse must not pass unseen by default, but Terraform written for `arm64` has to run on an x86_64 machine without cross-building every image or editing the Terraform.
- The host is the Docker daemon's architecture, not that of the understudy binary, since the daemon may be remote. A local image for it is used as it is, without a pull, whatever kind of reference names it. With no local image the declared platform is pulled, and an image for neither architecture fails as under `strict`.
- `Architectures` is stored and returned as declared. The effective architecture, the image's own, is derived at every resolution and never saved, so the state schema is unchanged and a snapshot loads under either value. It decides the container's platform, the pool key and the exit diagnosis.
- Each deployment that substitutes an image, a creation or a code update, journals one `architecture-substituted` `Advisory` on the function naming both architectures; a version the deployment publishes, and invocations, add none.
- Zip functions are left out: their base images are published for both architectures, so nothing has to be cross-built, and the package itself may hold code for the declared one.
