# Contributing to understudy

Thanks for helping. This file covers the setup, the rules every change follows, how to add an operation or a service, and the tests that prove a change.

## Setup

- Go 1.27, [golangci-lint](https://golangci-lint.run) 2.15 and [just](https://just.systems) for the core gate.
- [uv](https://docs.astral.sh/uv/), which runs `scripts/sealed`.
- Docker, for Lambda, DynamoDB Local and the `-tags docker` tests.
- For the conformance suites: bash 4 or later (macOS's `/bin/bash` is 3.2: `brew install bash` and put Homebrew's `bin` first in `PATH`), the AWS CLI v2, Terraform 1.16 or later, Python 3.14 (through uv), [Bun](https://bun.sh), `jq` and `curl`.
- For the Testcontainers modules (`just testcontainers`): Node 24 and Bun.
- For the web UI in `ui/`: Bun 1.4.3 exactly, which `just ui` checks for.

```sh
just verify
```

`just verify` checks formatting, runs `go vet` and `golangci-lint`, and runs every test with the race detector. It is the gate for every change; CI runs it with the other checks below. `just --list` shows every recipe.

## Rules

- **Dependencies are an allow-list.** The main module depends only on the modules in the table in ADR 0016 (amendment 2026-10-14): none at runtime, and `pgregory.net/rapid`, `github.com/google/go-cmp`, `github.com/cespare/xxhash/v2` and `github.com/zeebo/xxh3` in tests. Behaviour that is AWS's behaviour is written in-repo; a library may only be its test oracle. A new dependency meets the ADR's criteria and adds a row to its table and to `depguard` in `.golangci.yml`; refused candidates are listed there too. The conformance suites are separate modules with their own manifests and may use the AWS SDKs. So is the Go Testcontainers module, `testcontainers/go`, whose allow-list is the ADR 0016 amendment of 2026-10-26, mirrored by `depguard` in its own `.golangci.yml`.
- **Never call real AWS.** Run the AWS CLI, Terraform, SDK scripts and conformance suites through `scripts/sealed` (`just aws ...`, `just tf ...`). It strips inherited `AWS_*` settings, uses dummy credentials, never reads `~/.aws`, and refuses any endpoint that is not loopback.
- **AWS is the arbiter.** Tests assert what AWS does, as the research in `docs/research/` documents it, never what understudy happens to do. Cite the research next to a non-obvious expectation as `<note>.md <section>`, for example `(sqs.md 6.1)`: the file name of a note under `docs/research/` and the number of its section heading. Cite the architecture as `ARCHITECTURE.md <section>` and decisions as `ADR <number>`. Data shown outside the source tree, such as a `fidelity.Switch` `Ref`, uses the repo-relative path and an anchor (`docs/research/sqs.md#6.1`). Where a note is the only source of an AWS value, quote the value too. When AWS's behavior is unknown, say so in the code and in the coverage note rather than guessing silently.
- **Nothing is silently faked.** An operation that is not implemented stays unbound and answers 501. An operation that stores a setting without acting on it is marked stored-only. A deviation from AWS is a named fidelity switch or a coverage note.
- **Generated code is checked in** and carries a `// Code generated ... DO NOT EDIT.` header. Change the generator or its inputs, then run `just generate`; never edit generated files. The data files of `third_party/aws-managed-policies` are generator output too, without the header: `just generate` runs `go run ./internal/cmd/managedpolicies -verify` on them, and only the maintainer's networked `-fetch` or the offline `go run ./internal/cmd/managedpolicies -pack`, which rewrites `policies.json.gz` from `policies.json` and `LICENSE`, writes them.
- **Design.** Read `docs/ARCHITECTURE.md` and `docs/adr/` before a change that crosses packages. Prefer sum types over boolean flags, return typed errors as values, parse at boundaries, and keep packages small around one domain type. `internal/ref/deps_test.go` enforces which packages may import which.
- **Time.** Code outside `internal/clock` and the build tools under `cmd/` and `internal/cmd/` never calls `time.Now`, `time.Sleep` or timers; the linter refuses them. Anything AWS times runs on the emulator clock. Tests use `testing/synctest` or the emulator clock. Wall-clock waits are for what a bubble cannot hold: a deadline on an external process (`internal/smoke` drives the built binary) and a check that a goroutine is blocked on a mutex, which synctest does not count as durably blocked (`internal/blob/sync_internal_test.go`, ADR 0005).
- **Commits** follow the conventional form already in the history: `feat: ...`, `fix: ...`, `docs: ...`.

## Adding an operation

Every operation of each vendored model (`codegen/services/`, `internal/api/<service>api`), served services and not-yet-served ones alike, already has generated types, serialization, validation and a binder method, so adding one needs no generator run unless the service lists `boundOperations` (step 3).

1. **Read the research.** Find the operation in `docs/research/<service>.md`: its errors, limits and edge cases. If something you need is not there, record what you found and where.
2. **Write the handler** in the service package, next to its resource family:

   ```go
   func (s *Service) listQueueTags(_ context.Context, c *kernel.Call, in *sqsapi.ListQueueTagsInput) (*sqsapi.ListQueueTagsOutput, *awserr.Error) {
   	q, err := resolveURL(c, in.QueueUrl)
   	if err != nil {
   		return nil, err
   	}
   	tags, err := readQueue(s, q, func(_ *State, queue *Queue) map[string]string { return maps.Clone(queue.Tags) })
   	if err != nil {
   		return nil, err
   	}
   	return &sqsapi.ListQueueTagsOutput{Tags: tags}, nil
   }
   ```

   State changes go through `kernel.Write`, which holds one cell lock and records effects (deliveries, timers) that run after it commits. Build errors with the generated constructors in the service's `errors.go`, never with a literal error identity.
3. **Bind it** with an honest coverage mark:

   ```go
   b.ListQueueTags(s.listQueueTags, registry.Full{})
   b.EnableKeyRotation(s.enableKeyRotation, registry.StoredOnly{Note: "the rotation status and period are stored and reported; key material is never rotated"})
   b.CreateSecret(s.createSecret, registry.Partial{Note: "AddReplicaRegions (replication) answers NotImplemented"})
   ```

   The note is what `understudy coverage` and `docs/coverage.md` show users. Bind options after the mark add a typed validator (`kernel.WithValidator`), a check (`kernel.WithCheck`) or the ARNs the call touches (`kernel.WithResources`), which fault rules, the journal and the access recorder use.

   If `codegen/services/<service>.json` has a `boundOperations` list, add the operation's name to it, keeping it sorted, and run `just generate`: the schemas of operations it leaves out are generated without members (ADR 0001), and `internal/server` tests fail until the list matches what the kernel binds.
4. **Constraints the model lacks.** If AWS enforces a limit or an error the Smithy model does not declare, add an entry to `codegen/overlays/<service>.json` with its `dev.understudy#evidence` (label and source), then `just generate`. Limits that depend on state belong in the handler.
5. **Unsettled behavior.** Where the research leaves a choice open, make it a `fidelity.Switch` with its evidence label and research reference, and return its `Entry()` from the service's `Switches` method.
6. **Test it** through the kernel, in a `kerneltest` bubble, so timers and long polls run on the emulator clock with no sleeps:

   ```go
   func TestQueueTags(t *testing.T) {
   	run(t, func(h *harness) {
   		// h.Invoke(h.Context(), sqsapi.OpTagQueue, ...), then sqsapi.OpListQueueTags, and assert the result
   	})
   }
   ```

   Assert AWS's error codes and messages for the failure paths, not only the success. Use `rapid` property tests for parsers, matchers, encoders and state machines.
7. **Add conformance cases** for each client that should exercise it (see below), and regenerate the coverage page:

   ```sh
   just coverage-check
   ```

   It rewrites `docs/coverage.md` and fails while the file differs from what is committed, so commit the regenerated page with the change.

## Adding a service

A new service is a larger change; open an issue first so the depth and the research can be agreed.

1. **Research.** Write `docs/research/<service>.md`, under a file name no other document in `docs/` uses, from AWS's documentation, SDK source and published recordings, with every claim sourced.
2. **Pin the model.** Add the model to `pinnedModels` in `internal/cmd/vendor/upstream.go` and its IAM prefix to `referencePrefixes` in `internal/cmd/vendor/reference.go`. A maintainer then runs the vendor command's two networked modes, `-fetch` (the models, with their hashes recorded in `third_party/api-models-aws/UPSTREAM.json`) and `-service-reference` (the operation-to-IAM-action table); `internal/cmd/vendor/doc.go` describes both. Everything after that is offline:

   ```sh
   go run ./internal/cmd/vendor -verify
   ```
3. **Describe the generation.** Add `codegen/services/<service>.json` (the model's service shape, the Go package name, the model directory, the IAM prefix) and `codegen/overlays/<service>.json` with at least the service's `throttleError` and validation error identities, each with evidence. Add a `//go:generate go run ../cmd/gen -service <service>` line to `internal/api/generate.go`, then:

   ```sh
   just generate
   ```

   This produces `internal/api/<service>api/`. `go run ./internal/cmd/gen -all -check` reports drift without writing.
4. **Write the service package** in `internal/service/<service>/`. `internal/service/sts` is the smallest complete example: `New(kernel.ServiceDeps, Options)` binds the operations, and the service implements `kernel.Stateful` (export, import, reset, re-arming timers, listing resources) so snapshots, reset and `understudy resources` work.
5. **Wire it** in `internal/server/wire.go`: add one row to the wiring table, `wiredServices`, with its descriptor and its constructor. The descriptor carries the overlay's throttle and unknown-operation errors. The registry, the stateful set, the startup checks and the resource-policy lookup read that row.
6. **Prove it** with service tests, a request in `internal/smoke`, conformance cases per SDK and Terraform, and the coverage page.

A new wire protocol needs an ADR; the protocol compliance corpus already carries its cases.

## Test layers

| Layer | Command | What it proves |
|---|---|---|
| Unit and service tests | `just test` | Service semantics on the emulator clock through `kernel.Invoke`; property tests for engines and codecs; generator golden tests; the examples in AWS's models |
| Stress | `go test -race -run TestStress -count=20 ./internal/journal ./internal/server ./internal/service/kinesis ./internal/service/lambda ./internal/service/sns ./internal/service/sqs` | Under concurrent clients and the race detector, queues, FIFO groups, SNS fan-out, shards, event source mappings and journal streams lose, repeat and reorder nothing, long polls wake when they should, and reset and shutdown under traffic stay clean. `just test` runs each once; `-count` repeats them to look for rare schedules, one package at a time when hunting one |
| Protocol compliance | `go test -race -run TestCorpus ./internal/protocoltest` | Codecs and error writers against Smithy's official compliance corpus, as a ratchet over `internal/protocoltest/baseline.json` |
| Parity replay | `go test -race ./internal/parity` | Real AWS exchanges under `testdata/parity` replayed against an in-process server, as a ratchet over `internal/parity/baseline.json` ([testdata/README.md](testdata/README.md#replay-scenarios)) |
| Fuzzing | `go test -run '^$' -fuzz '^FuzzWildcard$' -fuzztime 60s -fuzzminimizetime 10x ./internal/ruler` | Generated inputs to the parsers, codecs, matchers, SigV4 verifier and Step Functions interpreter find no panic, no broken property and no disagreement with a target's reference; see [Fuzzing](#fuzzing) |
| Docker integration | `just test-docker` | Lambda execution, DynamoDB Local, container networking, the image |
| Smoke | `just smoke` | The built binary serves one request per service, over HTTP and TLS |
| Budgets | `just budgets` | Binary size, startup time, idle memory, cold build time, lint time and the journal ring's defaults stay under their ceilings |
| Benchmarks | `just bench-check` | Every benchmark still sets up and does the work it is named for; see [Benchmarks](#benchmarks) for measuring with them |
| Generated code | `go run ./internal/cmd/gen -all -check` | Regenerating from the vendored inputs reproduces what is committed; CI runs `just generate-check`, which also fails on any uncommitted change |
| Coverage page | `just coverage-check` | `docs/coverage.md` matches the binary |
| Web UI | `just ui-check` | The UI's `bun test` passes, and `ui/src/labels.gen.ts` and the embedded build in `internal/server/ui/dist` are what `just ui` produces from the Go enumerations and `ui/`; after changing either, run `just ui` and commit both |
| Conformance | `conformance/<suite>/run.sh` | Real clients against a real server; see below |
| Suite and example lint | `just lint-suites` | Every Go module under `conformance/` and `examples/` passes golangci-lint with its own `.golangci.yml`, the boto3 suite passes ruff, and the suites' shell scripts pass `shellcheck -x`; it needs no AWS and no server |
| Testcontainers modules | `just testcontainers` | The Go, Python and Node modules start the image from `just image`, pass their own lint, and drive it with real clients; each module's `testcontainers/<language>/run.sh` runs one |

When a fix makes a protocol compliance case pass, record it with `just protocoltest-baseline`. A case understudy cannot pass yet goes in `internal/protocoltest/skips.json` with its reason; the ratchet fails if a passing case regresses or the baseline would shrink.

The parity ratchet fails when a replayed step's outcome or a claim's result changes, naming the step. Once the change is intended, record it with `just parity-baseline` and regenerate the coverage page with `just coverage-check`. A step that newly differs from its recording is a finding: fix understudy or the research, never the scenario.

## Fuzzing

`just test` runs a fuzz target on its seeds only, and nothing runs `-fuzz` for you: after changing a parser, a codec, a matcher or `internal/auth`, fuzz each of its targets for a minute or more. `git grep '^func Fuzz'` lists them. `-fuzz` takes one target in one package, so anchor its name with `^` and `$`. Keep `-fuzzminimizetime 10x`: by default Go spends up to a minute shrinking each new input, which for the 16 KiB seeds of the targets that run a `rapid` property is the whole run. Add `-parallel 4` on a shared machine, since the default is one worker per core.

A failure is written to `testdata/fuzz/<target>/` in the package, where `just test` replays it: commit that file with the fix, or add the input as an `f.Add` seed. When the expectation is AWS's behaviour, as it is for the Step Functions targets, make the input a named test beside the fix instead and delete the file. A target built on `rapid.MakeFuzz` reads its input as a stream of random draws and prints what it drew; its file is good only until the generators change, so turn such a failure into a table case instead. When the fix is not yours to make, report the input, and keep the target fuzzing by leaving such inputs out under a `Known defect, reported and not fixed here` comment.

Under `-fuzz` the `internal/api` targets add the compliance corpus and the recorded requests to their seeds, so replay a failing `seed#N` that plain `go test` does not have with a `-fuzz` that matches no target: `go test -run 'FuzzDecodeRESTXML/seed#N$' -fuzz '^$' ./internal/api`.

The Step Functions targets:

| Package | Targets |
|---|---|
| `./internal/service/sfn/asl` | `FuzzParse` (the definition parser), `FuzzRun` (a definition, an input and scripted Lambda answers, run to an outcome and across saves and loads), `FuzzMachines` (the same over generated state machines) |
| `./internal/service/sfn/asl/jsonpath` | `FuzzParse`, `FuzzEval`, `FuzzPlace` |
| `./internal/service/sfn/asl/intrinsic` | `FuzzParse`, `FuzzEval` |

Under `-fuzz` an ASL run goes on to the 25,000-event history limit; in `just test` a run that loops is left after 200 steps, so the seeds stay fast.

## Benchmarks

`internal/server/bench_*_test.go` sends signed requests through the main listener's handler of a serving emulator, in process. `internal/auth`, `internal/policydoc`, `internal/ruler` and `internal/journal` hold micro benchmarks of the parts on that path. `internal/outbox` measures deliveries: a FIFO backlog (`BenchmarkFIFODelivery`) and a burst (`BenchmarkBurst`). Compare a change to a hot path before and after it, on an otherwise idle machine:

```sh
go test -run '^$' -bench '^BenchmarkSQSCycle$/^standard$/^depth=1000$' -count 10 ./internal/server > old.txt   # then new.txt, with the change
go run golang.org/x/perf/cmd/benchstat@latest old.txt new.txt
```

`-cpuprofile`, `-memprofile` and `-mutexprofile` name what an operation costs. Two benchmarks need flags of their own:

```sh
# which lock parallel workers wait on
go test -run '^$' -bench '^BenchmarkParallel$' -cpu 1,4,16 -mutexprofile mutex.out ./internal/server
# fails when a step that leaves nothing behind retains memory; with fewer than 10,000 iterations it only reports
go test -run '^$' -bench '^BenchmarkRetainedHeap$' -benchtime 20000x ./internal/server
```

`BenchmarkPersist*` measures what `--persist` costs, so it needs a disk: where `/tmp` is a tmpfs, a sync is free and `TMPDIR` has to name a directory on a real file system. Say which one with the figures.

Running every benchmark of `internal/server` takes about ten minutes, which is go test's default timeout: pass `-timeout 30m`, or `-short` to leave out the largest sizes.

## Conformance suites

Each suite in `conformance/` is its own module or project. Its `run.sh` builds understudy from the repository, starts it on its own loopback port with a fresh data directory, runs the suite through `scripts/sealed`, and cleans up its containers. Each takes arguments to run a subset:

```sh
conformance/go-sdk/run.sh -run TestSTS
conformance/js-sdk-v3/run.sh tests/sts.test.ts
conformance/aws-cli/run.sh sts
conformance/terraform/run.sh iam
```

| Suite | Client |
|---|---|
| `go-sdk/` | aws-sdk-go-v2 |
| `python-boto3/` | boto3, current and the last Query-protocol release for SQS |
| `js-sdk-v3/` | AWS SDK for JavaScript v3 |
| `aws-cli/` | AWS CLI v2 |
| `terraform/` | Terraform: apply, an empty second plan, an update, destroy, nothing left behind |
| `e2e-pipeline/` | An SNS to SQS to Lambda pipeline end to end, with its DynamoDB lock table, S3 bucket, KMS key, secret and logs, on three Lambda workers |
| `patterns/` | Terraform patterns from aws-samples/serverless-patterns, run as their READMEs say |
| `iam-loop/` | The aws-cli and go-sdk suites as IAM users: record under `--iam-enforce advise`, attach the rendered policies, run again under `enforce` |

The SDK, CLI and Terraform suites have one file per service, so a fix can own one service. [conformance/README.md](conformance/README.md) covers what the suites share: the DynamoDB opt-out (`CONFORMANCE_DYNAMODB=0`), the `--sigv4` mode each runs under (`SIGV4`) and the summary every run ends with. Each suite's README lists its requirements and options.

A conformance failure is a finding about understudy, or about the research: fix whichever is wrong, never the test to match understudy.

Configure each suite so it would pass against AWS. It creates what a call needs there: the roles, resource policies and grants of a delivery (queue and topic policies for SNS and EventBridge deliveries, function permissions, role trust and inline policies), never leaning on understudy accepting less.

## Documentation

- `docs/configuration.md` carries `understudy serve --help` verbatim; a test fails when they differ.
- `docs/coverage.md` is generated (`just coverage-check`).
- The guide in `docs/guide/` shows only commands that were run against a build. Update it with any user-visible change.
- `CHANGELOG.md` gets an entry under `[Unreleased]` for a user-visible change; a release's notes are cut from it.
- [GLOSSARY.md](GLOSSARY.md) defines the emulator's own terms. Use them as defined in code, comments and docs.

## Reporting problems

Open an issue with the understudy version (`understudy version`), the client and its version, the request id or the `understudy journal --errors --output json` lines, and what AWS does instead, with a source if you have one. For security issues, follow [SECURITY.md](SECURITY.md) instead.
