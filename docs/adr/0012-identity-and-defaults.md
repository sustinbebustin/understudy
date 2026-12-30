# ADR 0012: Account from the access key, default account, port and regions

Status: accepted, 2026-10-08.

## Context

understudy derives the account from the access key and supports multi-account and multi-region. Real `AKIA`/`ASIA` keys encode the account with a documented bit layout, and `AKIAIOSFODNN7EXAMPLE` decodes to a real-looking `581039954779`; LocalStack refuses to decode real-looking keys to avoid mapping a developer's production key to a foreign account (`iam-sts-kms.md 2.2 to 2.3`, `sigv4-checksums-endpoints.md 7`). DynamoDB Local accepts only alphanumeric keys. Terraform's `aws_region` data source rejects region names it does not know (`tf-remaining.md 10`). Existing user configurations use port 4566 and account `000000000000`.

## Decision

- `identity.Store.Resolve(key)` in order: a key minted by understudy (`CreateAccessKey`, `AssumeRole`, Lambda execution environment) maps to its principal and account; a 12-digit numeric key is that account's root; anything else, including real-looking keys and documentation keys, is the default account's root. Real-looking keys that understudy did not mint are never decoded; the server logs one warning per key.
- Minted keys are `AKIA`/`ASIA` plus 16 base32 characters with the account in the 48-bit window (top bit set, `account<<7`, random remainder), 40-character secrets, opaque session tokens, so they decode correctly in other tools and satisfy DynamoDB Local's character rule.
- Principal shapes: `Root`, `User`, `AssumedRole{Role, Session, Source}`, `ServicePrincipal`, `Anonymous`. `GetCallerIdentity` renders each exactly (`iam-sts-kms.md` Implications 7). STS `Expiration` is wall time.
- Region comes from the SigV4 credential scope and is validated against the table of real AWS region names; `regions.extra` adds names. IAM and STS accept any region and store per account. (Any region of the table. The amendment of 2026-12-30 makes one exception: a scope that names `aws-global`, signed for IAM or STS.)
- Defaults: listen `127.0.0.1:4566`, default account `000000000000`, so `AWS_ENDPOINT_URL=http://localhost:4566` with `test`/`test` credentials works unchanged for SDKs, the CLI and Terraform with no `skip_*` flags.

## Alternatives considered

- Decoding every well-formed key: silently selects a foreign account number for a real production key; rejected on safety grounds.
- A reserved understudy prefix (`LSIA`-style): minted keys would not decode in other tools; the store lookup gives the same guarantee without a new prefix.
- moto's default account `123456789012`: LocalStack's `000000000000` is what existing endpoint configurations assume.

## Consequences

- The access recorder and least-privilege generator attribute calls to real principals, including function execution roles.
- The journal links in-function calls to invocations through per-environment minted keys (ADR 0007).
- Users who want a non-AWS region name must add it to the configuration and set `skip_region_validation` in Terraform.

## Amendment 2026-10-08: the region source is a sum type

- The region source is a sum type: `CredentialScope{Region}` from SigV4, `HostRegion{Region}` from a `<svc>.<region>.<base>` host, `None` for SigV2, presigned-SigV2, unsigned and anonymous requests. Under `None` S3 serves the bucket's home region and sets `x-amz-bucket-region`; non-S3 calls use `us-east-1`. The cross-region rules of ADR 0013 apply only when a region is asserted.
- IAM and STS cells are keyed by `aws.AccountID`, not by a scope with a zeroed region.
- Internal calls run under an explicit `PrincipalMode` (ADR 0004), so the access recorder attributes forward-access KMS calls to the caller and Lambda log writes to the execution role. (Refined by ADR 0021: a forward-access KMS call made for a delivery is recorded as the delivery's.)

## Amendment 2026-10-13: signature verification under `sigv4: verify`

Signature verification is built before the first release. Under `parse` (the default) nothing changes.

- Under `sigv4: verify` the edge verifies every credential form it parses (SigV4 header and presigned, SigV2 header and presigned), after the claim and before decode.
- Secrets: the secret of a key understudy minted is its own, and `accounts.keys` entries carry theirs. The dummy key `test` and every 12-digit account key verify with the dummy secret `test`, so `AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test` and the account-selecting keys keep working. Any other unminted key is refused as AWS refuses an unknown key (JSON `UnrecognizedClientException`, Query `InvalidClientTokenId`, S3 `InvalidAccessKeyId`).
- A minted `ASIA` key must send its session token (header or query) and must not be past its expiry (JSON `UnrecognizedClientException` / `ExpiredTokenException`, Query `InvalidClientTokenId` / `ExpiredToken`, S3 `InvalidToken` / `ExpiredToken`).
- Presigned URLs expire on the emulator clock with S3's texts and elements, and signed `aws-chunked` uploads verify their chunk and trailer signatures.
- Static keys come from configuration at every start and are never exported in snapshots.

## Amendment 2026-12-30: an `aws-global` scope signed for IAM or STS is served in `us-east-1`

AWS's Java samples build their IAM clients with the pseudo-region `aws-global`. On AWS the endpoint rules of IAM and STS make such a client sign `us-east-1`. Against an endpoint override they name no signing region, so the client signs `aws-global` itself (`sigv4-checksums-endpoints.md 1.4`). The region table does not hold that name, so a program that runs on AWS was refused here on every IAM and STS call, with 403 `SignatureDoesNotMatch`. What IAM and STS answer such a scope is unrecorded, since no SDK sends one to AWS. This is therefore a leniency of understudy's own, not AWS's behavior, and an exception to the decision's rule that a scope's region is validated against the table. "IAM and STS accept any region" meant any region of the table.

- `auth.Parse` accepts the region `aws-global` (`aws.GlobalRegion`) in a SigV4 scope, header or presigned, when the signing name is `iam` or `sts`. The call is served in `us-east-1`: the `CredentialScope{Region}` of the 2026-10-08 amendment, the call's scope and the journal all carry that region.
- The table is consulted first (`resolveScopeRegion`, `internal/auth/globalregion.go`). A configuration that lists `aws-global` in its top-level `regions` array keeps it a region of its own, for every service. That array is the key the decision calls `regions.extra`; the configuration file takes no object of that name.
- `Credential` has two region fields. `Region` is where the call is served. `SignedRegion` is the name as signed, set only when the two differ. The signature covers the scope as sent, so the string to sign and the signing key take the region from the unexported `scopeRegion`. Under `sigv4: verify` a signature made for `us-east-1` under a scope that names `aws-global` is refused.
- Under any other signing name `aws-global` is still refused, for S3 as AWS was recorded refusing it (`s3.md 3.2`). The signing name decides, not the service reached, because the scope is parsed before the request is routed. A presigned REST request scoped to `iam` is S3's (ARCHITECTURE.md 4.1 rule 8), so S3 answers one that names `aws-global` as it answers one that names `us-east-1`, and does not refuse it for its region (`TestGlobalRegionScopeFollowsTheSigningName`, `internal/server`). No SDK sends either.
- Two fidelity switches disclose it, `iam.sigv4.aws-global-scope` and `sts.sigv4.aws-global-scope`, labelled `inferred` and not configurable. `auth.GlobalRegionSwitch` declares them, and each service reports its own, over every modeled operation it binds (`Bindings.BoundOps`).

Alternatives considered:

- Keep refusing, with `{"regions": ["aws-global"]}` as the documented way around. AWS's own sample then fails on first contact, with an error that reads like a credential problem, and the setting makes `aws-global` a region with its own queues and topics.
- Add the name to the table. Every service would accept it and hold state under it, S3 included.
- Verify against `us-east-1`. The client signed `aws-global`, so every such request would fail under `sigv4: verify`.
- Keep `aws-global` as the call's region. IAM and STS state is keyed by account, so it would work, but the journal would show a region that does not exist.
- A coverage note on each operation and no switch. It would repeat one sentence on every IAM and STS row, and a switch is the form for a behavior chosen without AWS-recorded evidence (ADR 0003): it names the recording that would settle it. One switch for both services is not possible, since a switch governs operations of the one service that reports it (`TestEverySwitchStatesItsOpsAndSettles`, `internal/server`).
- A configurable switch, with refusal as the other value. Refusing helps nobody while AWS's answer is unrecorded, and the credential parser would have to read the setting before any service is chosen.

Consequences:

- understudy may accept a hand-built request that AWS refuses. A recording of AWS's answer (recording queue AUTH-09) settles it: the switches are relabelled, or the leniency stays as a named difference from AWS.
- Every bound modeled operation of IAM and STS carries one more inferred claim in `docs/coverage.md`, though the leniency concerns only how the edge reads the scope. The page shows an operation's weakest claim, so STS's `GetCallerIdentity`, `GetAccessKeyInfo` and `GetSessionToken` read `inferred` where they read `third-party-recorded`.
- `internal/auth` now imports `internal/fidelity` and `internal/evidence`, for the switch declaration alone.
