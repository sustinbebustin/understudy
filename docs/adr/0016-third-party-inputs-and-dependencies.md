# ADR 0016: Third-party inputs and dependencies

Status: accepted, 2026-10-08.

## Context

The main module depends on the standard library only, with `pgregory.net/rapid` pre-approved for tests; any other dependency needs an ADR. (Superseded by the dependency policy amendment of 2026-10-14: an allow-list with written criteria.) The generator needs the AWS Smithy models, the protocol compliance corpus (published only as IDL inside jars, convertible with the Smithy CLI, `smithy-protocol-tests.md 5`), and an operation-to-IAM-action mapping (the AWS Service Reference JSON, whose licence is unstated, `smithy-models.md 8`). S3's ten checksum algorithms include XXHASH64, XXHASH3 and XXHASH128, which the standard library lacks; their wire form is settled (`s3-checksum-residuals-and-record-backlog.md 1`).

## Decision

- `third_party/api-models-aws/`: the model files of the first 12 services, verbatim at commit `1cfdfb4bb9ea858e65623e66d73af04bec353201` with `UPSTREAM.json` (git blob SHA-1 and sha256 per file), LICENSE and NOTICE. `internal/cmd/vendor` fetches by hand and verifies offline in CI. Pins bump deliberately with a coverage-diff review.
- `third_party/smithy-protocol-tests/model.json`: one flattened JSON AST produced by a human with Smithy CLI 1.74.0 (`smithy ast --no-config --flatten` over the six jars), with `PIN.json` recording the Smithy version and the jar and CLI sha256 values. No Java on the test path; no IDL parser.
- `third_party/aws-service-reference/actions.json`: a derived table of `Operations[].AuthorizedActions` and `Actions[].Annotations` for the 12 services with provenance (service `Version`, `modified`, body sha256). The raw JSON is not vendored until its licence is confirmed.
- `pgregory.net/rapid` v1.3.0 (MPL-2.0, file-level copyleft, test-only) is the only non-stdlib import; `depguard` enforces it. (Superseded by the dependency policy amendment of 2026-10-14, whose table lists four test-only modules.) Committed `testdata/rapid/**` failfiles are regression seeds.
- XXHASH64, XXHASH3 and XXHASH128 are ported in `internal/checksum` from the xxHash specification (seed 0, default 192-byte secret, big-endian output, XXH3-128 as `high64 || low64`), validated against the published vectors for every length class, with a streaming-equals-one-shot property. CRC combine for full-object multipart is implemented in-repo (`go-toolchain.md 7.4`).
- The stdlib CBOR subset, XML writer, form codec, SigV4 verifier and Docker Engine client are written in-repo; no library. (The dependency policy amendment of 2026-10-14 keeps them in-repo and replaces the reason: fidelity, not size.)
- Conformance suites are separate modules with their own manifests and pins (aws-sdk-go-v2, boto3, JS v3, AWS CLI, hashicorp/aws 6.68.0) and run only through `scripts/sealed`.

## Alternatives considered

- A CBOR, XML or Docker SDK dependency: each would need this ADR and would pull transitive code into a static binary meant to stay small; the needed subsets are small.
- Returning "unsupported" for the xxHash algorithms: botocore, Java and C++ clients that ask for them would break; the digest form is settled, so the port is the right cost.
- Vendoring the raw Service Reference JSON: licence unverified; the derived facts are what the generator needs.
- A Smithy IDL parser in Go: no maintained 2.0 parser exists; the CLI conversion is deterministic and byte-identical across runs.

## Consequences

- Generation and every test run offline.
- MPL-2.0 is recorded here because the project is Apache-2.0; the dependency never ships in the binary.
- The xxHash port is a maintained artifact with its own vector corpus.

## Amendment 2026-10-08: third-party recordings are an input; one evidence label type

- Overlay entries and parity fixtures labelled `third-party-recorded` are derived from LocalStack's snapshot files (Apache-2.0, archived repository). They are a third-party input like the others: `NOTICE` carries the attribution and the pinned commit, and every such overlay entry cites the file and line in its `evidence.source`.
- `evidence.Label` is one Go type shared by the generator, the fidelity ledger, the protocol-test skip list and the parity replayer.

## Amendment 2026-10-14: dependency policy

The "standard library only" rule is replaced by an allow-list with written criteria. This supersedes the Context's first sentence, the Decision's "`pgregory.net/rapid` ... is the only non-stdlib import" and "written in-repo; no library" bullets, and the first alternative's reason: measured on the release binary, the candidates add little (the Moby client 0.8 MB, about 2 percent; cobra 0.3 MB; bbolt 0.25 MB). The reason the hand-written code is right is fidelity, which rule 1 states. `depguard`'s two allow-lists in `.golangci.yml` mirror the table's two tiers.

1. Behaviour that is AWS's behaviour is implemented in-repo: wire shapes and serde, error identities and texts, check order, signature parsing and verification, pattern, filter and schedule grammars, IAM document rules and evaluation, checksum wire forms, the Lambda Runtime API. A library may serve as a test oracle for such code, never as its implementation. A library cannot be more faithful than its author's goal, and none of these authors' goal was to answer like AWS.
2. A runtime dependency may be admitted when all of these hold; passing admits nothing by itself, the table row must say what the library does that the repo should not own. It does none of the work in rule 1. It is CGO-free. Its licence is Apache-2.0, MIT or BSD. It is at a stable major version with a written compatibility statement, or a v0 with years of unchanged API and a single purpose. The modules it links into the binary, measured with `go list -deps -f '{{if .Module}}{{.Module.Path}}{{end}}'` on a probe build, are countable on one hand and come from the library's own organisation or golang.org/x, with no telemetry, logging or TLS framework among them. Its marginal cost on the release binary and on `serve` start is measured by adding a probe file to a copy of the repo and building with the release flags (`CGO_ENABLED=0 -trimpath -ldflags='-s -w'`), and recorded. Third-party assembly, especially runtime-dispatched, is noted in the row as a review point.
3. A test-only dependency needs the licence, stability and linked-module count checks only (rule 2's organisation clause does not apply); MPL-2.0 file-level copyleft is acceptable test-only (rapid). A differential oracle is admitted only when its output is fixed by a frozen specification, so the test cannot drift with the oracle's releases.
4. golang.org/x modules go through rule 2 like any other; they are not admitted by default.
5. `encoding/json/v2` and `encoding/json/jsontext` are standard library in Go 1.27 and are the JSON codec; no third-party JSON library replaces them.
6. Every admitted dependency is one row in the table below: module, pinned version, tier, reason, linked modules, measured cost, trigger if pre-qualified. Candidates refused in the 2026-10-14 review are listed below with their one-line reason so they are not re-litigated. No per-dependency ADR.

Admitted. The runtime tier is empty.

| Module | Version | Tier | Reason | Linked modules | Cost |
|---|---|---|---|---|---|
| pgregory.net/rapid | v1.3.0 | test | property testing | 1 | none (test) |
| github.com/google/go-cmp | v0.7.0 | test | struct diffs in failures | 1 | none (test) |
| github.com/cespare/xxhash/v2 | v2.3.0 | test | XXH64 differential oracle; output frozen | 1 | none (test) |
| github.com/zeebo/xxh3 | v1.1.0 | test | XXH3-64/128 differential oracle; output frozen at xxHash 0.8.0; cpuid-dispatched assembly, test-only | 2 (xxh3, klauspost/cpuid/v2; x/sys is indirect in go.mod, not linked) | none (test) |

Pre-qualified on trigger; the gate is re-run against the then-current version at adoption:

- `github.com/spf13/cobra` + `github.com/spf13/pflag`, when shell completion is wanted. Evaluated at v1.10.2 / v1.0.10: 2 linked modules, +0.29 MB. Needs a pre-scan so `-5s` stays a positional.
- `go.etcd.io/bbolt`, when the persistence write-ahead log is scheduled, beside the snapshot archive, not instead of it. Evaluated at v1.5.0: 2 linked modules, +0.25 MB.

Refused:

- `github.com/moby/moby/client` v0.6.2 for `internal/docker`: v0 API on a breaking-change treadmill, 19 linked modules with OpenTelemetry imported unconditionally, no Podman or dial-failure remediation.
- urfave/cli v3 and kong for `internal/cli`: urfave is +2.81 MB and ships monthly minors; kong is single-maintainer.
- viper and koanf for `internal/config`: viper links 13 modules; both replace the layering and lose source-spelled typo refusal.
- aws-sdk-go-v2 `signer/v4` for `internal/auth`: client-only, never verifies; no SigV2, no signed aws-chunked.
- smithy-go and the SDK serde for `internal/protocol` and `internal/api`: no server-side protocol support; SDK serde is unexported.
- fxamacker/cbor for `internal/protocol/cbor`, as implementation or oracle: a reflection codec whose strictness differs by design; a native fuzz target covers malformed input instead.
- `encoding/xml` and smithy-go `encoding/xml` for `internal/protocol/xmlw`: both replace out-of-range characters with U+FFFD and cannot write S3's `xsi:type` Grantee.
- chi and gorilla/mux for `internal/edge`: wrong layer; they normalise paths S3 must see raw.
- quamina for `internal/ruler`: no numeric, suffix, `$or` or cidr matching and none of AWS's error texts or limits.
- robfig/cron and cronplan/v2 for `internal/schedexpr`: robfig lacks year, `L`, `W` and `#`; cronplan is single-maintainer with two in-major breaks.
- micahhausler/aws-iam-policy for `internal/policydoc`: parse-only v0.x.
- google/uuid for `internal/ids`: the standard library's `uuid` is already used.
- clockwork and benbjohnson/clock for `internal/clock`: test fakes, one archived.
- The Lambda Runtime Interface Emulator for `lambda/runtimeapi`: binary-only, and the defects ADR 0010 records are still in its source.
- testify for tests: brings objx and yaml for assertion sugar and has shipped semantic regressions.
- No standalone aws-chunked decoder or CloudWatch Logs filter library exists to consider.

## Amendment 2026-10-14: managed policies

Evaluating attached AWS managed policies needs their documents, and IAM enforcement ([ROADMAP](../ROADMAP.md)) needs them shipped. The owner decided to ship them as a separate third-party input.

- **Source.** The AWS Managed Policy Reference Guide on docs.aws.amazon.com, read through its `llms.txt` and the `.md` page it lists for each policy. (The managed policies amendment of 2026-10-26 reads the single `full.md` instead.) AWS licenses docs.aws.amazon.com documentation under CC BY-SA 4.0 and the code in it under MIT-0, and each policy document is a code block on its page. AWS publishes the `llms.txt` for machine access, and the site's robots.txt does not disallow the path.
- **Not used.** The IAM API (`ListPolicies`, `GetPolicyVersion`), whose output is AWS Content under the Customer Agreement and needs an account, and third-party datasets (iam-dataset, MAMIP), whose compilation licences do not change the terms of each document. A third-party dataset may at most be an offline cross-check in tests, never shipped.
- **Generator.** Maintainer-run, under `internal/cmd`: it reads only the guide's `llms.txt` and the pages it lists, obeys robots.txt and its crawl delay, sends a descriptive User-Agent with the repository URL, and refetches on a release cadence. understudy binaries never fetch anything.
- **Layout.** `third_party/aws-managed-policies/`, licensed separately from the Apache-2.0 code: its own `LICENSE` (MIT-0 for the documents, a CC BY-SA 4.0 notice for the documentation-derived fields such as name, ARN, version and times), a `NOTICE` keeping the CC BY-SA 4.0 attribution (source URL, copyright Amazon Web Services, Inc. or its affiliates, reformatted to JSON with no other changes), and a per-policy source URL and sha256. The binary embeds the directory; the root `NOTICE` and the README licence section list it. Reformatting is a change of format, not an adaptation, so ShareAlike does not reach the code beside it.
- **Precedent.** moto (Apache-2.0) has embedded every AWS managed policy document since 2017, fetched from the IAM API, with no objection found.
- **If AWS objects.** Stop the generator and keep the shipped data, whose CC BY-SA 4.0 grant is irrevocable. If AWS publishes the documents in a separately licensed bundle, switch to it.
- Building the catalogue is part of IAM enforcement, not a separate roadmap entry.

## Amendment 2026-10-26: managed policies are read from `full.md` and embedded compressed

- **Source.** The generator reads the single-file `full.md` that `llms.txt` lists under "Full content", not each policy's page: it holds every page, headings demoted one level, with the same anchors (`docs/research/iam-evaluation.md` 10.4). That makes three requests in all (robots.txt, `llms.txt`, `full.md`), each one within the crawl delay, where per-page reads would take 1,608. `SOURCE.json` still records each policy's page URL from `llms.txt`. The single pages are not fetched, so the generator does not cross-check `full.md` against a sample of them, the check iam-evaluation.md 10.5 suggests.
- **Embedding.** The binary embeds `policies.json` as `policies.json.gz`, its exact bytes gzip-compressed (6.2 MB to 0.65 MB), and the other files of the directory as they are: uncompressed, the catalogue took the stripped binary from 39.3 to 45.8 MiB of its 48 MiB budget, and compressed it takes it to 40.5 MiB (linux/amd64, measured 2026-10-26). The generator writes `policies.json.gz` beside `policies.json`, which stays the reviewable source, and the directory's `LICENSE` and `NOTICE` name it as the compressed copy; `-pack` rewrites both derived files offline and `-verify` fails unless `policies.json.gz` decompresses to `policies.json`. Compression, like the reformatting, is a change of format, not an adaptation.

## Amendment 2026-10-26: models for the roadmap's services

The roadmap's new services need their models. Nine more files are vendored verbatim from the same `api-models-aws` commit, `1cfdfb4bb9ea858e65623e66d73af04bec353201`, so the first twelve files are unchanged: API Gateway (`api-gateway`, `apigatewayv2`), DynamoDB Streams, Kinesis, EventBridge Scheduler, SES (`ses`, `sesv2`), Step Functions and SSM. `actions.json` gains their IAM prefixes. Models now share a prefix in three cases (API Gateway v1 and v2 under `apigateway`, SES v1 and v2 under `ses`, DynamoDB Streams under `dynamodb`), so the table keeps each operation's Boto3 client names and a service config may name its client with `sdkService`. A maintainer ran the two networked modes; everything after them is offline as before.

## Amendment 2026-10-26: Testcontainers module

The Go Testcontainers module (ADR 0017, amendment 2026-10-26) is a nested module, `testcontainers/go`, with its own `go.mod`, like the conformance suites. Nothing in it links into understudy's binary or the root module's graph: the go tool excludes a nested module from the parent's packages and module zip (testcontainers.md 4.6). The root allow-list and its table are unchanged.

On 2026-10-26 the maintainer approved the dependencies testcontainers.md 8.10 names (9.8): testcontainers-go, moby `api`, understudy for `admin`, and the test-only `service/sqs`, which brings the SDK core, `config` and `credentials` with it as any SDK client does. Three test-only rows go beyond 8.10: `service/lambda` and `service/iam`, which 8.7's Lambda round trip needs, and moby `client`, already in tc-go's own graph, for the teardown listing. The Node package's dev dependencies `@aws-sdk/client-lambda` and `@aws-sdk/client-iam` (`testcontainers/node/package.json`) are the same case beyond 8.10's list. The maintainer approved all five as test-only on 2026-11-05.

| Module | Version | Tier | Reason | Licence |
|---|---|---|---|---|
| github.com/testcontainers/testcontainers-go | v0.44.0 | module | the Testcontainers for Go API the module plugs into: customizers, the exit-aware HTTP wait, Ryuk session labels, Terminate; 44 linked modules for a consumer not already on it (testcontainers.md 2.2) | MIT |
| github.com/moby/moby/api | v1.55.0 | module | `container.HostConfig`, port binding and mount types in tc-go's own API; already in tc-go's graph (testcontainers.md 4.3) | Apache-2.0 |
| github.com/sustinbebustin/understudy | the same tag | module | `admin` only, for the helpers and wire types | Apache-2.0 |
| github.com/aws/aws-sdk-go-v2 (core v1.47.3, config v1.33.9, credentials v1.20.9, service/sqs v1.52.4, service/lambda v1.112.1, service/iam v1.64.4) | the `conformance/go-sdk` pins | test | the round trips of testcontainers.md 8.7: SQS, and Lambda with its IAM role; never imported by the module's package code | Apache-2.0 |
| github.com/moby/moby/client | v0.5.0 | test | listing the session's containers to prove teardown; the version tc-go v0.44.0 requires | Apache-2.0 |

- `testcontainers/go/.golangci.yml` mirrors the table in two `depguard` lists: package code may import the standard library, testcontainers-go, moby `api` and understudy's `admin`; tests add the SDK and moby `client`. Anything under understudy's `internal/` is refused by both.
- Test-only requirements still appear in a consumer's module graph as go.mod entries, as LocalStack's SDK requirements do (testcontainers.md 4.1). They are never linked into a consumer's binary unless the consumer imports them.
- The root `.golangci.yml` rules (the clock, `panic`) do not apply: the module is a library running in its users' tests, not the emulator. It still never calls `panic`, and it turns a panic from tc-go's `MustExtractDockerSocket` into an error.

## Amendment 2026-12-30: the ECR model

One more model is vendored verbatim from the same `api-models-aws` commit, `1cfdfb4bb9ea858e65623e66d73af04bec353201`, so the 21 files before it are unchanged: ECR (`ecr`, version 2015-09-21, 58 operations). `UPSTREAM.json` records its git blob SHA-1 and sha256. understudy serves ECR as a control plane with no registry ([ecr.md 11.1](../research/ecr.md#111-depth)).

`actions.json` gains the `ecr` IAM prefix. The Service Reference has no versions to pin and `-service-reference` reads every service again, so the file also takes AWS's changes to the other services since 2026-10-26. In the generated tables those change secondary actions only, except that IAM's `UpdateDelegationRequest`, which is not bound, gains the action it lacked.

The two networked modes were run on 2026-12-29; everything after them is offline as before. No Go dependency is added.

## Amendment 2026-12-30: the EC2 model

One more file is vendored verbatim from the same `api-models-aws` commit, `1cfdfb4bb9ea858e65623e66d73af04bec353201`: `models/ec2/service/2016-11-15/ec2-2016-11-15.json`, 6,733,928 bytes, 807 operations, sha256 `9646b72b8bcea10b42cf5a53534ce96539df5248519c64f945b2ead19c086641`, git blob `df6fd2193de90385897f446732f49fd7ecf9ea2b`. The 22 files before it, ECR's included, are unchanged. It speaks `ec2Query` (ADR 0021) and generates with `boundOperations` (ADR 0001, amendment of 2026-11-02): understudy binds 17 of the 807.

`actions.json` gains the `ec2` IAM prefix, read from the Service Reference on 2026-12-29 as `ecr` was; the documents of the other services were the same in both reads. A maintainer allowed the two networked modes to be run for this change; everything after them is offline as before.
