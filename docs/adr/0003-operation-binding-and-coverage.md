# ADR 0003: Per-operation typed binding, coverage marks and 501 NotImplemented

Status: accepted, 2026-10-08.

## Context

understudy needs build-as-you-go extensibility, unimplemented operations that fail loudly in AWS's own format, and a coverage report against the Smithy models. Three binding designs were considered: a generated `Handlers` interface that is exactly the set listed in `codegen/services/<svc>.json` (compile-time enforcement, but a generator run per operation and a large interface per service), `api.Handle(r, op, fn)` with per-operation `Op[In,Out]` descriptors, and a generated `Binder` with one method per operation taking a handler and a `Coverage` value.

## Decision

- The generator emits types, serde, validators, descriptors and a `Binder` method for every operation in the model. Adding an operation needs no generator run: write `func (s *Service) op(ctx, c *kernel.Call, in *In) (*Out, *awserr.Error)` and call `b.Op(s.op, registry.Full)` in the service constructor. The exception (ADR 0001, amendment 2026-11-02): when `codegen/services/<svc>.json` lists `boundOperations`, also add the operation's name there, keeping the list sorted, and run `just generate`.
- Every bind site states coverage: `registry.Full`, `registry.StoredOnly(note)`, `registry.Partial(note)`. An operation never bound is `registry.Unimplemented`. (The amendment of 2026-10-08 renames these: `registry.BindCoverage` values at the bind site, `Bound` or `Unbound` as the kernel's status.)
- `Handler[In, Out]` returns the concrete `*awserr.Error`, so a handler cannot return an un-AWS-shaped failure. Internal bugs are wrapped with `awserr.Internalf` and render as 500 `InternalFailure` with the cause in the journal and log only.
- Unimplemented operations answer HTTP 501 in the protocol's native envelope with code `NotImplemented` (S3's real code, reused everywhere so one string identifies the condition) and the message `understudy does not implement <Service>.<Operation>. Run 'understudy coverage --service <svc>' for what is supported.` (The amendment of 2026-10-13 extends the message. The amendment of 2026-12-26 says when an operation on a kind of resource understudy cannot hold is bound to answer that none exists.) They are journaled and access-recorded. 501 is outside the retry sets of Go, botocore and JS, so SDKs fail fast with the message visible (`wire-json-query.md` Implications 15).
- Behaviors chosen without AWS-recorded evidence are `fidelity.Switch[T]` values with a name, provenance, research reference and the record-backlog item that settles them. They are not user-configurable, except those another decision exposes as a setting (`s3.crossRegion`, ADR 0013; `lambda.stateTransitions` and `sqs.queueDeletedRecently`, ADR 0006). (The amendment of 2026-11-13 makes a switch a named choice point that a recording relabels rather than replaces.)
- `understudy coverage` reports protocol compliance, operation coverage and evidence as three separate numbers.

## Alternatives considered

- Generated `Handlers` interface from an `implemented` list: strongest compile-time guarantee, but every added operation is a config edit plus a generator run plus a checked-in diff, and a service interface with dozens of methods is hostile to incremental work. The guarantee this design keeps is the typed signature: a wrong input or output type is a compile error.
- `error` return type constrained by review: rejected; "every failure is AWS-shaped" must be a property of the types.
- Returning 400 `UnknownOperationException` or 500 for unimplemented operations: retried by some SDKs, indistinguishable from a bug, and not a loud failure.

## Consequences

- Compile time and binary size scale with the whole model, not the implemented subset (ADR 0001 records the budgets and the pruning escape hatch).
- The boot-time `registry.New` check catches a binding to a nonexistent operation and a descriptor without a builder.
- Fault rules validate error shapes against the per-operation generated error list, which exists for unbound operations too.
- The exact `NotImplemented` code string is a product choice; AWS documents none.

## Amendment 2026-10-08: per-kernel bindings, bind coverage and operations outside the model

- Generated descriptors are immutable. Bindings live in a per-kernel `kernel.Bindings` table indexed by `Operation.Ordinal`; `Op[In, Out]` stays a static handle and `Invoke` resolves the handler through the kernel. Several kernels coexist in one process without a data race, which parallel tests and `understudytest` require.
- Bind sites state a `registry.BindCoverage` (`Full`, `StoredOnly{Note}`, `Partial{Note}`); the kernel reports a `Status` (`Bound{Coverage}` or `Unbound`). `Unbound` cannot be bound. `kernel.New` fails on a duplicate bind or a bind outside the binder's service; the "operation absent from its model" check was impossible and is gone.
- A bind may carry `kernel.WithValidator(func(*In) []awserr.Violation)`: a stateless, typed validator that runs at pipeline step 7 after the generated validator and before faults, so hand-owned limit texts keep the Coral check order.
- Two kinds of operation exist outside the model: `dev.understudy#internalOperation` (typed, non-routable, ADR 0002) and `rawOperations` in `codegen/services/<svc>.json` (a `registry.Operation` of kind `Raw` with an IAM action and a `BindRawHTTP` binder method, claimed by a prefix or host rule: Lambda `InvokeFunctionUrl`, SNS `ConfirmSubscriptionLink`, `UnsubscribeLink`, `SigningCert`). Both are journaled, faultable and listed separately in coverage.
- `*awserr.Error` does not implement `error`; `Dispatch` maps `(nil, nil)` and `(out, err)` to `Internal`. `awserr.Identity` composite literals are forbidden outside `internal/api` and `internal/awserr`.
- Services expose `Switches() []fidelity.Entry`; `wire.go` collects them for coverage.

## Amendment 2026-10-13: the NotImplemented message says where to ask

- The unimplemented-operation message also names where to request the operation: `understudy does not implement <Service>.<Operation>. Run 'understudy coverage --service <svc>' for what is supported; to ask for it, see https://github.com/sustinbebustin/understudy/issues?q=<Service>.<Operation>`, with no trailing period so terminals link the whole URL. The code (`NotImplemented`) and status (501) are unchanged. Service-specific refusals of an unsupported feature inside an implemented operation keep their own workaround text.

## Amendment 2026-11-13: a switch is a choice point, and a recording relabels it

This amends the Decision bullet that makes "behaviors chosen without AWS-recorded evidence" `fidelity.Switch[T]` values. That bullet implied a recorded answer replaces its switch with fixed behavior; the code instead kept recorded switches labelled `aws-recorded`, and this amendment adopts that.

- A fidelity switch is a named behavior choice point: one behavior understudy implements where more than one was possible, named so coverage lists it. Its `Label` says what backs its `Value`, whether or not a recording settled it.
- A recording that matches the switch's value relabels it `aws-recorded`; the switch stays. It keeps its `Settles` reference (`SettledBy` a replayed step, or `NoScenario` saying why none replays), so a regression replays as `contradicted (<fixture>)` on the coverage page. The coverage page's "Settled by recording, pending retirement" list is the switches whose recording settles them while the code still labels them lower: what retires is the lower label.
- A switch is deleted only when its choice point leaves the code. Deleting a settled switch would weaken the evidence coverage computes for the operations it governs (ARCHITECTURE.md 3.4, 19), and the Ruler and logsfilter switches front per-profile engine options that stay regardless.
- A recorded deviation, where a recording shows AWS doing otherwise and understudy keeps its value on purpose or for now, keeps its switch, or the operation's coverage note, with the recording cited. (The amendment of 2026-12-30 sets apart a recording that a dated AWS change supersedes: it is not a recorded deviation.) A switch for a recorded deviation follows one convention:
  - Its `Label` is the evidence for understudy's own value, usually `inferred`, never `aws-recorded`: the recording backs what AWS does instead, and an `aws-recorded` label would make the operations it governs read as recorded where they differ.
  - Where a parity scenario replays the deviation, `Settles` names that step, the baseline records it as `differs`, and the coverage page shows it `contradicted (<fixture>)`. Otherwise `Settles` is `NoScenario` whose reason opens `AWS contradicts it:`, then names the recording item, its date and fixtures, what AWS does, what understudy does and why, and why no scenario replays it. `iam.enforce.order`, `iam.policy.principal-existence` and `logs.authz.outdated-header` follow it.
  - The convention reuses the reason form two recorded deviations already had (`iam.policy.principal-existence`, `logs.authz.outdated-header`) instead of a helper: `authz.RecordedSwitch` labels its switch `aws-recorded`, which a deviation must not be, and the Lambda `differs` helper, which kept the label and wrote `recorded in ..., which differs:`, left the code once every switch it built was recorded. `TestRecordedDeviationsAreNotLabelledRecorded` (`internal/server`) refuses an `aws-recorded` switch whose reason opens `AWS contradicts it:`.
- When understudy changes to do what a recording shows, a recorded deviation becomes a recorded switch at its new value, labelled `aws-recorded`, unless the change removes the choice point.

## Amendment 2026-12-26: binding an operation on a kind of resource understudy cannot hold

This extends the rule that an unimplemented operation stays unbound and answers 501. It says when "none exists" is an implementation and when it is a fake.

`terraform destroy` of an `aws_iam_user` with `force_destroy = true` calls six IAM operations on credentials understudy has no state for: `ListSSHPublicKeys`, `ListVirtualMFADevices`, `ListMFADevices`, `DeleteLoginProfile`, `ListSigningCertificates` and `ListServiceSpecificCredentials` (`tf-remaining.md` 3.1). The provider gives up on a 501, so the destroy failed at the first of them and left the user behind. Yet each has one true answer here: no bound operation makes such a credential, so no user holds one.

- An operation that reads or deletes a kind of resource understudy cannot hold may be bound to AWS's answer for "none exists" when all of these hold:
  - No bound operation creates the kind. The answer is then true of understudy's state and does not stand in for state it dropped.
  - A mainstream client calls the operation on a path that otherwise works, here the delete of a user. "None" for a whole unbuilt feature tells a user nothing, so its operations stay unbound.
  - It is bound `registry.Partial`, and the note says that the answer is always "none" and names the unbound operation that would make one.
- A request member is honored only when its answer follows from "none exists": the user, named or defaulted to the calling user, who is looked up, so a missing user is `NoSuchEntity`; `Marker` and `MaxItems`, read as every IAM listing reads them, so a `Marker` no response issued is `InvalidInput`; and `AssignmentStatus`, a filter over nothing. The account root that names no user lists none, since understudy manages no credential of the root. A request whose answer does not follow is refused with 501 and a message that says why: `AllUsers` or `ServiceName` on `ListServiceSpecificCredentials`, and `DeleteLoginProfile` from the account root without `UserName`.
- What AWS answers for "none" follows the usual evidence rules (`iam-sts-kms.md` 3.7). The API reference states the empty list for three of the listings. Three answers no source states are switches labelled `inferred`, to be settled by recording item IAM-CRED-01: `iam.mfa-devices.none` for the two MFA listings, `iam.login-profile.missing-text` for the text of `DeleteLoginProfile`'s `NoSuchEntity`, and `iam.credentials.non-user-caller` for what a role session that names no user is answered.
- `ListGroupsForUser` and Step Functions' `ListStateMachineVersions` were already bound to an empty list, without a stated rule. The note of `ListGroupsForUser` still says only that groups are not implemented, and names no operation. `ListGroupsForUser` now reads `Marker` as the other listings do; it ignored the member.
- `terraform destroy` of a user with `force_destroy` completes; `conformance/terraform/iam.tf` covers it.
- Whoever binds an operation that makes one of these credentials replaces the matching "none" handler in the same change. `TestNothingMakesAnUnheldCredential` (`internal/service/iam/unheld_test.go`) fails when `UploadSSHPublicKey`, `EnableMFADevice`, `CreateVirtualMFADevice`, `UploadSigningCertificate`, `CreateServiceSpecificCredential`, `CreateLoginProfile` or `AddUserToGroup` is bound, and names the operation whose answer would then be false. It covers the operation that makes the first of a kind, not every one that could, and only IAM.
- A count of bound operations includes the ones that always answer "none"; only their notes tell them from implemented ones.
- The operations that make these credentials stay unbound, so a Terraform resource that gives a user one still fails at create with 501. `GetLoginProfile` stays unbound too, since the destroy does not call it. Ansible's `amazon.aws.iam_user` does when it deletes a user (`iam-sts-kms.md` 3.7), so that path is not claimed to work.
- Rejected: leaving the six unbound and documenting that `force_destroy` fails, which is honest but breaks a resource type understudy supports at its last step, with an error about SSH keys the user never asked for.
- Rejected: implementing the five kinds of credential, the right answer if anyone tests with them. An event-driven pipeline test uses none, their validation (key formats, certificates, MFA codes) is unrecorded, and the destroy needs none of it.
- Rejected for now: a coverage mark of its own for "always none". A handful of operations do not justify a fourth `registry.BindCoverage` that every report has to render, and `Partial` with a note already says it.
- Rejected: answering `AllUsers` and `ServiceName` as filters over nothing, and the root's `DeleteLoginProfile` with `NoSuchEntity`, since AWS might never give those answers. It documents that `AllUsers` cannot be combined with `UserName`, declares `NotSupportedService` for a service that has no such credentials without saying which services those are, and serves the root's call only to an `AssumeRoot` session, which understudy does not have (`iam-sts-kms.md` 3.7).

## Amendment 2026-12-30: a recording that a dated AWS change supersedes

This narrows the amendment of 2026-11-13. Read literally, its recorded deviation covers any recording that shows AWS doing other than understudy does. It does not cover a recording of what AWS did before AWS changed.

A recording says what AWS did on its day. On 2026-10-14 AWS refused an 11th message attribute: "Number of message attributes [11] exceeds the allowed maximum [10]." (`testdata/parity/sqs/R11/x-send-11-attributes.json`). On 2026-12-21 AWS announced a limit of 100, "increased from 10", and the SQS guide's pages say 100 (`sqs.md` 6.1). No recording made since shows either limit. `evidence.Labels` lists `aws-recorded` before `aws-doc`, which read alone would keep the limit at 10.

- A dated AWS statement that a behavior changed outranks a recording made before that date. The order of the labels ranks sources about the same AWS; the older recording is about an earlier one.
- A page that merely disagrees with a recording does not qualify. Without a dated change it is a conflict for the research note to resolve.
- The switch is labelled for its real evidence. `sqs.message-attributes.limit` is `100`, labelled `aws-doc`. Its `Settles` is `NoScenario`, whose reason opens `unrecorded:` and names the recording item that would settle it (SQS-07, `sqs.md` 14.2), then the superseded recording and its date. It does not open `AWS contradicts it:`, which stays reserved for a deviation from what AWS is known to do now.
- What the documentation does not state stays `inferred`, under its own switch. The pages give the limit, not the answer past it. `sqs.message-attributes.over-limit` keeps the recorded code and sentence with the new numbers. The JavaScript conformance suite (`conformance/js-sdk-v3/tests/sqs.test.ts`) expects only a client error for a 101st attribute; the package tests (`internal/service/sqs/attribute_limit_test.go`) pin the text and say it is inferred.
- The superseded recording stays in the tree, unedited. Each copy of the item's `notes.md` (R11, here under `sqs`, `sns` and `dynamodb`) gets a dated sentence on the step's line that says what superseded it and that a replay would now differ. No scenario replays this step, so the parity baseline does not change. A superseded step that a scenario does replay leaves the scenario's `steps`, and with them the baseline, in the same change; its recording stays, annotated the same way.
- Rejected: keeping 10 until SQS-07 is recorded. It follows the order of the labels, but refuses sends AWS documents that it accepts, and drops SNS raw deliveries of 11 to 100 attributes, on evidence about an earlier AWS.
- Rejected: a configurable limit. It would preserve a limit AWS says it has raised, and a test of the refusal can send 101 attributes.
- Rejected: deleting the recording. It is a true record of its day and the only source for the form of the refusal, which the inferred answer is built on.
- Rejected: replaying the step in a scenario as `differs`. That outcome says understudy departs from AWS, and a claim on the step would show the switch as contradicted on the coverage page, when it is the recording that is out of date.
- Until SQS-07 is recorded, the limit rests on documentation, and AWS's answer to a 101st attribute may differ from understudy's. A recording made after the change ranks first again: if it still shows 11 refused, the limit goes back to 10 (`sqs.md` 14.2).
- The rule is applied by hand. A label carries no date, so no test finds a recording that AWS has since superseded.
