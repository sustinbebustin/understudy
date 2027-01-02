# understudy architecture

The design contracts of understudy: package layout, core types, the request lifecycle, code generation, the protocol layer, identity and auth, state and concurrency, the clock, the journal, fault injection, IDs and determinism, snapshots, the Lambda runtime, the DynamoDB Local integration, cross-service delivery, the admin API and CLI, configuration, the testing strategy, the security model and distribution. Decisions with alternatives are recorded as ADRs in [adr/](adr/) (index in section 23). AWS behavior is researched in [research/](research/) and cited as `file.md section`.

## 1. Principles that decide ties

1. Wire fidelity beats convenience. The default is what AWS does; leniency is a named configuration switch.
2. Every deviation from AWS is data the coverage report lists: an overlay entry with evidence, a fidelity switch with provenance, a skip-list entry with a category, or a coverage mark at the bind site. Nothing deviates silently.
3. One pipeline for every call. An SDK request and an SNS-to-SQS delivery run the same stages; only the wire codec differs.
4. Time has three domains and the type system keeps them apart. Time a container, SDK signer or user code observes is wall time; time only the emulator observes is emulator time; durations of real work are monotonic.
5. Timers are a function of state. Nothing lives only in the scheduler; snapshots store state and `Rearm` rebuilds timers.
6. If the answer is a function of the model plus overlay, it is generated. If it depends on state or time, it is hand-written.
7. A contributor adds an operation by writing one typed function and binding it. No codec work, and no generator run unless `codegen/services/<svc>.json` lists `boundOperations`; then the name is added to that sorted list and `just generate` runs (5.3).

## 2. Package layout

One module, `github.com/sustinbebustin/understudy`, Go 1.27. Dependencies are the allow-list in ADR 0016 (amendment 2026-10-14): no runtime dependency, and the test tier `pgregory.net/rapid`, `github.com/google/go-cmp`, `github.com/cespare/xxhash/v2` and `github.com/zeebo/xxh3`. `depguard` and `forbidigo` enforce it with the configuration in `go-toolchain.md 13`.

```
cmd/understudy/                 main: builds the CLI tree, nothing else
admin/                          PUBLIC (experimental): admin API wire types, ErrorCode, and a typed client
understudytest/                 PUBLIC (experimental): start an in-process emulator from a Go test; exposes an admin.Client

internal/
  cli/                          subcommands: admin.Client calls plus formatting; no service imports
  config/                       Config type with sum-typed modes; parse flags > env > JSON file; validate; defaults
  server/                       serve: listeners, wire.go (explicit construction of every service), startup, shutdown, container sweep
  server/admin/                 admin API handlers over kernel, journal, snapshot, fault, clock, access
  server/ui/                    the web UI: the embedded build of ui/ served under /_understudy/ui/ with its headers, the session secret
  edge/                         front door: body caps, request id, auth parse, identity resolve, claim, codec dispatch, Unclaimed diagnostics
  kernel/                       Call, Handler, Op, Binder, Bindings, Dispatch, Invoke, Write, Tx, timer kinds, work tracker, Stateful, Run
  kernel/kerneltest/            run a kernel inside a synctest bubble; bind stub handlers for other services
  registry/                     immutable Service, Operation, Route descriptors; BindCoverage; Registry of descriptors
  ref/                          LEAF identifiers: ServiceID, OperationID, RuleID, EventID, Cause, Via, Origin, ProtocolID, ListenerKind
  evidence/                     LEAF: the one Label type for overlays, switches, skips and parity fixtures
  awserr/                       Error, Identity, Origin, Violation; renderers; generic catalogue (no descriptors, no registry)
  aws/                          AccountID, Region, Partition, Scope, ARN, RegionSource
  identity/                     Principal, credential store, key minting, account-from-key
  auth/                         SigV4 and SigV2 parse (sum type), opt-in verify, presign, payload hash
  clock/                        Instant, Clock, Scheduler (dispatch by TimerKind), Deadline, Wall, Stopwatch
  ids/                          id types and the seeded source: request, message, receipt, upload, version, key, UUID, Scheduler execution id, role session and flexible-window offset, EC2 security group and rule; the derived ids of EC2's predefined objects
  journal/                      Event ADT over ref types, ring store with byte accounting, indexes, query, NDJSON stream
  fault/                        Rule, Match, Phase, Action, Trigger, seeded evaluation against an error catalogue interface
  access/                       IAM access recorder (principal modes), resource-policy advisories, least-privilege rendering
  authz/                        PolicyProvider (stored resource policies by ARN namespace), Decide, CheckResource (a request against one resource policy)
  enforce/                      the kernel.Authorizer of iam.enforce advise and enforce: gathers policies, asks authz.Decide, journals advisories
  fidelity/                     named behavior switches with evidence.Label provenance; Entry for coverage
  store/                        Gate, Cell[S], Partitioned[K,S], Waiters, WaitKey, Section (no effect types)
  shardlog/                     the stream log DynamoDB Streams and the stream poller share: shard, sequence numbers, positions, iterator codec, wait keys
  paging/                       LEAF: keyset pager with listing-scoped, versioned markers; MarkerError
  paging/pagingtest/            SurvivesChanges: page a service listing while items come and go between pages
  blob/                         content-addressed bytes under os.Root; memory and disk; refcounts
  snapshot/                     archive format, manifest, section readers and writers, diff (masks from normalize)
  normalize/                    the closed, named normalizer set snapshot diff, the canonical trace and the parity replayer share (sections 12, 19)
  coverage/                     report (JSON, Markdown) from kernel bindings + protocol-test baseline + fidelity ledger + overlay evidence and parity baseline (offline only)
  fuzzseed/                     what fuzz, property and cost tests share: seeds (protocol corpus, recorded requests, rapid draws), the repository root and an allocation count; imported by tests and their support packages only
  delivery/                     LEAF types: Target variants with their payloads, Request, RetryPolicy, Mechanism
  outbox/                       the delivery engine: a Stateful outbox cell, attempts on the clock, DLQ routing, kernel.Invoke per attempt (egress for HTTP endpoints)
  serviceevent/                 a service's own EventBridge events (CloudWatch alarms, Parameter Store changes, S3 object events, Step Functions status changes): queued in commit order, each held until its call has left its writes, sent through PutServiceEventInternal, dropped by the owner's reset where it withdraws them
  egress/                       the only outbound HTTP dialer: allow-lists, hard refusals, checked-address dial, one HTTP/1.1 exchange on a wall deadline
  protocol/
    smithy/                     runtime schema descriptors incl. streaming kind, Serializer and Deserializer interfaces, ShapeID
    jsonx/                      the only importer of encoding/json/v2 and jsontext; tagged-union convention for persisted sums
    xmlw/                       streaming XML writer (namespaces, xsi:type, SDK escape table)
    cbor/                       stdlib CBOR subset (wire-cbor.md 7)
    form/                       x-www-form-urlencoded with numeric index ordering
    restbind/                   label, query, header, prefix-header, payload and deferred trailer binding
    awsjson/ awsquery/ restjson/ restxml/ rpcv2cbor/   one codec per protocol; awsquery/ also holds ec2Query's
  checksum/                     ten S3 algorithms incl. xxHash ports, CRC combine
  awschunked/                   aws-chunked decoder, four modes, streaming, trailer resolution at EOF
  ruler/                        Event Ruler core: compiled pattern ADT, Match; per-service allow-lists and limits
  logsfilter/                   CloudWatch Logs filter pattern compiler and matcher
  schedexpr/                    EventBridge rate and cron parser, next-fire; Scheduler's at(), rate and cron (ParseScheduler) and cron in a time zone (NextIn)
  httpevent/                    Lambda payload format 2.0 request event and response inference, shared by function URLs and HTTP APIs; the 1.0 event and response of API Gateway
  lambdaproxy/                  the Lambda proxy plumbing REST and HTTP APIs share: execute-api host form, body read, event request and its trace header, function policy check, invoke within the integration timeout
  policydoc/                    IAM policy document parse and validate; least-privilege rendering
  policycatalogue/              the AWS managed policy catalogue: validated model, canonical JSON codec, lazy embedded load (gunzip, then parse)
  docker/                       Engine API client over the unix socket: typed errors, stdcopy, progress, events
  docker/dockertest/            in-process fake of the Engine API on a unix socket
  basedomain/                   LEAF: a base domain and whether it resolves to loopback, which config decides and edge reads
  ec2tag/                       LEAF: what EC2 accepts as a tag, for config's ec2.vpcs and the ec2 service
  containermarker/              report the container marker files and cgroup runtime words (config and topology read it)
  topology/                     detect Linux bridge, Docker Desktop, rootless, Podman, in-container; derive addresses
  api/<svc>api/                 GENERATED per service: types, schema, serde, validators, errors, ops, binder, routes, iam, redact
  service/<svc>/                hand-written, one package per service:
    sqs/ sns/ s3/ dynamodb/ lambda/ logs/ secretsmanager/ kms/ iam/ sts/ events/ cloudwatch/ apigateway/ apigatewayv2/ sfn/ kinesis/ ssm/ ses/ scheduler/ ecr/ ec2/
    sns/envelope/ sns/filterpolicy/ s3/notify/ events/envelope/ cloudwatch/alarm/ apigateway/patch/ apigateway/resource/ apigatewayv2/route/
    lambda/runtimeapi/ lambda/pool/ lambda/pool/pooltest/ lambda/launcher/ lambda/codestore/ lambda/esm/ lambda/furl/ lambda/hotreload/ lambda/destination/
    dynamodb/ddblocal/
    sfn/asl/ sfn/asl/jsonpath/ sfn/asl/intrinsic/   the pure Amazon States Language engine: parser, JSONPath, intrinsics, steps
  codegen/                      generator library: loader, overlay merge, closure, trait classifier, role analysis, IR, emitters
  codegen/validationpolicy/     hand-written source of the validation policy runtime copied into each generated package (3.3)
  codegen/serdetest/            test doubles for generated serde: a recording Serializer, a replaying Deserializer
  cmd/gen/                      go run ./internal/cmd/gen
  cmd/vendor/                   vendoring tool (network only when a human runs it; -verify offline)
  cmd/managedpolicies/          AWS managed policy catalogue generator (-fetch reads docs.aws.amazon.com when a human runs it; -pack and -verify offline)
  cmd/budgets/                  measures the budgets of 5.7 (`just budgets`)
  protocoltest/                 compliance harness, comparators, skip list, checked-in baseline (ratchet)
  protocoltest/gen/             GENERATED synthetic test services and case tables
  smoke/                        in-repo smoke test: builds and starts the binary, a few raw HTTP requests per service
  parity/                       parity replay: scenarios, comparison, the baseline.json ratchet; tests replay against internal/server (section 19)
  distribution/                 tests only: the image built from the Dockerfile (docker tag) and the GoReleaser configuration

codegen/
  services/<svc>.json           per service: package, extra protocols, raw binding, raw operations, route overrides
  overlays/<svc>.json           Smithy JSON AST fragments with dev.understudy traits and evidence
  overlays/common.json          framework errors, generic vocabulary
third_party/
  api-models-aws/               23 model files verbatim at 1cfdfb4bb9ea858e65623e66d73af04bec353201, UPSTREAM.json, LICENSE, NOTICE
  smithy-protocol-tests/        flattened AST from Smithy 1.74.0 jars, PIN.json
  aws-service-reference/        derived operation -> IAM action table with provenance
  aws-managed-policies/         AWS managed policies from the AWS Managed Policy Reference Guide (policies.json), its gzip copy policies.json.gz, SOURCE.json, LICENSE, NOTICE; its Go package embeds all but policies.json
testdata/parity/<svc>/<item>/   parity recordings, one file per step, and where one exists the item's replay scenario (scenario.json)
scripts/                        sealed (AWS clients against loopback endpoints only), distill-parity, parity-record (record mode, section 19), bump-version
conformance/                    separate modules, own manifests, each with a run.sh that goes through scripts/sealed:
  go-sdk/ python-boto3/ js-sdk-v3/ aws-cli/ terraform/ e2e-pipeline/ patterns/ iam-loop/
testcontainers/                 Testcontainers modules for Go, Python and Node, each with a run.sh against the built image
examples/                       runnable example projects; check.sh runs them in CI
.agents/                        the Claude Code plugin: one skill whose guide/ is a symlink to docs/guide; .claude-plugin/marketplace.json at the root lists it
ui/                             the web UI's TypeScript source and bun tests, no npm dependencies; `just ui` builds it into internal/server/ui/dist
Dockerfile, .goreleaser.yaml    distribution (section 22)
docs/coverage.md                generated by `understudy coverage --format markdown`, drift-checked
```

Dependency direction is checked by a test in `internal/ref` that walks imports, with the allowed edges kept as data (`ref/deps_test.go`); a new package adds a row there:

- Leaves, in order: `ref` imports only `aws`; `store` imports only `aws` (the shared `aws.Scope` and `aws.AccountID` key codecs); `evidence`, `aws`, `basedomain`, `ec2tag`, `clock`, `ids`, `blob`, `checksum`, `awschunked`, `xmlw`, `cbor`, `form`, `ruler`, `logsfilter`, `schedexpr`, `policydoc`, `docker`, `containermarker`, `paging`, `httpevent` import nothing in the repo. `ruler` and `logsfilter` therefore return switch metadata that the owning service wraps in `fidelity.Switch` values. `topology` and `docker/dockertest` import `docker`. `delivery` imports `aws` and `ref`. `shardlog` imports `aws`, `clock` and `store`; DynamoDB, Lambda and `lambda/esm` import it. They all run under `testing/synctest`.
- `awserr` imports `ref`, `evidence` and `protocol/smithy`; it holds plain values (`Unimplemented{Op ref.OperationID}`, `Injected{Rule ref.RuleID}`) and never a descriptor. `registry` imports `awserr`, `smithy`, `ref`, `aws` and `evidence` (`registry.Denial.Label`, iam-enforcement-surfaces.md 12.3). `journal` imports `ref`, `aws`, `clock`, `ids`, `normalize` (the canonical trace, section 12) and owns its record types; it never imports `kernel`. `fault` imports `ref`, `aws`, `awserr`, `smithy`, `ids`, `delivery` and `jsonx` (rules export through the tagged-union convention). `access` imports `ref`, `aws`, `policydoc` and `registry` (recorder entries carry `registry.IAMAction`). `authz` imports `aws`, `policydoc` and `registry`; a service imports it to implement `authz.PolicyProvider` and to call `authz.CheckResource` (function URLs with AuthType NONE), and `outbox` reads stored policies through `authz.PolicyProvider`. `enforce` imports `kernel`, `authz`, `policydoc`, `identity`, `journal`, `registry`, `aws`, `awserr`, `clock` and `ref`; only `server` imports it.
- `kernel` imports `registry`, `journal`, `fault`, `access`, `identity`, `clock`, `ids`, `store`, `delivery`, `awserr`, `ref`, `auth` (the verified credentials on a `Call`, section 7), and `blob` and `docker` for `ServiceDeps` (3.2). Services that need the container topology get it from the container host through the Lambda launcher and Runtime API options, not from `ServiceDeps`. It never imports a codec or `snapshot`.
- `api/*` (generated) imports only `protocol/smithy`, `awserr`, `registry`, `kernel`, `aws`, `ref`.
- `service/*` imports `api/*`, `kernel`, `store`, `clock`, `ids`, `blob`, `delivery`, `fidelity`, `paging` and the engines it needs. A service never imports another service; it calls it through `kernel.Invoke` with the other service's generated `Op`. Five exceptions: a service imports `journal` for `Detail` values only, which it records through `kernel.Call.Record` or `kernel.Tx.Record` (section 10); DynamoDB imports `protocol/awsjson` to encode a `Synthesized` call as a client would; S3 imports `protocol/xmlw` and `protocol/restxml` for the bodies and `x-amz-id-2` of its raw S3 Control tag operations; IAM imports `policycatalogue` for the AWS managed policies it serves; API Gateway's REST and HTTP APIs import `lambdaproxy`, the Lambda proxy plumbing they share, which imports `api/lambdaapi`, `kernel`, `httpevent`, `authz`, `policydoc`, `registry`, `aws`, `awserr`, `ref` and `ids` and never a service.
- `service/sfn/asl/...`, the Step Functions engine, imports only itself, `protocol/smithy/document` (JSON values) and `protocol/jsonx` (its persisted sums), never `kernel`, `clock`, `ids` or `store`: it is a pure function from an execution's state and an input to the next state and the effects it asks for (a timer, a Lambda invocation), and `service/sfn` runs those effects on the kernel.
- `third_party/aws-managed-policies` (the embedded data files) imports nothing in the repo; `policycatalogue` imports it and `aws`. `cmd/managedpolicies` imports `policycatalogue`, `policydoc`, `aws` and `third_party/aws-managed-policies`.
- `protocol/*` imports `protocol/smithy`, `awserr`, `ref` and the other protocol helpers it builds on; the codecs and `restbind` also import `registry` and `aws`, because a codec claims requests through the service descriptor and reads its identities. It never sees a service or a generated package.
- `outbox` imports `kernel`, `delivery`, `journal`, `store`, `clock`, the generated `api/*` packages whose `SendMessage`, `Invoke`, `Publish`, `PutEvents` and `PutObject` ops its attempts call, and `egress`, which imports only `clock` and is the one package that dials outbound HTTP (ADR 0015 amendment of 2026-10-26). `edge` imports `kernel`, `registry`, `auth`, `identity`, `basedomain` and the codec interface, plus the public `admin` package (standard library only) for the JSON error envelope it sends to LocalStack paths (4.1 rule 1); `server` is the only package that names every service, every codec and `outbox`.
- `snapshot` imports `store`, `blob`, `jsonx`, `clock`, `ids`, `ref` and `normalize`; `kernel.Stateful` exports `store.Section` values and `snapshot` archives them, so neither imports the other. `normalize` imports `ids` (minted access keys decode to their account) and `store` (scope keys).
- `parity` imports only `normalize`; its test files drive `server` in process. `coverage` reads `internal/parity/baseline.json` with its own reader (`coverage.ParseParity`) and never imports `parity`.
- `server/ui` imports nothing in the repo; `server` mounts it on the main listener. The TypeScript label table it embeds, `ui/src/labels.gen.ts`, is written by its test `TestLabelTable` from `journal.Kinds`, `ref.Vias`, `delivery.Mechanisms` and `ids.Kinds`, so a new value fails `just verify` until the table is regenerated.
- `cli` depends on `admin`, `config` and `server`, plus the read-only non-service packages its offline subcommands need: `serve` maps `config.Config` onto `server.Config`; `coverage` runs offline in process and filters, renders and adds overlay evidence and the parity baseline (`--parity`) through `coverage`; `snapshot inspect` and `diff` read local archives through `snapshot`; `doctor` and `cleanup` reach the daemon through `docker` and detect the topology through `topology`; `env` checks `--region` against the region names in the `aws` leaf. It never imports a service.

Every service package has the same files, so reading one teaches all: `service.go` (struct, `New(kernel.ServiceDeps, Options)`, lifecycle, one `bind<Family>` call per resource family), `state.go` (persisted types with `json` tags and `stateVersion`), one file per resource family, `validate.go` for typed per-operation validators bound with `kernel.WithValidator`, `errors.go` for message builders over the generated constructors (never an `awserr.Identity` literal), `*_test.go` through `kernel.Invoke` inside `kerneltest` bubbles.

Shared helpers have homes, never a utils package: `paging` holds keyset listings, and `store.Partitioned` carries the `Stateful` export, import and reset every service delegates to.

## 3. Core types

### 3.1 Scope and identity

```go
package aws

type AccountID struct{ digits string } // exactly 12 ASCII digits; ParseAccountID is the only constructor
type Region struct{ name string }      // member of the region table (real AWS names; config adds more)
type Partition struct{ name string }   // only the aws partition exists

type Scope struct {
	Partition Partition
	Account   AccountID
	Region    Region // IAM and STS cells ignore Region; S3 buckets have a home region
}

type ARN struct{ Partition, Service, Region, Account, Resource string }
func ParseARN(s string) (ARN, error)
```

```go
package identity

type Principal interface{ isPrincipal() }

type Root struct{ Account aws.AccountID }
type User struct{ Account aws.AccountID; Path, Name, ID string }          // ID is AIDA...
type AssumedRole struct {
	Account aws.AccountID
	Role    RoleRef // name, path, AROA id
	Session    string
	Source     SessionSource
	Attributes *SessionAttributes // what AssumeRole passed for the session; nil otherwise
}
type ServicePrincipal struct{ Name string } // "sns.amazonaws.com" on internal deliveries
type Anonymous struct{}                     // unsigned request; function URL with AuthType NONE

type SessionSource interface{ isSessionSource() }
type FromAssumeRole struct{}
type FromExecutionEnvironment struct{ Function aws.ARN; Env EnvID }

// Resolve maps an access key to who is calling (section 7). Order: a minted key is its
// principal; a configured static key or the dummy key is its account's root; a 12-digit
// numeric key is that account's root; anything else is the default account's root.
// Resolution says which rule applied: Minted | Static | AccountKey | Fallback.
func (s *Store) Resolve(key string) (Principal, Resolution)
```

### 3.2 The call and the handler contract

```go
package ref // leaf: identifiers only

type ServiceID string
type OperationID struct{ Service ServiceID; Name string }
type RuleID string
type EventID uint64
type Cause struct{ Parent, Trace EventID } // Parent 0 for roots; Trace is the root of the causal tree
type ProtocolID string                      // awsjson1_0 | awsjson1_1 | awsquery | ec2query | restjson1 | restxml | rpcv2cbor | raw
type ListenerKind uint8                     // Main | Container

type Via uint8 // closed: SNSDelivery | LambdaESM | EventsTarget | S3Notification | LambdaLogs | DynamoDBTTL | Timer | Snapshot | Admin | KMSForward | STSAssumeRole | LambdaCode | LambdaDestination | ViaAPIGateway | SFNLogDestination | SFNTask | CloudWatchAlarm | SchedulerTarget | SSMParameter | LambdaRole | SFNExecution

// Origin says where a call came from.
//
//sumtype:decl
type Origin interface{ isOrigin() }
type External struct{ Protocol ProtocolID; Listener ListenerKind; RemoteAddr netip.AddrPort; UserAgent string }
type Internal struct{ Via Via }
```

```go
package kernel

// Call is the context of one operation invocation, external or internal. The edge or Invoke
// builds it; handlers read it through accessors and may Touch resources. Fields are unexported.
type Call struct{ /* id, scope, region source, principal, verified auth, origin, mode, op, event, cause, links, admitted, endpoint, trace, headers, touched, holding, success headers */ }

func (c *Call) ID() ids.RequestID
func (c *Call) Scope() aws.Scope
func (c *Call) RegionSource() aws.RegionSource // where an external request asserts its region from (section 7)
func (c *Call) Principal() identity.Principal
func (c *Call) VerifiedAuth() (auth.Auth, bool) // the credentials the edge verified; false under sigv4: parse (section 7)
func (c *Call) Origin() ref.Origin
func (c *Call) Mode() PrincipalMode           // how an internal call is authorized; nil for external and timer calls
func (c *Call) Op() *registry.Operation
func (c *Call) Event() ref.EventID            // this call's journal event
func (c *Call) Cause() ref.Cause              // parent event and trace; zero parent for roots
func (c *Call) Admitted() clock.Instant       // admission instant: journal time and request time (commit time comes from Write)
func (c *Call) Endpoint() Endpoint            // scheme and host as the client addressed us, inherited by the internal calls it causes; the main listener's advertised endpoint for a timer's call, which every delivery runs under
func (c *Call) Trace() string                 // X-Amzn-Trace-Id, or inherited from the parent call
func (c *Call) Header(name string) (string, bool) // read-only view of a closed set of unmodeled request headers
func (c *Call) Touch(arns ...aws.ARN)        // feeds the journal and fault matching, and the access recorder up to step 8's pairing
func (c *Call) Record(ctx context.Context, scope aws.Scope, d journal.Detail) // journal an event beside the call's own (section 10)
func (c *Call) SetSuccessHeader(name, value string) // a response header sent only if the call succeeds (Output.Headers)

// Handler implements one AWS operation. Dispatch maps (nil, nil) and (out, err) to Internal,
// naming the operation; unit outputs are the empty struct, so nil is never legitimate.
type Handler[In, Out any] func(ctx context.Context, c *Call, in *In) (*Out, *awserr.Error)

// RawHandler is the passthrough form (DynamoDB proxy only, ADR 0014): the typed input is decoded
// and validated before the handler runs.
type RawHandler[In any] func(ctx context.Context, c *Call, in *In, w Wire) (RawResponse, *awserr.Error)

// Wire says whether a client request exists to forward.
//
//sumtype:decl
type Wire interface{ isWire() }
type FromClient struct{ Request RawRequest } // original bytes and headers
type Synthesized struct{}                    // internal caller; the service encodes the typed input itself

// RawHTTPHandler serves a raw operation (codegen/services/<svc>.json "rawOperations"): the
// function URL data plane and the SNS confirm, unsubscribe and certificate links. It runs the
// full pipeline (journal, faults, access record) and owns the HTTP body in both directions.
type RawHTTPHandler func(ctx context.Context, c *Call, r *http.Request, w http.ResponseWriter) *awserr.Error

// Op is a typed, immutable handle on an operation, one generated var per operation. Bindings
// never live on the descriptor: each Kernel holds its own Bindings table indexed by Operation.Ordinal,
// so several kernels (parallel tests, understudytest) coexist without a data race.
type Op[In, Out any] struct{ desc *registry.Operation }
func NewOp[In, Out any](d *registry.Operation) Op[In, Out]

type Binder struct{ k *Kernel; svc *registry.Service }
func Bind[In, Out any](b *Binder, op Op[In, Out], h Handler[In, Out], cov registry.BindCoverage, opts ...BindOption)
func BindRaw[In any](b *Binder, op Op[In, RawOutput], h RawHandler[In], cov registry.BindCoverage, opts ...BindOption)
func BindRawHTTP(b *Binder, op *registry.Operation, h RawHTTPHandler, cov registry.BindCoverage)
func WithValidator[In any](v func(*In) []awserr.Violation) BindOption // stateless; runs at step 7 after the generated validator, before faults
// The other bind options are WithCheck, WithResources, WithResourcesFor, WithItemCount, WithActions,
// WithoutSecondaryActions, WithConditionKeys, WithConditionKeysFor, RefuseConditionKeys and the authorization options of section 4.
// Binding the same operation twice fails New; binding an operation outside the binder's service fails New.

// Decoded is what the edge hands the kernel: the kernel is the only caller of journal.Begin,
// journal.End and access.Record, so a rejected decode and a 501 are journaled by the same code.
//
//sumtype:decl
type Decoded interface{ isDecoded() }
type Ok struct{ In any; Wire Wire }                    // Wire carries the client's request to a BindRaw handler; nil means Synthesized
type Rejected struct{ Err *awserr.Error; Partial any } // a body that does not decode, an operation the service does not model; Partial: the *In as far as the codec bound it
type Unauthenticated struct{ Err *awserr.Error }       // refused at authentication: journaled like Rejected, no IAM action recorded

// Result is what the pipeline returns to the edge or to Invoke.
//
//sumtype:decl
type Result interface{ isResult() }
type Output struct{ Out any; Status int; Headers http.Header } // Headers: the handler's SetSuccessHeader calls
type Failure struct{ Err *awserr.Error }
type StatusOKFailure struct{ Err *awserr.Error } // S3's 200-with-error answer

// Success headers: a handler that must answer a header AWS sends beside a modeled output, but which
// the output does not model (S3's x-amz-bucket-region on ListObjectsV2, x-amz-storage-class on a
// non-STANDARD PutObject), sets it with Call.SetSuccessHeader; an overlay cannot add the member
// (ADR 0002). Only Output carries the headers, and the edge writes them beside the codec's answer on
// every protocol, replacing an encoded header of the same name. A call that fails after the handler
// set them (its error, a deferred denial, an after-commit fault, a strict refusal) sends none: an
// error's headers are its own awserr.Error.Headers. Invoke's internal callers receive only the output.
//
// Refusal headers: a header AWS sends on every error of an operation, which its handler adds to its
// own errors, also goes on the refusals the kernel makes before the handler through the bind option
// kernel.WithRefusalHeaders: a Rejected decode (read from Partial), a step 7 validation error, a
// resolve-first answer, a step 8 or deferred denial. S3 ListObjectsV2 gives them x-amz-bucket-region
// when the bucket exists (ADR 0013, amendment 2026-11-13). A header the error carries is kept;
// Unauthenticated requests and fault rules are left as they are.

func (k *Kernel) Dispatch(ctx context.Context, c *Call, d Decoded) Result

// Invoke runs an internal call through the full pipeline minus wire codec and auth. It returns
// Internal (never panics) when parent is holding a cell lock.
func Invoke[In, Out any](ctx context.Context, k *Kernel, parent *Call, op Op[In, Out], t Target, in *In) (*Out, *awserr.Error)

type Target struct {
	Scope aws.Scope      // from the target resource ARN
	As    PrincipalMode  // who AWS would authorize this call as
	Via   ref.Via
	At    clock.Instant  // admission instant for deferred work (the timer's due instant); zero means the parent's Admitted
	Resume ref.Cause     // a stored cause the call continues, such as an outbox entry's source call (section 10); zero means the parent's event and trace
	Links []ref.EventID  // related events besides the parent: the other messages of an ESM batch
	OnLatency func()     // signalled once when a request-phase latency rule holds the call, before the wait (ADR 0018, amendment 2026-11-11)
	Withdrawn func() bool // asked when such a hold ends and at each Write of the call, under the gate: true answers RequestAborted and changes nothing (section 16)
}

// PrincipalMode: AsCaller is a forward-access call charged to the original principal (a service
// calling KMS for the caller, STS reading the role AssumeRole names, Lambda reading a package from
// S3), and one made while a service principal delivers keeps that delivery's source
// (Call.ForwardedDelivery); AsExecutionRole is a call made as an execution role (ESM polling and Lambda logs as a
// function's, Scheduler deliveries as a schedule's);
// AsService is a resource-policy-gated delivery (SNS, S3, EventBridge to their targets);
// AsPlatform is a service acting on its own behalf, which no policy grants (an ESM invoking its
// function, S3's notification destination check, DynamoDB's TTL sweep), so step 8 never asks
// about it and the access recorder leaves it out.
//
//sumtype:decl
type PrincipalMode interface{ isPrincipalMode() }
type AsCaller struct{}
type AsExecutionRole struct{ Role aws.ARN; ID, Session string }                  // the role's AROA id and the session name
type AsService struct{ Name string; Source aws.ARN; SourceAccount aws.AccountID } // "sns.amazonaws.com", the topic, the aws:SourceAccount it sends
type AsPlatform struct{ Name string }                 // "dynamodb.amazonaws.com"

// ServiceDeps is what wire.go hands every service constructor; service-specific settings are a
// per-service Options struct with usable zero values, filled from config by wire.go. Blob is
// always set; Docker is nil when containers are disabled.
type ServiceDeps struct{ Kernel *Kernel; Binder *Binder; Clock *clock.Clock; IDs *ids.Source; Blob *blob.Store; Identity *identity.Store; Docker *docker.Client; Log *slog.Logger }
```

Generated binder and a hand-written service:

```go
// Code generated by understudy-gen from api-models-aws@1cfdfb4 sqs-2012-11-05.json; DO NOT EDIT.
package sqsapi

var OpSendMessage = kernel.NewOp[SendMessageInput, SendMessageOutput](&descSendMessage) // descSendMessage is immutable

type Binder struct{ b *kernel.Binder }
func NewBinder(b *kernel.Binder) Binder

func (b Binder) SendMessage(h kernel.Handler[SendMessageInput, SendMessageOutput], cov registry.BindCoverage, opts ...kernel.BindOption)
// one method per model operation and per dev.understudy#internalOperation; a Raw variant per operation only when codegen/services/<svc>.json sets "rawBinding": true
```

```go
package sqs

type Service struct {
	k          *kernel.Kernel
	cells      *store.Partitioned[aws.Scope, State]
	visibility kernel.HandledKind
}

func New(d kernel.ServiceDeps, o Options) *Service {
	s := &Service{k: d.Kernel, cells: store.NewPartitioned[aws.Scope, State](d.Kernel.Gate(), newState)}
	b := sqsapi.NewBinder(d.Binder)
	b.CreateQueue(s.createQueue, registry.Full, kernel.WithValidator(validateCreateQueue))
	b.SendMessage(s.sendMessage, registry.Full)
	b.AddPermission(s.addPermission, registry.Partial("statements stored in Policy; enforced under iam.enforce=enforce"))
	// unbound operations are Unbound: 501 in the native envelope, listed in coverage
	s.visibility = d.Kernel.Timers().Handle(TimerVisibility, s.onVisibility) // the HandledKind Tx.Arm takes
	return s
}
```

Generated input types: `required` members are plain values; optional members are pointers (`new(expr)` makes them cheap); `NullableInteger` style members are pointers so absent differs from zero (`sqs.md 6.1`). Output types follow the same rule, and the overlay trait `dev.understudy#alwaysEmit` promotes the output members whose absence crashes the Terraform provider (`tf-remaining.md 11`) to plain values. A member with a modeled default is a plain value when the default is its Go zero value (`0`, `false`, `""`), and otherwise a pointer even when required, nil meaning unset; lists, maps, documents and blobs keep their own nil. The serializer writes the default for an unset member at every depth, and the decoder fills it in for an absent one (`smithy-protocol-tests.md 14.2`). `@streaming` blob members (S3 bodies) are generated as `smithy.Body` (input: a bounded reader whose trailer-bound members resolve at EOF; output: a `smithy.BodySource` with size and a range opener), never `[]byte`. The pipeline's encode step treats a zero-valued required timestamp as an `Internal` error in strict mode (tests and conformance), so a forgotten field is a failing test, not a provider crash.

`*awserr.Error` does not implement `error`; `AsError()` exists for the rare boundary that needs one. This keeps the typed-nil trap out of handler code, and the plain-`error` returns of `Export`, `Deserialize` and config never mix with it.

### 3.3 Errors

```go
package awserr

// Error is the only failure a handler returns. It is always AWS-shaped. It does not implement error.
type Error struct {
	ID       Identity
	Message  string            // empty only where AWS sends none
	Messages []ProtocolMessage // per-protocol override of Message (SQS NonExistentQueue over Query says "... for this wsdl version.")
	Fields   []Field           // extra string members in recorded wire order: S3 BucketName, Key, UploadId, ArgumentName; Lambda Type, Reason
	Headers  []Header          // Retry-After, x-amz-bucket-region
	Origin   Origin
	members  Members           // the generated value of the shape, for members beyond the message; only WithMembers sets it
}

// Members is a generated error structure; every generated error type implements it on its pointer.
type Members interface {
	smithy.Serializable
	ErrorIdentity() Identity // the generated Identity<X>()
}

// DecodableMembers also decodes, so a fault rule's members can be read into it (the generated NewErrorMembers).
type DecodableMembers interface{ Members; smithy.Deserializable }

func WithMembers(v Members, message string, origin Origin) *Error // ID is v.ErrorIdentity(); a later ID of another shape detaches v
func (e *Error) Members() Members                                  // nil when e carries no value, or ID names another shape than v's
func (e *Error) WireMembers() (smithy.Serializable, bool)           // the value without its message member, as codecs write it

// Identity is everything a codec needs to render an error on any protocol.
// For modeled and overlay-added shapes it is a generated constant. Composite literals outside
// internal/api and internal/awserr are forbidden by lint (forbidigo on awserr.Identity{).
type Identity struct {
	Shape           smithy.ShapeID // com.amazonaws.sqs#QueueDoesNotExist, or a synthetic id for generic errors
	JSONType        string         // __type exactly as AWS sends it: overlay namespace (awsJson1_0), bare name (1.1)
	QueryCode       string         // awsQueryError.code, else shape name
	Status          int            // httpError, else 400 client / 500 server (statusOverride from overlays)
	QueryModeStatus int            // awsQueryError.httpResponseCode when x-amzn-query-mode: true (CloudWatch 404)
	QueryErrorWhen  QueryErrorWhen // QueryErrorAlways | QueryErrorInQueryMode (overlay queryErrorHeader): when JSON/CBOR send x-amzn-query-error
	Fault           Fault          // Sender | Receiver
	MessageKey      MessageKey     // MessageLower | MessageUpper | NoMessage, from the shape
	Retryable       bool           // retryable trait or the throttling catalogue
}

// Origin says why an error exists, which decides how it renders.
//
//sumtype:decl
type Origin interface{ isOrigin() }
type Modeled struct{}
type Generic struct{}                          // SerializationException, UnknownOperationException, auth family
type Validation struct{ Violations []Violation }
type Unimplemented struct{ Op ref.OperationID }
type Injected struct{ Rule ref.RuleID }
type Denial struct{}                           // an authorization refusal (pipeline step 8, kernel.Authorize)
type Internal struct{ Cause error }            // a bug: 500 InternalFailure; Cause is journaled and logged, never sent

type Violation struct {
	Path       Path       // lowerCamel segments; indexed (targets.1.member.id) or rolled up (Lambda), per overlay style
	Value      Rendered   // Java toString rendering; blobs omitted
	Constraint Constraint // Required | LengthMin | LengthMax | RangeMin | RangeMax | Pattern{Echo} | Enum{Values} | Encoding (invalid UTF-8) | Composite
}

type Style uint8 // Coral (AWS text) | SmithyFramework (fieldList envelope; synthetic test services only)

func Internalf(cause error) *Error
func (e *Error) AsError() error
```

```go
package kernel // the helpers that need descriptors live here, not in awserr

func NotImplemented(op *registry.Operation) *awserr.Error
func Validate[In any](vs []awserr.Violation) *awserr.Error // picks code and style from the overlay per (operation, member path, constraint kind), then operation, then service; reports the first violation in member order when a set spans two codes
```

`registry.Operation` has no validation-policy field, and generated packages may import only the vocabulary packages (section 2). The policy runtime is therefore written once in `internal/codegen/validationpolicy` and copied into each `validate_gen.go`. Every generated input type has the method `ValidationError([]awserr.Violation) *awserr.Error`, and `kernel.Validate[In]` reaches the policy by type-asserting `*In` on that method; an input type without it is an `Internal` error.

Generated constructors read like the SDK's: `sqsapi.ErrQueueDoesNotExist(msg)`, `s3api.ErrNoSuchBucketPolicy(bucket)`. No string codes in handler code.

A shape with members besides its message also gets `Err<X>Members`, which takes the generated value and sets its message member, if it models one, from the message argument (a shape whose identity is `NoMessage` takes no message): `dynamodbapi.ErrTransactionCanceledExceptionMembers(msg, dynamodbapi.TransactionCanceledException{CancellationReasons: reasons})`. The message-only `Err<X>` exists for every shape, but `dynamodbapi.ErrTransactionCanceledException`, a shape AWS always sends with its reasons (`smithy-protocol-tests.md 12.2, 14.14`), is forbidden outside tests by lint (forbidigo).

Each codec writes the value's members into its error body through the serializer it uses for outputs, sends `@httpHeader` members as headers on restJson1 and restXml, and writes `Fields` after the members. It never writes the value's message member, so the message has one source: `MessageFor` under `ID.MessageKey`. A value that does not serialize is answered as `InternalFailure` (`smithy-protocol-tests.md 14.7`). Real-service handlers set their string members through `Fields`, in recorded wire order. Each generated package's `NewErrorMembers`, reached as `registry.Service.NewErrorMembers`, returns an empty value of an error shape it generates a deserializer for, which is how a fault rule's `members` are checked (section 11).

Rules the codecs share, taken from `error-matrix.md 7` (D1 to D10, H1 to H10):

- Status comes from `httpError`; SQS `PurgeQueueInProgress` is 403 because the SQS model sets `httpError` equal to `awsQueryError.httpResponseCode` (`sqs.md` finding 4). CloudWatch's 404 under `x-amzn-query-mode: true` is `QueryModeStatus`.
- Message member spelling is the shape's own (`Message` for Secrets Manager, `message` for KMS); Go v2 drops a differently cased message on modeled errors.
- Unmodeled codes services really send are overlay shapes, so they are generated, typed and listed in coverage: the 20 S3 codes and their context members (`wire-rest.md 2.4`), SQS `InvalidParameterValue` and `MissingParameter` (`__type` `InvalidParameterValueException` and `MissingRequiredParameterException`), CloudWatch `ValidationError`, Lambda `RequestEntityTooLargeException`, every service's generic vocabulary (`overlays/common.json`). The vocabulary is per protocol family: `common.json` declares one service shape per family (`dev.understudy.defaults#JSONFamily`, `#QueryFamily`) whose standard Smithy `errors` list is that family's generic errors, so no new trait is needed; each generated package emits them as `GenericErrors(f)`. `awserr.Catalogue` stays the runtime copy for the edge and the kernel, which act before a service is known, and a test in `internal/api` keeps the two in step for every service.
- The constraint-violation code comes from `dev.understudy#validationError`, which applies at service, operation or member level with an optional constraint-kind filter: `ValidationException`, `ValidationError`, `InvalidParameterException`, `InvalidParameterValueException`, or a hand-text style (SQS `Value X for parameter P is invalid. Reason: ...`, SNS `Invalid parameter: P Reason: ...`) with per-member reason templates. The same trait carries `enumPolicy: closed | open | handler`; `handler` defers a member's checks to the service so step 7 cannot pre-empt a business error (SQS `InvalidAttributeName`, Lambda's creatable runtime subset). Each recorded row in `error-matrix.md`, `lambda-api.md 2.1`, `lambda-events.md 1.3`, `sqs.md 2.4` and `sns.md 1` is a golden test.
- Check order follows the Coral front end: unknown operation, auth, deserialization, constraint validation (generated, then the typed per-operation validator), faults, business rules.

### 3.4 Registry and coverage

```go
package registry // immutable descriptors; nothing here changes after generation

type Service struct {
	ID               ref.ServiceID
	Shape            smithy.ShapeID
	SigningName      string          // "monitoring" for CloudWatch
	IAMPrefix        string          // "cloudwatch" for CloudWatch (smithy-models.md 3.1)
	ARNNamespace     string
	Protocols        []ref.ProtocolID // model protocols plus extras from codegen/services (SQS awsQuery)
	JSONTargetPrefix string           // AmazonSQS, TrentService, GraniteServiceVersion20100801
	QueryVersion     string
	XMLNamespace     string
	QueryCompatible  bool
	ResponseCRC32    bool                // overlay responseCrc32
	XMLDeclaration   bool                // overlay xmlDeclaration
	RefuseDuplicateMembers bool          // overlay refuseDuplicateMembers
	QueryErrorEnvelope QueryErrorEnvelope // overlay queryErrorEnvelope
	UnknownOperationAnswer UnknownOperationAnswer // overlay unknownOperationAnswer; zero is unknownOperationError's identity in the protocol's envelope
	MalformedRequestError awserr.Identity // overlay malformedRequestError; zero means the codec's protocol default
	RequestTooLargeError awserr.Identity // overlay requestTooLargeError; zero means the generic RequestEntityTooLargeException with understudy's text
	Denial           Denial          // overlay denialError: the identity an authorization refusal answers with and its evidence label; zero is a 500 naming the missing trait
	NewErrorMembers  func(smithy.ShapeID) (awserr.DecodableMembers, bool) // an empty value of an error shape, for fault rules (section 11)
	GenericErrors    func(awserr.Family) []awserr.Identity                // the generic vocabulary per protocol family (3.3)
	Operations       []*Operation    // every operation, sorted; Ordinal is the index
	Routes           *RouteTable     // REST services: generated routes plus codegen/services route overrides, ordered by Smithy specificity
}

type OperationKind uint8 // Modeled | Internal (dev.understudy#internalOperation: typed, never claimed by the edge) | Raw (rawOperations: RawHTTPHandler, claimed by a prefix or host rule)

type Operation struct {
	Service         *Service
	ID              ref.OperationID
	Ordinal         int
	Kind            OperationKind
	Shape           smithy.ShapeID
	Input, Output   *smithy.Schema
	Errors          []awserr.Identity // modeled plus overlay errors, for fault-rule validation
	IAM             []IAMAction       // primary (same-name or mapped) first, from the Service Reference table
	HTTP            *HTTPBinding      // REST services only
	SuccessCode     int               // dev.understudy#successCode, else the model's http code, else 200
	MaxRequestBytes int64             // overlay cap; 0 means none, and the edge and codec apply the protocol default
	Readonly, Idempotent bool
}

// BindCoverage is what a bind site states. Status is what the kernel reports: Bound{Coverage} | Unbound.
//
//sumtype:decl
type BindCoverage interface{ isBindCoverage() }
type Full struct{}
type StoredOnly struct{ Note string } // accepted, stored, echoed; no runtime effect
type Partial struct{ Note string }    // implemented with named gaps

type Registry struct{ /* services by id, operations by (service, ordinal), JSON target and Query (Action, Version) tables */ }
func New(services ...*Service) (*Registry, error) // fails on duplicate ids or ordinals
```

Bindings are per kernel (`kernel.Bindings`, indexed by `Operation.Ordinal`); `kernel.New` fails when the same operation is bound twice. Runtime coverage (`Bound{Full}`, `Bound{StoredOnly}`, `Bound{Partial}`, `Unbound`) is read from the kernel, never from the descriptor. A `-race` test builds two kernels concurrently with different handlers for the same operation.

Wiring is explicit in `internal/server/wire.go`: one table row per service (its descriptor and a constructor that builds it with `kernel.ServiceDeps` and its `Options`) from which wire registers the descriptors, constructs each service, collects every service's `Switches()` and `Stateful` view, and finds the resource-policy providers by interface. No `init()` registration. A service is wired even while its `New` binds nothing, so binding its operations never edits the wiring file.

```go
package evidence // leaf

type Label string // aws-recorded | third-party-recorded | aws-doc | sdk-source | inferred; the one vocabulary for overlays, switches, skip-list entries and parity fixtures
```

```go
package fidelity

// Switch is a named behavior choice point, labelled by what backs its value, recorded or not
// (ADR 0003, amendment 2026-11-13); the coverage report lists every switch. Configuration sets five (s3.crossRegion, lambda.stateTransitions,
// lambda.architecture, sqs.queueDeletedRecently, iam.assumeRole); the rest are fixed.
type Switch[T comparable] struct {
	Name    string         // "logs.filter.term-boundary"
	Value   T
	Label   evidence.Label
	Ref     string         // "docs/research/logs-filter-patterns.md#5"
	Record  string         // backlog item that settles it, e.g. "R10/C1"
	Ops     []string       // the operations it governs: "sqs.DeleteMessage"
	Settles Settles        // SettledBy{Step: sqs/R01#03-recv-after-6s} or NoScenario{Reason}
}

type Entry struct{ Name, Value, Ref, Record string; Label evidence.Label; Ops []string; Settles Settles } // type-erased view for coverage
func (s Switch[T]) Entry() Entry
// Every service exposes Switches() []fidelity.Entry; wire.go collects them.
```

`understudy coverage` reports three separate numbers, never summed:

- Protocol compliance: Smithy cases passed, skipped with reason and failed per protocol, from the checked-in baseline.
- Operations: Full, StoredOnly, Partial and Unbound per service against the model; internal and raw operations are listed separately.
- Evidence: overlay entries and fidelity switches by label, and per operation the weakest label among the overlay items, switches and replayed steps that claim it. The parity baseline turns a claim its recording settles into `aws-recorded (<fixture>)` and one it contradicts into `contradicted (<fixture>)` (section 19).

### 3.5 State store

```go
package store // no effects, no kernel, no clock; imports only aws, for the shared key codecs

// Gate is shared by every cell in a kernel. Writes take the read side for the microseconds
// they hold a cell; snapshot cut, reset and load take the write side and see a consistent cut.
type Gate struct{ mu sync.RWMutex }

type Cell[S any] struct{ gate *Gate; mu sync.Mutex; s S; rev uint64 } // rev counts mutating Updates (Rev)

// Update runs fn under the gate's read side and the cell mutex. It is the primitive kernel.Write
// builds on; handlers never call it directly (lint: Update is allowed only in kernel and tests).
func Update[S, R any](c *Cell[S], fn func(s *S) (r R, mutated bool)) R
func Read[S, R any](c *Cell[S], fn func(s *S) R) R
// Rule: R never aliases S. Return values or explicit clones; persisted records are immutable
// values replaced on change, never mutated in place. Service tests read results while writes run under -race.
// What a record only derives from its values and does not persist, an index or a bound, may be filled in or
// updated in place inside kernel.Write, when a copy of the record can tell that it no longer describes it
// (sqs.Messages).

// Partitioned lazily creates one cell per key on For; Lookup never creates. Keys: aws.Scope for most
// services, aws.AccountID for IAM and STS, a bucket name for S3 buckets, a single key for indexes.
type Partitioned[K comparable, S any] struct{ /* gate, mu, codec, cells map[K]*Cell[S], init func(K) S */ }
func NewPartitioned[K comparable, S any](g *Gate, codec Codec, init func(K) S) *Partitioned[K, S] // Codec{Marshal, Unmarshal} for sections
func (p *Partitioned[K, S]) For(k K) *Cell[S]
func (p *Partitioned[K, S]) Lookup(k K) (*Cell[S], bool)
func (p *Partitioned[K, S]) Keys(kc KeyCodec[K]) []K // sorted by encoded key, for snapshots and resource listing
func (p *Partitioned[K, S]) Delete(k K)              // retires the cell: Cell.Retired() reports true from then on. Call it inside the kernel.Write fn of the cell being deleted, after Retired() returned false, so the delete is atomic against cuts, load and reset
func (c *Cell[S]) Retired() bool                      // kernel.Write checks it inside fn and re-resolves with For, so a long poll holding a cell survives reset and load
func (p *Partitioned[K, S]) Export(kc KeyCodec[K], version int) ([]Section, error) // one Section per non-zero cell; the per-service Export loop lives here
func (p *Partitioned[K, S]) Import(kc KeyCodec[K], version int, ss []Section) error // refuses a mismatched version
func (p *Partitioned[K, S]) Each(fn func(k K, s *S)) // visits every cell without the gate: how a service's Import reads what it loaded, where Read would wait for the load that holds the gate
func (p *Partitioned[K, S]) Reset(keep func(K) bool)

type Section struct{ Path string; Version int; Data []byte; Blobs []string } // Path "000000000000/us-east-1.json", relative to the service; snapshot adds and strips "services/sqs/". Blobs are sha256 hex refs the section pins

// KeyCodec maps a partition key to its section path. An empty encoding means the key has none
// (a zero or non-aws scope), and Export refuses it. ScopeKeys() ("<account>/<region>"),
// AccountKeys() (12 digits) and StringKeys() are the shared codecs.
type KeyCodec[K any] struct{ Encode func(K) string; Decode func(string) (K, error) }

type WaitKey string
type Waiters struct{ /* channel-based, ctx-aware; a registration ends when ctx does */ }
func (w *Waiters) Wait(ctx context.Context, k WaitKey) <-chan struct{}
func (w *Waiters) Wake(k WaitKey)
// Subscribe has every Wake of k call woke, on the waking goroutine and before that Wake
// returns, until ctx ends. kernel.Subscribe builds the counted subscription on it (section 16).
func (w *Waiters) Subscribe(ctx context.Context, k WaitKey, woke func())
```

```go
package kernel

// Write is the only write entry point for handlers and timer callbacks. It marks the Call as
// holding (Invoke and a nested Write return Internal while holding), reads now under the lock
// (the commit instant for state deadlines and server-assigned timestamps), applies Arm and
// Disarm to the scheduler inside the critical section in commit order, and runs Wake and
// Deliver after unlock, stamped with the Call's Cause and counted by the work tracker. It takes
// the Partitioned and the key rather than a resolved cell, so a cell that reset or snapshot load
// retired is resolved again with For.
func Write[K comparable, S, R any](c *Call, p *store.Partitioned[K, S], key K, fn func(s *S, now clock.Instant, tx *Tx) (R, *awserr.Error)) (R, *awserr.Error)

type Tx struct{ /* effects */ }
func (tx *Tx) Wake(k store.WaitKey)
func (tx *Tx) Arm(kind HandledKind, id string, at clock.Instant) // replaces the timer of the same kind and id; HandledKind comes from Timers().Handle, so an unregistered kind cannot be armed
func (tx *Tx) Disarm(kind HandledKind, id string)
func (tx *Tx) Deliver(r delivery.Request)              // inserted into the outbox cell before the call returns
func (tx *Tx) Record(scope aws.Scope, d journal.Detail) // journaled when the write commits (section 10)
func (tx *Tx) Resume(cause ref.Cause)                  // stamp this write's records and deliveries with a stored cause, as Target.Resume does a call
func (tx *Tx) Unchanged()                              // fn left the state as it was: the cell's revision does not advance
```

The convention, enforced by per-service tests, is validate first, mutate last: if `fn` returns an error the state is unchanged. Timer callbacks and `Rearm` re-read state and do nothing when their condition no longer holds (a visibility timer for a deleted message is a no-op). Writes that start in a timer get a synthetic `Call` with `Origin Internal{Via: Timer}`, so there is one write path.

## 4. Request lifecycle

```
External request
  edge:  1 admit      body cap (op's MaxRequestBytes or protocol default; a counting reader for streaming members), request id, Admitted = clock.Now()
         2 auth       auth.Parse -> SigV4Header | SigV4Query | SigV2Header | SigV2Query | Anonymous; verify in step 4a when configured (after the claim, before decode)
         3 identity   principal from the access key; Scope = account from key, region from RegionSource (7)
         4 claim      Route{service, protocol, operation | unknown}  (order in 4.1)
        4a verify     only with sigv4: verify: every parsed credential form, in the claimed service's dialect; a failure is dispatched as Unauthenticated (section 7)
         5 decode     codec + generated Deserialize -> Decoded = Ok{*In} | Rejected{Generic error} | Unauthenticated{error}; streaming members bind the head only
  kernel.Dispatch(ctx, call, decoded)                 <-- kernel.Invoke enters here for internal calls
         6 journal.Begin(APICall with redacted input); an unknown operation, an Unbound operation (501) or a Rejected decode ends here, journaled and access-recorded by the same code
         7 validate   generated Validate, then the bound typed validator -> Violations -> kernel.Validate[In](v)
        7a resolve-first  only with Options.Authorizer, never for BindRawHTTP or AsPlatform calls: a ResolveFirst binding's check answers a resource that does not exist (an SQS queue, an S3 bucket or key) with its not-found error, unauthorized
         8 authorize      only with Options.Authorizer, never for BindRawHTTP, AsPlatform or NeverAuthorized calls, and deferred into the handler for AuthorizedAfterResolve ones: one question, the primary action (unless AuthorizedInHandler) plus the declared actions the generated list holds (never the whole list; an internal operation: its declared actions), each paired with the resources of its service its WithResourcesFor options resolved, else with the touched ones, or with AnyResource when it is the operation's service's and it has none; Denied ends the call with the service's denial identity, journaled and access-recorded as Failed, not as a fault
           fault.Before   first matching Request-phase rule may short-circuit (Error, Throttle, Latency)
         9 handler    (pulls a streaming body only after its own pre-checks, so 100-continue and early rejects work; a resource it resolves itself, such as an IAM role by name, it touches and asks the Authorizer about through kernel.Authorize, before kernel.Write and holding no lock)
        10 fault.After    AfterCommit, StatusOKError (S3 200-with-error)
        11 access.Record(principal mode, primary action + actions the binding declared used (WithActions, Declare), or the whole generated list when it declared none, each paired as step 8 pairs it, then each pair the handler asked through kernel.Authorize)   (never for injected faults or AsPlatform calls; a call with no pair records nothing)
        12 journal.End(outcome, latency)
  edge: 13 encode     generated Serialize + codec, or the protocol's error writer; Date header is wall time; streaming outputs stream from blob
```

Internal calls skip 1 to 5: `Invoke` builds a `Call` with `Origin Internal{Via}`, the target scope, the principal the `PrincipalMode` resolves to, `Cause{Parent: parent.Event, Trace: parent.Cause.Trace}`, `Admitted = Target.At` when set (deferred work is stamped with the instant that triggered it, never `Now()`), and runs 6 to 12. Validation runs for internal calls too; it is cheap and catches a delivery that builds an input AWS would reject. `Deliver` effects are inserted into the outbox before step 12 returns; `Wake` effects run after unlock; the work tracker counts both.

IAM enforcement is opt-in. Under `iam.enforce` `advise` and `enforce`, `wire.go` sets `kernel.Options.Authorizer` to the `internal/enforce` Authorizer; under `off` it sets none and step 8 asks nothing. For each `(action, resource)` pair the Authorizer reads the principal's identity-based policies (`authz.IdentitySource`) and the resource's stored policy (`authz.StoredPolicyReader`), decides with `authz.Decide` and journals the advisories. A denial answers the service's `registry.Service.Denial` identity. The access recorder gets the same pairs whatever the mode, and `POST /iam/evaluate` (17) answers from the same Authorizer.

Step 8's pairing (`internal/kernel/authorize.go`) follows the access recorder's (17), and its exceptions are declared at the bind site:

- `AnyResource` stands for `"*"`. It is right for an action whose call names no resource, such as `sqs:ListQueues`. It is wrong for an operation whose handler resolves its resource itself: a policy granting the action only on that resource would be denied at step 8, though AWS evaluates the call against the resource (iam-evaluation.md 2.1). Four bind-site options cover it. With `kernel.AuthorizedInHandler()`, step 8 leaves the primary action to the handler's `kernel.Authorize`, which makes it the call's only question about that action; IAM `GetRole` is bound so. With `kernel.AuthorizedAfterResolve()`, step 8 asks nothing. The kernel asks once, about the binding's pairs over the resources the call has touched by then, at the handler's first `kernel.Write` or `kernel.Invoke`, at its call of `kernel.AuthorizeResolved` (for work that is neither), or at its successful return. A denial is what that `Write`, `Invoke` or `AuthorizeResolved` returns, before it takes a lock or does the work. `kernel.AuthorizedAfterResolveForDeliveries()` asks a delivery (an `AsService` call) after its resource is found, in the same way, and every other call deny-first at step 8; SQS `SendMessage` and SNS `Publish` are bound so, under the `<service>.enforce.missing-resource.delivery` switches at `resolve-first` (iam-enforcement-surfaces.md 8.2); Lambda `Invoke` is not, since a delivery to a deleted function is a denial (`lambda.enforce.missing-resource.delivery` `deny-first`, IAM-ENF-22, 8.4). A handler error before any of those is answered as it is, so a missing resource answers its not-found error first (`kms.enforce.missing-resource.by-name` at `resolve-first`, stated in each such coverage note). KMS operations addressed by alias are bound so. IAM's by-name operations and every Secrets Manager `SecretId` operation resolve their resource at step 7 and are asked at step 8, a missing one on the ARN the request implies, and `kernel.WithDenialResource` names it in a denial as the request gave it (`role <name>`, the `SecretId`), as AWS denies first there (the `<service>.enforce.missing-resource.by-name` switches at `deny-first`, IAM-ENF-14); IAM `GetRole`'s `kernel.Authorize` carries the same text. An operation whose ARN follows from the input alone declares it at step 7 with `kernel.WithResources` and is asked at step 8: STS `AssumeRole` on the role, EventBridge `PutEvents` on its buses, and Lambda's function, alias, mapping and tag operations on the function, alias or mapping they address, so a missing one is denied to a direct caller before `ResourceNotFoundException`, as AWS does, and a delivery to Lambda `Invoke` likewise. Where the ARN follows from the input but AWS answers a missing resource first, the binding adds `kernel.ResolveFirst(check)`: the check runs after step 7 and before step 8, and only the resource's absence ends the call there, so every other handler error is still authorized first. SQS operations on a queue and S3 operations on a bucket or key are bound so (`sqs.enforce.missing-resource`, `s3.enforce.missing-resource`, IAM-ENF-14); S3's check asks `s3:ListBucket` about a read of a missing key through `kernel.Authorize`.
- Condition keys AWS sends with an operation's request (`sts:RoleSessionName`, `sts:TransitiveTagKeys`, `iam:PassedToService` and the like) are declared with `kernel.WithConditionKeys`, a function of the valid input. Keys AWS sends with one action of the operation only, such as S3's SSE keys on `s3:PutObject` but not on a `CopyObject`'s source read, are declared with `kernel.WithConditionKeysFor`: step 8 passes them as `AuthzQuery.ActionKeys`, and only that action's pairs carry them (`AuthzQuery.KeysFor`). The Authorizer adds them to the request context it builds (`authz.BuildContext`) beside the global keys. A key no binding supplies and understudy cannot compute is Unsupplied: it evaluates as absent and journals a `condition-key-unsupplied` advisory (iam-evaluation.md 6.14). A binding names with `kernel.RefuseConditionKeys` the unsupplied keys whose absence could let through a call AWS denies (a Deny on a positive condition never applies): step 8 passes them as `AuthzQuery.Refused`, and under `enforce` a statement matching a pair that tests one ends the call with the `kernel.Unsupported` verdict, 501 `NotImplemented` naming the key, after the same advisory. Only a key the call leaves unsupplied is refused, so one binding can refuse a key for some inputs and supply it for others. A key whose value does not depend on the input, such as SES's `ses:ApiVersion`, is declared with `kernel.WithFixedConditionKeys`, which fits a binding of any input type. SES supplies `ses:ApiVersion` on every binding and `ses:FromAddress` and `ses:Recipients` on its Simple and templated sends, and refuses the address keys it does not supply (iam-enforcement-surfaces.md 12.5). An `iam:PassRole` pair keeps the `iam:PassedToService` value its call sent, in the access record too, so `/iam/policy` grants that pass on `StringEquals iam:PassedToService` rather than for any service (`docs/guide/policy.md`). An operation whose input names the role it passes declares the pass with `kernel.WithPassedRoles(service, roles)`: step 8 asks `iam:PassRole` on those roles alone, with that service as `iam:PassedToService` on those pairs and not on the call's own action, as `kernel.WithConditionKeysFor` supplies a key, and asks nothing when the input passes none; EventBridge `PutRule` and `PutTargets`, the SNS calls that take a delivery status role or a `SubscriptionRoleArn`, and S3 `PutBucketReplication` are bound so (iam-enforcement-surfaces.md 10.4).
- A handler that must ask about a principal the request names rather than its caller, such as Step Functions asking whether `states.amazonaws.com` may assume a machine's execution role, calls `kernel.AuthorizeAs` with that principal's `PrincipalMode`. The question goes to the same Authorizer within the call, so a denial is the call's service's denial identity; nothing is touched or access-recorded, since the caller does not use those pairs. Work with no modeled call of its own, such as an outbox attempt, asks before an internal call with `kernel.AuthorizeBefore`, naming the operation and `Target` the call would have: a Scheduler invocation asks whether `scheduler.amazonaws.com` may still assume the execution role and whether the role session may `kms:Decrypt` with the schedule's key, and a denial is a permanent failure of the attempt, dead-lettered, with the target never called (scheduler.md 9, 14.11). A pair a handler asks about through `kernel.Authorize` keeps the `iam:PassedToService` it was asked with in the access record, as a step-8 pair keeps its binding's.
- `sts:GetCallerIdentity` is `kernel.NeverAuthorized()`: AWS evaluates no policy for it, not even an explicit Deny (iam-enforcement-surfaces.md 5.1, 12.10).
- A raw HTTP binding is not authorized at all unless its handler asks. Function URLs with `AuthType` `NONE` check the resource policy with `authz.CheckResource` under every mode, and an `AWS_IAM` URL checks only the signature. Lambda's code links and SNS's subscription links and signing certificate are unsigned links, which AWS serves without IAM too. S3 Control `TagResource`, `UntagResource` and `ListTagsForResource` ask `kernel.Authorize` about their action on the bucket before they look it up.
- An action paired with only the resources it applies to is named in a `kernel.WithResourcesFor` option, which resolves those resources from the valid input and touches them: `CopyObject` and `UploadPartCopy` pair `s3:GetObject` with the source object and their write actions with the destination, and KMS `ReEncrypt`, SQS `StartMessageMoveTask` and IAM `AddRoleToInstanceProfile` pair each action with its own key, queue or role (iam-enforcement-surfaces.md 12.6). A DynamoDB `Query` that names a secondary index pairs its action with the index, `table/<table>/index/<index>`, and a `Scan` or `DescribeContributorInsights` that names one with the table and the index, while their `WithResources` still touches the table, which resource-scoped fault rules match (iam-enforcement-surfaces.md 10.5). A named action that resolved none is paired with `AnyResource` when it is of the operation's service, and not asked about otherwise. Every other action is still paired with every touched resource of its service, and the access record pairs exactly as step 8 does.

A panic in steps 7 to 10 (validators, checks, resource resolvers, the Authorizer, the handler and the after-commit work) is recovered by one deferred recover over those steps and becomes `Internal` (500 `InternalFailure`) with the stack in the journal and the log, never in the response. Every goroutine the kernel starts (`Kernel.Go`: delivery attempts, pollers, stream writers, timer dispatch) has the same recovery.

### 4.1 Front-door claiming

Order, first match wins (`wire-json-query.md` Implications 1, `wire-rest.md 5`). AWS dispatch uses `r.RequestURI` and `EscapedPath()`, never `http.ServeMux`, which redirects `.`, `..` and `//` paths and loses `%2F` (`go-toolchain.md 5`).

1. Path prefix `/_understudy/` on the main listener: admin API, the service links `/_understudy/<service>/<Op>` (each the raw operation `<Op>` of its service, one row per service in `internal/edge/claim.go` `serviceLinks`: SNS `SigningCertURL` and unsubscribe or confirm links under `sns/`, the SES verification link `ses/VerificationLink`), function URL path fallback `/_understudy/lambda-url/<url-id>/...`, execute-api path fallback `/_understudy/execute-api/<api-id>/...` (the front that owns the API id, as rule 2 resolves it, else rule 2's execute-api answer, whatever the credentials). Every answer on the two path fallbacks and on the SES link carries exactly one `Content-Security-Policy: sandbox`, replacing any the function or the edge set, since their pages share the admin API's origin and the SES link echoes an identity a client wrote; the host forms carry none (ADR 0020). Bucket names cannot start with `_`, so this never shadows S3. The container listener serves only `GET /_understudy/v1/health` and `GET /_understudy/v1/clock` from this prefix. Paths whose first segment is `_localstack` (a migrated `/_localstack/health` check) are claimed here too, before S3: they get a 404 in the admin API's JSON error envelope that names `GET /_understudy/v1/health`, and are journaled as `Unclaimed`. A bare `/health` is not claimed, since `health` is a valid bucket name.
2. Host `<url-id>.lambda-url.<region>.<base>`: function URL data plane. Host `<api-id>.execute-api.<region>.<base>` or `<api-id>.execute-api.<base>`: API Gateway's execute-api data plane, on every listener, whatever the credentials, so it is never an S3 virtual-hosted bucket, as AWS serves execute-api hosts apart from S3 (ADR 0013 amendment, 2026-10-26); a bucket of that name is still reachable path style. It goes to the raw operation of the front that owns the API id (the host's first label, or the path fallback's first segment, lowercased): `apigatewayv2.InvokeApi` for an HTTP API, `apigateway.InvokeRestApi` for a REST API, which reads the API id and region from the request. An id no front holds goes to the first registered front, `apigatewayv2.InvokeApi`, whose answer is its unknown-API 403; an id both hold is an understudy bug, answered 500 naming both services and journaled as `Unclaimed` (ADR 0019 amendment, 2026-10-31). With neither front registered, it answers 501 with API Gateway's `{"message": ...}` body (`apigateway-http.md 4.5`) naming the missing feature and the issues link, journaled as `Unclaimed`. The browser defences refuse neither.
3. Host `<account>.<base>` with path `/v20180820/`: S3 Control tagging (`tf-storage.md` 1).
4. Parse auth. The credential-scope service is the router key from here on.
5. `Smithy-Protocol: rpc-v2-cbor` and a `/service/<Name>/operation/<Op>` path: rpcv2cbor. Reject if `X-Amz-Target` is also present.
6. `X-Amz-Target`: awsjson; service from the target prefix table, cross-checked against the signing name. Services sharing a signing name differ by prefix (DynamoDB and DynamoDB Streams, ADR 0019). An operation whose credential is scoped to a name AWS refuses for its service (DynamoDB Streams scoped to its endpoint prefix `streams.dynamodb` rather than `dynamodb`, `dynamodb-streams.md` 3.2) is answered here with AWS's 400 `InvalidSignatureException` "Credential should be scoped to correct service: 'dynamodb'. " under either sigv4 mode, a credential-scope check like the region check, and never reaches the service.
7. Form media type (parameters ignored) or a GET with `Action`: awsquery or ec2query, whichever has a service of that `Version` (ADR 0021); service from `(Action, Version)`, confirmed by the signing name; services sharing a signing name differ by Version (ADR 0019). SQS legacy Query is also accepted on `/<account>/<queue>`, taking the queue from the path. A request without `Version` is SQS's when signed for `sqs` or on a queue path (`testdata/parity/sqs/R11/x-query-sendmessage-no-version.json`), and declined otherwise.
8. REST: signing name `lambda` is the Lambda route table; `s3`, a presigned query credential or SigV2 is S3; unsigned: a Host matching a configured S3 base domain with a DNS-valid bucket label is S3 virtual-hosted; a `^/\d{4}-\d{2}-\d{2}/` path that matches a Lambda route is Lambda only when no bucket of that name exists (`wire.go` injects `BucketExists(name) bool`, the one routing input that reads state); anything else that is unsigned, SigV2 or scoped to `s3` is S3 path-style. A request a REST service's route table does not match is that service's unknown operation, unless the service answers it itself through `edge.Options.UnmatchedRoute`, which `wire.go` fills from the service's package: S3 answers a method no object route takes with 405 `MethodNotAllowed` (`s3/R12/14-post-without-upload-id.json`), and a `multipart/form-data` POST to a bucket, the browser upload POST Object, with 501 `NotImplemented`. A request signed for any other name that rules 5 to 7 did not claim goes to the route tables of the REST services registered under that name, tried in registration order (ADR 0019): the first match wins, a request none matches is the first one's unknown operation, and a candidate whose codec is not registered is skipped (with every one skipped, rule 9). With no REST service under the name, its first registered service answers with its `unknownOperationError` or `malformedRequestError` identity (SQS GET without `Action`: 404 `UnknownOperationException` XML; DynamoDB without `X-Amz-Target`: 400; wrong Content-Type: 404 `<UnknownOperationException/>`; `sqs.md 2.3`, `error-matrix.md` finding 6 and H7), never by S3. The exception is a JSON service AWS also serves over the legacy Query protocol (`edge.Options.LegacyQuery`, only SSM, `ssm-parameters.md 2.3`): a POST signed for it with no `X-Amz-Target` and either an `Action` query parameter or a form body answers 501 `NotImplemented` in the service's JSON envelope, naming the legacy Query protocol, the action (when it is in the query string; the edge does not read a form body) and the `X-Amz-Target` that reaches it, and is journaled as `Unclaimed`; it is never the service's unknown operation.
9. Nothing claimed: AWS-shaped 400 and a journal `Unclaimed` event listing why each rule declined. `Unclaimed` is the one journal event the edge writes itself.

A request rule 8 claims as S3 path-style is also checked for a Host that looks virtual-hosted under a name that is not a base domain: `<label>.<parent>`, where the label could name a bucket and the parent has itself been a Host on that listener (`edge.SeenHosts`: in memory, bounded, emptied by a reset and a snapshot load). It is routed no differently. The edge warns once per Host and hands the call a `host-not-base-domain` advisory to record, and when no path-style operation matches, the error's message names the addressing style (ADR 0013, amendment 2026-12-29).

Media types match by essence (ignore `; charset=`); header names case-insensitively. Every response carries exactly one `Date` header (wall), `x-amzn-RequestId` or the protocol's equivalent, and S3's `x-amz-request-id` and `x-amz-id-2` (`s3.md` finding 7). The edge is codec-agnostic: codecs register per `ref.ProtocolID` in `wire.go`, and the REST matcher works over `registry.RouteTable` (Smithy specificity: literal beats label beats greedy; path beats query literals; more segments beat fewer; S3 rows add subresource-key presence and required headers).

## 5. Code generation

### 5.1 Inputs

| Input | Location | Pin and integrity |
|---|---|---|
| 23 service models, Smithy 2.0 JSON AST, verbatim | `third_party/api-models-aws/` | commit `1cfdfb4bb9ea858e65623e66d73af04bec353201`; `UPSTREAM.json` with git blob SHA-1 and sha256 per file; `cmd/vendor -verify` runs offline in CI (`smithy-models.md 10`) |
| Protocol compliance corpus, flattened AST | `third_party/smithy-protocol-tests/model.json` | Smithy 1.74.0; `PIN.json` with the six jar sha256 values and the CLI sha256; regenerated by a human with `smithy ast --no-config --flatten` (`smithy-protocol-tests.md 5`) |
| Operation to IAM action table, derived | `third_party/aws-service-reference/actions.json` | provenance per service (`Version`, `modified`, body sha256); raw JSON not vendored until its licence is settled (ADR 0016) |
| AWS managed policy catalogue | `third_party/aws-managed-policies/` | from the AWS Managed Policy Reference Guide's `full.md` (ADR 0016, amendment "managed policies"); `SOURCE.json` with the retrieval date, the three requests' sha256 and the sha256 of each document; the binary embeds `policies.json` as `policies.json.gz`, which `cmd/managedpolicies -pack` rewrites from it offline, with `LICENSE`; `cmd/managedpolicies -verify` checks both offline (`iam-evaluation.md 10`) |
| Overlays | `codegen/overlays/*.json` | hand-owned, reviewed; every entry carries `dev.understudy#evidence` |
| Service generation config | `codegen/services/*.json` | hand-owned |

Network is used only by `cmd/vendor` when a human bumps a pin and by `cmd/managedpolicies -fetch` when a human refreshes the catalogue. `go generate` and every test are offline.

### 5.2 Overlay format (ADR 0002)

Smithy JSON AST fragments: `apply` entries for traits on existing shapes and members, new `structure` shapes for unmodeled errors, and traits in the `dev.understudy#` namespace. Example:

```json
{
  "smithy": "2.0",
  "shapes": {
    "com.amazonaws.sqs#SendMessageRequest$DelaySeconds": {
      "type": "apply",
      "traits": {
        "smithy.api#range": {"min": 0, "max": 900},
        "dev.understudy#evidence": {"label": "aws-doc", "source": "https://docs.aws.amazon.com/AWSSimpleQueueService/latest/APIReference/API_SendMessage.html"}
      }
    },
    "com.amazonaws.sqs#InvalidParameterValue": {
      "type": "structure",
      "members": {"message": {"target": "com.amazonaws.sqs#ExceptionMessage"}},
      "traits": {
        "smithy.api#error": "client",
        "smithy.api#httpError": 400,
        "aws.protocols#awsQueryError": {"code": "InvalidParameterValue", "httpResponseCode": 400},
        "dev.understudy#jsonType": "com.amazon.coral.service#InvalidParameterValueException",
        "dev.understudy#evidence": {"label": "aws-recorded", "source": "testdata/parity/sqs/R11/02-receive-max-0.json", "validated": "2026-10-14"}
      }
    }
  }
}
```

The closed set of `dev.understudy#` traits; the generator fails on anything else in the namespace:

| Trait | On | Meaning |
|---|---|---|
| `evidence` | any overlay entry | `{label, source, validated?}`; required; labels are `evidence.Label` values: `aws-recorded`, `third-party-recorded`, `aws-doc`, `sdk-source`, `inferred` |
| `errorNamespace` | service | awsJson1_0 `__type` namespace (`com.amazonaws.sqs`, `com.amazonaws.dynamodb.v20120810`, `com.amazonaws.cloudwatch.v2010_08_01`) |
| `jsonType` | error shape | `__type` override for unmodeled names: a bare name, or an absolute `namespace#Name` whose namespace an awsJson1_0 `__type` carries (SQS `com.amazon.coral.service#InvalidParameterValueException`) |
| `messageByProtocol` | error shape | per-protocol message text (`{"awsquery": "... for this wsdl version."}`) |
| `messageKey` | error shape | the body key of the message, `message` or `Message`, where AWS's differs from the model member's spelling or the shape declares none (SSM `ValidationException` sends `message`, member-less `InvalidFilterKey` sends `Message`; `ssm-parameters.md 2.2`) |
| `validationError` | service, operation or member | constraint-failure code and text style; on a member: `{code, style?, constraints?: [...], bound?: max, reason?: "template", enumPolicy?: closed/open/handler, value?: echo/omit, enumSet?: list/omit}`; `bound: max` narrows `constraints: ["length"]` to the length maximum (Logs' over-length name text); `value: omit` and `enumSet: omit`, independent and coral style only, leave the value and an enum's value set out of each entry (IAM omits both, DynamoDB Streams the value; `error-matrix.md 5.10`, `dynamodb-streams.md 6.5`) |
| `validationPathStyle` | service | `indexed` or `rolledUp` (Lambda) |
| `validationInputRoot` | service | annotation: a Coral validation message names a member not bound to the URI under `<operation>Input` and a URI label bare (API Gateway `updateRestApiInput.patchOperations.1.member.op`, but `statusCode`; `apigateway-rest.md 2.4`) |
| `enumOrder` | enum shape | the enum's values in the order an enum violation lists them, when AWS's differs from the model's; a permutation of the values (API Gateway `Op`, `IntegrationType`; `apigateway-rest.md 3.8`) |
| `successCode` | operation | HTTP status of a success where the model is wrong or silent (S3 `PutBucketPolicy` 204, Lambda `DeleteFunction` 204; `s3.md 14.1`, `lambda-api.md 2`) |
| `queryKeyAlias` | member | the Query wire key when two members collide (`ReceiveMessage.AttributeNames` and `MessageSystemAttributeNames` both `AttributeName.N`; `sqs.md 2.3`) and how to resolve the ambiguity on decode: `{key, decode: receive | ignore}`, emitted as `smithy.Member.QueryKeyAlias`; the awsQuery decoder leaves an `ignore` member unset |
| `emptyCollection` | service or member | `omit` or `emit` for empty required collections (SQS omits `Successful`, `Failed`, `Tags`; IAM emits `<Roles/>`; `sqs.md 2.1`, `wire-json-query.md 8.5`) |
| `internalOperation` | operation shape added by the overlay | typed, validated, journaled operation that the edge never claims and the access recorder skips (`sqs.HoldVisibility`, `logs.PutLogEventsInternal`); coverage lists it separately |
| `patternEcho` | string shape | echo text when it is not "pattern minus anchors" |
| `patternValidator` | string shape | hand validator for the 7 lookaround patterns RE2 cannot compile |
| `alwaysEmit` | output member | promote to a plain value in the generated output type |
| `optionalOutput` | required member of an output-only structure | annotation: the member AWS leaves out of an answer although the model requires it stops being required, so its Go field is a pointer and every protocol writes it only when set (SES v1 `IdentityNotificationAttributes` topics, `ses.md 9.1`); refused on a member the model does not require, one with a modeled default, one beside `alwaysEmit`, or a structure input also uses |
| `memberOrder` | output structure | the member names in the order AWS writes them in an answer, when it differs from the model's; the serializer follows it in every protocol, and everything else keeps the model's order (SES v1 `IdentityNotificationAttributes`, `ses.md 9.1`); refused unless it names every member exactly once, when it repeats the model's order, or on a structure no output uses |
| `maxRequestBytes` | operation | body cap (Lambda `CreateFunction` and `PublishLayerVersion` 70,167,211; SQS above the encoded 1 MiB batch) |
| `requestTooLargeError` | service | the identity the edge answers a body past its operation's cap with, in Coral's text `Request must be smaller than <cap> bytes for the <operation> operation`, emitted as `registry.Service.RequestTooLargeError` (Lambda, `testdata/parity/lambda/LDL-14/03-publish-53-zipped.json`); without it the edge answers the generic `RequestEntityTooLargeException` with understudy's own text |
| `throttleError` | service | the identity `fault.Throttle` resolves to |
| `denialError` | service | the identity an authorization refusal answers with (pipeline step 8, `kernel.Authorize`), emitted as `DenialError()` and `registry.Service.Denial` with the weakest label of the evidence covering the trait; the shape joins the closure even when no operation lists it (`iam-enforcement-surfaces.md 12.3`) |
| `notConfigured` | S3 Get* operation | error shape or default document when the subresource is unset |
| `malformedRequestError` | service | identity for undecodable bodies (Lambda `InvalidRequestContentException`, DynamoDB `SerializationException`) |
| `statusOverride` | error shape | KMS documented 400/400/500 where the model says 404/409/503 (`iam-sts-kms.md` Implications 3) |
| `unknownOperationError` | service | identity for an operation absent from the model, per protocol family |
| `unknownOperationAnswer` | service | `"awsFault"` (awsQuery) or `"notFound"` (REST): the form the edge answers an unknown operation in, emitted as `registry.Service.UnknownOperationAnswer`. `awsFault` is the identity in Coral's `AWSFault/2005-15-09` envelope with `Could not find operation X for version V` (SNS, SES v1); `notFound` is Coral's 404 `<UnknownOperationException/>` with no `Content-Type` (SES v2; `ses.md 3.1`, `3.2`) |
| `responseCrc32` | awsJson service | annotation: every answer the codec encodes, success and error, carries `x-amz-crc32`, the CRC-32 (IEEE) of its body in decimal, emitted as `registry.Service.ResponseCRC32` (DynamoDB Streams; `dynamodb-streams.md 3.1`) |
| `xmlDeclaration` | awsQuery service | annotation: every body the codec encodes, success and error, opens with `<?xml version="1.0"?>` and no newline, emitted as `registry.Service.XMLDeclaration` (SQS; SNS sends none, `testdata/parity/sqs/R11/notes.md`) |
| `refuseDuplicateMembers` | awsJson service | annotation: a request body repeating a member name in any object is refused with `SerializationException` "Duplicate key found in payload" instead of keeping the last value, emitted as `registry.Service.RefuseDuplicateMembers` (DynamoDB; recorded for a top-level repeat in `testdata/parity/dynamodb/R11/06-dynamodb-duplicate-member.json`, deeper repeats inferred) |
| `queryErrorEnvelope` | awsQuery service | `{namespace?, detail?}`: how `ErrorResponse` differs from Smithy's example, emitted as `registry.Service.QueryErrorEnvelope` (CloudWatch and IAM declare the service's `xmlns`, SQS sends an empty `<Detail/>`; `error-matrix.md 3`) |

Overlays are applied after loading and before validation of the merged model. Applying a trait the vendored model already has with a different value is an error unless the entry says `"replace": true`, so a model bump that fixes a gap surfaces as a failing generate.

### 5.3 Service generation config

```json
{
  "service": "com.amazonaws.sqs#AmazonSQS",
  "package": "sqsapi",
  "model": "sqs",
  "iamPrefix": "sqs",
  "iamPrimary": [],
  "iamAdditions": [],
  "extraProtocols": ["aws.protocols#awsQuery"],
  "rawBinding": false,
  "rawOperations": [],
  "routeOverrides": [],
  "additionalRoutes": []
}
```

`model` names the service's directory in `third_party/api-models-aws/UPSTREAM.json`. `iamPrefix` is the IAM action prefix (`cloudwatch` for CloudWatch, `events` for EventBridge, `logs` for CloudWatch Logs; `smithy-models.md 8`), required because the model's `arnNamespace` differs from it for some services. It is kept beside the Service Reference table: generation fails when `actions.json` has no entry under it, and `TestReferencePrefixesMatchTheServiceConfigs` checks it against `cmd/vendor`'s `referencePrefixes()`. An operation's IAM actions come from the Service Reference table; the primary one is the action of the same name, else the single form of a `*Batch` action, else the sole action under the service's own prefix. `iamPrimary` (`[{operation, action, reason}]`) names the primary only where those rules leave it ambiguous (S3 `CopyObject` is `s3:PutObject`, addressed to the destination); a redundant entry fails generation, so the list stays minimal and a Service Reference change that settles the ambiguity is noticed. `iamAdditions` (`[{operation, actions, reason, evidence}]`) appends actions the Service Reference omits and AWS needs after the operation's own (S3 `HeadObject` adds `s3:GetObjectVersion`), since `kernel.WithActions` keeps only actions in the generated list. `evidence` is one overlay evidence object (`{label, source, validated?}`, 5.2), the shape for every service config entry that carries evidence. An entry adding an action the table already lists, or extending an operation that lists none, fails generation.

The optional keys:

- `boundOperations` (sorted) names the operations a handler binds. Without it, types, serde, validators and a binder method are generated for every operation in the model, so adding an operation needs no generator run. With it, other operations' schemas are generated without members (ADR 0001), so binding an operation means adding its name, keeping the list sorted and running `just generate`; `internal/server` tests fail until the list matches what the kernel binds.
- `rawBinding: true` (DynamoDB only) adds a `<Op>Raw` binder method per operation.
- `rawOperations` declares synthetic operations outside the model that still need a descriptor, IAM actions, journal, faults and coverage. Each gets a `registry.Operation` of kind `Raw` and a `BindRawHTTP` method: Lambda `InvokeFunctionUrl` (claimed by the function URL host and path rules) and `DownloadFunctionCode`, SNS `ConfirmSubscriptionLink`, `UnsubscribeLink` and `SigningCert`, SES `VerificationLink`, the S3 Control tag operations, and the execute-api fronts `apigatewayv2.InvokeApi` and `apigateway.InvokeRestApi` (4.1).
- `routeOverrides` carries the hand S3 dispatch rows (`wire-rest.md` Implications 2), so the generated `RouteTable` is complete and the edge needs no S3-specific code.
- `additionalRoutes` (`[{operation, method, uri, query, reason, evidence}]`) adds a row beside an operation's modeled one instead of replacing it: a binding an older model gave the operation that AWS still answers (sesv2 `GET /v2/email/identities` to `ListEmailIdentities`, `ses.md` 3.2). `query` (`[{param, member}]`) binds query parameters onto input members the modeled route reads from the body document; `evidence` takes the `iamAdditions` form. The descriptor lists the route in `registry.Operation.AdditionalRoutes`, and `restbind` reads labels and those members by the route a request arrived by. One entry per operation; generation fails for a route another row already serves (the operation's own modeled row included), a member the input lacks or one the modeled route binds with an HTTP trait, and on a service that is not REST. A body member the route also binds from the query keeps the body's value, as the modeled route reads it.

### 5.4 Stages

```
verify      cmd/vendor -verify: UPSTREAM.json and PIN.json hashes, offline; cmd/managedpolicies -verify:
            the AWS managed policy catalogue's canonical form, document hashes and gzip copy, offline
load        encoding/json with UseNumber; reject unknown shape types, mixins, apply, set (smithy-models.md 2)
overlay     merge codegen/overlays; reject conflicts and unknown dev.understudy traits
closure     service -> operations -> resources (lifecycle, operations, collectionOperations, nested; Lambda's 72 resource-bound ops)
classify    every trait ID is honor | generation-only | ignore (smithy-models.md 4.3); an unclassified trait fails the build
effective   member traits merged over target traits
regex       ECMA-262 -> RE2: \uXXXX -> \x{XXXX}, \p{Print} -> [[:print:]], drop lone surrogates;
            semantics too: \s, \S, \w, \W, \d, \b and `.` are rewritten to explicit ECMA classes
            (Unicode-aware \s, `.` excludes \r, U+2028, U+2029; smithy-models.md 6.2), with a rapid
            differential test against an ECMA semantics table; lookarounds require
            dev.understudy#patternValidator; every emitted pattern must compile
roles       each shape is Input-only, Output-only or Both by reachability; Deserialize and Validate are
            emitted for Input shapes, Serialize for Output and error shapes, both for Both, for
            rawBinding services and for protocoltest/gen
IR          typed IR: ServiceIR, OperationIR, ShapeIR, MemberIR, ErrorIR, HTTPBindingIR, RouteIR
emit        per service package; go/format; sorted iteration; temp file + rename
```

String `length` counts Unicode scalar values (`utf8.RuneCountInString`). `jsonx` decodes input with invalid UTF-8 and lone surrogates allowed so validators classify them (SQS `InvalidMessageContents`), never as a `SerializationException`.

### 5.5 Outputs per service (`internal/api/<svc>api/`)

| File | Content |
|---|---|
| `service_gen.go` | `registry.Service` descriptor with every operation |
| `types_gen.go` | structures, enums (string type, constants, `Known()`), unions (sealed interfaces), error structs |
| `schema_gen.go` | static `smithy.Schema` values: wire names, `xmlName`, `xmlFlattened`, `xmlNamespace`, `timestampFormat`, HTTP bindings, defaults, `sensitive`; members linked in the literals (recursive shapes in `init`), and only for bound operations' closures and error shapes when `codegen/services/<svc>.json` lists `boundOperations` (ADR 0001) |
| `serde_gen.go` | `Serialize(smithy.Serializer)` and `Deserialize(smithy.Deserializer) error` per the shape's role (5.4); streaming members as `smithy.Body` |
| `validate_gen.go` | constraint checks emitting `awserr.Violation` in AWS's per-member order (pattern, then max length; `error-matrix.md 4`) |
| `errors_gen.go` | `Identity` constants and constructors per error shape; per-operation error lists |
| `ops_gen.go` | immutable `registry.Operation` descriptors, IAM actions, `MaxRequestBytes`, `SuccessCode`, kinds (modeled, internal, raw) |
| `bind_gen.go` | `kernel.Op` handles and the typed `Binder` over `kernel.Binder` |
| `routes_gen.go` | REST only: `registry.RouteTable` rows: Lambda routes by Smithy specificity; S3 rows `(method, scope, query-key presence, required header)` plus `routeOverrides` and `additionalRoutes`, ordered by specificity, `x-id` stripped (`wire-rest.md` Implications 2) |
| `redact_gen.go` | `Redact()` per input and output type from `sensitive` plus overlay additions |
| `examples_gen_test.go` | each model `examples` input decoded and validated, for the services whose models carry examples; an over-strict overlay or a bad regex translation fails here |

Header on line 1: `// Code generated by understudy-gen from api-models-aws@1cfdfb4 <file>; DO NOT EDIT.`; no timestamps or paths.

### 5.6 Protocol-test generation

The same generator runs over the corpus AST and emits `internal/protocoltest/gen/<testsvc>/`: types, schema, serde and binders for the synthetic services (`JsonRpc10`, `QueryCompatibleJsonRpc10`, `JsonProtocol`, `AwsQuery`, `AwsEc2`, `RestJson`, `RestJsonValidation`, `RestXml`, `RestXmlWithNamespace`, the corpus's S3 service, `RpcV2Protocol`) plus `cases_gen.go` with every server-runnable case as a typed Go literal (not a test file, since the harness in `internal/protocoltest` imports the tables and Go never lets one package read another's test files). The corpus uses shape kinds the service models do not (documents, `byte`, `short`, `float`, `bigInteger`, `intEnum`, sparse collections); the generator supports them because the corpus needs them.

### 5.7 Determinism and drift

`just generate` runs `cmd/vendor -verify`, `cmd/managedpolicies -verify`, then `go generate ./...`; CI runs it with `git diff --exit-code` and `git status --porcelain`. `docs/coverage.md` is regenerated by the same recipe and drift-checked. A generator golden test feeds small model fragments through every stage. Generated code has its own schema and codec tests because linters skip it.

Budgets, measured by `just budgets` and gated in CI; a breach is fixed by the role pruning in 5.4 or by tightening the closure, never by waiving the gate. The binary ceiling moves only by an amendment of ADR 0001, when services added on purpose account for the growth:

| Measure | Ceiling |
|---|---|
| stripped `linux/amd64` binary | 56 MiB |
| time from `serve` start to a ready `/health` | 250 ms |
| idle RSS after start, no Docker | 128 MiB |
| cold `go build ./...` on the CI runner | 180 s |
| `golangci-lint run ./...` wall time | 600 s |
| journal ring default | sized to the RSS budget: 100,000 events or 128 MiB, whichever first |

### 5.8 Recipes

Adding an operation: write `func (s *Service) listQueueTags(ctx, c, in *sqsapi.ListQueueTagsInput) (*sqsapi.ListQueueTagsOutput, *awserr.Error)`; add `b.ListQueueTags(s.listQueueTags, registry.Full)` in `New`; add overlay entries if research shows AWS enforces more than the model; write a test through `kernel.Invoke` in a synctest bubble; `understudy coverage` and the conformance suites pick it up over every protocol the service speaks.

Adding a service: `cmd/vendor -add <dir>`; `codegen/services/<svc>.json` and `codegen/overlays/<svc>.json`; `just generate`; copy STS's skeleton; add its row to the wiring table in `wire.go`; bind handlers one at a time; add a conformance case per SDK.

## 6. Protocol layer

### 6.1 Shared serde

```go
package smithy

type Serializer interface {
	WriteStruct(m *Member, s *Schema); CloseStruct() // m is the member holding a nested structure, nil at the top level
	WriteUnion(m *Member, s *Schema); CloseUnion()
	WriteList(m *Member, n int); CloseList()
	WriteMap(m *Member, n int); WriteMapKey(key string); CloseMap()
	WriteString(m *Member, v string); WriteBool(m *Member, v bool)
	WriteInt64(m *Member, v int64); WriteFloat64(m *Member, v float64) // and the narrower and big number kinds
	WriteTimestamp(m *Member, v time.Time) // format from the member's effective trait and protocol default
	WriteBlob(m *Member, v []byte); WriteDocument(m *Member, v document.Value); WriteNull(m *Member)
	WriteBody(m *Member, b BodySource) // @streaming blobs
}

type Deserializer interface { /* mirror; ReadStructMember returns the next member present on the wire, ReadBody a Body */ }

// Streaming payloads. A @streaming blob member is a Body, never []byte.
type Body interface {
	Open() (io.ReadCloser, error) // the handler pulls it after its pre-checks; net/http sends 100 Continue on the first read
	Len() (int64, bool)           // declared length when known
	Trailer(name string) (string, bool) // a trailer-bound member; valid only after EOF (aws-chunked x-amz-checksum-*)
}
type BodySource interface { Size() int64; Range(off, n int64) (io.ReadCloser, error) } // outputs stream from blob
```

REST protocols put `restbind` in front: label, query, header, prefix-header and payload members are split per `HTTPBinding`, and the body codec sees only the unbound members. Members bound to trailers are exposed as deferred values that the `aws-chunked` reader resolves at EOF; `BadDigest`, `IncompleteBody` and `XAmzContentSHA256Mismatch` are therefore handler outcomes after the body is consumed. Caps on streaming members are enforced by a counting reader (`EntityTooLarge`), never by buffering. Codecs are lenient on input and exact on output (`wire-rest.md` Implications 9).

### 6.2 Per-protocol contracts

| Codec | Services | Must get right |
|---|---|---|
| `awsjson` 1.0 and 1.1 | SQS, DynamoDB, DynamoDB Streams, CloudWatch, Step Functions (1.0); Logs, Secrets Manager, KMS, EventBridge, Kinesis, SSM, ECR (1.1) | accept empty body, `{}`, unknown and `null` members, `charset`, gzip for `PutMetricData`; emit plain-digit integers, epoch-second timestamps with ms precision, padded base64, `{}` for any modeled output; `__type` always (namespaced for 1.0 from the overlay, bare for 1.1); message under the shape's own key; `x-amzn-query-error: <code>;<Sender or Receiver>` on every error from SQS and CloudWatch, regardless of `x-amzn-query-mode`, with the `awsQueryError` code when the shape has the trait, else the shape name, and the catalogue's Query spelling for generic errors (`wire-json-query.md` 11 to 12, `error-matrix.md` 3). Built on `jsonx` only |
| `awsquery` | SNS, IAM, STS, SES v1, CloudWatch legacy, SQS legacy | indexed keys sorted numerically (`member.10` after `member.2`), `+` and `%XX`, empty list keys, GET form; always `<OpResponse xmlns><OpResult/><ResponseMetadata><RequestId/></ResponseMetadata></OpResponse>`, Result whenever the op has output, envelope even for `Unit` (boto3 raises on an empty body); lowercase booleans, ms timestamps, percent-encoded IAM policy documents (`+` as `%2B`); SQS legacy from retained `xmlName`/`xmlFlattened` with namespace `http://queue.amazonaws.com/doc/2012-11-05/`; errors `ErrorResponse/Error{Type,Code,Message}` + `RequestId`, `Code` from `awsQueryError`, status from `httpResponseCode`; `ErrorResponse` declares the service's `xmlns` for SNS, IAM, STS, CloudWatch and SQS legacy, and SQS adds an empty `Detail` (overlay facts) |
| `awsquery` as `ec2query` | EC2 | request keys by `ec2QueryName`, else the capitalized `xmlName` or member name; lists always directly under `Key.N`; `<OpResponse xmlns>` with the members and `<requestId/>` in it and no Result; errors `Response/Errors/Error{Code,Message}` + `RequestID`; `text/xml;charset=UTF-8` (ADR 0021) |
| `restjson` | Lambda, API Gateway (REST and HTTP APIs), EventBridge Scheduler, SES v2 | labels decoded before matching (`:` arrives as `%3A`); `X-Amzn-Errortype: <Shape>` and a body with the model's exact keys (`Type`, `Message` or `message`); `httpResponseCode` members from the handler (`Invoke` 200/202/204); ESM create, update, delete 202; `Invoke` accepts any `Content-Type` and an empty body; malformed bodies `InvalidRequestContentException` (overlay); the Smithy malformed corpus runs against the synthetic `RestJson` whose overlay says `SerializationException` |
| `restxml` | S3, S3 Control tags | generated dispatch table; subresource keys tested by presence (`?uploads` and `?uploads=` are the same); `{Key+}` percent-decoded once, `/` preserved, dot segments verbatim; `xmlw` for responses (`xmlns` on success roots, `xsi:type` grantees, flattened lists, SDK escape table incl. NEL and LS); `encoding/xml` only to parse requests on local names; `<Error>` root with context elements, `RequestId`, `HostId`, HEAD status-only; unwrapped `GetBucketLocation`; `encoding-type=url` on every key field; 200-with-error path for `CompleteMultipartUpload`, `CopyObject`, `UploadPartCopy` |
| `rpcv2cbor` | CloudWatch (Go v2, so Terraform) | claim on `Smithy-Protocol: rpc-v2-cbor` + `/service/{GraniteServiceVersion20100801 or dotted form}/operation/{Op}`; reject `X-Amz-Target`; `protocol/cbor` subset of `wire-cbor.md 7` (decoder accepts indefinite lengths, half floats, non-minimal widths; caps depth 128 and declared lengths; encoder definite minimal; timestamps tag 1); empty body for `Unit` output (any member panics the Go client); errors never empty, `__type` absolute shape id; `Smithy-Protocol` on every response; `DeleteAlarms` of a missing alarm succeeds (`wire-cbor.md 3.5`) |

CloudWatch is served by three codecs and SQS by two; handlers are written once.

### 6.3 Unknown and unimplemented operations

| Situation | Answer |
|---|---|
| Operation not in the model | per service from the overlay `unknownOperationError`, in the form its `unknownOperationAnswer` names: JSON `UnknownOperationException` 400; Query `InvalidAction` 400 `The action X is not valid for this endpoint.`, or in the AWSFault form `Could not find operation X for version V` (SNS, SES v1); SES v2 Coral's 404 `<UnknownOperationException/>`; S3 `NotImplemented` 501 naming POST Object for a form upload to a bucket, 405 `MethodNotAllowed` on an object (4.1 rule 8), else `UnknownOperationException` 400, where AWS's answer is unrecorded; Lambda `UnknownOperationException` 404 (UNVERIFIED entries carry that label) |
| In the model, not bound | 501 in the native envelope; code `NotImplemented`; message `understudy does not implement <Service>.<Operation>. Run 'understudy coverage --service <svc>' for what is supported; to ask for it, see https://github.com/sustinbebustin/understudy/issues?q=<Service>.<Operation>` (no trailing period; ADR 0003) |
| Signed for a service that no rule claimed | that service's `unknownOperationError` or `malformedRequestError` (4.1 rule 8); for EC2, `InvalidAction` in `ec2Query`'s error shape, `<Response><Errors><Error>` with `<RequestID>`, the only one aws-sdk-go-v2's EC2 client reads (ADR 0021); a wire golden per service and claim rule |
| Signed for a service understudy does not emulate | 501 `NotImplemented` naming the service and the emulated ones, in the envelope of the protocol the request's shape names |

501 is outside the retry set of Go, botocore and JS, so SDKs fail fast with the message visible (`wire-json-query.md` Implications 15).

### 6.4 Proof targets

| Protocol | Server-runnable cases (`smithy-protocol-tests.md 3`) |
|---|---|
| awsJson1_0 | 26 request + 23 response |
| awsJson1_1 | 58 + 45 |
| awsQuery | 35 + 31 (no reference server runner exists; the `both` cases plus four-client conformance are the proof) |
| ec2Query | 27 + 26 (no reference server runner exists) |
| restJson1 | 137 + 92, plus 655 expanded malformed cases |
| restXml | 101 + 77 (13 S3 cases) |
| rpcv2Cbor | 39 + 29, plus the G01 to G24 Go vectors |

The counts above are the corpus's server-runnable cases; `docs/coverage.md` lists the few that belong to no generated synthetic service and the result of every other one.

The skip list (`internal/protocoltest/skips.json`) follows smithy-rs's `ExpectFail`, `BrokenTests` and `DisabledTests` plus the `host` and `resolvedHost` cases. Every entry has a reason and a category: `corpus-bug`, `client-only`, or `aws-differs` with an `evidence.Label`. The restXml `ComplexError` response case is a `corpus-bug`, since its body expects a `<Message>` the shape does not model; a restxml codec test covers its nested members instead (`smithy-protocol-tests.md 9.1, 14.1`). Validation message text in the Smithy cases is asserted as expected-to-differ (`error-matrix.md` finding 2).

The same file can record known failures under the category `gap`: cases understudy itself fails because a part it builds on cannot express what they assert, each reason naming the owning package. A known failure is not a skip: the coverage report counts it as failed and lists it apart, and the ratchet accepts it only until the baseline is rewritten. None is recorded.

The corpus is a ratchet, not a wall. `internal/protocoltest/baseline.json` records the passing case ids per protocol, the expanded restJson1 malformed cases included. A run fails when any baseline case fails, when the baseline would shrink, or when a skipped case passes; `just protocoltest-baseline` rewrites it when cases are fixed.

## 7. Identity, auth, accounts and regions

- Account from access key (ADR 0012): a key minted by understudy (`CreateAccessKey`, `AssumeRole`, Lambda execution environment) maps to its principal; a 12-digit numeric key is that account's root; anything else, including real-looking `AKIA`/`ASIA` keys and `AKIAIOSFODNN7EXAMPLE`, is the default account `000000000000`. Real-looking keys are never decoded into foreign account numbers; the server logs one warning per such key. Minted keys embed the account with the documented bit layout so they decode correctly in other tools (`iam-sts-kms.md 2.2`).
- Region: `aws.RegionSource` is `CredentialScope{Region}` from SigV4, `HostRegion{Region}` from a `<svc>.<region>.<base>` host, or `None` for SigV2, presigned-SigV2, unsigned and anonymous requests. Regions are validated against the table of real AWS names (Terraform's `aws_region` data source rejects others, `tf-remaining.md 10`); `regions.extra` adds names. The edge passes the source on the call (`kernel.Call.RegionSource`). With `None`, S3 serves the bucket from its home region and sets `x-amz-bucket-region` on every error about an existing bucket. Whatever region the request asserts, the header also goes on HeadBucket, whose output models it, on ListObjectsV2, whose handler sets it on a 200 with `Call.SetSuccessHeader` (section 3.2) and whose errors carry it, and on the cross-region refusals; no other error to a request that asserts the bucket's own region carries it, as recorded (ADR 0013, amendment 2026-11-13). The cross-region error rules of ADR 0013 apply only when the request asserts a region; non-S3 calls with `None` use the default region `us-east-1`. IAM and STS accept any region in the scope; their cells are keyed by account. One name outside the table is accepted, as a leniency of understudy's own and not as AWS's recorded behaviour: a scope naming the pseudo-region `aws-global` and signed for `iam` or `sts`, which an SDK client built with that region signs against an endpoint override (`sigv4-checksums-endpoints.md 1.4`). `auth.Parse` resolves it to `us-east-1`, so the call's scope and the journal carry that region, and keeps the name as signed in `Credential.SignedRegion`, which verification signs with. A scope that names `aws-global` under any other signing name is refused, S3's as AWS was recorded refusing it (`s3.md 3.2`). The signing name decides, not the service reached: a presigned REST request scoped to `iam` is S3's by rule 8 of section 4.1, and is served there under `aws-global` as under `us-east-1`. A configuration that lists `aws-global` among its regions keeps it a region of its own. IAM and STS report the choice as the switches `iam.sigv4.aws-global-scope` and `sts.sigv4.aws-global-scope`.
- Auth is always parsed, verified only with `sigv4: verify`. Verification runs in the edge after the claim (the family vocabulary and S3's path-style form are known then) and before decode; a failure is dispatched as `kernel.Unauthenticated`, so it is journaled but records no IAM action. The verified credentials travel on the call (`kernel.Call.VerifiedAuth`), which S3 uses to verify aws-chunked chunk and trailer signatures; under `parse` the call carries none. A presigned SigV4 request's `x-amz-*` query parameters reach the call's headers as if sent in the header (`auth.HoistedHeader`, a header sent wins), so S3 reads hoisted aws-chunked framing in both modes. An operation may refuse credentials in its own vocabulary (`edge.Options.OperationAuth`): Lambda's `InvokeFunctionUrl` answers the JSON family's identities with 403, as the function URL front end refuses (the status for a refused signature is inferred, not recorded). A service may refuse in other words over one protocol than its family does (`edge.Options.ProtocolAuth`, after `ServiceAuth`): SQS over awsJson1_0 answers a request outside the skew window with 403, where DynamoDB answers the same `InvalidSignatureException` with 400 (`testdata/parity/sqs/R18/03-sqs-json-skew-16min.json`). Secrets resolve by the same rules as principals (`identity.Resolution`, ADR 0012). The verifier is a pure function over a normalized request with the payload hash as a tagged value (`Hex | Unsigned | StreamingUnsignedTrailer | StreamingSigned | StreamingSignedTrailer | NotSent`); the seven DOC vectors are table tests and a rapid sign-then-verify property covers the rest. Skew checks and the `Date` header use wall time; presign expiry uses the emulator clock (`lambda-runtime-contract.md` rows 9 and 10).
- SigV2 presigned S3 URLs are supported because boto3 emits them by default in the legacy regions (`sigv4-checksums-endpoints.md 2.3`).
- STS mints `ASIA` credentials with `Expiration = wall now + DurationSeconds`; `AssumeRole` succeeds only if the role exists (`AccessDenied` otherwise; `iam.assumeRole: lenient` relaxes it). The same path mints execution-role credentials for Lambda environments: Lambda reads the role's unique id through IAM's internal `ResolveRole` before it starts one, holding no lock, and mints a session with it; a role IAM does not hold gives a session with no id.
- `GetCallerIdentity` works for every principal shape so the Terraform provider's bootstrap is one call with no `skip_*` flags.

## 8. State and concurrency

Rules, enforced by tests and an always-on check (one atomic bool on the `Call`):

1. A handler holds at most one cell lock and never calls `kernel.Invoke` while holding it. Cross-service work is an effect that runs after unlock, or a synchronous `Invoke` made before the lock (S3 and Secrets Manager to KMS). `kernel.Write` marks the `Call` as holding; `Invoke` or a nested `Write` on a holding call returns `Internal` naming both operations.
2. Lock hierarchy, documented here and in the contributor checklist: the clock's step lock, then the gate, then one cell, then leaf locks (clock mode, scheduler heap, waiters, journal ring, ids streams, fault budgets, outbox cell when the kernel inserts a delivery). Leaf locks never call out and never call back. The scheduler and `Advance` release their data mutex before dispatching a timer, but dispatch runs under the step lock that serializes advances and mode changes; a timer callback takes a cell through `kernel.Write` like any handler. So `Clock.Advance`, `AdvanceTo`, `Freeze`, `Resume` and `Scale` are never called while holding the gate or a cell, nor from inside a timer callback.
3. Granularity: one cell per `(account, region)` by default. S3 uses a partition-wide bucket-name index cell (bucket names are global) plus one cell per bucket; conditional writes and multipart completion take the bucket cell, so `ConditionalRequestConflict` races resolve under one lock (`s3.md` Implications 8). IAM and STS use one cell per account (`Partitioned[aws.AccountID, S]`).
4. No I/O under a lock. Blob bytes are written to `blob` before the cell write that publishes them; DynamoDB proxying and container work happen outside cells.
5. Waiting is channel-based and context-aware (`Waiters.Wait(ctx, key)`, `Clock.Until(ctx, d)`, `context`), never a mutex hand-off, so `testing/synctest` bubbles advance (`go-toolchain.md 1`). A registration ends with its context; a test wakes a long poll 1,000 times and asserts no registrations remain.
6. The snapshot cut, reset and load take the gate's write side; nothing else does, and nothing does I/O or `Invoke` under it (13).
7. Cross-scope references: a handler resolves the scope a resource reference names with `kernel.ResolveScope(c, ref)` where `ref` is `SameScope{Mismatch *awserr.Error}` (SNS `Invalid parameter: TopicArn`, Lambda `ResourceNotFoundException` "Functions from 'x' are not reachable in this region", S3 SSE-KMS `KMS.NotFoundException` "Invalid arn <region>"), `CrossAccount` (SQS queue URLs: the account in the path wins), or `Global` (S3 bucket names). Each service tests the forms name, same-scope ARN, other-region ARN and other-account ARN. The DynamoDB proxy applies the same resolution before forwarding.

Long poll, as the reference for every blocking operation:

```go
func (s *Service) receiveMessage(ctx context.Context, c *kernel.Call, in *sqsapi.ReceiveMessageInput) (*sqsapi.ReceiveMessageOutput, *awserr.Error) {
	q, err := s.lookup(c, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	wait := clock.Deadline{
		Emu:     c.Admitted().Add(waitTime(in, q)),           // the AWS semantics
		WallCap: s.k.Clock().Wall().Add(waitTime(in, q)),    // a frozen clock still ends the HTTP request (sqs.md 13.11)
	}
	for {
		woke := s.k.Waiters().Wait(ctx, waitKey(q))           // subscribe before checking: no lost wakeups; ends with ctx
		msgs, err := kernel.Write(c, s.cells, c.Scope(), func(st *State, now clock.Instant, tx *kernel.Tx) ([]Message, *awserr.Error) {
			return st.receive(q, in, now, tx)                 // now is the commit instant; arms visibility timers via tx; returns copies
		})                                                    // a cell retired by reset or load is re-resolved inside kernel.Write
		if err != nil || len(msgs) > 0 {
			return render(msgs), err
		}
		select {
		case <-woke:
		case <-s.k.Clock().Until(ctx, wait):
			return &sqsapi.ReceiveMessageOutput{}, nil
		case <-ctx.Done():
			return nil, awserr.RequestAborted()
		}
	}
}
```

Blob store: object bodies and Lambda code live in `blob` under content-addressed names inside an `os.Root`; an S3 key never becomes a path component (`go-toolchain.md 8.2`). Objects above 8 MiB spill to disk even in ephemeral mode (temp dir, removed at exit); refcounts span versions and snapshots. A snapshot load imports the archive's blobs and holds one reference to each, taken as the import stores or finds the blob, so a concurrent delete cannot remove a blob the load has still to retain; a `--persist` startup finds its blobs indexed with zero references and pins them. Both retain each `Section.Blobs` entry, then drop the hold, which deletes what only the load held, and call `Prune` to delete the indexed blobs no state retained. Under `--persist` a put does not wait for the disk: blobs are flushed in the background, at most 512 waiting at a time and a put past that flushing its own, and a checkpoint waits for those before its archive names them (section 13; ADR 0009, amendment 2026-12-28).

## 9. The clock

```go
package clock

// Instant is emulator time. Not time.Time, so an emulator deadline cannot be compared with a
// wall timestamp by accident. Wire() is the one sanctioned conversion, used by codecs.
type Instant struct{ t time.Time }
func (i Instant) Add(d time.Duration) Instant
func (i Instant) Sub(j Instant) time.Duration
func (i Instant) Before(j Instant) bool
func (i Instant) Wire() time.Time

type Mode interface{ isMode() }
type Running struct{ Offset time.Duration }                               // emu = wall + Offset
type Frozen struct{ At Instant }
type Scaled struct{ Factor float64; AnchorWall time.Time; AnchorEmu Instant } // 0 < Factor <= 10000

type Clock struct{ /* mu, step, mode, scheduler, wall source, waiters */ }

// New refuses a mode that is not a Running, Frozen or Scaled value (*ModeError), an invalid
// Scaled factor (*ScaleError), a Start that conflicts with the Mode's own instants
// (*StartConflictError) and a start more than MaxSkew (100 years) from wall time (*RangeError).
func New(opts Options) (*Clock, error)

// ModeChange reports a mode change for the journal's ClockChanged; To keeps its concrete type.
type ModeChange[T Mode] struct{ From Mode; To T }

func (c *Clock) Now() Instant
func (c *Clock) Mode() Mode
func (c *Clock) Freeze() ModeChange[Frozen]
func (c *Clock) Resume() (ModeChange[Running], error)        // back to Running; *RangeError past MaxSkew
func (c *Clock) Scale(f float64) (ModeChange[Scaled], error) // *ScaleError outside 0 < f <= MaxScale
// Restore sets the instant and mode for reset and snapshot load (the instants inside m are
// ignored); the caller runs Scheduler.Clear first and Stateful.Rearm after.
func (c *Clock) Restore(at Instant, m Mode) (ModeChange[Mode], error)
func (c *Clock) Advance(d time.Duration) (Advanced, error) // d >= 0; fires due tasks stepwise
func (c *Clock) AdvanceTo(t Instant) (Advanced, error)     // t >= Now(); *BackwardsError otherwise
func (c *Clock) Until(ctx context.Context, d Deadline) <-chan struct{} // the wait ends with ctx; no leaked registrations
func (c *Clock) Wall() time.Time                           // the only other sanctioned time.Now
func (c *Clock) Stopwatch() func() time.Duration           // monotonic elapsed

type Deadline struct{ Emu Instant; WallCap time.Time }     // zero WallCap means none

type TimerKind string                                      // declared constants per service: sqs.TimerVisibility = "sqs.visibility"
type TimerKey struct{ Kind TimerKind; ID string }          // {sqs.visibility, "<queue-arn>/<msg-id>"}

// Scheduler is a heap ordered by (due, seq) with an index by TimerKey. Arm replaces any timer
// with the same key; Disarm is idempotent. Timers carry no closure: the scheduler calls the one
// dispatch function it was built with, and the kernel routes by Kind to the handler the service
// registered at wiring. Kernel.Timers().Handle(kind, fn) returns the HandledKind that Tx.Arm
// takes, so a handler-less kind cannot be armed and a timer is never silently dropped.
func NewScheduler(dispatch func(k TimerKey, due Instant)) *Scheduler
func (s *Scheduler) Arm(k TimerKey, due Instant)
func (s *Scheduler) Disarm(k TimerKey)
```

Semantics:

- Emulator time never moves backwards. `serve --clock frozen@<RFC3339>` starts a frozen clock anywhere (a running clock starts at wall time); afterwards only forward moves. `reset` and `snapshot load` are the only ways to an earlier time.
- In every mode a timer with `due <= Now()` fires at once. Frozen only stops `Now()` from moving; SNS fan-out, S3 notifications, EventBridge `PutEvents` deliveries, the first Lambda async attempt and window-0 ESM polls all run on a frozen clock.
- Timer callbacks never block. A callback may `kernel.Write` and start tracked work (`Kernel.Go`); anything that calls `kernel.Invoke`, waits on a container or long-polls runs as tracked work that carries the due instant as its `Target.At`. A synctest test schedules one task that blocks forever and asserts a later timer still fires on `Advance`.
- `Advance` is stepwise: due timers fire in `(due, seq)` order and each callback observes `Now() == due`; timers armed by callbacks fire in the same advance if due. Advancing an hour across a `rate(5 minutes)` rule fires twelve events stamped 5, 10, ... 60 minutes after the one at its creation, because the work they start is stamped with the due instant. Waiters are woken once per advance.
- `Advance` does not wait for real work. `understudy clock advance 1h --settle` advances, then waits until the work tracker is idle.
- A driver goroutine sleeps `(nextDue - now) / factor` of wall time in Running and Scaled, and in Frozen only until the next arm, advance or mode change. The scheduler releases its mutex before dispatching.
- `forbidigo` bans `time.Now`, `time.Sleep`, timers and tickers outside `internal/clock`. Under `synctest` wall time is the bubble's fake time, so the real `Clock` runs unmodified in tests.

Two timer classes:

| Class | Examples | Clock |
|---|---|---|
| AWS semantics | visibility, delay, retention, schedules, delivery retries, deletion windows, TTL, log retention | emulator clock, as in the domain table |
| Provisioning settle | Lambda `State`, `LastUpdateStatus`, ESM `Creating`/`Enabled`/`Deleting`, SQS `QueueDeletedRecently` | final before the mutating call returns, in every mode, by default; the fidelity switches `lambda.stateTransitions: clock` and `sqs.queueDeletedRecently: enforce` (both default off) restore clock-driven intermediates for waiter tests (`tf-storage.md` implication 3, `tf-messaging.md 4.2` row 17) |

Domain contract (`lambda-runtime-contract.md 3`, adopted in full):

| Emulator clock | Wall clock (monotonic where it is a duration) |
|---|---|
| SQS visibility, delay, retention, dedup window, purge cooldown, move-task rate | `Lambda-Runtime-Deadline-Ms` = dispatch wall ms + Timeout |
| SNS delivery retries, FIFO dedup, confirmation token expiry | function timeout enforcement, init limit, REPORT durations, idle reaping |
| ESM batching windows, async invoke retries (60 s, 120 s), max event age | SigV4 skew check and the `Date` response header |
| EventBridge schedules and event `time` (unless the caller sent `Time`) | STS `Credentials.Expiration` |
| DynamoDB TTL sweep, secret deletion windows, KMS deletion, log retention | `slog` timestamps |
| server-assigned timestamps (`Last-Modified`, `CreatedTimestamp`, `LastModified`) | injected fault latency |
| S3 presigned URL expiry (`emu now >= X-Amz-Date + X-Amz-Expires`) | `PutLogEvents` 2 h / 14 day windows accept if valid against wall OR emulator |
| | API Gateway integration timeout (`TimeoutInMillis`; `apigateway-http.md` 13.3 item 6) |

Two consequences the docs state: user code that calls `time.time()` cannot be steered (functions read emulator time from `GET /_understudy/v1/clock`, served on the container listener too), and a frozen clock never fires, shortens or lengthens a function timeout.

ESM in-flight visibility: in Running mode messages held by an in-flight batch follow AWS (visibility keeps counting). In Frozen and Scaled modes the poller pins its held messages invisible until the invocation returns through the internal SQS operation `HoldVisibility` (an overlay `dev.understudy#internalOperation`: generated types and `Op`, validated, journaled, never claimed by the edge), because a scaled clock would otherwise produce duplicates AWS would not. The journal marks pinned messages.

## 10. The journal

```go
package journal // owns its record types; imports ref, aws, clock, ids only

type Event struct {
	ID     ref.EventID // monotonic per kernel; preserved across snapshot load
	Cause  ref.Cause
	Links  []ref.EventID // related, not parent: the other messages in an ESM batch
	At     clock.Instant
	Wall   time.Time
	Scope  aws.Scope
	Detail Detail
}

// Detail is the kind-specific payload of a journal event.
//
//sumtype:decl
type Detail interface{ isDetail() }
type APICall struct {
	Op        ref.OperationID
	RequestID ids.RequestID
	Origin    ref.Origin
	Principal string          // rendered principal ARN (journal does not import identity)
	Mode      string          // caller | execution-role | service:<name>, for internal calls
	Resources []aws.ARN       // from Call.Touch
	Outcome   Outcome         // OK | Failed{Identity, Status, Message} | Injected{Rule, Identity}
	Latency   time.Duration   // wall
	TraceHeader string        // X-Amzn-Trace-Id when the request carried one
	Input     Redacted        // generated Redact(); sensitive members never stored
}
type Delivery struct{ From, To aws.ARN; Endpoint string; Mechanism delivery.Mechanism; Attempt int; Outcome DeliveryOutcome; HTTP *HTTPExchange } // Endpoint: an HTTP delivery's host:port, To then zero, and HTTP its {Status, Class, Duration}; Delivered | Filtered{rule} | Retrying{next} | DeadLettered{dlq} | Dropped{reason} | Refused{reason}
type Invocation struct{ Function aws.ARN; Version, Env string; Cold bool; Init, Duration time.Duration; Outcome InvocationOutcome } // OK | FunctionError{Type} | Timeout | ExitError{Code} | OOM | Throttled
type TimerFired struct{ Key clock.TimerKey }
type StateChange struct{ Resource aws.ARN; From, To ResourceState } // ResourceState is a closed string type per service, declared next to the state machine
type FaultInjected struct{ Rule ref.RuleID; Hit, Of int }
type ClockChanged struct{ From, To clock.Mode; Op ClockOp } // freeze | resume | scale | advance | set | restore (a reset with clock)
type AdminAction struct{ Op AdminOp } // Reset{Services, Accounts, Regions, Clock, Faults} | SnapshotSave{Path} | SnapshotLoad{Path} | FaultRuleAdded{Rule} | FaultRuleRemoved{Rules}
type Redrive struct{ From, To aws.ARN; Messages []ids.MessageID; Reason RedriveReason } // MaxReceiveCount{Count} | MoveTask{TaskHandle}; an SQS move between queues, recorded with Tx.Record by the receive or move-task step that moves the messages, never a Delivery
type Advisory struct{ Kind AdvisoryKind; Resource aws.ARN; Text string } // resource policy would deny a delivery; unminted credentials from a function container; shadowed code update under hot reload; a cross-region request s3.crossRegion lenient served; an image function lambda.architecture host runs as another architecture than it declares; an IAM decision under iam.enforce advise or enforce (access-would-deny, access-denied, access-unevaluated, condition-key-unsupplied); a call served without a check AWS runs, such as Block Public Access or KMS's lockout check (check-not-run); an S3 request that looks virtual-hosted under a name that is not a base domain (host-not-base-domain)
type Unclaimed struct{ Method, Host, Path string; Reasons []string }
type Gap struct{ Missed uint64 } // slow stream consumer
```

How causality survives hops:

- Internal calls inherit `Cause{Parent: caller.Event, Trace: caller.Cause.Trace}`; causes are stamped by the pipeline and by `kernel.Write` on effects, never by handler code. A handler that has more to say than its call's event (a dropped EventBridge delivery, S3's cross-region advisory) describes the event and hands it to the kernel: `Call.Record(ctx, scope, detail)` journals it at once, `Tx.Record(scope, detail)` when its write commits, under the cell's lock and before any timer the write arms can fire; either way the kernel stamps the cause.
- State carries causes across time: an SQS message stores the event id of the call that enqueued it; the ESM invocation's parent is the earliest message's enqueue event and the rest are `Links`. The same holds for outbox entries, EventBridge target delivery, S3 notifications and async invoke queues.
- The admin handler records `ClockChanged` and `AdminAction` itself, one for each clock, reset, snapshot save or load and fault rule call that changed state, once the call has done its work, with no cause, no links and the zero scope (ADR 0007); a call that changed nothing, refused or read-only, records nothing. A reset, load or rule addition that fails after it changed state records its events before it answers the error: a reset once it has dropped any service's state, a load that left the state partially loaded. An advance or set records its `ClockChanged` after every event its fired timers recorded; a reset with `clock` records the `restore` `ClockChanged` and then its `AdminAction`; a snapshot load records no `ClockChanged`. Start-up work (`--load-snapshot`, `--persist` restores and checkpoints, preloaded fault rules, `--clock`) records nothing. So a stream consumer such as the web UI sees every reset, load, fault edit and clock move.
- Calls made by function code link to the `Invoke` call that the invocation serves (the parent of the `Invocation` event too), init phase included: each execution environment has its own minted credentials and runs one invocation at a time, so the access key on a request identifies the current invocation (`kernel.Linker`). A call made between invocations roots its own trace; its principal, the execution-role session named after the function, ties it to the function. On Linux bridge and in a container the request's `RemoteAddr` is the function container's own address, which each environment records from its container, so it is a second linking signal: a call from a function container that carries unminted credentials is `kernel.Unminted`, still roots its own trace, and produces an `unminted-credentials` `Advisory` naming the function. Docker Desktop and a remote daemon hide the container's address, and journal none. No SDK cooperation is needed; `X-Amzn-Trace-Id` is stored when present but correctness does not depend on it.

Storage: a bounded ring with indexes by trace, resource ARN, operation and request id. Events hold slices and redacted inputs, so `Append` estimates each event's bytes and eviction is by bytes and by count: 100,000 events or 128 MiB by default, whichever comes first. With persistence on, events also append to `<data-dir>/journal.ndjson` with size-based rotation. A background writer appends to the file, never under the journal's lock; if the disk falls `MaxBytes` estimated bytes behind, the file stops there (a prefix of recording order) and `FileErr` reports the queue-full error (ADR 0007).

Query filters: trace, request id (the key users hold from an SDK error or a log line), service, operation, resource ARN glob, kind, outcome, principal, emulator-time range or event-id range, limit with cursor, or the newest N matches (`Journal.Tail`).

Stream: NDJSON over a chunked response with the same filters, resumable with `?after=<event id>`. A slow consumer gets a `Gap` event, never backpressure on the emulator, and a stream resumed after events the ring has evicted starts with one.

Redaction is generated from `sensitive` plus overlay additions (SigV4 `Authorization`, `X-Amz-Security-Token`), so the journal cannot leak what `slog` cannot. The journal is history, not state: snapshots omit it unless `--include-journal`.

The journal is also a test oracle: conformance and e2e tests assert causal chains (`PutObject -> S3 notification -> SQS SendMessage -> ESM ReceiveMessage -> Invoke -> DeleteMessageBatch`) instead of sleeping.

## 11. Fault injection

```go
package fault

type Rule struct {
	ID      ref.RuleID
	Match   Match
	Phase   Phase   // Request | Delivery
	Action  Action
	Trigger Trigger
}

type Match struct {
	Services   []ref.ServiceID        // empty = any
	Operations []ref.OperationID      // Request phase
	Mechanisms []delivery.Mechanism   // Delivery phase: SNSToSQS, SNSToLambda, S3ToSQS, ...
	Resource   ARNGlob                // over the ARNs the call Touches: "arn:aws:sqs:*:*:orders-*"
	Accounts   []aws.AccountID
	Regions    []aws.Region
	Origin     OriginMatch            // Any | ExternalOnly | InternalOnly
}

// Catalogue is what rule validation reads; the kernel implements it over the registry so fault never imports registry.
type Catalogue interface {
	Errors(op ref.OperationID) ([]awserr.Identity, bool)
	Throttle(svc ref.ServiceID) awserr.Identity
	NewMembers(op ref.OperationID, shape smithy.ShapeID) (awserr.DecodableMembers, bool) // registry.Service.NewErrorMembers
}

type Action interface{ isAction() }
type Error struct{ Shape smithy.ShapeID; Message string; Members Members } // validated against the operation's generated error list plus the generic catalogue; Members is a JSON object, names as modeled
type Throttle struct{}                                   // the service's own throttling identity (overlay throttleError)
type Latency struct{ Wall time.Duration }                // before the handler; wall, so a frozen clock cannot hang it
type AfterCommit struct{ Shape smithy.ShapeID }          // the side effect happens, the client sees the error
type StatusOKError struct{ Shape smithy.ShapeID }        // S3 200-with-error (CompleteMultipartUpload, CopyObject, UploadPartCopy)
type DropDelivery struct{}                               // Delivery phase: the target never receives it
type HTTPStatus struct{ Status int }                     // Delivery phase, HTTP endpoints: the attempt is answered with this status (16)
type HTTPTimeout struct{}                                // Delivery phase, HTTP endpoints: the attempt times out (16)

type Trigger interface{ isTrigger() }
type Always struct{}
type NextN struct{ N int }           // removed after N hits; every SDK retry counts as a hit
type Probability struct{ P float64 } // ChaCha8 stream keyed by hash(global seed, rule id)
```

- Rules are validated at creation: an error shape outside the operation's modeled plus overlay errors is rejected with the list of codes the service really sends; `Throttle{}` resolves to `RequestThrottled` 403 (SQS), `ProvisionedThroughputExceededException` (DynamoDB), `TooManyRequestsException` 429 (Lambda), `SlowDown` 503 (S3) and so on.
- An `Error` rule's `members` set the shape's members beyond its message. They are decoded at creation into the value `Catalogue.NewMembers` returns, through the shape's generated deserializer, so an unknown member or a wrong type is refused; a shape whose service generates no deserializer for it takes none. A hit carries the decoded value (`awserr.WithMembers`). A DynamoDB `TransactionCanceledException` rule must set `CancellationReasons`; each hit pads them with `{"Code":"None"}` to one reason per item of the call, which the binding counts (`kernel.WithItemCount`), a call with fewer items than the rule's reasons does not match, and a rule without a message gets AWS's text listing the codes (`smithy-protocol-tests.md 12.4, 14.9`).
- Hook points: pipeline steps 8 and 10 for every call, internal ones included (`{Service: sqs, Operation: SendMessage, Origin: InternalOnly}` makes SNS-to-SQS delivery fail and drives the SNS retry and DLQ path); the delivery engine for `Phase: Delivery`; the DynamoDB proxy before forwarding, so Local never sees the request. The DynamoDB export, import and reset run outside the pipeline, so they never match a rule (ADR 0014).
- `Store.Evaluate(Hook, MatchInput) Decision` names the hook, not the phase: `BeforeHandler` (step 8 and the DynamoDB proxy: `Error`, `Throttle`, `Latency`), `AfterHandler` (step 10, only after the handler succeeded: `AfterCommit`, `StatusOKError`) and `DeliveryAttempt`. `Decision` is `None | Fail | Delay{Wall, Then} | FailAfterCommit | FailStatusOK | Drop | RespondHTTP | TimeOutHTTP`, each hit carrying `Injection{Rule, Hit, Of}`. `Delay.Then` is evaluated eagerly, so the caller journals its hits even when the client leaves during the hold. Shapes in the `dev.understudy` namespace are never injectable (ADR 0008).
- Typed validators (3.2 `WithValidator`) run before faults, so the SQS limit texts and CloudWatch `InvalidParameterCombination` precede an injected error exactly as generated constraints do.
- Determinism: same seed, same rule set, same call order gives the same hits. Concurrent clients make call order nondeterministic; `FaultInjected{Hit, Of}` makes every hit visible either way.
- SDK retries are surfaced: the CLI warns when a rule targets a retryable code (Terraform's SDK retries up to 25 attempts, `tf-compute.md` 14), and the docs give the fail-fast codes.
- Rules come from the admin API, the CLI, or the config file (preloaded at startup).

## 12. IDs and determinism

`internal/ids` owns every generated identifier: request ids, SQS message ids and receipt handles, SNS message ids, Lambda request ids, ESM UUIDs, upload ids, version ids, SSE-KMS and SSE-C ETags, SSE-C key salts, the ID of an S3 lifecycle rule sent without one, KMS key ids, IAM `AROA`/`ANPA`/`AIDA` ids, minted access keys, EC2 security group and rule ids. The ids of EC2 objects that exist without being created are derived, not drawn (ADR 0018, amendment 2026-12-30). Default source is `crypto/rand`. With `--seed N` each generator kind draws from its own ChaCha8 stream derived from `(seed, kind)`; stream positions are recorded in snapshots. The stdlib `uuid` package cannot be seeded, so UUIDs are formatted from the stream. KMS key material always comes from `crypto/rand`. Map iteration for output always sorts. Drawing from an undeclared kind panics on either source (ADR 0018).

The determinism contract is narrower than "byte-identical", because one client still fans out into concurrent internal work and Lambda runs on wall time. With the same seed, rule set and call order:

- Fault hits are identical.
- Snapshot state sections are byte-identical except a named set of wall-domain fields (STS `Expiration`, persisted as `expiry` by identity's export; Lambda REPORT durations; DynamoDB Local timestamps) and, between runs under different accounts, account ids (ARN and URL accounts, `Account`/`AccountId` members, and minted access key ids, whose whole value is masked when `ids.DecodeAccount` finds an account in it).
- Journals are equal as canonical trace trees: children sorted by kind, operation and resource; event ids replaced by tree positions; request ids and wall-domain values (`Wall`, `Latency`, HTTP exchange and invocation durations) ignored. The emulator time of each event and the call inputs stay, so the clock must be frozen; ADR 0018 (amendment 2026-12-28) lists what differs even then, such as an SNS notification's signature.
- Request ids are not in the contract: client calls, internal deliveries and fired timers draw them from one stream while they run concurrently, so which call gets which can vary. The ids of a client's own calls, request ids included, repeat when it settles between them; a call that overlaps a delivery can draw another id of any kind both mint.

`snapshot diff --normalize` applies the closed normalizer set of `internal/normalize`, which the parity replayer shares (section 19), and masks the manifest's wall readings: a Running or Scaled clock's time, and in every mode a `--persist` checkpoint's `cutWall` (section 13, ADR 0018 amendment 2026-11-13). The journal's `Canonical()` view gives the tree form above and applies the set's `request-id` rule to the failure texts it keeps; golden fixtures never contain raw event ids. There is no single-worker deterministic mode.

## 13. Snapshots and persistence

One deterministic archive: uncompressed POSIX tar (`archive/tar`), entries sorted, mtime 0, uid and gid 0, mode 0644; optional gzip with an empty name and zero mtime. Same state and same understudy version give the same bytes, so snapshots are committable fixtures and diffable.

```
manifest.json                                   format, writer, model pin, clock mode and time, seed and stream positions,
                                                journal.next, section list with schema versions and sha256
faults.json                                     rules with seeds and remaining budgets
services/sqs/000000000000/us-east-1.json        one canonical JSON document per cell (jsonx, Deterministic)
services/s3/index.json                          bucket-name index cell
services/s3/buckets/<bucket>.json               per-bucket metadata, versions, multipart state
services/dynamodb/<account>/<region>.json            shim state: tags, TTL, PITR, table class, SSE, table ids
services/dynamodb/<account>/<region>/<table>.ndjson   items exported by Scan through the proxy, sorted by key
blobs/sha256/<hex>                              object bodies, multipart parts, Lambda code zips
journal.ndjson                                  optional (--include-journal)
```

```go
package kernel

// Stateful is implemented by every service with state (and by outbox). Export does no I/O: it
// serializes to in-memory sections and pins blob references. A test asserts Export -> Import ->
// Export is byte-identical for every registered service, and that Rearm after Import reproduces
// the scheduler. Partitioned implements Export, Import and Reset; services add Rearm and Resources.
type Stateful interface {
	Name() ref.ServiceID
	SchemaVersion() int
	Export() ([]store.Section, error)
	Import(ss []store.Section) error           // refuses a section whose version differs (13, versions)
	Reset(scope ResetScope)
	Rearm(now clock.Instant)                   // timers are derived from state, never stored
	Resources(scope aws.Scope) []Resource
}

// Late is implemented by services whose data is not cell state (DynamoDB items). It runs after the
// cut, outside the gate and outside the pipeline: no fault rules, no journal events of its own.
type Late interface { ExportLate(ctx context.Context) ([]store.Section, error); ImportLate(ctx context.Context, ss []store.Section) error }
```

- Save is two-phase: under the gate's write side every `Stateful` exports to memory and pins its blobs (the consistent cut, microseconds); the gate is released; then `Late` exports run and the tar is written. Load is the mirror: `Late` imports first, then reset-then-import under the gate, then `Rearm`. Nothing does I/O or runs the pipeline under the gate. A write hands its deliveries to the outbox after it leaves the gate, so a save, a load and a reset take the gate's write side through `snapshot.Quiesce`, which first waits up to 5 s of wall time for the effects of committed writes to run, then goes on and reports how many are left.
- The state structs are the schema: every persisted field has a `json` tag; each service declares `const stateVersion = N`. The archive `format` is `0` while understudy is pre-1.0: a section whose version the running binary does not read is refused with a message naming the versions and the binary that wrote it. A service reads its own version and, when it declares an oldest readable version (`snapshot.OlderReader`), every older one down to it, which its import migrates; DynamoDB, Lambda and SES do. From 1.0, a state version change needs a migration with a golden fixture per past version (ADR 0009). A newer `format` is always refused.
- Persisted member names follow the normalizer's naming convention: a `ref.EventID` member's JSON name ends in `EventId`, and a member whose value is an account ends in `Account` or `AccountId`. `snapshot diff --normalize` masks values by these names, so a member that breaks the rule shows up as a difference between every two runs; the only listed exception is SQS's `senderId`, an account only for root senders. A member ending in `AccessKeyId` is masked whole when its value encodes an account (`ids.DecodeAccount`), and STS expiry is masked under both `Expiration` and identity's persisted `expiry`. State that sorts by a masked value sorts by what the mask keeps (identity's export orders keys with `ids.CompareAccessKeys`, which ignores the account). Member-name rules do not apply inside user-keyed maps of strings persisted as `Tags`, `Variables` or `Metadata` (any case), whose keys are the user's; a service that persists another user-keyed map of strings uses one of those names, or the snapshot owner extends `scopeOf` in `internal/snapshot/normalize.go` (`internal/snapshot` package doc).
- Sealed sums in state (message state, ESM state, function state, pool state) serialize through one tagged-union convention in `jsonx`: `{"kind": "<variant>", ...fields}` with a per-sum table; every persisted sum has a rapid round-trip property.
- `jsonx.Codec.Marshal` sorts every object's members, so equal values give equal bytes. A `jsonx.Verbatim` value keeps the order its `MarshalJSON` writes, for a value whose order is part of it: `fault.Members` is an ordered `document.Map`, so a rule with its members reordered is a different rule, and sorting them would make a rule come back from Export then Import unequal to itself. Equal values still give equal bytes. `fault.Rule` is Verbatim because its own `MarshalJSON` already writes that form, sorted but for the members.
- Timers are never saved. Visibility deadlines, `nextFireAt`, deletion dates, ESM state and outbox attempts are state; `Rearm` rebuilds every timer and poller after load. A restart test asserts every re-armable thing fires (MiniStack#889 is the bug this prevents).
- A load into a running server drains Lambda and clears the scheduler before it replaces anything. The drain stops the environments and holds invocations, and no ESM poller starts a step while its function is held. The hold ends, and the pollers are reconciled with the loaded mappings (`RearmPollers`), once the state is imported and before any service's `Rearm` (`snapshot.LoadOptions.BeforeRearm`), because `Rearm` starts work that invokes: SQS wakes the pollers of queues with visible messages, Step Functions invokes the tasks in flight, and the async queue runs its due events. A reset takes the same order, and so does a load that fails before it replaces anything, over the unchanged state. A load at start has no poller running and nothing to drain.
- From the start of a shutdown (`Kernel.Stopping`) no ESM poller starts a step or a receive and no asynchronous attempt starts. An attempt that fails or is cut short from then on leaves its event queued as it was, for `Rearm` to attempt after a restart, and a failed stream batch is not discarded, so the next start reads it again from its checkpoint. An SQS batch received before then has spent its receive (ADR 0023, amendment 2026-12-30).
- Accepted deliveries are state in the outbox, so a save never names deliveries as not captured.
- DynamoDB: under `--persist` Local runs with `-dbPath <dir>/dynamodb` and owns item data; the periodic archive carries shim state only. An explicit `snapshot save` exports items through the proxy (`DescribeTable` plus paginated `Scan`) as `Late` sections; `snapshot load` and `reset` issue `DeleteTable` per scope against the running container, then `CreateTable` plus `BatchWriteItem` from the sections. Local's SQLite files are never copied. These calls never match fault rules and are not journaled; the admin action is (section 10).
- Persistence across restarts is opt-in (`--persist <dir>`): the archive is written atomically to `<dir>/state.snapshot` on graceful shutdown and at every checkpoint (every 30 s of wall time by default, `--persist-every`) whose cut differs from the last saved one, and loaded at startup. A cut differs when its sections, fault rules or runtime head differ; the instant of a Running or Scaled clock, which moves with wall time, does not count, so an idle server writes nothing. A checkpoint's manifest also records the wall instant of its cut (`cutWall`), which an explicit save leaves out, so a restart resumes a Running clock at its offset from wall time (ADR 0009 amendment 2026-11-11); `snapshot diff --normalize` masks it (section 12). Blobs live in `<dir>/blobs` and the archive references them, so the blobs the archive on disk names stay pinned until a newer archive replaces it. Every blob an archive names is on disk before the archive is moved into place; a blob stored since then may not be, and a restart deletes the blobs its archive does not name before it stores any. There is no write-ahead log: a crash loses at most one checkpoint interval. The data dir is `flock`ed so two `serve` processes cannot share it. Archives saved through the admin path form live in `<dir>/snapshots`, which cannot reach the lock, the state file, the blobs or DynamoDB Local's files. With `--tls` the listener's key is kept as `<dir>/tls.key` (0600), and its two certificates with the CA's that issued them as `<dir>/tls.crt`; the CA's key is never stored (ADR 0013, amendment 2026-12-30). They are reused while they match each other and exactly what the build issues, and are valid for at least another day of wall time; otherwise new ones replace them, with a warning naming why.
- Archive size: one setting, `snapshotMaxBytes` (`--snapshot-max-bytes`, `UNDERSTUDY_SNAPSHOT_MAX_BYTES`), caps every archive, counted as the uncompressed tar: `snapshot save` and `PUT /snapshots` uploads, `--load-snapshot`, and the `--persist` load and checkpoint. The default is 1 GiB, accepted from 1 MiB to 4 GiB. 4 GiB is also the bound `snapshot inspect` and `diff` read with, so every archive a server writes can be inspected. Writes enforce the cap through `snapshot.WriteOptions.MaxBytes`, so no path writes an archive its own load would refuse. `snapshot.Read` holds an archive in memory, so the setting also bounds a load's memory.
- `understudy snapshot diff a b [--normalize]` compares archives section by section and prints resource-level differences; `--normalize` applies the normalizer set of section 12.

## 14. Lambda runtime

### 14.1 Execution: understudy hosts the Runtime API (ADR 0010)

Each execution environment is one container from AWS's official base image (or the user's image) with `AWS_LAMBDA_RUNTIME_API=<gateway-ip>:<env-port>`; `/lambda-entrypoint.sh` then execs the runtime directly instead of starting the RIE (`containers.md` findings 1 to 3). The RIE never sets `X-Amz-Function-Error`, crashes on concurrent invokes, hard-codes the invoked ARN and fakes memory; images built from non-AWS bases have no RIE at all. Functions still run the official runtime interface clients in the official base images; only the server of `2018-06-01` differs.

`service/lambda/runtimeapi` (about 600 lines of `net/http`): `GET /2018-06-01/runtime/invocation/next` blocks and always sends `Content-Type: application/json` (the Python RIC segfaults without it), `Lambda-Runtime-Aws-Request-Id`, `Lambda-Runtime-Deadline-Ms` (wall epoch ms), `Lambda-Runtime-Invoked-Function-Arn` (real account, region, qualifier), `Lambda-Runtime-Trace-Id`, client context and `Lambda-Runtime-Invocation-Id`; `/response` and `/error` answer 202, read chunked bodies and the `Lambda-Runtime-Function-Error-*` trailers from `r.Trailer`; any `/error` becomes `X-Amz-Function-Error: Unhandled`; `/init/error`, exit before the first `/next`, `die` and `oom` events map to AWS-shaped payloads (`Runtime.ExitError` wording, `Sandbox.Timedout` text); a reply that names an invocation other than the running one gets `400 InvalidInvocationId`; after a timeout or an abandoned invocation the runtime's replies get no answer until its Runtime API closes (14.6; ADR 0010, second amendment of 2026-12-28).

### 14.2 Pool

```go
package pool

type EnvState interface{ isEnvState() }
type Starting struct{ Elapsed func() time.Duration } // from Clock.Stopwatch: monotonic wall time, never emulator time
type Reserved struct{}                               // leased to one caller that has not dispatched yet
type Busy struct{ Invocation ids.LambdaRequestID }   // running one invocation for its leaseholder
type Idle struct{ Elapsed func() time.Duration }
type Draining struct{ Reason DrainReason }  // closed: IdleExpired | NewGeneration | Evicted | Reset | Shutdown | Abandoned | Deleted
type Faulted struct{ Cause FaultCause }     // InitFailed{Type} | Crashed{Code} | OutOfMemory | TimedOut | WrongArchitecture{Declared, Host}
type Gone struct{}

// Key is a hash of everything in the container spec. Any config or code update bumps the
// function generation, as does a change of the minted names in the function's account and
// Region (14.5); idle environments of old generations drain at once.
type Key struct{ Function aws.ARN; Version string; Generation uint64; SpecHash [32]byte }
```

`Starting -> Reserved -> Busy -> Idle -> Reserved ... -> Draining -> Gone`, and `Starting|Reserved|Busy|Idle -> Faulted -> Gone`. Exclusive reservation; one in-flight invocation per environment; concurrency by more environments. Start semaphore (default 16), per-function idle cap `max(4, CPUs)`, global cap with LRU eviction, idle timeout on wall time (default 10 minutes). Concurrency limits (account 1000, reserved concurrency) are checked before container work and return the 429 shape. Removal is `POST /kill` (SIGKILL), then the Runtime API listener is removed from the lookup table, then `DELETE ?force=1&v=1`: a runtime that outlived its listener would print an error into the function's log (14.6), and a container deleted before its listener closes could leave a late request to an environment the pool no longer tracks. Environments that go together are removed up to 16 at once. `DeleteFunction` drains the environments of the function, or of the one version it names. A reset or snapshot load drains every environment of the accounts and Regions it covers, asked of the pool by scope (`pool.InScope`) before and after it waits for the running invocations, not by the function versions known to have one: an invocation that was preparing its code when its version's slots were retired puts its environment into the pool afterwards. Crash detection comes from one Docker `events` subscription filtered by instance label, with `wait` as a fallback. The exit fails the invocation the runtime took. A runtime can also answer an invocation and then exit (Node.js on an uncaught exception, Go on a panic), and its environment looks warm until the exit arrives; an invocation leased to it that it never took runs in another environment, and the exiting one's log stream gets no line of it (`lambda-api.md 9.6`).

### 14.3 Code and images

Zip functions extract once per `CodeSha256` into a content-addressed directory under `os.Root`: names must be `filepath.IsLocal`, symlink entries rejected, total and per-entry sizes capped (262,144,000 unzipped), modes normalized (`bootstrap` 0755), `//go:debug zipinsecurepath=0` in `main` as a second layer. Mounted read-only at `/var/task` via `HostConfig.Mounts` (never `Binds`, which silently creates host directories as root). When understudy runs in a container or the path is not daemon-visible, it falls back to tar copy without `ReadonlyRootfs`. A function's layers are extracted the same way and copied, in the order the function lists them, into one merged tree keyed by their digests in that order, a later layer's file replacing an earlier one's; it is mounted read-only at `/opt` (under tar copy, uploaded there after the code), and no search path is set, since the base images and runtimes search the layer directories themselves (`lambda-destinations-layers.md 8.1, 8.2, 11.5`). A zip function's runtime base image is pulled on its first invoke, not at `CreateFunction`: the control plane works without Docker (`docs/guide/lambda.md`). A container-image function's image is pulled at `CreateFunction` (state `Pending` until present), never on first invoke, single-flight, with `platform`, digest recorded; local tags are resolved first and understudy's ECR has no registry (its repositories hold no images, and the launcher never asks it), so an ECR URI that is not present locally fails with an error that says to build or tag the local image as that URI. A failed pull (offline, registry error) moves the function to `State: Failed` with `StateReasonCode: ImageAccessDenied` or `InvalidImage` and a message naming the image and the Docker error, so Terraform fails fast instead of waiting for its timeout. Runtime base images are pinned per understudy release in `internal/service/lambda/launcher/images.go` (tag plus digest), re-pinned to the day's index digests by `scripts/repin-runtime-images` when `prepare-release.yml` prepares the release; `understudy images pull [--runtime R]` pre-warms them for CI. `Architectures` is honoured: the container is created for the declared platform; an `exec format error` or exit 126 becomes a function error that names the declared and host architectures, and `doctor` reports binfmt availability. Under `lambda.architecture: host` (default `strict`) an image function whose image is present locally only for the Docker daemon's architecture runs on it: `EnsureImage`, told `HostToo`, reports the image's own architecture, which is what the container's platform, the pool key and the exit diagnosis use, while `Architectures` stays as declared. That effective architecture is derived each time the image is resolved, at deployment and at invoke, and never saved; the deployment journals one `architecture-substituted` advisory (ADR 0010, amendment 2026-12-29).

Container spec: `Env` from the reserved set (`lambda-api.md 12.7`) plus minted execution-role credentials, `AWS_ENDPOINT_URL` as an IPv4 literal, `AWS_EC2_METADATA_DISABLED=true`, `TZ=:UTC`; `Memory = MemorySwap`, `PidsLimit`, `nofile` ulimit, `LogConfig` json-file with rotation, labels (section 20), `Tty=false`, no `AutoRemove`, `CapDrop: ["ALL"]`, `no-new-privileges`, read-only code mount, writable `/tmp` as an unsized anonymous volume (removed with the container). A tmpfs would count its pages against the container's memory limit, and the local volume driver sizes only tmpfs volumes, so `EphemeralStorage` is validated against Lambda's range but not enforced (`launcher/doc.go`).

### 14.4 Hot reload

An execution-layer overlay invisible to the control plane: the API keeps reporting the deployed `CodeSha256` and `LastModified`, so a second `terraform plan` stays empty. Enabled by `understudy lambda hot-reload <function> <dir>`, by the config file (`lambda.hotReload`), or by the LocalStack-compatible `hot-reload` bucket: CreateFunction and UpdateFunctionCode with `S3Bucket` `hot-reload` and an absolute directory as `S3Key` store the directory as the function's code (directory code, a third variant beside zip and image code, carried by snapshots) instead of fetching from S3. Such a function reports a placeholder `CodeSha256`, the SHA-256 of the path, not the contents, and its invocations run under a binding of the directory that the Execution keeps in step with the state after every call that changes code and after a reset or snapshot load. The Lambda API may be reachable by more callers than the admin API (`checkExposure`), so the bucket's directory passes the admin binding's checks (absolute, a directory, owned by the user understudy runs as, under `lambda.hotReloadRoots` when set); a refused directory answers `InvalidParameterValueException` naming the check, and nothing is stored. AWS has no such bucket: it is understudy's extension. The watcher polls mtimes and sizes every 300 ms with a 300 ms quiet period; a change bumps the overlay generation and the next invoke cold-starts. With understudy in a container, the directory is the path as understudy's container sees it; host paths are not translated through the container's mounts. Only `doctor` checks shared paths, and only on Docker Desktop: it warns when a directory `lambda.hotReload` declares is outside Desktop's default shared paths; the banner checks none, and Colima is not a detected topology. An active overlay wins over `UpdateFunctionCode` until it is removed; the update is stored and reported by the API as usual and the journal records an `Advisory` that the overlay shadows it.

### 14.5 Networking (ADR 0011)

```go
package topology

// Topology is the detected container networking environment.
//
//sumtype:decl
type Topology interface{ isTopology() }
type LinuxBridge struct{ Gateway netip.Addr }                  // listener on the gateway IP; ExtraHosts localhost:host-gateway
type DockerDesktop struct{}                                     // functions are handed Desktop's documented host.docker.internal address, 192.168.65.254 (ADR 0011, amendment 2026-11-06)
type RootlessDocker struct{ HostAddr netip.Addr }               // host loopback blocked by default; unsupported, with a specific error
type Podman struct{ Rootless bool; Gateway netip.Addr }         // rootless is unsupported (ADR 0011)
type InContainer struct{ Network string; Self netip.Addr }      // function containers and DynamoDB Local join understudy's network
type Remote struct{ Daemon, Self netip.Addr }                    // tcp:// daemon on another host; listeners on Self, code copied in (ADR 0011, amendment 2026-10-14)
```

The topology is detected once, at first Lambda use. The container listener (the topology's address, main port, created on demand) serves the AWS API but not the admin API; per-environment Runtime API listeners bind the same address on ephemeral ports. Neither binds `0.0.0.0`.

- Linux bridge and Podman: `ExtraHosts: ["localhost:host-gateway"]` makes `localhost:<port>` URLs minted on the host (Terraform outputs, queue URLs in message bodies) reachable from functions (`lambda-runtime-contract.md 6.2` option D). Rootful Podman is best effort with `doctor` checks.
- Docker Desktop: no container listener is created. Desktop forwards a container's connection to `host.docker.internal:<port>` to the host's loopback, so the main listener and the per-environment Runtime API listeners bind `127.0.0.1`. The address handed to functions must still be an IPv4 literal (path-style S3 in every SDK), so it is Desktop's documented address for `host.docker.internal`, `192.168.65.254` (ADR 0011).
- `InContainer`: the main listener binds `0.0.0.0` inside the container (the published port is the exposure control, see 18). Function containers and DynamoDB Local attach to understudy's own network and are addressed by container IP.
- Rootless Docker and rootless Podman are unsupported and fail with a specific error.
- Every topology: one more `ExtraHosts` entry per minted name of the function's account and Region (each function URL host, each `execute-api` host of both API Gateway services), at the address `AWS_ENDPOINT_URL` names, so a function calls those URLs as minted. The names are part of the launch spec: creating or deleting a URL or API gives each function there one cold start. Lambda reads the API hosts through `lambda.MintedNames`, which the server binds (ADR 0011, amendment 2026-12-29).

A missing first `GET /next` within the 10 s init limit is the diagnostic for an unreachable listener: the error names the address handed to the container, the detected topology and the three likely causes. CI tests the Linux bridge and, by running the smoke test inside the image, `InContainer`; Docker Desktop is not tested in CI ([ROADMAP](ROADMAP.md)).

### 14.6 Logs

One `logs?follow=1&timestamps=1` stream per environment, opened right after start, demultiplexed and written to `/aws/lambda/<function>` stream `YYYY/MM/DD/[<version>]<env-id>` through the overlay-declared internal operation `logs.PutLogEventsInternal` (`Internal{Via: LambdaLogs}`, `AsExecutionRole`, bypassing the client time windows), stamped with emulator time. `INIT_START`, `START`, `END`, `REPORT` are synthesized with wall-measured durations and a settle barrier after `/response` so the last lines land in the right invocation and in `LogType: Tail` (`containers.md` finding 9). The log group is created on first invocation, never on `CreateFunction`; `CreateLogGroup`, `CreateLogStream` and `PutLogEvents` are recorded against the execution role so the generated policy contains the basic-execution actions. An invocation creates a group a client deleted again; output cut between invocations is written only to a stream that exists. A runtime never reports the end of its own environment, as on AWS, which ends one with SIGKILL (`lambda-api.md 9.7`): the pool kills it before its Runtime API closes (14.2), and the Runtime API leaves a runtime whose invocation timed out unanswered until then. The output of a killed container is read to its end, however late the daemon delivers it; what arrives after the settle barrier follows `REPORT`. Only a container Docker fails to kill has its stream muted instead. A reset or snapshot load waits up to 10 s for the drained containers' output to end and a second for their batches to be written into the state it replaces, and withdraws the rest (`Target.Withdrawn`), so none reaches the new state.

### 14.7 Invoke, async, state machine, function URLs

- RequestResponse answers 200 with `X-Amz-Executed-Version`, DryRun 204, and Event 202 into a per-function async queue on the emulator clock. `X-Amzn-RequestId` always. Limits: 6 MB sync, 1 MB async (`lambda-api.md` finding 4; not 256 KB).
- The async queue retries after 60 s and 120 s on function errors; throttles and 5xx requeue with 1 s to 5 min backoff for up to 6 h (`lambda-events.md 8`). A settled invocation's destination record or dead letter is a `Deliver` effect (16). The queue lives in the Lambda execution layer's own per-scope cells rather than the Lambda cell: it is a `Stateful` of its own with `ServiceID` `lambda-async`, listed beside `lambda` in snapshots, resources and reset, and a reset of `lambda` empties it too through the execution layer's `Drain`.
- Function state and `LastUpdateStatus` are final before the mutating call returns (`Active`, `Successful`) in every clock mode by default; `lambda.stateTransitions: clock` restores `Pending -> Active` and `InProgress -> Successful` on the emulator clock with a 10 ms delay and the exact `ResourceConflictException` for updates inside the window, for SDK-waiter tests.
- Docker unavailable: the control plane keeps working (Terraform applies cleanly); Invoke answers 501 NotImplemented, which no SDK retries, naming the Docker endpoint tried and `understudy doctor`.
- Containers keep running between invocations (AWS freezes the sandbox); background work between invocations belongs to no invocation and roots its own trace under the function's execution-role session. Environments are not paused through the Engine API.
- Function URLs: `http://<url-id>.lambda-url.<region>.localhost:<port>/` (host-header routed; the provider derives `url_id` from the first label) with the path fallback; served by the raw operation `lambda.InvokeFunctionUrl` (IAM `lambda:InvokeFunctionUrl`) so it is journaled, faultable and covered; payload v2.0 builder and response inference per `lambda-events.md 7`; `NONE` auth evaluates the resource-policy statements because the 403 `{"Message":null}` with `x-amzn-ErrorType` is observable; every response is buffered whole, a `RESPONSE_STREAM` URL's stream included, whose posted content type says whether it opens with a prelude (`lambda-events.md 7.5`).

### 14.8 Event source mappings

One poller per enabled mapping, tracked work (`Kernel.Go(InvocationRunning)`) that never parks inside the pipeline: it waits on the queue's `WaitKey`, through a `kernel.Subscription` so the wake itself is tracked work until the poll is armed (section 16), and on the batching-window timer, then calls `ReceiveMessage` through `kernel.Invoke` with `WaitTimeSeconds: 0` as `AsExecutionRole` (so the access recorder attributes `sqs:ReceiveMessage`, `DeleteMessage` and `GetQueueAttributes` to the role). Per cycle: receive up to `min(BatchSize, 10)` per call and loop until `BatchSize`, the batching window (emulator time) or 6 MB; window 0 invokes as soon as a message is visible (the 20 s long-poll floor is not modeled). Filters run before invoke with `ruler` under the Lambda allow-list; non-matching messages are deleted without invoking. Partial batch response per `lambda-events.md` Implications 12 (empty, `null`, `{}` or empty list is full success; any malformed or unknown `itemIdentifier` is full failure); deletes go through `DeleteMessageBatch` so the journal links receive, invoke and delete; redrive comes from SQS `maxReceiveCount`. FIFO: one in-flight batch per group; a batching window is refused at create and update (`Batching window is not supported for FIFO queues`). Control plane returns 202 with `State: Enabled` final before the call returns by default (`lambda.stateTransitions: clock` restores `Creating`, `Enabling`, `Deleting`); responses carry `FunctionResponseTypes: []` and `MaximumBatchingWindowInSeconds: 0` and omit unset `ScalingConfig` and `FilterCriteria`. Mappings survive function deletion but stop invoking, with a journal event saying why.

A mapping on a DynamoDB stream (`lambda-stream-sources.md 12.5`) shares that lifecycle with a stream reader (`esm_stream_poller.go`). An idle reader waits on the stream's `shardlog.WaitKey`, which every append wakes, so it reads a record as soon as it arrives and a quiet stream never holds a settle; AWS's polling rates (4 per second for DynamoDB) become the delay before a retry, `lambda.esm-stream.retry-delay`. Each shard has its own checkpoint, batching window and failed batch waiting for a retry, so a failing batch pauses its own shard only (`lambda-stream-sources.md 5.1`). A step visits the shards in turn, starting after the one the last step invoked: it reads a shard through an `esm.StreamSource` (`DescribeStream`, `GetShardIterator`, `GetRecords` through `kernel.Invoke` as `AsExecutionRole`) from the shard's checkpoint, batches into the generic `esm.Batch` until `BatchSize`, the shard's batching window (which opens when the reader starts and when each invocation of the shard's batch ends) or 6 MB of serialized event, invokes the first batch that is due synchronously `AsPlatform`, and on success moves that shard's checkpoint past the batch. One poller and one call per step mean one invocation at a time per mapping, where AWS has one batch of each shard in flight at once; the coverage note says so. A shard left with nothing to read, or waiting for its window or retry, is not read again before then unless a record arrives on it: a Kinesis put wakes the `shardlog.ShardWaitKey` of each shard it wrote to before the stream's key, and the step the stream's wake asks for reads the shards whose keys it finds woken, so the reads a record costs do not grow with the shard count. A wake that names no shard (a DynamoDB stream's, which has one shard, or a deleted stream's) and a change to the mappings have every shard read again. A read that fails, other than by finding the stream gone, pauses its shard alone: the shard is read again after its own backoff, a second doubling to five minutes, and the others are read meanwhile. `MaximumRetryAttempts`, `MaximumRecordAgeInSeconds` and `ReportBatchItemFailures` follow the 5.2, 5.3 and 5.5 recordings; a discarded batch sends `esm.FailureRecord` to its SQS or SNS destination through the outbox (`ESMToSQS`, `ESMToSNS`, 16) as the execution role. Checkpoints are Lambda state, so they survive snapshots and a disable and re-enable; a checkpoint behind the 24-hour trim drops the lost records, journals it and resumes at `TRIM_HORIZON`; a stream that is gone stops the reader with a journal entry and the mapping stays `Enabled`. Every checkpoint move is a journaled `StateChange` on the mapping's ARN.

A mapping on a Kinesis data stream is the `esm.KinesisStream` kind: the same reader with its own `StreamSource`. `service/kinesis` keeps each shard's records in a `shardlog.Shard`, with the data in the blob store, and issues `shardlog` `Opaque` iterators. A stream mapping is a pull, never a `delivery.Target`. A mapping on any other source answers 501.

## 15. DynamoDB Local integration (ADR 0014)

DynamoDB is the one service that proxies rather than implements. It still uses the generated `dynamodbapi` package: every request is decoded and validated so the journal, faults, access recorder and Coral-grammar validation run, then the original bytes are forwarded through a `RawHandler`.

- Container: one `amazon/dynamodb-local` pinned by digest (`sha256:ff89bd48ff32cd8d9be5fee8873b65b8854dc408f1afe881be6eb00247bc0dab`, 3.3.1; ECR Public mirror as fallback, same digest), pulled at first use, never bundled, re-tagged or patched. Args `-jar DynamoDBLocal.jar -port 8000 -disableTelemetry` plus `-inMemory` (default) or `-dbPath /data` (persistence); env `DDB_LOCAL_TELEMETRY=0` (only the literal `0` works). Published on `127.0.0.1:0` where the host cannot route to container addresses (Docker Desktop, rootless engines), addressed at its default-bridge IP on a Linux bridge or rootful Podman, or attached to understudy's network and addressed by container IP when the topology is `InContainer` (ADR 0014, amendment 2026-10-14); labeled, memory-bounded. Started in the background at `serve` when the image is present, otherwise on first call with a bounded wait.
- Licence (ADR 0014 amendment of 2026-10-14): no acceptance gate. DynamoDB runs by default; the first start of DynamoDB Local logs one line saying DynamoDB is served by Amazon DynamoDB Local under Amazon's licence terms, with the licence URL. The config state is one sum type, `Enabled | Disabled`; `dynamodb.enabled: false` turns the service off, and its calls then answer 501 naming that setting, as they do while Docker is disabled. The CLI never prompts. The image is never bundled, mirrored, re-tagged, saved, pushed or patched, and understudy is never offered as a hosted multi-user service with Local behind it.
- Isolation: the forwarded `Credential=` is rewritten to `<account>/<date>/<region>/dynamodb/aws4_request` so Local partitions by `(account, region)` natively; only regions from understudy's validated table are forwarded (they become file names under `-dbPath`).
- Before forwarding, understudy answers what Local gets wrong (`error-matrix.md` finding 6): malformed JSON (`com.amazon.coral.service#SerializationException` 400), missing or bad target (`UnknownOperationException` 400), wrong Content-Type (404 XML), missing auth, request too large, generated validation. Unsupported operations are `NotImplemented` before Local sees them. Empty bodies are forwarded as `{}`; `Accept-Encoding` is forced to `identity`.
- Shims (typed state per `(account, region, table)` in `service/dynamodb`): tags (seeded from `CreateTable.Tags`), TTL spec (never forwarded, so Local's wall-clock sweeper stays off), PITR describe and update (`TableNotFoundException` for missing tables), `WarmThroughput {12000, 4000, ACTIVE}`, `TableClassSummary`, `SSEDescription`, `TableId` injected on table descriptions (without `WarmThroughput` Terraform hangs about 2.5 minutes), the table's `OnDemandThroughput` maximums, which Local drops on the next `UpdateTable`, kept in them and each maximum that is not set left out (`dynamodb-local.md 6.1`), every index of an on-demand table described with a capacity of 0, where Local keeps the old one (`dynamodb-local.md 6.2`), `DeleteTable` reporting `DELETING`, `UpdateTable` with only shim-owned fields answered locally.
- Responses: operations whose outputs carry ARNs or `awsRegion` are rewritten through a `jsontext` value tree (`arn:aws:dynamodb:ddblocal:000000000000:` to the caller's scope), `message` casing normalized, Local's wall-clock timestamps (`CreationDateTime`, `LastUpdateToPayPerRequestDateTime`) replaced from instants the shim stores on the emulator clock, Local's `LatestStreamArn` and `LatestStreamLabel` replaced by understudy's stream's, `x-amz-crc32` recomputed over the final bytes; everything else passes through byte-identical with Local's checksum. Local's message texts that clients match are translated through a small table before the checksum is recomputed, starting with `ResourceNotFoundException` ("Cannot do operations on a non-existent table" becomes "Requested resource not found: Table: <name> not found"), which Terraform keys on for `DeleteTable` (`dynamodb-local.md 4.2, 7.1`).
- TTL sweep is a timer kind on the emulator clock whose callback starts tracked work: `Scan` with `#ttl <= :now` following `LastEvaluatedKey`, then `DeleteItem` conditioned on the attribute still being expired, so a concurrent refresh wins. Admin hook `POST /_understudy/v1/dynamodb/ttl-sweep` runs it now. Its deletes have the Origin `Internal{Via: DynamoDBTTL}`, so their stream records, alone of all records, carry the service `userIdentity`.
- Table names are forwarded verbatim: Local is case-insensitive, so the shim rejects a `CreateTable` whose name collides case-insensitively with an existing table in the same scope with `ResourceInUseException`, listed in coverage as `aws-differs: dynamodb-local`. Passthrough stays byte-exact for every operation, PartiQL included, with one exception: an `UpdateTable` that takes an on-demand table back to `PROVISIONED` is encoded anew without the index updates that repeat the capacity Local still stores, which Local refuses and AWS describes as 0 (`dynamodb-local.md 6.2`). A request with nothing to leave out keeps the client's bytes.
- Streams (ADR 0014 amendment of 2026-10-26, `dynamodb-streams.md 11.1`): understudy owns the stream log, one per `(account, region, table)`, a single `internal/shardlog` shard. After every forwarded write to a stream-enabled table (PutItem, UpdateItem, DeleteItem, BatchWriteItem, TransactWriteItems, the PartiQL writes, the TTL sweeper's deletes) the feed drains Local's shard from its saved position before answering, holding the table's stream lock across forward and drain (multi-table writes lock in table-name order; PartiQL writes lock every stream-enabled table of the scope, so no statement is parsed). Each record keeps Local's keys, images, `SizeBytes` and `eventName` and takes the write's admission instant, understudy's sequence number and a seeded `eventID`; a failed drain is retried and journaled, never dropped. A write already sent to Local when its client goes away is still waited for and drained, for up to 3 seconds, less than a shutdown waits for the calls it ends. Local's Streams API is never proxied: the DynamoDB Streams registry service (signing name `dynamodb`, ADR 0019) is built from the DynamoDB service and serves `ListStreams`, `DescribeStream`, `GetShardIterator` and `GetRecords` from the log, with HMAC iterators that expire after 15 minutes and records trimmed at 24 hours on the emulator clock. Stream labels are minted by the shim on the emulator clock and saved with each stream's records; after `snapshot load` the re-created table's new Local stream is mapped to the restored stream, whose label is unchanged (ADR 0009 amendment of 2026-10-27).
- Faults inject `ProvisionedThroughputExceededException`, `ThrottlingException`, `TransactionConflictException` (which Local never raises).
- Known gaps (no throughput enforcement, sequential `Scan` segments) are coverage entries marked `aws-differs: dynamodb-local`; a stream's single shard is the DescribeStream entry's `aws-differs: understudy`. A permanent integration test runs the pinned image with understudy's exact arguments on an `--internal` network and asserts zero DNS lookups and connections.
- Local's stream retention is its own, 24 hours on the wall clock: it refuses a read behind the oldest record that young. The feed reads a refused position again from `TRIM_HORIZON` and skips what it already copied, so a stream whose last record is a day old keeps feeding. A record Local trimmed while no drain of its table succeeded for a day is the one way a record is lost. It is never invented, and it is logged when a drain kept failing that long in one server run, not when a restart came in between (`dynamodb-streams.md 8.4`).

## 16. Cross-service delivery

```go
package delivery // leaf types; the payload lives in the target variant

// Target is where a delivery goes, with its payload.
//
//sumtype:decl
type Target interface{ isTarget() }
type SQSQueue struct{ ARN aws.ARN; Body string; Attributes []MessageAttribute; GroupID, DedupID, TraceHeader string } // TraceHeader: the AWSTraceHeader system attribute
type LambdaFunction struct{ ARN aws.ARN; Qualifier string; Event []byte; Invocation InvocationType } // Event | RequestResponse (ESM uses Invoke directly, not the outbox)
type SNSTopic struct{ ARN aws.ARN; Message string; Attributes []MessageAttribute; Subject, GroupID, DedupID string }
type EventBus struct{ ARN aws.ARN; Entries []EventEntry }           // events:PutEvents, exactly 1 entry; EventEntry.Forwarded is the envelope and hop mark of an event a bus target forwards; DLQ under EventsToEvents and SchedulerToEvents only
type StateMachine struct{ ARN aws.ARN; Input, Name string }        // states:StartExecution of a state machine, version or alias; SchedulerToStates and EventsToStates only
type S3Object struct{ Bucket, Key string; Body []byte }             // s3:PutObject; takes no DLQ
type HTTPEndpoint struct { // POST through internal/egress
	URL                  url.URL
	Kind                 HTTPKind // Notification | SubscriptionConfirmation | UnsubscribeConfirmation
	Headers              []HTTPHeader
	Body                 []byte
	DeadLetterAttributes []MessageAttribute // a raw notification's attributes, sent with its dead letter only
}

type Mechanism uint8 // closed: SNSToSQS | SNSToLambda | S3ToSQS | S3ToSNS | S3ToLambda | EventsToLambda | EventsToSQS | EventsToSNS | EventsToEvents | SNSToHTTP | LambdaToSQS | LambdaToSNS | LambdaToLambda | LambdaToEvents | LambdaToS3 | ESMToSQS | ESMToSNS | CloudWatchToSNS | CloudWatchToLambda | SchedulerToLambda | SchedulerToSQS | SchedulerToEvents | SchedulerToSNS | SchedulerToStates | EventsToStates; EventsToEvents, LambdaToEvents and SchedulerToEvents deliver to EventBus, LambdaToS3 alone to S3Object, SchedulerToStates and EventsToStates to StateMachine, SNSToHTTP alone to HTTPEndpoint

type Request struct {
	Source    aws.ARN
	SourceAccount aws.AccountID // the aws:SourceAccount the delivery sends; zero when it sends none
	Mechanism Mechanism
	Target    Target
	Policy    RetryPolicy // SNSManaged | EventBridgeTarget{MaxAge, MaxAttempts} | S3Notification | SNSHTTP{phase counts, delay targets, BackoffFunction} | None
	DLQ       *aws.ARN
	Sender    *LambdaSender // {Role, Carries: DestinationRecord | DeadLetter}; set for the Lambda and ESM mechanisms alone, which run as the execution role
	As         Principal            // ExecutionRole{Role, RoleID, Session}; the Scheduler mechanisms, which run as a session of the schedule's execution role, and EventsToEvents and EventsToStates when the target has a RoleArn (iam-enforcement-surfaces.md 8.4)
	Invocation *SchedulerInvocation // {ScheduleARN, TargetARN, Scheduled, ExecutionID, Template, OnPermanent}; the Scheduler mechanisms alone: each attempt's payload is rendered from it
	AlarmAction *AlarmAction // {StateUpdated, Published}; CloudWatchToSNS alone: its Outcome goes back to CloudWatch for the Action history item
}
```

```go
package outbox // the engine: a Stateful service with one cell per scope

type Entry struct {
	ID       ids.DeliveryID
	Request  delivery.Request
	Attempt  int
	NextAt   clock.Instant
	Cause    ref.Cause
	Accepted clock.Instant
	Seq      uint64 // the order the outbox took deliveries in, drawn under the cell lock
	Order    uint64 // kernel.Delivery.Order: drawn in the producing write's commit, under the source cell lock
	Jitter   uint64 // seeds an EventBridge target's retry jitter; 0 for other policies
	Running  bool   // an attempt is in flight; this process's claim, never saved
}
```

Deliveries to one SQS FIFO queue with one `GroupID` form a lane, attempted one at a time in `Order` order, the commit order of the writes that produced them, `Seq` breaking ties: only the first pending one is armed, a retry keeps the lane blocked, and a terminal outcome arms the next no earlier than itself (`sns.md 10`). The kernel hands deliveries over after the source cell unlocks, so a later commit's delivery can reach the outbox first; a head is not attempted until every delivery numbered before it has been handed over (`Kernel.HandedOver`), and one that arrives late takes the head back, at once while the head has no attempt in flight and otherwise when that attempt ends or is to be retried. A group on a standard queue is a fair-queue tenant label and forms no lane (`sqs.md 8.5`); deliveries outside a lane run concurrently. The state keeps each lane in order beside the entries, so a FIFO delivery costs the same whatever the backlog; the order follows from the entries, so a snapshot omits it and a load rebuilds it.

A `Deliver` effect is an outbox insert the kernel performs before the source call returns, so an accepted delivery is state the moment SNS returns a `MessageId`; the insert arms the attempt timer. Attempts, backoff and DLQ routing run on the emulator clock with jitter drawn from the seeded source, so `clock advance` replays a retry storm deterministically. A due attempt is tracked work (`DeliveryAttempt`) stamped `At = due` that calls the target through `kernel.Invoke` as `AsService{name}` (as `AsExecutionRole{Role}` for a Lambda delivery, whose resource-policy advisory is skipped) with `Origin Internal{Via}`, is subject to `Phase: Delivery` rules, emits a `journal.Delivery` event whose parent is the source event, and removes the entry on a terminal outcome. `Rearm` restores every pending attempt after a snapshot load. A reset or load retires the outbox cells it replaces, and an attempt claimed from a retired cell, queued behind the running one or held by a latency rule of either phase, makes no further call, target or dead letter: a dropped delivery reaches nothing created after the reset, and a loaded one is sent by the attempt `Rearm` arms. So that a delivery whose write committed first is in a cell they retire, both wait up to 5 s for the pending effects of committed writes before they take the gate, as a save does (`snapshot.Quiesce`, 13). The attempt's check and its call are two steps, since the call takes the gate the reset holds, so the kernel asks again on the attempt's behalf (`Target.Withdrawn`): when a `Phase: Request` latency's hold on the call ends, and at the handler's `Write`, under the gate's shared side, where no reset can come between the answer and the write. A withdrawn call changes nothing. What the outbox then reports to CloudWatch of an attempt it recorded, an alarm action's outcome or a failed SNS delivery, is a second write, withdrawn by the same rule (`Call.WithdrawWhen`). Only work already under way outside a `Write` when the reset lands, a function a synchronous invoke waits for or a POST to an HTTP endpoint, is not recalled. Client-side failures (queue or function missing) go straight to the DLQ; filtered messages never reach a DLQ. Fan-out order is deterministic (subscription or target creation order).

Authorization of a delivery depends on `iam.enforce`. Under `off`, before each attempt the access recorder checks the target's stored resource policy with `access.AdviseWith` and journals a `policy-would-deny` `Advisory` when it would not allow the delivery in AWS (SNS to a queue without a `sqs:SendMessage` statement for the topic, EventBridge to a function without `lambda:InvokeFunction` permission); the delivery is still attempted. Under `advise` and `enforce` the attempt is a call that step 8 decides like any other (a Lambda delivery as its execution role), with `aws:SourceArn` and the `aws:SourceAccount` the producer sends (`delivery.Request.SourceAccount`: the topic's account, the bucket owner's, the alarm's, the rule's to a function, queue or topic, none to an event bus or state machine; iam-enforcement-surfaces.md 8.1). A CloudWatch alarm's publish to a topic alone also carries `aws:SourceOwner`, the alarm's account, which a topic's default policy is conditioned on; `authz.SourceOwner` derives it from the call, for the request context the enforcer builds and for the advice of `off`, so no stored delivery holds it (iam-enforcement-surfaces.md 7.2, ADR 0022). Under `enforce` a refused attempt fails with the target's denial, which is never retried: it goes to the DLQ when one is set (an EventBridge dead letter's `ERROR_CODE` is `NO_PERMISSIONS`) and is dropped otherwise (iam-enforcement-surfaces.md 8).

Stored policies are read through `authz.PolicyProvider`, which each service with resource policies implements: the SQS queue's and SNS topic's `Policy`, the S3 bucket policy (for the bucket and its objects), the Lambda function's permissions, the KMS key policy, the Secrets Manager secret's policy and the IAM role's trust policy (iam-enforcement-surfaces.md 12.2). `internal/server` finds the providers by interface among the collected services and routes each read by the target ARN's namespace.

A service's own housekeeping is not an `AsService` call. S3's check that each notification destination exists (`sqs:GetQueueUrl`, `sns:GetTopicAttributes`, `lambda:GetFunction` at `PutBucketNotificationConfiguration`) is not the test message AWS sends each destination at configuration (iam-enforcement-surfaces.md 8.3). That message needs the same grant as a delivery, so it adds no requirement beyond the delivery's action. understudy checks no destination policy at configuration, where AWS refuses a destination whose policy does not admit S3 (12.4); under enforce the `s3:TestEvent` delivery and each notification are decided at delivery instead, and a refused one is dropped (`s3.notification.delivery-denied`), as `PutBucketNotificationConfiguration`'s coverage note states. DynamoDB's TTL sweep is the service's own deletion (dynamodb-local.md 5.1). Both run as `AsPlatform`, so they are journaled as `platform:<name>`, step 8 never asks about them, they are never advised, and the access record, `GET /iam/usage` and the `resourcePolicies` of `GET /iam/policy` leave them out. An S3-to-SQS notification therefore lists `sqs:SendMessage` alone.

An `EventBus` or `S3Object` attempt is one `events:PutEvents` or `s3:PutObject` through `kernel.Invoke` like the others; an `EventBus` delivery carries one entry, and a failed entry is retried or not as `API_PutEventsResultEntry` classes its code. An `HTTPEndpoint` attempt is the only delivery that leaves the process: it POSTs through `internal/egress` on its own goroutine, off the attempt sequencer, since it waits on the network. Egress refuses, before anything is sent, any scheme but `http` and `https`, any name under an AWS partition suffix, the `aws` top-level domain or `execute-api.com` (in the URL or anywhere in its CNAME chain), metadata, link-local, unspecified and multicast addresses, and understudy's own listeners. A host must match the producer's allow-list, `<service>.<feature>.allow` (empty by default); a DNS-name entry never reaches loopback, which only `localhost` or an IP literal entry lists, but may reach a private address; a `localhost` entry reaches only loopback. Every address is checked after resolution and the checked address is the one dialed, with no proxy, no redirect followed, verified TLS, a bounded response read and one deadline on the clock's wall time (`sns-http-delivery.md 7.2-7.4`, ADR 0015 amendment of 2026-10-26). 429, 5xx and a failed exchange retry; every other answer, 3xx and 4xx included, delivers (`sns-http-delivery.md 6.1`, SNSH-05; connection-level failures stay UNVERIFIED, SNSH-24); a header that frames the request is refused at `Enqueue`; a refusal is journaled `Refused{reason}`, never retried or dead-lettered, and the `Delivery` event names the endpoint's host and port instead of an ARN. SNS `http` and `https` subscriptions deliver through it to the hosts `sns.httpDelivery.allow` lists; the server also refuses its own listeners, read at each check, and a `tcp://` Docker Engine.

SNS to HTTP (`SNSToHTTP`, `sns-http-delivery.md 8.2`) is the one mechanism that delivers to an `HTTPEndpoint`, and `Kind` names what it carries. `Subscribe` of an `http` or `https` endpoint enqueues a SubscriptionConfirmation due at the commit instant, so it goes out on a frozen clock; `Publish` enqueues a Notification for each confirmed subscription its filter policy admits and skips a pending one, holding nothing for it; an unsigned GET of `UnsubscribeURL` enqueues an UnsubscribeConfirmation. Only a Notification takes a DLQ, whose message is the stored body with `DeadLetterAttributes` as SQS message attributes; the two confirmations never go to one (`sns.http.control-dlq`). SNS resolves the `SNSHTTP` policy when it enqueues, from the subscription's `DeliveryPolicy` over the topic's `http` defaults over the system default of 3 retries at 20 s (`sns-http-delivery.md 6.2`). `SNSHTTP.Delay` gives each retry's delay by phase, every backoff function stepping linearly without jitter (`sns.http.backoff-curves`, `sns.http.retry-jitter`), and a retry is due that long after the failed attempt ended on the emulator clock; retries resend the stored bytes. `throttlePolicy.maxReceivesPerSecond` is stored by SNS and never reaches the outbox: a burst of 10 at rate 1 was not paced on AWS and the pacing above it is unrecorded (`sns-http-delivery.md 6.4`, SNSH-20). The delivery-phase actions `http-status` and `http-timeout` answer an attempt without calling egress, on the outbox sequencer, so attempts they answer keep their firing order; an injected timeout's retry runs from the end of the 15-second deadline it stands for. Each attempt's `journal.Delivery` carries `HTTP{Status, Class, Duration}`. The bodies' `SigningCertURL`, `SubscribeURL` and `UnsubscribeURL` are on the TLS listener (`https://localhost:<port>`) while it serves, so AWS's validators can fetch the certificate, and otherwise on the calling client's endpoint, or on `localhost` at the client's port when the client addressed an AWS name, which an exposed listener or an S3 base domain can answer; never on an AWS host (`sns-http-delivery.md 8.3`). Since a service may not import egress, `sns.Options.AWSName` carries `egress.IsAWSName` in.

| Path | Trigger | Target operation | Retry and failure |
|---|---|---|---|
| SNS -> SQS | Publish (after response) | `sqs:SendMessage`, envelope or raw; FIFO keeps group and dedup ids | AWS-managed policy (3 immediate, 2 at 1 s, 10 exponential 1 to 20 s, 100,000 at 20 s); missing queue to subscription DLQ at once |
| SNS -> Lambda | Publish | async `Invoke` with `Records[0].Sns` | Lambda async retries after acceptance |
| SNS -> HTTP/S | Subscribe (SubscriptionConfirmation), Publish (Notification), an unsigned `UnsubscribeURL` (UnsubscribeConfirmation) | signed POST through `internal/egress` to a host in `sns.httpDelivery.allow` (none by default) | the DeliveryPolicy's phases, every backoff linear (`sns-http-delivery.md 6.3`), its `throttlePolicy` stored and not applied; a Notification to the RedrivePolicy DLQ; a refusal journaled, never retried |
| SQS -> Lambda | ESM poller cycle | sync `Invoke`, then internal `DeleteMessageBatch`, both `AsExecutionRole` | visibility timeout; DLQ by `maxReceiveCount` |
| SQS -> SQS (DLQ) | the receive attempt that exceeds `maxReceiveCount` | inside SQS | no journal event of its own: the receive's event names both queues, and the moved message's enqueue event is the receive, so what its delivery leads to descends from it |
| EventBridge -> Lambda, SQS, SNS, Step Functions | schedule timer or `PutEvents` | async `Invoke`, `SendMessage`, `Publish`, `StartExecution` named `<event id>_<uuid>` as a session of the target's `RoleArn` (`stepfunctions-api.md 10.1`), with `Input`, `InputPath`, `InputTransformer` | stored target retry policy; unknown bus drops with 200 and a journal entry |
| S3 -> SQS, SNS, Lambda | object commit (`Deliver` effect) | `SendMessage`, `Publish`, async `Invoke` with `Records`; `s3:TestEvent` to SQS and SNS on configuration | async; per-key monotonic `sequencer` |
| S3, Secrets Manager, SQS (SSE) -> KMS | synchronous, before the caller's lock | `GenerateDataKey`, `Decrypt`, `Encrypt` as `AsCaller` (forward access, `iam-sts-kms.md 5.8`), `Via: KMSForward` | journaled as KMS calls, faultable; recorded against the caller so the generated policy carries `kms:GenerateDataKey` and `kms:Decrypt`; for a delivery into an encrypted queue the caller is the delivering service, the call carries the delivery's `aws:SourceArn` and `aws:SourceAccount`, and the key's policy is listed as one the delivery needs |
| Lambda -> Logs | container log stream | internal `PutLogEventsInternal` as `AsExecutionRole` | none |
| Lambda -> SQS, SNS, Lambda, EventBridge, S3 | an asynchronous invocation settling (`Deliver` effect in the write that removes the event) | the invocation record to an on-success or on-failure destination: `SendMessage` with `AWSTraceHeader`, `Publish`, async `Invoke`, `PutEvents` (source `lambda`), `HeadBucket` then `PutObject`; the event as invoked to the dead-letter queue or topic with `ErrorCode`, `ErrorMessage`, `RequestID`; all as `AsExecutionRole` | none: one attempt; a FIFO target is never called; a failure is journaled with `DestinationDeliveryFailures` or `DeadLetterErrors` (`lambda-destinations-layers.md 4.6, 5.4, 11.3`) |
| CloudWatch alarm -> SNS, Lambda | a state change, by evaluation on the emulator clock or `SetAlarmState`, while `ActionsEnabled` (`Deliver` effect in the transition's write) | `Publish` of the notification JSON with its `Subject` (FIFO topics get group and deduplication ids), async `Invoke` of the alarm event; the state change event goes to the default bus through `PutServiceEventInternal`, not the outbox (ADR 0015 amendment of 2026-10-30) | none: one attempt, no DLQ; a missing topic or function is journaled and dropped (`cloudwatch-alarms.md 12.4`); an SNS action's outcome goes back to CloudWatch for its `Action` history item (ADR 0015 amendment of 2026-11-13) |
| S3 -> EventBridge | an object commit in a bucket whose notification configuration has an `EventBridgeConfiguration` | the `Object Created`, `Object Deleted`, `Object Tags Added`, `Object Tags Deleted` or `Object Retention Updated` event on the default bus of the bucket owner's account and the bucket's Region, through `PutServiceEventInternal` as `AsPlatform` `s3.amazonaws.com`, `Via: S3Notification`, admitted at the commit instant, queued in commit order by `internal/serviceevent`, not the outbox (`s3.md 13.3`) | none: one attempt; a failed send is logged and dropped; no multipart part or abort event |
| Parameter Store -> EventBridge | a committed create, overwrite, label or delete | the `Parameter Store Change` event on the default bus through `PutServiceEventInternal` as `AsPlatform` `ssm.amazonaws.com`, `Via: SSMParameter`, queued in commit order by `internal/serviceevent`, not the outbox (`ssm-parameters.md 9.2`) | none: one attempt; a failed send is logged and dropped |
| Step Functions -> EventBridge | a Standard execution starting (`RUNNING`) or ending (`SUCCEEDED`, `FAILED`, `TIMED_OUT`, `ABORTED`), in a call or on a timer | the `Step Functions Execution Status Change` event on the default bus through `PutServiceEventInternal` as `AsPlatform` `states.amazonaws.com`, `Via: SFNExecution`, admitted at the instant of the change, queued in commit order by `internal/serviceevent`, not the outbox (`stepfunctions-api.md 6.7`) | none: one attempt; a failed send is logged and dropped. A reset or load of Step Functions withdraws the events not yet on the bus (`Target.Withdrawn`) |
| Scheduler -> Lambda, SQS, SNS, EventBridge, Step Functions | the `scheduler.fire` timer at a schedule's due instant (`Deliver` effect in the write that moves its plan) | async `Invoke`, `SendMessage` (FIFO with `MessageGroupId`, no dedup id), `Publish` without `Subject`, `PutEvents` of one entry, `StartExecution` named after the invocation's execution id; the `Input` template with the four context attributes rendered before each attempt; all as a session of the execution role, with no resource-policy advisory (`scheduler.md 14.4`) | the target's `RetryPolicy` as `EventBridgeTarget`; client-side errors dead-lettered at once (`scheduler.retry.permanent-errors`); the dead letter is the payload, a bus target's included, cut to 262,144 bytes, with the String attributes of `scheduler.md 7.2`; a missing or refusing DLQ drops and journals (14.5) |

Synchronous integrations are calls, not deliveries: the caller waits for the answer, so they use `kernel.Invoke` directly and never the outbox or its retry engine.

- Step Functions (Standard workflows): `service/sfn` runs the pure `asl` engine's steps as emulator-clock timers. A Lambda Task is a synchronous `kernel.Invoke` of Lambda's `Invoke` as the execution role (`Via: SFNTask`), made from tracked work that the `sfn.invoke` timer starts. Retry and Catch belong to the engine. From the start of a shutdown (`Kernel.BeginStop`, before the listeners close and the environments end) no task is invoked and a failed answer is discarded, so the checkpoint saves the task in flight and `Rearm` invokes it again; a result is still applied (ADR 0023).
- API Gateway: the raw operations `apigatewayv2.InvokeApi` (HTTP APIs) and `apigateway.InvokeRestApi` (REST APIs, a second registry service on the same signing name with a disjoint route table, ADR 0019) serve the execute-api claims (4.1). A Lambda proxy integration is a `kernel.Invoke` (`Via: ViaAPIGateway`); a REST `MOCK` integration runs in process. An integration understudy stores but does not run answers 501 when reached (21).
- CloudWatch: an evaluation of an alarm on an `AWS/SQS` queue count or the oldest message's age reads the queue through `cloudwatch.QueueSampler`, which the server binds to SQS. It is a read inside a timer callback, not an operation, so it is neither invoked nor journaled (ADR 0015 amendment of 2026-12-29).
- SNS metrics: the outbox tells CloudWatch of each failed SNS delivery through `outbox.NotificationReporter`, which the server binds to it, and CloudWatch stores a point of `AWS/SNS` `NumberOfNotificationsFailed` in a write of the attempt's own call, not an operation (ADR 0015, second amendment of 2026-12-29).

Envelope and event builders are pure functions with golden fixtures and rapid properties, owned by the producing service: `service/sns/envelope` (SQS envelope with the recorded key order, the three HTTP bodies and their headers, FIFO variant without signature fields, Lambda `Records[0].Sns` casing; one RSA key per account-region, persisted, cert at `SigningCertURL`), `service/s3/notify` (`eventVersion 2.6`, URL-encoded key, unquoted `eTag`, `sequencer`), `service/events/envelope` (version `0`, second-precision `time`, `InputPath` and `InputTransformer`), `service/cloudwatch/alarm` (the alarm notification and event), `service/lambda/destination` (the invocation record and dead letter), `service/sqs` (shared attribute MD5).

The shared `ruler` engine serves EventBridge patterns, SNS filter policies (behind SNS's operator allow-list and limits) and ESM filters, compiled once to a typed pattern ADT at configuration time. The four Ruler-versus-doc conflicts (`matching-engines.md 10`) are fidelity switches, default Ruler, strict compile errors for malformed `$or` shapes.

Settling: the kernel's work tracker counts a closed `WorkKind` set: `EffectPending`, `DeliveryAttempt`, `AsyncInvokeQueued`, `InvocationRunning`, `TimerDue`, `ImagePull`, `WakePending`. Parked waiters never count: a client long poll, an idle ESM poller waiting on its `WaitKey`, a journal stream. `GET /_understudy/v1/settle?timeout=30s` returns when all are zero or names what is still pending grouped by kind; in Running mode it ignores timers not yet due.

A waiter whose reaction to a wake starts work is not parked once it is woken, and the hop from the wake to that work must not be a gap settle can answer in. Such a waiter holds a `kernel.Subscription` (`Kernel.Subscribe(ctx, key)`, then `Run(react)` on its own goroutine) instead of calling `Waiters.Wait`: every `Wake` of the key, whether a write's `Tx.Wake`, a timer handler's or a `Rearm`'s after a load, counts one `WakePending` before `Wake` returns, on the waking goroutine and so while the waker's own work still counts, and the count is released when the reaction returns, by which time it has armed its timer or started its tracked work. Wakes that arrive before a reaction starts are one; a subscription whose context ended counts nothing. The subscribers are the ESM pollers, each on its queue's or stream's key, and their supervisor, on the key every mapping transition and `RearmPollers` wake (14.8). A waiter that answers its own caller when woken, a client long poll, stays on `Waiters.Wait` and is never counted: its caller is still waiting for the answer.

## 17. Admin API and CLI (ADR 0017)

Mounted at `/_understudy/v1/` on the main listener; JSON both ways; errors `{"error": {"code", "message", "hint"}}` where `code` is a closed `admin.ErrorCode` (`invalid_request`, `not_found`, `conflict`, `condition_not_met`, `unavailable`, `internal`) mapped to CLI exit codes in one table in `admin`. A non-loopback main listener requires `Authorization: Bearer <admin token>` on every admin endpoint unless the listener is `Exposed{ContainerPublished}` (18). The container listener exposes only `GET /health` and `GET /clock`. `GET /health` answers `503` with `{"ready": false, "waiting": [...]}` until every service is constructed and the listener accepts, then `200`; readiness is what `--ready-file`, Testcontainers wait strategies and `understudy health --wait` key on. Every 2xx answer to `POST /clock`, `POST /reset`, `POST` or `PUT /snapshots`, `PUT /faults/{id}` or `DELETE /faults[/{id}]` journals a `clock-changed` or `admin-action` event (10).

| Endpoint | Purpose |
|---|---|
| `GET /health` | version, uptime, per-service status (enabled, disabled with reason, degraded), Docker and DynamoDB Local status, model pin, the container topology (`admin.Topology`), the bound main listener and the clock as `GET /clock` reports it |
| `POST /reset` | all state, or `{"services":[], "accounts":[], "regions":[]}`; drains Lambda environments; clock and faults kept unless asked |
| `GET /clock`, `POST /clock` | read; `{"op":"freeze"|"resume"|"advance"|"set"|"scale", "by":"90s", "to":"...", "factor":60}`; returns timers fired |
| `GET /faults`, `PUT /faults/{id}`, `DELETE /faults/{id}`, `DELETE /faults` | rules; PUT validates against the operation's catalogue |
| `GET /journal/events` | query with cursor pagination; `request_id=` is a filter; `tail=N` answers the newest N matches in one page, oldest first, and is refused with `limit` or `cursor` |
| `GET /journal/stream` | NDJSON stream, same filters, `?after=<id>` |
| `GET /journal/traces/{id}` | causal tree by trace id or by `request_id=`; `?canonical=1` returns the normalized tree of section 12 |
| `POST /snapshots` (archive out), `PUT /snapshots` (archive in) | save and load; with `--persist` also `{"path": ...}` under `<data dir>/snapshots`, apart from the lock, state file, blobs and DynamoDB files |
| `GET /snapshots` | with `--persist`, every regular file under `<data dir>/snapshots` by path (`path`, `bytes`, `modified` in file-system time), leaving out a save's in-flight temporary file; `503 unavailable` without persistence |
| `GET /ui/session` | `{"valid": true}` when the call carries this run's web UI secret in `Understudy-UI-Session` (20) |
| `GET /resources` | every resource ARN by service, account, region with a short state summary |
| `GET /coverage?format=json|markdown` | registry coverage, protocol compliance results, fidelity switches; overlay evidence and parity results only in the offline report (`docs/coverage.md`, `understudy coverage`), since the binary does not carry the overlay files or `internal/parity/baseline.json` |
| `GET /iam/usage`, `GET /iam/policy?principal=` | access record; least-privilege policy. Contract: one statement per `(service, resource)` with exact ARNs, except that a segment understudy mints renders as the narrowest wildcard matching every AWS-form id (KMS `key/*`, Secrets Manager `secret:<name>-??????`, SNS subscription `<topic arn>:*`, Lambda `event-source-mapping:*`, the log streams Lambda creates `log-group:<group>:log-stream:*`, DynamoDB stream labels `table/<name>/stream/*`, API Gateway API ids `/apis/??????????` and `/restapis/??????????`, an HTTP API's route, integration and deployment ids and a REST API's resource and deployment ids `*`, also inside `/tags/<encoded ARN>`, EC2 `security-group/*` and `security-group-rule/*`), and `*` only for an action of the called service whose call named no resource of it (the first use of an `alias/aws/<service>` alias, which creates that AWS managed key, is authorized and recorded on the key it creates, iam-sts-kms.md 5.4); an action the document grants on `*` without a condition is left out of every other statement, one it grants without a condition on a minted wildcard is left out of a statement on an exact ARN the wildcard matches, and a statement left with no action is dropped (the record itself is unchanged); policy rule (ADR 0004 amendment): the primary action always; same-prefix secondaries when the binding declares them used for the input (`kernel.WithActions`, or none with `kernel.WithoutSecondaryActions`, at the bind site or later through `kernel.Declare`), and the whole generated list for a binding that declares neither (a known over-grant); each action on the resources step 8 pairs it with (4), plus each pair a handler asked through `kernel.Authorize`; other-prefix actions only on a touched resource of their service; `sts:GetCallerIdentity` never, since it needs no permission; a use the resource's own policy grants the caller (`kernel.GrantedByResource`: a service's forward access to its AWS managed key) stays in the usage and out of the policy; S3 object operations touch object ARNs, which the access record keeps, and the usage and policy render, as `<bucket>/*`, so the record grows with buckets rather than keys; calls the edge refused at authentication (sigv4 verify) are not recorded, since on AWS they never reach authorization; failed calls that were not injected are recorded, because the application's handled failures need permissions too; a separate `resourcePolicies` section lists the resource-policy requirements deliveries would need (target ARN, service principal, action, source ARN, and the `aws:SourceAccount` the delivery sends when it sends one) |
| `POST /iam/evaluate` | decide `(action, resource)` pairs for a principal as advise and enforce would, under every mode, journaling nothing: `{"principal", "identityPolicies"?, "requests": [{"action", "resource"}]}`, where `identityPolicies` replaces the principal's identity-based policies for that evaluation (`[]` is none); each result has the decision (`allowed`, `implicitDeny`, `explicitDeny`, the simulator's spellings), the policy type and ARN that decided it, the denial message and the unsupplied condition keys. No CLI command |
| `GET /settle?timeout=` | wait for quiescence; `pending` grouped by `WorkKind` on timeout |
| `POST /lambda/functions/{name}/hot-reload` | bind a host directory |
| `POST /lambda/images/pull` | pre-warm pinned runtime images |
| `POST /dynamodb/ttl-sweep` | run the TTL sweep now |
| `GET /sns/subscriptions/{arn}/token` | read a pending confirmation token |
| `GET /ses/messages` | the messages SES recorded instead of sending them, oldest first, across accounts and Regions: filters `account`, `region`, `messageId`, `from`, `to` (any recipient), `since` (RFC 3339 emulator time), paged by `limit` (1 to 1000, default 100) and `cursor`; `{"messages", "next", "evicted"}`, where `evicted` counts what the store dropped at 10,000 per account and Region (ses.md 11.2) |
| `DELETE /ses/messages` | delete what the same filters, without `limit` and `cursor`, select; `{"deleted": n}`. The send quota's `SentLast24Hours` is not changed |

Unversioned AWS-visible URLs under `/_understudy/` (outside `/v1`): SNS `SigningCertURL`, unsubscribe and confirm links, Lambda code links, the function URL and execute-api path fallbacks. ADR 0020 lists every sub-prefix, who controls its content and the headers it is served with.

The web UI is a static page under `/_understudy/ui/` on the main listener and the TLS listener, never the container listener: `internal/server/ui` serves the build of `ui/` embedded in the binary, `index.html` with `Cache-Control: no-cache` and the content-hashed assets as immutable, every answer with ADR 0020's headers and no token check, since a navigation cannot send one and the files hold no secret. The page follows the journal (`GET /journal/stream`, then `GET /journal/events?tail=500`, deduplicated by id; after a dropped stream, `GET /journal/stream?after=<id>` with the newest id a stream delivered, so the server replays what it missed or starts with a `Gap`), rebuilds trace trees from the events as they arrive, and calls `/resources`, `/faults`, `/clock`, `/iam/usage`, `/iam/policy` and `/coverage` with the session header (20); an `admin-action`, `clock-changed` or `fault-injected` event makes it refetch the views that event changes. The stream is read with `fetch`, not `EventSource`, because the session header must travel with it. `ui/` reads the admin API only, through the boundary readers in `ui/src/wire.ts`, so a new view is a new reader and panel over an existing endpoint. The page renders a journal kind it has no label for generically; the label table itself is generated (section 2).

The CLI is a thin client of `admin.Client`. Non-interactive always; `--output text|json` on every command; `--endpoint` or `UNDERSTUDY_ENDPOINT` (default `http://127.0.0.1:4566`); exit codes 0 success, 1 operation failed, 2 usage, 3 emulator unreachable, 4 condition not met (settle timeout, health not ready), 5 admin token missing or rejected; every error names what failed and the next command to try; every `--help` has examples. The command tree, abbreviated (each `--help` is authoritative, and `docs/configuration.md` carries `serve --help` verbatim):

```
understudy serve [--config FILE] [--listen 127.0.0.1:4566] [--persist DIR] [--load-snapshot FILE] [--seed N]
                 [--clock running|frozen|frozen@RFC3339] [--clock-scale F] [--sigv4 parse|verify]
                 [--iam-enforce off|advise|enforce] [--iam-assume-role strict|lenient]
                 [--ready-file PATH] [--log-format json|text] [--log-level L]
understudy health [--wait 30s]
understudy settle [--timeout 30s]
understudy reset [--service S] [--account A] [--region R] [--clock] [--faults]
understudy clock now | freeze | resume | advance 15m [--settle] | set 2026-12-31T23:59:00Z | scale 60
understudy faults list | add [--service S] [--operation O] [--resource GLOB] [--account A] [--region R] [--origin any|external|internal]
                       [--phase request|delivery] [--mechanism M] (--error SHAPE [--message TEXT] [--members JSON] | --throttle | --latency D
                       | --after-commit SHAPE | --status-ok SHAPE | --drop | --http-status CODE | --http-timeout) [--next N | --probability P]
                       | remove ID | clear | load FILE
understudy journal [--trace ID] [--request-id ID] [--service S] [--operation O] [--resource ARN] [--errors] [--since 10m] [--follow]
understudy journal trace (ID | --request-id ID) [--canonical]
understudy snapshot save FILE [--gzip] [--include-journal] [--on-server] | load FILE | inspect FILE | diff A B [--normalize]
understudy resources [--service S] [--account A] [--region R]
understudy coverage [--service S] [--format text|markdown|json] [--switches] [--overlays DIR] [--parity FILE]     # offline from the registry when no server is up
understudy iam usage [--principal ARN] | iam policy --principal ARN
understudy ses messages [--to ADDR] [--from ADDR] [--message-id ID] [--account A] [--region R] [--since RFC3339] [--limit N]
understudy lambda hot-reload FUNCTION DIR
understudy images pull [--runtime R]
understudy env [--sdk go|python|js|cli|terraform] [--format sh|fish|dotenv|github]
understudy doctor
understudy cleanup
understudy version
```

`--ready-file PATH` writes `{"endpoint", "pid"}` once listening; with `--listen 127.0.0.1:0` parallel CI jobs are trivial. The startup banner prints the endpoint, the `env` block, the admin URL, the web UI URL with this run's session secret in its fragment (`ui        <endpoint>/_understudy/ui/#s=<secret>`; attribute `ui` in the JSON form), enabled services and warnings (`*.localhost` does not resolve here; Docker not reachable).

## 18. Configuration

Precedence: flags > `UNDERSTUDY_*` environment > JSON config file (`--config`, or `understudy.json` in the working directory) > defaults. JSON because it needs no dependency; parsed strictly (unknown keys are errors naming the key and the closest valid one) into a typed `config.Config` at the boundary. Durations are Go duration strings, times RFC 3339.

```go
package config

type Config struct {
	Listen      Listen         // Loopback{AddrPort} | Exposed{AddrPort, Auth: Token{Secret} | ContainerPublished}; default Loopback 127.0.0.1:4566
	TLS         TLS            // Off | SelfSigned{Listen}
	Persistence Persistence    // Ephemeral | Dir{Path, SaveEvery}
	Snapshot    Snapshot       // MaxBytes: every archive, saved, uploaded, loaded or checkpointed
	SigV4       SigV4Mode      // ParseOnly | Verify
	Seed        *uint64
	Clock       ClockStart     // Running | Frozen{At} | Scaled{Factor}; a running clock starts at wall time
	Accounts    Accounts       // default account, static keys
	Regions     []aws.Region   // additions to the real-name table
	Docker      Docker         // DockerSocket{Path} | DockerTCP{Addr} | DockerTLS{Addr, CertDir} | DockerDisabled
	S3          S3             // BaseDomains (names that resolve to loopback, and any DNS name with a Listen beyond loopback); CrossRegion: AWS | Lenient
	Lambda      Lambda         // Network: Auto | Bridge{Gateway} | Disabled; StartConcurrency; IdleTimeout; MaxEnvironments; StateTransitions; Architecture: Strict | Host; HotReload; HotReloadRoots
	SQS         SQS            // DeletedRecently: Ignore | Enforce
	SNS         SNS            // HTTPDelivery: Allow (egress allow-list), CABundle
	SES         SES            // VerifiedIdentities; ProductionAccess
	IAM         IAM            // AssumeRole: strict | lenient; Enforce: off | advise | enforce
	DynamoDB    DynamoDB       // Mode: Enabled | Disabled; MemoryLimit
	Journal     Journal        // Capacity (events); MaxBytes; File
	Faults      []fault.Rule   // preloaded
	Log         Log            // slog level; JSON or text
	// also DockerLabels, ReadyFile, LoadSnapshot and the Warnings that serve logs and doctor reports
}
```

The invalid combinations are unrepresentable: a non-loopback listener without a token cannot be constructed, and `ContainerPublished` is accepted by the boot validation only in a container with its own network namespace, outside Kubernetes (the published port is then the exposure control; the banner warns and documents `-p 127.0.0.1:4566:4566`). The token guards only the admin API and the AWS API verifies no signature by default (`sigv4: parse`), so `Token` is built only with `--allow-unauthenticated-aws-api`, which accepts the AWS API as open to every peer that reaches the listener; the server repeats the check (`server.AWSAPIUnauthenticated`). Defaults worth defending: port 4566 and account `000000000000` so existing `AWS_ENDPOINT_URL=http://localhost:4566` setups work unchanged; `Lambda.Network: Auto` binds the container listener only once an environment is needed and only on the topology's address; body caps per operation, not global.

## 19. Testing strategy

Shape conformance, behavioral tests and recorded parity are reported separately, never summed.

| Layer | Where | Runs in | Proves |
|---|---|---|---|
| Generator golden tests | `internal/codegen` | `go test` | model fragments to expected Go; unknown traits fail; generate twice, compare |
| Model example tests | generated `examples_gen_test.go` | `go test` | every model example decodes and validates |
| Protocol compliance | `internal/protocoltest` | `go test` | codecs, bindings and error writers against the official corpus (6.4); per-protocol pass, skip, fail counts feed coverage |
| Codec and engine properties | per package, rapid | `go test` | round trips for every codec; CBOR never panics on mutated input (all 65536 half-float patterns); form index permutations; `aws-chunked` encode and decode over random chunkings with and without trailers; checksums streaming equals one-shot and combine equals whole; Ruler invariants (array and scalar intersection, rule-order independence, numeric never matches strings); log pattern algebra (complement, commutativity); schedule expressions; input transformer output parses; SigV4 sign-then-verify; listing pages concatenate to the unpaginated listing; `encoding-type=url` round trip; SQS MD5 vectors |
| Fuzz targets | `Fuzz*` in the parsers' packages, `internal/api` and `internal/auth` | `go test` on their seeds; `-fuzz` by hand (`CONTRIBUTING.md`, Test layers) | no input makes a parser panic or allocate out of proportion to its size; accepted input holds what an independent reader finds in it; every codec against a client written from the Smithy specifications; SigV4 against a second signer written from AWS's documentation |
| Service semantics | `internal/service/*` | `go test`, `synctest.Test` via `kerneltest` | AWS-observable behavior on the emulator clock through `kernel.Invoke`: visibility, redrive, FIFO group blocking, dedup, long polls, TTL, retention, schedules, deletion windows, key states; rapid `StateMachineActions` for the SQS queue (interleaving receive, delete and change-visibility against timer state), the DynamoDB TTL shim and the Lambda pool against a fake launcher; golden vectors from research (SQS MD5, CBOR G01 to G24, checksum vectors, Coral texts, Ruler seeds, Logs vectors); identifier-form fanout (name, `name:qualifier`, partial ARN, full ARN, other-region and other-account ARN) and create-then-get echo per resource type |
| Policy generation | `internal/access` and the smoke test | `go test` | the generated policy for a function role contains `AWSLambdaSQSQueueExecutionRole` and `AWSLambdaBasicExecutionRole` actions after an ESM-driven invoke; the policy for an SSE-KMS workload contains `kms:GenerateDataKey` and `kms:Decrypt` |
| Budgets | `just budgets` | CI | the ceilings in 5.7 |
| Benchmarks | `internal/server/bench_*_test.go` and per package | `just bench-check`; CI `budgets` job | each benchmark sets up and does the work it is named for; no figure is gated |
| Wire goldens | `internal/edge/testdata` | `go test` | exact request lines real SDKs send (Go snapshots, botocore forms, `?uploads` vs `?uploads=`, `x-id`) route to the same operation; `httptest.NewTestServer` inside bubbles |
| Parity replay | `internal/parity` over the `scenario.json` files in `testdata/parity` | `go test` | real AWS exchanges replayed against an in-process server, re-signed as the masked account's root under both `--sigv4 parse` and `verify`, in recorded order with setup calls, clock advances and bound ids; status, error code and message, selected headers and the whole body compared, hidden only by a per-field waiver or the closed, named normalizer set of `internal/normalize` (request and host ids, timestamps, account and masked identities, credentials, receipt handles, bound values); each step's outcome and each settled claim a ratchet over `internal/parity/baseline.json`. awsJson and awsQuery only: REST (S3, Lambda) and Docker steps are skipped with the reason |
| Snapshot round trip | per service | `go test` | random state, save, load, save, byte-identical; `Rearm` reproduces the scheduler |
| Real-client conformance | `conformance/{go-sdk,python-boto3,js-sdk-v3,aws-cli}` | each suite's `run.sh` via `scripts/sealed`; CI `conformance` job | Go v2, boto3, JS v3 and the AWS CLI against a served binary, under `--sigv4 parse` and, for all but go-sdk, `verify` (`conformance/README.md`); DynamoDB runs unless opted out explicitly (`CONFORMANCE_DYNAMODB=0`), and every skip is listed in the run's summary |
| Terraform | `conformance/terraform` | its `run.sh` via `scripts/sealed`; CI `conformance` job | per service at provider 6.68.0: apply, a no-change plan, an update, destroy, then a check that the state is empty and understudy holds nothing in the service's account; one account per service |
| End to end | `conformance/e2e-pipeline` | its `run.sh` via `scripts/sealed`; CI `conformance` job | the event-driven pipeline (S3, SNS, SQS, Lambda, EventBridge, DynamoDB, KMS, Secrets Manager, Logs) through the Go SDK on a frozen clock: journal causal chains, fault rules, destinations, snapshots |
| Serverless patterns | `conformance/patterns` | its `run.sh` via `scripts/sealed` | AWS serverless-patterns projects applied through Terraform as their READMEs run them |
| IAM loop | `conformance/iam-loop` | its `run.sh` via `scripts/sealed` | the aws-cli and go-sdk suites as an IAM user: record under `--iam-enforce advise`, attach the rendered policies, re-run under `enforce` |
| Testcontainers modules | `testcontainers/{go,python,node}` | `just testcontainers`; CI `testcontainers` job | each module starts the built image and reaches it (`testcontainers.md 8.7`) |
| Examples | `examples/` | `examples/check.sh`; CI `examples` job | the example projects run as documented |
| Docker integration | `-tags docker` | `just test-docker` | Python 3.13 and `provided.al2023`: warm reuse, `Unhandled`, `Runtime.ExitError`, timeout then cold start, OOM, concurrent invokes get separate environments, chunked-trailer errors, the missing `Content-Type` regression, hot reload, crash recovery after `kill -9`, the deadline test (frozen then advanced clock leaves `get_remaining_time_in_millis()` within 100 ms of the timeout; `lambda-runtime-contract.md 1`), DynamoDB Local egress; CI `test-docker` job |
| Smoke | `internal/smoke` | `just smoke` | builds the binary, starts it on `127.0.0.1:0` with `--ready-file`, waits for `/health` ready, drives a few raw HTTP requests per service (both HTTP and the TLS listener for the S3 write path with an `aws-chunked` trailer body), asserts the generated policy for the smoke workload, runs inside the Docker image as the `InContainer` check |

Behavior tests do not go over HTTP with a hand-rolled client; wire correctness is the job of the compliance suite, the goldens and the real-SDK modules. Time-dependent tests use `synctest` with the emulator clock; no test sleeps on wall time except the Docker and Terraform suites, whose provider floors (55 s per lifecycle configuration, 5 s per Lambda waiter, 25 s and 42 s SQS waits) are documented and sized into their timeouts. Every test gets its own account or region namespace, or its own server on `127.0.0.1:0`. Docker tests carry `understudy.dev/test=1` plus a per-run label, unique names, and delete by name.

A scenario's `settles` entries claim fidelity switches and overlay evidence items for one step's field (`testdata/README.md`, Replay scenarios). A claim is settled only when the step matches and the comparison fails once the recorded value at that field is changed, so a field a waiver or normalizer hides settles nothing; a step that differs contradicts the claim. `understudy coverage --parity internal/parity/baseline.json` (run by `just coverage-check`) attributes the overlay items, switches (by their `Ops`) and replayed steps to operations, shows each operation's weakest claim, labels a settled claim `aws-recorded (<fixture>)` and a contradicted one `contradicted (<fixture>)`, and lists a settled switch or overlay item still labelled lower in code as pending retirement. A drift from the baseline is a finding or an improvement: `just parity-baseline` records it once intended.

Record mode is `scripts/parity-record`. By default it prints a scenario's queued `record` commands in the recording kit's `rec` form and runs nothing; `--record` runs them only at a terminal, with no `AWS_ENDPOINT_URL*` set, once `aws sts get-caller-identity` answers with `UNDERSTUDY_RECORD_ACCOUNT` and that account id is typed at its prompt, then rebuilds the fixtures with `scripts/distill-parity`. Agents never run `--record`. Its backlog is R01 to R18 in `s3-checksum-residuals-and-record-backlog.md`.

Gates. `just verify` is the gate for every change: the gofmt check, `go vet`, `golangci-lint` (the strict configuration in `go-toolchain.md 13`) and `go test -race ./...`, which includes the protocol-test and parity replay ratchets and the snapshot round trip across every registered service. CI (`.github/workflows/ci.yml`) adds, on pushes to main and pull requests: `just sealed-test`, `just generate-check`, `just ui-check`, `just coverage-check`, `just budgets`, `just bench-check`, `just smoke`, `just test-docker`, the image build, `just release-check`, `examples/check.sh`, the conformance suites (go-sdk, python-boto3, js-sdk-v3, aws-cli, terraform and e2e-pipeline, one matrix entry each, DynamoDB Local included) and the Testcontainers modules against one image build. The patterns and iam-loop suites run by hand.

The human-run R01 to R18 recordings are filed under `testdata/parity/`, captured with the [recording kit](recording-kit.md).

## 20. Security model

- Listeners: main on `127.0.0.1` by default. The container listener and per-environment Runtime API listeners bind only the topology's address, never `0.0.0.0`, exist only while Lambda environments do, and serve no admin API. A non-loopback main listener requires an admin token together with `--allow-unauthenticated-aws-api` (the token guards only `/_understudy/`), except inside a container with its own network namespace outside Kubernetes (`Exposed{ContainerPublished}` validated against the detected placement), where Docker's port publishing is the exposure control; without one of the two, `serve` exits with an error that explains both options. A loopback listener answers only Hosts no outside DNS server can point at it (DNS rebinding); a listener beyond loopback answers every Host from a client that is not a browser, since its clients name it by whatever their network calls it, and holds a browser's request to the loopback names. A base domain that does not resolve to loopback needs such a listener and is not one of the loopback names. The Runtime API has no authentication in AWS's protocol; isolation is the per-environment port on the bridge address, documented as within the local Docker trust domain.
- Pages: user-controlled content under `/_understudy/` (the function URL and execute-api path fallbacks) is served with `Content-Security-Policy: sandbox`, so it runs in an opaque origin and cannot read admin or UI answers; the host forms are origins of their own, as on AWS (ADR 0020).
- Web UI (ADR 0020): `serve` draws a session secret with `crypto/rand` at every start (`ui.NewSecret`, 26 characters of A-Z and 2-7) and hands it over only in the fragment of the banner's UI URL, which a browser sends neither to a server nor in a `Referer`. The page removes the fragment with `history.replaceState`, keeps the secret in module memory (never a cookie, `localStorage` or `sessionStorage`) and sends it as `Understudy-UI-Session` on every admin call. The admin handler's `refuseBrowser` has exactly one pass beyond its rule for programs (neither `Origin` nor a `Sec-Fetch-Site` other than `none`): exactly one session header equal to the secret (constant-time compare), `Sec-Fetch-Site` exactly `same-origin`, and `Origin` absent or the request's own `<scheme>://<Host>`. Every other browser call is refused, the edge's host policy and `crossSiteAdmin` still run first, and the bearer token is still required where configured; the page asks for it once, on a `401 unauthorized`, and keeps it in memory too. The custom header makes a cross-origin call preflighted, and no preflight is approved. The UI's files are served with `Content-Security-Policy: default-src 'self'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'`, `X-Content-Type-Options: nosniff`, `Cross-Origin-Opener-Policy: same-origin` and `Referrer-Policy: no-referrer`, and the page writes event data as text, never as markup. `crossSiteAdmin` guards the UI's files like the admin API, and answers a cross-site request for them, such as following a link to the UI on another site, with text that says to paste the printed URL. Known limit, not verified in a browser: a page opened at a name that is not loopback (an exposed listener addressed by its network address) sends that name as `Origin` on its POST, PUT and DELETE calls, which `crossSiteAdmin` refuses, and on its module script if the browser sends `Origin` there, which would keep the page from loading; over plain HTTP at such a name the browser sends no `Sec-Fetch-*` headers, so the page's reads would pass as a program's calls rather than through the secret. Loopback names (`localhost`, `127.0.0.1`, names under `localhost`) work fully, over HTTP and over the TLS listener; a remote listener or one bound to one specific address is reached through a port forward from a loopback port.
- Docker socket access is root-equivalent on the host; the README and `doctor` say so. Function containers: memory limit, `PidsLimit`, `nofile`, `CapDrop: ["ALL"]`, `no-new-privileges`, no privileged mode, no host network, no socket mount, read-only code mounts, labels for sweeping.
- Filesystem: S3 keys never become paths; zip extraction rejects non-local names and symlinks and caps sizes; extracted trees are content-addressed and read-only once written; the snapshot loader validates every tar entry name with `filepath.IsLocal` before writing; no symlink is ever created from user input.
- Input limits: body caps per operation, `MaxHeaderBytes`, `MaxHeaderValueCount`, CBOR depth and length checks, JSON and XML decoders with size limits; region strings validated before they reach DynamoDB Local; user metadata 2 KB; S3 single PUT 5 GiB; DynamoDB 413 above 16 MiB.
- Secrets: `sensitive` members are redacted in the journal and logs from the schema; credential and secret types implement `slog.LogValuer`; secret values and KMS plaintext never appear in errors; minted credentials and container `Env` arrays are never logged. KMS uses real AES-256-GCM with the encryption context as AAD; key material comes from `crypto/rand` even when seeded.
- Identity: real-looking access keys are never decoded into foreign account numbers; SigV4 verification is opt-in, parsing always runs.
- Outbound network: none at runtime except image pulls and SNS HTTP deliveries; no telemetry; DynamoDB Local telemetry disabled and egress-tested. `internal/egress` is the one package that may dial outbound HTTP, only to hosts a producer's `<service>.<feature>.allow` lists (empty by default), never to AWS names, metadata, link-local, unspecified or multicast addresses, understudy's own listeners (read at each check) or a `tcp://` Docker Engine (resolved when `Serve` starts), and on the address it checked after resolution (16). A DNS-name entry never reaches loopback, but may reach a private address, so compose and Kubernetes service names can be listed (ADR 0015 amendment of 2026-10-26). `sns.httpDelivery.allow` is the one setting that enables it, for SNS `http` and `https` subscriptions; TLS is always verified, against the system roots plus `sns.httpDelivery.caBundle`. The list starts empty because any client of the AWS API can make understudy POST a body and content type of its choosing to a listed host (`sns-http-delivery.md 7.1`).
- Containers: every object labeled with `understudy.dev/managed`, `instance`, `owner`, `function`, `account`, `region`, `generation`; graceful drain on SIGINT and SIGTERM (`DELETE ?force=1&v=1`, Python RIC as PID 1 ignores SIGTERM), which a second signal ends at once, with the containers still there and the last checkpoint unwritten, as the line logged at the first signal says (`cmd/understudy` cancels with the signal as the cause); startup sweep of this owner's leftovers guarded by the data-dir `flock`; every `serve` also removes, in the background, the containers, networks and temporary directories of runs without persistence whose process is gone, judged by boot id, PID namespace, PID and process start time (`internal/server/runs.go`), and never a run of another boot or PID namespace, which may be live elsewhere; `understudy cleanup` on demand; `understudy.dev/test=1` is set only by test harnesses.
- `scripts/sealed` is the only way tooling in this repo talks to understudy; conformance suites run through it.

## 21. Extension points

What understudy does not do, and the seam each addition would use. Everything in the left column is unbuilt; an operation among them stays unbound or answers 501 (6.3).

| Extension | Seam |
|---|---|
| New service | vendor the model, add overlay and service config, `just generate`, copy a skeleton, bind handlers, add a conformance case (5.8) |
| New protocol | implement `smithy.Serializer` and `Deserializer`, add a claim rule and an error writer; the corpus already carries its cases |
| IAM groups, KMS grants, the IAM policy simulator | inputs to the Authorizer of section 4: a group's policies are one more identity source for `authz.Decide`, a grant one more KMS policy input. Each has a coverage note |
| S3 Block Public Access, the KMS lockout check | checks in the owning service; a call served without one journals a `check-not-run` advisory (10) |
| Kinesis over CBOR or HTTP/2 prior knowledge | CBOR is a body variant of the awsJson codec on `internal/protocol/cbor`; HTTP/2 is `Server.Protocols` with `UnencryptedHTTP2` on the main listener. The edge answers both with a 501 diagnostic naming the client setting |
| Kinesis resharding | a split or merge closes a `shardlog.Shard` and opens its children |
| Kinesis enhanced fan-out | an `application/vnd.amazon.eventstream` encoder |
| EventBridge targets on Kinesis streams | a new `delivery.Target` variant and envelope builder. The retry engine and journal edges are shared (16) |
| Step Functions Express workflows and Task integrations other than Lambda (SQS, SNS, DynamoDB, nested executions) | one more Task resource in the `asl` engine and one more `kernel.Invoke` in `service/sfn` (16) |
| HTTP API integration subtypes (SQS, EventBridge) | `kernel.Invoke` calls from `apigatewayv2.InvokeApi`, not `delivery.Target` variants (`apigateway-http.md` 13.8); stored and answering 501 when reached |
| REST API `HTTP`, `HTTP_PROXY` and `AWS` integrations, Velocity mapping templates | branches of `apigateway.InvokeRestApi` (`apigateway-rest.md` 12.2); answering 501 when reached |
| Server-sent events for the journal stream | one `Accept` branch on `GET /journal/stream` (17) |
| Wildcard DNS for containers, for names no host entry covers (virtual-hosted S3) | `topology` yields addresses; a stdlib DNS responder handed to containers via `HostConfig.Dns` is a new listener on port 53 behind an ADR |
| Named-volume code delivery, Ryuk-style reaper, private registries | `lambda/launcher` and `docker` own those decisions; nothing else knows about mounts or auth |
| SigV4A | `auth.Parse` recognizes the algorithm and refuses it by name (`UnsupportedAlgorithm`); the verifier is a pure function over a normalized request (7) |
| Scaled-clock ramp semantics for ESM, provisioned concurrency | state-derived scheduler tasks per mapping |
| Write-ahead log for persistence | `Cell.Rev` and the section writers; the archive format is versioned; bbolt is pre-qualified for the log, beside the archive (ADR 0016) |

## 22. Distribution

- Binary: `CGO_ENABLED=0`, `-trimpath`, `-ldflags "-s -w -X main.version=..."`, for `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`. `.goreleaser.yaml` builds the matrix, archives, checksums, the multi-arch image and a Homebrew cask; a `v*` tag publishes them through `release.yml`. `just release-check` runs `goreleaser check` and a snapshot release with publishing skipped, using the pinned GoReleaser from the Go module proxy; CI's `release-check` job runs it on every pull request, and the release workflow runs GoReleaser on `v*` tags.
- Image: `FROM scratch` plus `ca-certificates` (image pulls over TLS), the static binary, a non-root user (`65532`), `ENTRYPOINT ["/understudy"]`, `CMD ["serve"]`, `EXPOSE 4566`, `HEALTHCHECK` running `understudy health` (which follows `UNDERSTUDY_ENDPOINT`, else the port of `UNDERSTUDY_LISTEN`), labels `org.opencontainers.image.*`. Inside the image `serve` binds `Exposed{0.0.0.0:4566, ContainerPublished}` without a token only when the container has its own network namespace outside Kubernetes; with host networking or in a pod it defaults to loopback with a warning, and listens beyond it only with an admin token. It warns in the banner, and reaches Docker only when `/var/run/docker.sock` is mounted (otherwise Docker and DynamoDB are "disabled: no Docker socket" in `/health`, and Lambda is degraded to its control plane: functions can be created and read, and only Invoke fails). Persistence mounts `/data`. The compose example (`examples/docker-compose`) and the Testcontainers modules (`testcontainers/`) build on the health endpoint.
- Platforms: Linux and macOS natively; Windows through WSL2 only. The Docker socket on Windows is a named pipe the standard library cannot dial, and the data-dir lock uses `flock`.

## 23. ADR index

| ADR | Decision |
|---|---|
| [0001](adr/0001-generated-schema-serde.md) | Generated schema serde against codec interfaces, not reflection |
| [0002](adr/0002-model-overlays.md) | Overlays as Smithy JSON AST with `dev.understudy#` traits and mandatory evidence |
| [0003](adr/0003-operation-binding-and-coverage.md) | Per-operation typed binding with coverage marks; 501 `NotImplemented`; fidelity ledger |
| [0004](adr/0004-one-kernel-pipeline.md) | One kernel pipeline for external and internal calls; no HTTP loopback |
| [0005](adr/0005-state-cells-and-effects.md) | State cells with typed post-commit effects and a gate |
| [0006](adr/0006-clock-domains-and-scheduler.md) | Three time domains, `clock.Instant`, forward-only stepwise clock, heap scheduler, ESM pinning |
| [0007](adr/0007-causal-journal.md) | Causal journal: typed events, state-carried causes, NDJSON stream, schema-driven redaction |
| [0008](adr/0008-fault-injection.md) | Fault rules validated against the error catalogue, seeded triggers, request and delivery phases |
| [0009](adr/0009-snapshot-format.md) | Snapshot format, re-arm instead of serialized timers, opt-in persistence without a WAL |
| [0010](adr/0010-lambda-hosted-runtime-api.md) | Lambda runs on an understudy-hosted Runtime API, not the RIE; hot reload as an overlay |
| [0011](adr/0011-container-networking.md) | Container listener on the bridge gateway, per-environment listeners, IPv4-literal endpoints |
| [0012](adr/0012-identity-and-defaults.md) | Account from access key policy, default account, port, region table |
| [0013](adr/0013-s3-addressing-and-urls.md) | No DNS server, base-domain addressing, AWS cross-region behavior by default, queue URLs echo the Host |
| [0014](adr/0014-dynamodb-local-proxy.md) | DynamoDB Local as a raw proxy behind the pipeline, on by default under Amazon's licence terms, TTL in the shim |
| [0015](adr/0015-cross-service-delivery.md) | Delivery engine on the clock; outbound HTTP only through `internal/egress`, behind a per-producer allow-list |
| [0016](adr/0016-third-party-inputs-and-dependencies.md) | Pinned models and corpus, derived IAM table, rapid, in-repo xxHash |
| [0017](adr/0017-admin-api-cli-config.md) | Admin API, non-interactive CLI, configuration precedence, public Go packages |
| [0018](adr/0018-ids-and-determinism.md) | Seeded id streams and the determinism contract |
| [0019](adr/0019-shared-signing-names.md) | Several services on one signing name, told apart by target prefix, Version or disjoint route tables |
| [0020](adr/0020-understudy-namespace.md) | The `/_understudy/` sub-prefixes, a sandbox policy on user-controlled path fallbacks, the UI secret bootstrap |
| [0021](adr/0021-ec2query-protocol.md) | ec2Query as a second dialect of the Query codec, claimed by `Version` |
| [0022](adr/0022-iam-decision-inputs.md) | The inputs of an IAM decision: a delivery's source keys, passed roles, an AWS managed key asked about before it exists |
| [0023](adr/0023-shutdown-and-work-in-flight.md) | The shutdown order; the kernel's stopping mark, which keeps a Step Functions Lambda task, an asynchronous invocation and a mapped backlog as they were across a stop |
