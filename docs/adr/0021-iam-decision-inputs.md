# ADR 0021: What an IAM decision is asked with: a delivery's source keys, passed roles and a key that does not exist yet

Status: accepted, 2026-12-29.

## Context

Under `iam.enforce` `advise` and `enforce`, authorization asks about pairs of an action and a resource, with the condition keys of the request (ARCHITECTURE.md 4, step 8). The access recorder keeps the same pairs, and `understudy iam policy` is rendered from them. An input missing from the question is therefore wrong twice: `enforce` refuses a call AWS serves or serves one AWS refuses, and the rendered policy is wrong in the same way. A bare section number below is one of `iam-enforcement-surfaces.md`.

Four inputs were missing:

- A CloudWatch alarm's publish carried no `aws:SourceOwner`. The default policy of an SNS topic has that key as its only condition (`sns.md 2.2`), so `enforce` refused every alarm on such a topic. AWS delivered through one (`iam-enforcement-surfaces.md 7.2`; CWA-11, CWA-16).
- SQS stores a delivery into an SSE-KMS queue by calling KMS `AsCaller`, for the service principal that delivers. That call had no `aws:SourceArn` or `aws:SourceAccount`, so a key policy written as AWS publishes it for SNS refused every delivery (8.1). The access recorder refused the call too, because only a delivery may be attributed to a service principal.
- EventBridge, SNS and S3 operations that hand a role to their service recorded the role but never asked `iam:PassRole` on it.
- The first use of an `alias/aws/<service>` alias creates the AWS managed key (`iam-sts-kms.md 5.4`). It was asked about on `*` with no key policy, because the key did not exist yet. KMS decides on the key's policy, which must allow (`iam-evaluation.md 4.1`).

## Decision

An input that follows from the call is derived where the question is formed. It is not stored with a delivery, and no service has to pass it on. A key belongs to the pair AWS documents it for, not to the whole call. A question names the resource it is about, even one the call has yet to create, and a refused call leaves no resource behind.

### `aws:SourceOwner` is derived from the delivery

This extends ADR 0015's advisory (amendment 2026-10-08) and its rule that the policy check takes the service principal of each mechanism (amendment 2026-10-30): the check now also takes the account keys the delivery sends.

- `authz.SourceOwner(servicePrincipal, op, source)` (`internal/authz/context.go`) is the one rule. It answers the account of the source ARN when `cloudwatch.amazonaws.com` calls an SNS operation, and nothing for any other delivery.
- Two callers ask it. `via` in `internal/enforce/evaluate.go` does for the request context of `advise` and `enforce`. `attempt.advise` in `internal/outbox/attempt.go` does for the advisory of `off`, and hands the answer to `access.AdviseWith` in an `access.SourceKeys`. The three modes then agree on an alarm's publish.
- `delivery.Request`, the outbox state and `kernel.AsService` hold no owner.
- That CloudWatch sends the key, and its value, are inferred. The fidelity switch `cloudwatch.alarm.sns.source-owner` holds them.

### A call forwarded for a delivery keeps the delivery's source

- When a call whose mode is `AsService` makes a forward-access call (`AsCaller`, ADR 0004), the kernel keeps the delivery on the new call (`Call.ForwardedDelivery`, `internal/kernel/call.go`). `kernel.AsCaller` stays an empty struct.
- `via` passes it on as `authz.ForwardAccess.For`, and `authz.BuildContext` sets the delivery's `aws:SourceArn`, and its `aws:SourceAccount` when it sends one. The call keeps `kms:ViaService` and `aws:ViaAWSService`, and does not carry `aws:SourceOwner`.
- The access recorder files the call as the delivery's, `access.AsService` with its source (`accessMode`, `internal/kernel/dispatch.go`). This refines two amendments of 2026-10-08: ADR 0004's "The access recorder attributes each call accordingly" and ADR 0012's "attributes forward-access KMS calls to the caller". The principal is still the caller's. When that caller is a delivering service, the mode recorded is the delivery's, not `AsCaller`, so the key policy statement is listed with the resource policies deliveries need.
- An AWS managed key grants such a call nothing: its policy admits the account's principals only, so `managedKeyGrants` (`internal/service/kms/authorize.go`) does not mark the recorded pair as granted by the key.
- AWS documents `aws:SourceAccount` for SNS, and the AWS CDK writes the topic's ARN as `aws:SourceArn`. The values for S3 and EventBridge are inferred (8.1; switch `sqs.sse-kms.delivery-source-keys`).

### A passed role is declared with one bind option

- `kernel.WithPassedRoles(service, roles)` (`internal/kernel/passrole.go`) composes `WithActions`, `WithResourcesFor` and `WithConditionKeysFor`. `iam:PassRole` is asked only when the input passes a role, and only on the roles it passes. It adds no pipeline step.
- `iam:PassedToService` rides on the `iam:PassRole` pairs alone. The Service Authorization Reference lists the key on that row of an operation and on no other (10.2). The access record keeps the key those pairs were asked with, so the rendered policy grants the pass to that service only.
- The question is asked at step 8 with the call's other actions, before the handler runs. A refused pass refuses the whole call: a `PutTargets` stores no target and reports no failed entry.
- Its users are EventBridge `PutRule` and `PutTargets`, SNS `CreateTopic`, `SetTopicAttributes`, `Subscribe` and `SetSubscriptionAttributes`, and S3 `PutBucketReplication`.
- This refines ADR 0004's amendment of 2026-10-13, "`iam:PassRole` lands on the passed role because the binding's `WithResources` resolver returns it". For these seven operations the option's own resolver returns the role, and the pass is a declared action, so it is asked and not only recorded.
- What each service answers a refused pass, and in which order, is inferred. The switches `events.passrole.denied`, `sns.passrole.denied` and `s3.passrole.denied` hold it.

### The first use of an AWS managed key is asked about the key it will create

- The KMS service draws the managed key's id when a first use resolves the alias, from the KMS key id stream (ADR 0018), and keeps it per scope and alias (`managedIDs`, `internal/service/kms/firstuse.go`).
- The call is asked about, and recorded on, that key's ARN. `StoredPolicy` answers the ARN with the policy the key will have. The question comes before the write that creates the key, so a refused call creates none.
- Only an operation whose use creates the key draws an id (`usedKeysOf`): `DescribeKey`, `Encrypt`, `GenerateDataKey`, `GenerateDataKeyWithoutPlaintext`, and `ReEncrypt` for its destination. `Decrypt` and the alias operations only look.
- An id is kept after its key exists, so a call that raced the creating one names the same key.
- Drawn ids are process state, never saved. `Import` forgets them all and `Reset` those of the scopes it covers, because a load can move the id stream back over a drawn id, which `CreateKey` would then draw again.
- Whether AWS creates the key before it authorizes the call is unrecorded (`iam-sts-kms.md 5.4`).

## Alternatives considered

For `aws:SourceOwner`:

- A field on `delivery.Request`, set by the producer and persisted, as `SourceAccount` is: a new outbox state version for a value that follows from the principal, the operation and the source ARN, and deliveries pending at an upgrade would lack it.
- A field on `kernel.AsService`: no stored state, but every delivery would carry a member one mechanism uses, and a forwarded call would inherit it unless told not to.
- `BuildContext` deciding from the principal's name: it would add a key its caller did not state. As a function the caller asks, a forwarded call gets no key by not asking.
- The rule in `internal/enforce` alone: `off` would then give no advice on an alarm that a topic refuses on this key, or would need a second copy of the rule.
- The key for every service the SNS page lists as sending it, API Gateway, SES and Lambda among them (7.2): understudy makes no delivery to SNS as their service principal, and only CloudWatch's delivery is recorded.

For a forwarded call:

- The source as fields of `kernel.AsCaller`, filled by SQS: every service that forwards a call would have to remember it, and forgetting fails silently.
- Making the KMS call `AsService`: it would lose `kms:ViaService` and `aws:ViaAWSService`.
- Leaving the keys out for S3 and EventBridge: a key policy with either condition would refuse deliveries, though AWS lists both services as supporting `aws:SourceArn` with encrypted queues (8.1).
- The queue's ARN as `aws:SourceArn`, as an example in the SQS guide reads: that example's principal is `sqs.amazonaws.com`, and it contradicts the CDK's policy for SNS.

For a passed role:

- A helper per service: the same generic function three times.
- `kernel.Authorize` in the handler, per target, so that `PutTargets` could fail one entry: it needs a guessed error code and message for the entry, a second unrecorded choice on top of the first.
- The key supplied call-wide with `WithConditionKeys`: the call's own action would carry it, and a Deny of `events:PutTargets` conditioned on the key would refuse a call the reference gives no reason to refuse.
- Not asking until a refusal is recorded: the requirement is documented (10.4), and serving a call AWS refuses is the worse error for a policy tested locally.

For a managed key's first use:

- Create the key, then ask: a refused call would leave a key behind.
- Ask on the alias ARN: an alias has no policy, and an identity policy on `key/*` would not match it.
- Carry the future policy in the pair, or a new kind of resource: every authorizer and the access recorder would learn a case only KMS has.
- Derive the id from the account, Region and alias: no state to keep, but the id would leave the streams of ADR 0018, and two unseeded runs would share key ids.

## Consequences

- If a recording shows another `aws:SourceOwner`, only `authz.SourceOwner` and its switch change. If one shows other source keys on the forwarded KMS call, only `internal/enforce`, the recorded mode and that switch do. No stored delivery changes.
- The rule reads the service principal's name, so any delivery `cloudwatch.amazonaws.com` makes to SNS carries the key. An alarm's action is the only one.
- A second sender of `aws:SourceOwner` is one more case in `authz.SourceOwner`. If senders multiply, a value the producer decides becomes the better home.
- Under `off`, a delivery that sends no `aws:SourceOwner` is still not advised on that key: a rule or a bucket pointed at a default-policy topic gets no `policy-would-deny`, though `enforce` refuses it (`internal/access/doc.go`).
- One hop is kept. A call forwarded by a call that was itself forwarded names no delivery; no service makes one.
- SQS is the only service that forwards a call for a delivery. SNS stores `KmsMasterKeyId` and calls no KMS. If it starts to, EventBridge's publish into an encrypted topic must leave the source keys out, since AWS does not support them there (8.1). `TestEventBridgeSendsAnEncryptedTopicNoSourceKeys` (`internal/server`) holds SNS to that.
- A queue on `alias/aws/sqs` takes no delivery under `enforce`. Its key policy line in `understudy iam policy` cannot be followed, since nobody can change that policy (7.1; `docs/guide/policy.md`).
- Lambda, Step Functions, Scheduler and IAM `AddRoleToInstanceProfile` keep their own declarations of the pass. All but Scheduler, which asks in its handler, supply `iam:PassedToService` call-wide, so their own action carries it too. Moving them to `WithPassedRoles` would change that.
- API Gateway does not ask. AWS lists `iam:PassRole` for a REST API's `PutIntegration` with `credentials` and an HTTP API's `CreateIntegration` and `UpdateIntegration` with a `CredentialsArn` (10.4), so `enforce` serves a caller without it. A request that reaches such an integration answers 501, and the role is not in the access record. The coverage notes and `docs/guide/policy.md` say so.
- If a recording shows that AWS refuses one entry of a `PutTargets`, or asks later, that service moves the question into its handler.
- A first use that creates no key, such as a refused one, still takes one id from the KMS key id stream. The contract of ADR 0018 holds: the same seed and the same call order give the same key ids.
- Between a refused first use and an allowed one, `StoredPolicy` answers an ARN that `DescribeKey` does not find by key id.
- If a recording shows that AWS keeps the key after it refuses the first use, the KMS service creates it before the question. Nothing outside the service changes.
