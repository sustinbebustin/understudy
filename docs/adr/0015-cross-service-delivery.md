# ADR 0015: The delivery engine and SNS HTTP delivery

Status: accepted, 2026-10-08.

## Context

SNS fan-out, S3 notifications, EventBridge targets and Lambda async retries all deliver to SQS, Lambda or SNS with retry policies on the emulator clock and DLQ routing (`sns.md 7.2`, `lambda-events.md`, `secrets-logs-events-alarms.md 4`). SNS also supports `http`/`https`, `email`, `sms`, `application` and `firehose` endpoints. An emulator that makes outbound HTTP requests to arbitrary hosts is an SSRF vector and breaks the rule of no network access at runtime. SNS was first scoped to SQS and Lambda delivery only.

## Decision

- `internal/delivery` owns `Target` (`SQSQueue`, `LambdaFunction`, `SNSTopic`), `Request{Source, Target, Payload, Policy, DLQ, Cause}` and `RetryPolicy` (`SNSManaged`, `EventBridgeTarget`, `S3Notification`, `None`). (The amendment of 2026-10-08 makes `internal/delivery` a leaf of types, moves the engine to `internal/outbox` and puts the payload in the target; later amendments add targets.) A request is a scheduler task at `now`; attempts, backoff and DLQ routing run on the emulator clock with seeded jitter. Each attempt is a `kernel.Invoke` of the target's real operation as a `ServicePrincipal` with `Origin Internal{Via}`, subject to `Delivery`-phase fault rules, emitting a `journal.Delivery` event whose parent is the source event, and counted by the work tracker. Client-side failures (queue or function missing) go straight to the DLQ; filtered messages never reach a DLQ; fan-out order is deterministic.
- Envelope and event builders are pure functions owned by the producing service with golden fixtures and rapid properties.
- One `ruler` engine serves EventBridge patterns, SNS filter policies (behind SNS's allow-list and limits) and ESM filters, compiled at configuration time; the four Ruler-versus-doc conflicts are fidelity switches, default Ruler.
- SNS `http`/`https` subscriptions: `Subscribe` stores the subscription as pending with a confirmation token readable through the admin API, `ConfirmSubscription` works, and outbound delivery runs only to hosts in `sns.httpDelivery.allow` (empty by default, so disabled). (Postponed by the amendment of 2026-10-08; built by the SNS HTTP delivery amendment of 2026-10-26.) `email` and `email-json` stay pending forever with the token readable. `sms`, `application`, `firehose` and `PublishBatch` to phone numbers or endpoint ARNs return an AWS-shaped error that names the protocol as unimplemented in understudy.
- Settling: `GET /_understudy/v1/settle` waits for in-flight deliveries, queued async invokes, running invocations and due timers.

## Alternatives considered

- Per-service delivery code with `tracker.Go` goroutines: fewer abstractions, but every source would reimplement retry schedules, DLQ routing and journal edges, and deterministic replay under `clock advance` needs the scheduler.
- SNS HTTP delivery fully enabled: required by the SNS research for completeness, but it is outbound network from an emulator; the allow-list keeps loopback test receivers working.
- Delivery over HTTP to understudy's own endpoint: rejected by ADR 0004.

## Consequences

- `clock advance` replays a retry storm deterministically; `understudy journal trace` shows every attempt and filter decision.
- Destinations (Lambda async), DynamoDB Streams and future services are new `Target` variants.
- The SNS envelope signature needs one RSA key per account-region, persisted in snapshots, with the certificate served under `/_understudy/`.

## Amendment 2026-10-08: the outbox, payloads in the target and the work tracker

- `internal/delivery` is a leaf of types and the engine is `internal/outbox`, a `kernel.Stateful` service with an outbox cell of `{id, request, attempt, nextAt, cause, accepted}`. A `Deliver` effect is an outbox insert the kernel performs before the source call returns, so an accepted delivery is state the moment SNS returns a `MessageId`; the insert arms the attempt timer and `Rearm` restores pending attempts after a load. The insert is a separate cell write after the source cell unlocks, never a nested lock.
- Payloads live in the target variant: `SQSQueue{ARN, Body, Attributes, GroupID, DedupID}`, `LambdaFunction{ARN, Qualifier, Event, Invocation}`, `SNSTopic{ARN, Message, Attributes, Subject}`. `Mechanism` is a closed enum.
- A due attempt is tracked work stamped with the due instant (ADR 0006) that invokes the target as `AsService{name}`; ESM polling and Lambda logs run `AsExecutionRole`; forward-access KMS calls run `AsCaller` (ADR 0004). Before an attempt the access recorder checks the target's stored resource policy and journals an `Advisory` when AWS would deny the delivery; the delivery is still attempted. (Extended by ADR 0021: the check also takes the account keys the delivery sends.)
- SNS outbound HTTP/S delivery and its allow-list are not built yet. What is built keeps `Subscribe` pending with a readable token, `ConfirmSubscription`, and the unsubscribe and certificate links as raw operations. (The amendments of 2026-10-26 build the allow-list, egress and then SNS HTTP delivery.)
- Lambda async throttles and 5xx requeue with 1 s to 5 min backoff for up to 6 h.
- The work tracker counts a closed `WorkKind` set (`EffectPending`, `DeliveryAttempt`, `AsyncInvokeQueued`, `InvocationRunning`, `TimerDue`, `ImagePull`, `WakePending`); parked waiters never count, and a waiter that was woken to start work is not parked (amendment 2026-12-28 on wakes); on timeout `settle` names what is pending by kind.

## Amendment 2026-10-26: egress, the allow-list key and three targets

The services on the roadmap need three more delivery targets, and one of them, an HTTP endpoint, is the first delivery that leaves the process. `sns-http-delivery.md 7` sets the rules for that. This amendment records them, the key that names an allow-list, and the targets. It replaces the 2026-10-08 amendment's not-built note for the engine, not for SNS: the allow-list and the engine exist; SNS HTTP subscriptions do not deliver yet. (They do since the SNS HTTP delivery amendment of the same date, below.)

Egress (`internal/egress`, the only package that dials outbound HTTP; it imports only `clock`):

- Hard refusals, whatever the allow-list says (`sns-http-delivery.md 7.3`): a scheme other than `http` or `https`; a name equal to or under any partition DNS or dual-stack suffix, the `aws` top-level domain (which holds `on.aws`) or `execute-api.com`, in the URL or anywhere in its CNAME chain; the metadata addresses `169.254.169.254` and `fd00:ec2::254`, the ECS address `169.254.170.2`, link-local, unspecified and multicast addresses; understudy's own listeners and the Docker Engine (`Options.Refuse`, and `Options.Listeners`, read at each request's check because a Runtime API listener comes and goes with its environment). An allow-list entry that names an AWS host or an always-refused address is refused when the list loads.
- The allow-list grammar is `host:port`, the host `localhost`, an IP literal (`[v6]` for IPv6) or a DNS name, the port `1-65535` or `*`, with no host wildcards and no CIDR (7.2). Hosts compare lowercased, without a trailing dot or brackets, IPv4-mapped addresses unmapped. A malformed entry is an error naming the setting, the entry's index and the grammar.
- Addresses are checked after resolution, and the checked address is the one dialed, so DNS rebinding cannot steer the connection (7.4). A `localhost` entry reaches only loopback. A DNS-name entry never reaches loopback, which is listed by `localhost` or its IP literal, but may reach a private address (RFC 1918, ULA: `netip.Addr.IsPrivate`), so a receiver on a LAN or a Docker network can be named; private ranges are not among the hard refusals of 7.3. An IP literal entry reaches that address.
- The client uses no proxy, never follows a redirect (a 3xx is the attempt's answer; AWS's handling is UNVERIFIED, SNSH-06), speaks HTTP/1.1 only, verifies TLS against `Options.RootCAs` or the system roots, reads at most a bounded part of the response and discards it. It makes one exchange per connection, so it sends `Connection: close`, where SNS sends `Keep-Alive` (3.1). It sends the producer's headers under the names given, plus `Host`, `Content-Length` and Go's `User-Agent` when the producer sets none. It never sends the URL's userinfo: a producer that authenticates (3.1, UNVERIFIED SNSH-22) writes the header itself. Interim 1xx answers are skipped, as net/http does.
- One deadline covers resolution, dial, TLS and the exchange: `DefaultTimeout`, 15 s (3.1), on the clock's wall time (ADR 0006), never `time.Now` or `http.Client.Timeout`. Resolution and dialing are interfaces, so tests run against in-memory listeners under `testing/synctest`. The system resolver's chain is the host and its canonical name, because the standard library exposes no intermediate CNAMEs.
- Every refusal is a `*RefusedError` naming the host, the refused name or address and the next step: the entry to add to the setting, or that no setting allows it. A failed exchange is a `*TransportError`, which says whether the deadline passed.

The allow-list key has one shape, `<service>.<feature>.allow`, empty by default: `sns.httpDelivery.allow` is SNS HTTP delivery's, nested in the config file as `{"sns": {"httpDelivery": {"allow": [...]}}}`. This settles the naming question `sns-http-delivery.md 7.2` leaves to this ADR. The producer that first uses a key adds it to the config, validates it at load (a bad entry stops `serve`) and passes the listener addresses as `Refuse`. This amendment adds no key and wires no client: `outbox.Options.Egress` stays nil, which refuses every HTTP delivery.

Targets (`internal/delivery`), with attempts in `internal/outbox`:

- `EventBus{ARN, Entries}`: one `events:PutEvents` through `kernel.Invoke`, one request entry per entry in order, `EventBusName` the bus ARN, no `Time`. A delivery carries exactly one entry: PutEvents fails entries one by one, and a retry of a call with several would put the ones that succeeded again, so a producer enqueues one delivery per entry. A failed entry fails the attempt, named by its `ErrorCode` and `ErrorMessage` and classed by the code as `API_PutEventsResultEntry` classes it: the non-retryable codes (`InvalidArgument`, `MalformedDetail`, `NotAuthorizedForSourceException` and the rest of that list) end the delivery at once, understudy's own `NotImplemented` (a bus in another region) drops it as a 501 does, and any other code, `InternalFailure` and `ThrottlingException` among them, is retried. How AWS's own bus targets (rules, pipes, schedules) treat a failed entry is UNVERIFIED. It takes no dead-letter queue until a producer researches that dead letter's form.
- `S3Object{Bucket, Key, Body}`: one `s3:PutObject` through `kernel.Invoke` with the body and its length. The journal's `To` is the object's ARN in the source's partition. It takes no dead-letter queue until a producer researches that dead letter's form.
- `HTTPEndpoint{URL, Headers, Body}`: one POST through egress, on its own goroutine, off the attempt sequencer, since it waits on the network. The classes follow `sns-http-delivery.md 6.1` and the SNSH-05 recording. 429, 5xx and a failed exchange are retried under the request's policy, then dead-lettered or dropped; whether a connection-level failure (refused, reset, DNS or TLS) is retried is UNVERIFIED (SNSH-24), and it is retried under the inferred switch `sns.http.connection-failure`. Any other answer, 2xx, 3xx and 4xx alike, delivers after one attempt with the status kept in the journal: AWS counted 301, 302, 307, 400, 403, 404 and 410 as delivered (SNSH-05, amended 2026-11-11). The dead letter's body is the request body, the form `sns-http-delivery.md 6.5` calls likely (UNVERIFIED, SNSH-08). A header that frames the request (`Host`, `Content-Length`, `Transfer-Encoding`, `Connection`, `Trailer`, `TE`, in any case) is refused at `Enqueue`, since egress writes those itself. An egress refusal, or any request when no client is configured, is the journal outcome `Refused{reason}`: never retried, never dead-lettered, never an AWS-shaped failure (7.3). The `Delivery` event's `To` is the zero ARN, and `Endpoint` names the host and port, never the path, query or userinfo.
- No `Mechanism` delivers to the three yet. `Enqueue` refuses a target whose kind the mechanism does not deliver to, naming both, so each producer adds its mechanism with its target (DynamoDB Streams and Kinesis to Lambda, SNS to HTTP, SES and Scheduler targets). Snapshot records of the three are additive variants of the outbox's target union; a loaded record passes `Enqueue`'s checks.

Alternatives considered for this amendment:

- `http.Client` with a `Control` hook on its dialer (7.4): it hands the dialer the URL's host to resolve again inside the transport, and the transport may resend a request it judges replayable. One exchange over a connection to the address the client checked keeps resolution, the dial and the request in one place.
- A flat flag and file key per producer (`--sns-http-allow`, `snsHttpAllow`, 7.2): set aside for one dotted shape, so every producer's list reads and validates the same way.

## Amendment 2026-10-26: events-to-events, the forwarded envelope and its context carrier

An EventBridge rule's event bus target (`eventbridge-buses.md 6.2, 10.4.12`) is the first producer of `EventBus` deliveries, under the new mechanism `EventsToEvents` (wire name `events-to-events`, `Via` `ref.EventsTarget`, `Target` the registry service ID `eventbridge`, not the ARN namespace `events`).

- The forwarded event keeps the id, account, region and time it was first put with, and the PutEvents input has no member for the first three. `delivery.EventEntry.Forwarded` carries them, and its presence is the hop mark: the receiving bus forwards the event to no further bus (`eventbridge-buses.md 6.5, 10.4.13`). `Enqueue` requires it under `EventsToEvents`, refuses it under any other mechanism, and requires the entry's `Detail` to be one JSON object. The outbox state version is 2: the snapshot record keeps the envelope.
- The attempt sends the entry's `Time` and puts the envelope on the call's context (`delivery.WithForwarded`). Only the events PutEvents handler reads it, and only for an internal call over an EventBridge target, so a client call cannot forge an envelope. This is the repo's first context value. Rejected: smuggling the envelope through `TraceHeader`, which fakes a member; entering the events service directly from the outbox, which loses the internal PutEvents call's journal event, faults and access record.
- An `EventsToEvents` delivery gets no access advisory. AWS authorizes a bus target through its `RoleArn`, or the sender account against the receiving bus's policy (`eventbridge-buses.md 6.2, 6.3`), not through a grant to `events.amazonaws.com`, so the advisory's model would misreport every same-account forward.
- An `EventBus` delivery takes a dead-letter queue under `EventsToEvents`, as any EventBridge target does (eb-rule-dlq.html, `iam-enforcement-surfaces.md 8.4`). The dead letter's body is the forwarded event as the destination bus would have received it (`delivery.EventEntry.Envelope`, the recorded member order of `secrets-logs-events-alarms.md 4.3`), with the EventBridge dead-letter attributes. That body is inferred: no recording shows a bus target's dead letter, and for a bus in another region it carries the id drawn for that region, which AWS assigns on arrival (`eventbridge-buses.md 6.4`) and may never assign to an event that did not arrive (EBB-08). Under any other mechanism an `EventBus` delivery still takes no queue.

## Amendment 2026-10-26: SNS HTTP delivery

SNS `http` and `https` subscriptions now deliver (`sns-http-delivery.md 8`). For SNS and `HTTPEndpoint` this replaces the egress amendment's "SNS HTTP subscriptions do not deliver yet", "adds no key and wires no client" and "No `Mechanism` delivers to the three yet".

- Keys: `sns.httpDelivery.allow` (`--sns-http-delivery-allow`, `UNDERSTUDY_SNS_HTTP_DELIVERY_ALLOW`) is parsed with `egress.ParseAllowList` when the configuration loads, so `internal/config` imports `internal/egress`. `sns.httpDelivery.caBundle` is the extra CA bundle of `sns-http-delivery.md 7.4`. understudy's own TLS certificate is not added to the roots, since it never delivers to its own listeners (7.3).
- Wiring: the server always builds one `egress.Client` and passes it as `outbox.Options.Egress`, with the allow-list, the emulator clock, the system roots plus the bundle, and `Listeners` reporting the main, TLS, container and each Runtime API listener's addresses at each check. A `tcp://` Docker Engine's addresses are resolved when `Serve` starts, not in `server.New`, which does no network I/O, and are reported with them. An unlisted host is therefore refused `not-allowed`, naming the setting, rather than for want of a client.
- `SNSToHTTP` delivers to `HTTPEndpoint`, whose `Kind` is a Notification, a SubscriptionConfirmation or an UnsubscribeConfirmation, under the `SNSHTTP` retry policy SNS resolves from the subscription's and the topic's `DeliveryPolicy`. Only a Notification takes a dead-letter queue. `throttlePolicy` pacing is outbox state of the running process, which a reset or snapshot load forgets.
- The DNS-name rule above applies: a DNS-name entry may reach a private address, never loopback.

## Amendment 2026-10-30: CloudWatch alarm actions

A metric alarm's state change runs its SNS and Lambda actions (`cloudwatch-alarms.md 12.4`) through the outbox under two new mechanisms: `CloudWatchToSNS` (wire `cloudwatch-to-sns`, target `sns`) delivers to `SNSTopic`, and `CloudWatchToLambda` (wire `cloudwatch-to-lambda`, target `lambda`) to `LambdaFunction` as an asynchronous invoke. Both have `Via` `ref.CloudWatchAlarm`, `Source` the alarm ARN, and the `None` retry policy with no dead-letter queue: AWS documents no retry of an alarm action and does not report SNS errors (5.3), so a missing topic or function is the outbox's journaled failure and the delivery is dropped.

- `SNSTopic` gains `GroupID` and `DedupID`, sent as `MessageGroupId` and `MessageDeduplicationId` when set. Alarms set them only for a topic whose name ends in `.fifo` (`cloudwatch.alarm.sns.fifo-group`).
- The policy check takes the service principal of each mechanism: `cloudwatch.amazonaws.com` for a topic, `lambda.alarms.cloudwatch.amazonaws.com` for a function (5.3, 6.1). (Extended by ADR 0021: an alarm's publish to a topic also carries `aws:SourceOwner`.) Under `iam.enforce` enforce a refused action is dropped with its journaled refusal (`cloudwatch.alarm.actions.denied`).
- EC2, Auto Scaling, Systems Manager and investigation actions are not deliveries: each is journaled as an `alarm-action-not-run` advisory and never run (12.7).
- The "CloudWatch Alarm State Change" and "Configuration Change" events are not deliveries either. CloudWatch puts them on the default bus with the internal `PutServiceEventInternal` call after its write commits, as `AsPlatform` (12.4).

## Amendment 2026-10-31: EventBridge Scheduler, a delivery principal and a payload rendered per attempt

A schedule invokes its templated target as a session of its execution role, not as a service principal, and its payload carries the attempt number (`scheduler.md 6.3, 9, 14.4`). Five mechanisms are appended with `Via` `ref.SchedulerTarget` and `Source` the schedule ARN: `SchedulerToLambda` (`scheduler-to-lambda`, `lambda`), `SchedulerToSQS` (`scheduler-to-sqs`, `sqs`), `SchedulerToEvents` (`scheduler-to-events`, `eventbridge`), `SchedulerToSNS` (`scheduler-to-sns`, `sns`) and `SchedulerToStates` (`scheduler-to-states`, `sfn`, the registry's service id), all under the `EventBridgeTarget` policy built from the schedule's `RetryPolicy`.

- `delivery.Request` gains `As`, a `Principal` sum whose one variant is `ExecutionRole{Role, RoleID, Session}`, nil meaning the mechanism's service principal, and `Invocation *SchedulerInvocation`. The outbox requires both for the Scheduler mechanisms and refuses either elsewhere; a Scheduler delivery has no Lambda `Sender`. Both persist as absent keys when nil, so earlier snapshots load unchanged at outbox state version 4.
- Every call of the attempt runs as `kernel.AsExecutionRole{Role, ID, Session}`. `AsExecutionRole` gains `ID` and `Session`; an empty `Session` keeps `understudy`, so event source mapping polls and Lambda log writes are unchanged. Role sessions get no resource-policy advisory, as Lambda deliveries already do: AWS needs no grant to `scheduler.amazonaws.com` (`scheduler.md 1 item 1`). Scheduler resolves the role id through IAM's internal `ResolveRole` as `AsPlatform{scheduler.amazonaws.com}` before its fire write; a role IAM does not hold delivers with no id.
- The target's payload is rendered from `Invocation` before each attempt, `<aws.scheduler.attempt-number>` being `Entry.Attempt`+1; the rest of the entry, first-attempt timing, the `MaxAge` origin and FIFO lanes are unchanged. One execution id covers an invocation and its retries (inferred, SCH-08).
- `SchedulerToStates` delivers to a new `Target` variant, `StateMachine{ARN, Input, Name}`: one `states:StartExecution` of a state machine, version or alias ARN, with the payload as the input and the producer's execution name (Scheduler's: the invocation's execution id, so a retry names the same execution; inferred, SCH-07). It persists as the `state-machine` target record.
- Rejected: a new `PrincipalMode` for Scheduler, which an earlier draft of `scheduler.md 14.4.4` proposed, since a role session is what `AsExecutionRole` already models. Also rejected: reusing the Lambda deliveries' `Sender` (`delivery.LambdaSender`), which is Lambda-only (its `Carries` names a Lambda metric and it forbids retries and a dead-letter queue).

## Amendment 2026-11-13: an alarm notification's outcome goes back to CloudWatch

AWS writes an `Action` history item for each SNS action an alarm runs, once the publish has delivered or failed (`cloudwatch-alarms.md 5.3, 8.3`; CWA-16, CWA-23). Until now a delivery's outcome reached only the journal. This replaces the 2026-10-30 amendment's "a missing topic or function is the outbox's journaled failure" for SNS actions: the failure is still journaled, and CloudWatch hears it too.

- `delivery.Request` gains `AlarmAction{StateUpdated, Published}`, required for `CloudWatchToSNS` and refused under every other mechanism: the state change's instant and the message CloudWatch publishes, which the item records. It persists as `alarmAction`, and the outbox state version is 7, since an earlier `CloudWatchToSNS` entry would end without its item.
- `outbox.Options.Alarms` takes an `AlarmReporter`, which the server binds to the CloudWatch service. When an attempt ends a delivery that carries an `AlarmAction`, after the write that removes the entry, the outbox calls `ActionEnded` with the attempt's call and due instant and a `delivery.Outcome`: `Delivered`, `Denied` (the target's policy refused it), `TargetFailed{Message}` or `Undelivered{Reason}` (no target call answered, such as a fault rule's drop). A retry reports nothing. CloudWatch appends the item in a write of its own, so a snapshot cut between the two loses the item, never repeats the delivery, as the history write after a state write already accepts for `StateUpdate` items.
- Lambda actions report nothing: no recording shows their item.
- Rejected: an internal CloudWatch operation through `kernel.Invoke`, the pattern of `PutServiceEventInternal`, which needs a codegen overlay for an operation no client may call; a callback keyed by an opaque token in the request, which hides the item's inputs from the snapshot schema; and writing the item before the entry is removed, which a snapshot cut between the two would replay as a second delivery and a second item.

## Amendment 2026-12-24: events-to-states, and the principal of an EventBridge role target

An EventBridge rule's state machine target (`stepfunctions-api.md 10.1`) delivers under the new mechanism `EventsToStates` (wire name `events-to-states`, `Via` `ref.EventsTarget`, `Target` the registry service ID `sfn`) to the `StateMachine` target that `SchedulerToStates` introduced, under the `EventBridgeTarget` policy. This replaces the 2026-10-31 amendment's "The outbox requires both for the Scheduler mechanisms and refuses either elsewhere".

- `Request.As` is required for the Scheduler mechanisms, optional for `EventsToEvents` and `EventsToStates`, which deliver as a session of the target's `RoleArn` (`iam-enforcement-surfaces.md 8.4`), and refused elsewhere. It is nil for a `RoleArn` that names no IAM role, and the delivery then runs as `events.amazonaws.com`. `Invocation` stays the Scheduler mechanisms' alone.
- Before the target call the attempt asks whether `events.amazonaws.com` may assume the role. A denial dead-letters the event with `ERROR_CODE` `FAILED_TO_ASSUME_ROLE`.
- The dead letter of both mechanisms is sent as `events.amazonaws.com`, not as the role, with the rule's account as `aws:SourceAccount`, whatever `Request.SourceAccount` says of the delivery. AWS documents only `aws:SourceArn` for it, so the account is inferred from EventBridge's recorded deliveries to queues (8.1).
- The producer draws the execution's name, `<event id>_<uuid>`, with the delivery, so a retry names the same execution. `ExecutionAlreadyExists` is a client-side error like any other: a retry after the first attempt's execution ended dead-letters the event, as `SchedulerToStates` does. Rejected: counting that answer as delivered, since no recording shows that EventBridge or Scheduler does.
- `EventsToStates` is a new value in the outbox state's existing `mechanism` field, so the state version does not change.

## Amendment 2026-12-24: an attempt a reset or load overtook makes no call, and its target commits nothing

A reset or snapshot load retires the outbox cells it replaces. That stopped only the attempts whose timer had not fired. An attempt already claimed holds a copy of its entry, so one that waited on the sequencer, or on its own goroutine under a latency rule, still called its target. A message published before a reset arrived in a queue created after it, and a loaded delivery was sent twice: by the stale attempt and by the one `Rearm` armed. The call takes the gate's shared side itself and a reset holds the exclusive side, so no check the attempt makes can hold across its call.

- An attempt asks whether its cell was retired, or the kernel stopped (`attempt.overtaken`, `internal/outbox/attempt.go`): before it advises or calls its target, after a Delivery-phase delay, between the `HeadBucket` and the `PutObject` of a Lambda record for S3, and before its dead letter. An overtaken attempt makes no further call and records no outcome.
- `kernel.Target.Withdrawn` is a predicate the caller of an internal call supplies. The kernel asks it at the two points the caller cannot reach: when a request-phase latency hold ends (the hold that `Target.OnLatency` signals, ADR 0018 amendment 2026-11-11), and at every `Write` the call makes, before the write's function runs. A withdrawn call answers `RequestAborted` there and changes nothing. `Write` asks under the gate's shared side and the cell's lock, so no reset or load lands between the answer and the write. The predicate must therefore take no lock: the outbox passes its cell's `Retired`, an atomic read. Calls the handler makes do not inherit it.
- An overtaken attempt still journals the fault hits already decided for it. A reset keeps the fault rules by default, so their spent budgets and the journal agree.
- `kernel.Stateful.Import` runs under the gate's exclusive side and reads what it loaded with `store.Partitioned.Each`, which takes no gate and is new to the `store` leaf of ADR 0005. `store.Read` would wait for the gate its own caller holds. The outbox's `Import` and SES's did that, and a load of any archive with a pending delivery or SES state never answered.

Rejected:

- Emptying the sequencer's queue on reset: it misses the attempts on their own goroutines, and the retired cell already is the signal every attempt carries.
- Having a reset or load wait for running attempts: an HTTP attempt can take 15 s and a synchronous invoke longer, so the wait needs a bound and a second path for those.
- Asking only when a latency hold ends: a call already in its handler could still write after the reset.
- A check in each target service: every target would repeat it and a new one could forget it, while `kernel.Write` is the one write entry point.

Consequences:

- Tests that share a server need not settle before a reset to keep one test's deliveries out of the next. What is not recalled is work under way outside a `Write`: a function a synchronous invoke waits for, or a POST to an HTTP endpoint. Its outcome is discarded.
- A handler that makes several writes for one call can have the first committed and a later one refused.
- A reset that names services without `outbox` retires no outbox cell, so the deliveries pending into those services stay pending.
- Any internal caller can pass `Withdrawn`. Lambda's log delivery does (`internal/service/lambda/logs_delivery.go`), and so does the service-event queue (amendment 2026-12-28 on S3's and Step Functions' own events).

## Amendment 2026-12-28: a wake whose subscriber starts work is tracked work

`settle` answered settled between a wake of an event source mapping's poller and the poller arming `lambda.esm-poll`: `Waiters.Wake` only closes a channel, and the goroutine that received it was not tracked work. The same hop sat between a mapping transition and the pass of the pollers' supervisor. A test that settled and then asserted on the function's effect could run before the invocation its own write caused had started. This makes the 2026-10-08 amendment's "parked waiters never count" precise for a waiter that has been woken, and adds one function to the `store` leaf of ADR 0005.

- `store.Waiters.Subscribe(ctx, key, woke)` has every `Wake` of the key call `woke`, on the waking goroutine, outside the Waiters' lock and before that `Wake` returns, until `ctx` ends. The leaf still knows no effect: `woke` is a plain function that must not block. A subscriber is not a registration, and `Wait` and `Len` are unchanged.
- `Kernel.Subscribe(ctx, key)` returns a `kernel.Subscription`, whose `Run(react)` runs on the subscriber's own goroutine. Each wake adds one to a new work kind, `WakePending` (`wake-pending`), inside `Wake`, and the count is released when `react` has returned. Wakes that arrive before a reaction starts are one wake, since that reaction sees the state after all of them; a wake during a reaction asks for another. When the context ends, a wake no reaction took is released and later wakes count nothing.
- What settle relies on: the wake is counted before `Wake` returns, so while the waker's own work still counts (`EffectPending` in a write's effects, the firing timer in a handler, the running step in a poller's retirement), and a reaction arms its due timer or starts its tracked work before it returns. `Kernel.pending` reads the tracker before the scheduler, so the three overlap.
- The count is taken at the subscribed key, not at a waker, so no waker changed and every route is covered: a write's `Tx.Wake` (an SQS send, a Kinesis put, a DynamoDB stream append, a mapping transition), the `sqs.delay` and `sqs.visibility` handler, SQS's `Rearm` and `RearmPollers` after a reset or load, a retired poller's wake of the supervisor, and a send made by an outbox delivery attempt.
- The ESM pollers subscribe to their queue's or stream's key, and their supervisor to the key every mapping transition wakes. A waiter that answers its own caller when woken stays on `Waiters.Wait` and never counts: SQS `ReceiveMessage`'s long poll, and the per-shard flags a stream reader's step reads without blocking. An idle subscription counts nothing, so an idle mapping still holds no settle.
- The snapshot cut still waits for `EffectPending` only: a wake is not state, timers are never saved, and a load rearms the pollers.
- A settle timeout can name `wake-pending`: a reaction that is stuck, or a `Subscription` nobody runs. A reaction must not wait for anything a settle waits for.
- Rejected: holding `EffectPending` in the write's effects until the poller has armed, which covers a write's wake and none of the others; counting the wake as `EffectPending`, since the snapshot cut relies on that count only falling while it holds the gate's exclusive side, and a timer handler's wake is not under the gate; running the reaction inside `Wake`, which fits a poller but not the supervisor, whose pass reads every Lambda cell and starts goroutines under whatever its waker holds; tracking the pollers' waiting goroutines, which has an idle mapping hold every settle; having `Settle` yield or read twice, which guarantees nothing; and having the source services arm the mapping's poll timer, which has SQS, Kinesis and DynamoDB know Lambda's mappings.

## Amendment 2026-12-28: S3 and Step Functions put their own events on the default bus

A bucket with an `EventBridgeConfiguration` sends its object events to the default bus (`s3.md 13.3`), and a Standard execution sends a `Step Functions Execution Status Change` event when it starts and when it ends (`stepfunctions-api.md 6.7`). understudy sent neither. This extends the 2026-10-30 amendment's rule for CloudWatch's own events to both services: they are service events, not deliveries. They go through `internal/serviceevent` and `PutServiceEventInternal`, not the outbox.

The queue:

- The write that makes the change pushes its event under its cell's lock, so events queue in commit order. The call then flushes on every path, after its last write: `Flush` in a handler or tracked work, which waits until the event is sent unless its context ends first, and `FlushLater` in a timer handler, which must not block the clock (ADR 0006).
- An event is not sent before its own call has flushed it. `kernel.Invoke` refuses a parent that holds a cell lock, so a drainer that sent another call's event too early lost it. The drainer waits at an unflushed event, which keeps commit order. The cost is a contract: a `Push` that is never flushed stalls the events behind it.
- An event is sent once. A failed send is logged and the event is lost; the change it reports stands. The queue is in memory and in no snapshot, so an event not yet sent when the process stops is lost too.
- Both services admit the event at the instant of the change, not of the request. The envelope's `time` is then the commit of a slow upload, or the due time of a timeout that `clock advance` reached.

S3:

- `commitObject` raises the event beside the notification records, from the same `notify.Event`, so both formats carry one request id and, where both have a sequencer, the same one. The event is sent as `AsPlatform` `s3.amazonaws.com` in the bucket owner's account and the bucket's Region, whoever made the change.
- It reuses `Via` `ref.S3Notification`: the mechanism is the bucket's notification configuration either way.
- The two multipart detail-types, part created and upload aborted, are not sent, and events start with the first change after the configuration is stored, where AWS takes about five minutes. The inferred members are fidelity switches (`s3.md 13.3`).

Step Functions:

- `begin` pushes `RUNNING` and `record`, the one place an execution ends, pushes the terminal status, so a call, a timer and a task's answer all raise it. A repeated start and a stop of a closed execution raise nothing.
- The event is sent as `AsPlatform` `states.amazonaws.com` under a new `Via`, `ref.SFNExecution` (`sfn-execution`). `ref.SFNTask` means a Lambda invocation as the execution role.
- A member without a value is written as `null`. An event pattern tells null from absent: `[null]` and `{"exists": true}` match a null member and not an absent one (`matching-engines.md 4.4`).
- `serviceevent.Queue.Withdraw` drops the queued events of the scopes a reset or load covers. Step Functions calls it from `Reset` and `Import` (`internal/service/sfn/stateful.go`), because most executions end on a timer or in tracked work, so an event is often unsent when a test resets. Each send passes the event's withdrawn flag as `Target.Withdrawn` (the second 2026-12-24 amendment), which covers the event being sent. A withdrawn event is not reported as lost.
- S3, Parameter Store and CloudWatch do not call `Withdraw`. Their queued events still survive a reset or load, such as one a latency rule on `eventbridge.PutServiceEventInternal` holds (`docs/guide/snapshots.md`).

Rejected:

- A `PutEvents` delivery through the outbox, as a Lambda destination reaches a bus: `PutEvents` refuses an `aws.` source, and the outbox would retry and journal a delivery where AWS shows none. This gives up what an outbox entry has for free: it survives a snapshot, and a reset drops it.
- Sending inside the write: the bus call would run under the source's cell lock.
- A kernel entry point that lets the drainer send for a call that still holds its lock: the event would reach the bus, and its rule targets, before the write that made the change has returned.
- A `Via` of its own for S3's events: a new journal name with no new meaning.
- Clearing the queue on reset instead of marking its events: the event being sent has already left for the kernel, and a caller waiting in `Flush` needs its event closed by the drainer.

Consequences: each object change in an enabled bucket makes one more internal call, and each execution two. A rule that matches every `aws.states` event and starts a state machine feeds itself, as it would on AWS (`docs/guide/stepfunctions.md`).
