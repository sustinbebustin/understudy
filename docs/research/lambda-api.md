# Lambda API, function lifecycle and execution environment

Primary-source research for understudy phase 1. Researched 2026-10-08. Scope: the Lambda control plane, Invoke, and the execution environment (Runtime API, RIE, base images).

## Evidence key and pinned sources

Every claim carries an inline URL. Evidence classes:

| Tag | Meaning | Pin |
|---|---|---|
| SMITHY | AWS's own Lambda model (`restJson1`, service version 2015-03-31) | [api-models-aws @ f3c23808](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json) (commit dated 2026-09-09) |
| DOCS | AWS developer guide / API reference pages, fetched 2026-10-08 | URL on each claim |
| TF | hashicorp/terraform-provider-aws, what the provider sends and reads | [@ 972faab3](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go) |
| RIE-SRC | aws/aws-lambda-runtime-interface-emulator source | [@ 3ccddd7](https://github.com/aws/aws-lambda-runtime-interface-emulator/tree/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5) (latest release [v1.37](https://github.com/aws/aws-lambda-runtime-interface-emulator/releases/tag/v1.37)) |
| PROBE | I ran the RIE binary that ships inside the official images, 2026-10-08, and recorded what it did. Images: `public.ecr.aws/lambda/provided@sha256:e10c4765865b384b15eacc855a3f25ac61745d8dd1f510217deecf23b88fdbd5` (al2023), `public.ecr.aws/lambda/python@sha256:0fddf7542198843bd5a488b17e35473659fdf69f0788c7b3563f0231edf3384d` (3.13). Source for the images: [gallery.ecr.aws/lambda](https://gallery.ecr.aws/lambda/provided) | |
| REC | Responses LocalStack recorded against real AWS in its `aws_validated` snapshot tests. Third-party, not AWS-published, but the best available wire evidence for exact messages. [test_lambda_api.snapshot.json](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json), [test_lambda.snapshot.json](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json) (repo archived; last commit 2026-03-23) | |

Items marked **UNVERIFIED** are inferences, single-source, or not observable without real AWS. Where docs, model and observed behavior disagree, the disagreement is stated and the behavior clients actually see is preferred.

## 1. Findings that change the plan

1. **The RIE does not behave like Lambda's Invoke.** For a function error it returns HTTP 200 with the error JSON as body and no `X-Amz-Function-Error` header; for a timeout it returns HTTP 200 with the plain text `Task timed out after N.00 seconds`; for an init failure or runtime crash it returns HTTP 502 with a JSON body. See section 8.3 for the probe transcripts and [handlers.go](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/internal/lambda/rie/handlers.go) and [server.go](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/internal/lambda/rapidcore/server.go). Real Lambda returns `X-Amz-Function-Error: Unhandled` and a JSON body for all of these ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json)).
2. **A second concurrent request to one RIE crashes it** (nil-pointer panic in `Server.Invoke`, process exits, container stops). PROBE, section 8.3. understudy must serialize to one in-flight invocation per RIE process.
3. **The official entrypoint skips the RIE when `AWS_LAMBDA_RUNTIME_API` is set** and execs the runtime directly ([`/lambda-entrypoint.sh` extracted from the image](https://gallery.ecr.aws/lambda/provided), PROBE; same logic in the [RIE README](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/README.md)). understudy can therefore host the Runtime API itself in official images and get exact Lambda semantics. Decision in section 12.
4. **Async invoke payload limit is 1 MB, not 256 KB.** [Quotas page](https://docs.aws.amazon.com/lambda/latest/dg/gettingstarted-limits.html) and [Invoke API reference](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html) both say 1 MB. The 256 KB figure in the original phase 1 scope is outdated. 256 KB survives only as the SNS destination limit ([invocation-async-retain-records](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async-retain-records.html)).
5. **The Smithy model is wider than the documented limits.** `Timeout` is modeled 1..5400 and `MemorySize` 128..32768 ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json), `CreateFunctionRequest`) because of Lambda Managed Instances. The docs say 900 s and 10,240 MB for ordinary functions ([quotas](https://docs.aws.amazon.com/lambda/latest/dg/gettingstarted-limits.html)). Enforce the documented limits; above 900 AWS answers `ValidationException` `Value '901' at 'timeout' failed to satisfy constraint: Member must have value less than or equal to 900`, with no "1 validation error detected:" prefix (recorded 2026-10-14, `testdata/parity/lambda/R13/05-timeout-901.json`).
6. **Terraform's read path needs more than GetFunction.** It also calls `ListVersionsByFunction` (to compute `version` and `qualified_arn`) and `GetFunctionCodeSigningConfig` ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go), `resourceFunctionFlatten`). Both must exist for a clean second `plan`.
7. **Function URLs need two permission statements for new URLs since October 2025** (`lambda:InvokeFunctionUrl` and `lambda:InvokeFunction` with `lambda:InvokedViaFunctionUrl`). Older recorded behavior needed only the first ([urls-auth](https://docs.aws.amazon.com/lambda/latest/dg/urls-auth.html)).
8. **RIE hard-codes the invoked ARN** to `arn:aws:lambda:us-east-1:012345678912:function:<name>` regardless of region or account, and defaults memory to 3008 MB, log group to `/aws/lambda/Functions`, log stream to `$LATEST` ([handlers.go](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/internal/lambda/rie/handlers.go), PROBE).
9. **The Runtime API gained `Lambda-Runtime-Invocation-Id`** (optional to echo back; mismatch gives `400 InvalidInvocationId`) ([runtimes-api](https://docs.aws.amazon.com/lambda/latest/dg/runtimes-api.html)). Not emitted by RIE v1.37 (PROBE).
10. **Terraform waits start with a fixed 5 s delay** (`Delay: 5 * time.Second`) in `waitFunctionCreated` and `waitFunctionUpdated` ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go)). Every `aws_lambda_function` create or update costs at least 5 s wall time against any backend, including understudy. Not fixable server-side.

## 2. Wire protocol and routes

Lambda is `restJson1`. Error identification: header `X-Amzn-Errortype` (clients also accept body `__type` or `code`); clients sanitize by cutting at the first `:` then after the first `#` ([Smithy restJson1](https://smithy.io/2.0/aws/protocols/aws-restjson1-protocol.html)). Default content type `application/json`; blob `httpPayload` uses `application/octet-stream` (same page). REC shows the real service sending `x-amzn-errortype`, `x-amzn-requestid` and `content-type: application/json` on errors ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json), `test_function_revisions_permissions`).

Routes needed for phase 1, with the success status from the model. Note the API version prefix differs per operation group ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json), `@http` traits):

| Operation | Method and path | OK |
|---|---|---|
| CreateFunction | POST `/2015-03-31/functions` | 201 |
| GetFunction | GET `/2015-03-31/functions/{FunctionName}?Qualifier=` | 200 |
| GetFunctionConfiguration | GET `/2015-03-31/functions/{FunctionName}/configuration?Qualifier=` | 200 |
| ListFunctions | GET `/2015-03-31/functions?FunctionVersion=ALL&Marker=&MaxItems=&MasterRegion=` | 200 |
| DeleteFunction | DELETE `/2015-03-31/functions/{FunctionName}?Qualifier=` | 204 (model has no code; [REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json) `delete_response` shows 204) |
| UpdateFunctionCode | PUT `/2015-03-31/functions/{FunctionName}/code` | 200 |
| UpdateFunctionConfiguration | PUT `/2015-03-31/functions/{FunctionName}/configuration` | 200 |
| PublishVersion | POST `/2015-03-31/functions/{FunctionName}/versions` | 201 |
| ListVersionsByFunction | GET `/2015-03-31/functions/{FunctionName}/versions` | 200 |
| CreateAlias / GetAlias / UpdateAlias / DeleteAlias / ListAliases | POST,GET,PUT,DELETE `/2015-03-31/functions/{FunctionName}/aliases[/{Name}]` | 201,200,200,204,200 |
| AddPermission | POST `/2015-03-31/functions/{FunctionName}/policy?Qualifier=` | 201 |
| GetPolicy | GET `/2015-03-31/functions/{FunctionName}/policy?Qualifier=` | 200 |
| RemovePermission | DELETE `/2015-03-31/functions/{FunctionName}/policy/{StatementId}?Qualifier=&RevisionId=` | 204 |
| PutFunctionConcurrency | PUT `/2017-10-31/functions/{FunctionName}/concurrency` | 200 |
| GetFunctionConcurrency | GET `/2019-09-30/functions/{FunctionName}/concurrency` | 200 |
| DeleteFunctionConcurrency | DELETE `/2017-10-31/functions/{FunctionName}/concurrency` | 204 |
| TagResource / UntagResource / ListTags | POST,DELETE(`?tagKeys=`),GET `/2017-03-31/tags/{Resource}` | 204,204,200 |
| Create/Get/Update/Delete/ListFunctionUrlConfig(s) | POST,GET,PUT,DELETE `/2021-10-31/functions/{FunctionName}/url[?Qualifier=]`; list is GET `.../urls` | 201,200,200,204,200 |
| Put/Get/Update/Delete/ListFunctionEventInvokeConfig | PUT,GET,POST(update),DELETE `/2019-09-25/functions/{FunctionName}/event-invoke-config`; list is GET `.../event-invoke-config/list` | 200,200,200,204,200 |
| GetFunctionCodeSigningConfig | GET `/2020-06-30/functions/{FunctionName}/code-signing-config` | 200 |
| GetRuntimeManagementConfig | GET `/2021-07-20/functions/{FunctionName}/runtime-management-config` | 200 |
| GetFunctionRecursionConfig / PutFunctionRecursionConfig | GET,PUT `/2024-08-31/functions/{FunctionName}/recursion-config` | 200 |
| GetAccountSettings | GET `/2016-08-19/account-settings` | 200 |
| Invoke | POST `/2015-03-31/functions/{FunctionName}/invocations?Qualifier=` | 200 / 202 / 204 |
| InvokeWithResponseStream | POST `/2021-11-15/functions/{FunctionName}/response-streaming-invocations` | 200 |

Total operations in the model: 88 (layers, code signing, provisioned concurrency, capacity providers, durable executions, event source mappings and more). Event source mappings are covered by the SQS/ESM research, not here.

### 2.1 Error body shape

Modeled error structures differ in member casing, and the casing is on the wire: `InvalidParameterValueException`, `ResourceConflictException`, `PreconditionFailedException`, `TooManyRequestsException`, `RequestTooLargeException`, `PolicyLengthExceededException`, `AliasLimitExceededException`, `CodeStorageExceededException`, `InvalidRequestContentException` use **`message`** (lowercase) plus `Type`. `ResourceNotFoundException`, `ServiceException`, `NoPublishedVersionException`, `RecursiveInvocationException`, `PublicPolicyException`, `ServiceQuotaExceededException` and the 502 family use **`Message`**, except `ResourceNotReadyException` (502), which uses lowercase `message` (corrected by gap G7, 2026-10-08, checked at api-models-aws 1cfdfb4: https://github.com/aws/api-models-aws/blob/1cfdfb4bb9ea858e65623e66d73af04bec353201/models/lambda/service/2015-03-31/lambda-2015-03-31.json; this file's own model pin f3c2380 differs from the project pin 1cfdfb4, see [error-matrix.md](error-matrix.md) section 2). `TooManyRequestsException` additionally has `Reason` and `retryAfterSeconds` (bound to header `Retry-After`) ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)). Recorded real responses carry `"Type": "User"` for 4xx ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)); `Type` for 5xx is UNVERIFIED (`"Service"` is the usual Coral value).

HTTP status by error type, from the model's `@httpError`: 400 InvalidParameterValue, InvalidRequestContent, CodeStorageExceeded, PolicyLengthExceeded, PublicPolicy, AliasLimitExceeded, NoPublishedVersion, RecursiveInvocation, ResourceInUse, ModeNotSupported; 402 ServiceQuotaExceeded; 404 ResourceNotFound, CodeSigningConfigNotFound; 409 ResourceConflict; 412 PreconditionFailed; 413 RequestTooLarge; 415 UnsupportedMediaType; 429 TooManyRequests; 500 Service; 502 InvalidRuntime, InvalidZipFile, KMS*, EC2*, ENI*, ResourceNotReady, SubnetIPAddressLimitReached ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)).

**Frontend-generated errors that are not in the Smithy model** (recorded from real AWS, [REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)):

- `ValidationException`, HTTP 400 (the shape is not in the model, so boto3 keeps no extra members and the snapshot cannot show them; the wire has header `x-amzn-ErrorType: ValidationException`, a lower-case `message` and no `Type`, recorded 2026-10-14, `testdata/parity/lambda/R13/05-timeout-901.json`, `testdata/parity/lambda/R07/00-create-function-env-key-one-char.json`; corrected by gap G7, 2026-10-08, record case L01-hdr in [error-matrix.md](error-matrix.md) section 10): `1 validation error detected: Value '<v>' at '<camelCaseMember>' failed to satisfy constraint: Member must satisfy regular expression pattern: <regex>` / `Member must satisfy enum value set: [..]` / `Member must have length less than or equal to N`. Multiple: `2 validation errors detected: ...`. Used for: qualifier pattern, alias name pattern, statementId pattern, role ARN pattern (`at 'role'`), architectures enum and length (`Member must satisfy constraint: [Member must satisfy enum value set: [x86_64, arm64], Member must not be null]`, `Member must have length less than or equal to 1`), `functionVersion` enum `[ALL]`, function name pattern and length (`at 'functionName'`, `less than or equal to 140`), vpc ids, snapStart.applyOn, `invokeMode` enum `[RESPONSE_STREAM, BUFFERED]`, routing weights.
- `InvalidParameterValueException` also carries a validation-style message for `runtime`: `Value non-existent-runtime at 'runtime' failed to satisfy constraint: Member must satisfy enum value set: [nodejs20.x, python3.14, provided.al2023, ...]` and for function name length 64: `1 validation error detected: Value 'aaaa...' at 'functionName' failed to satisfy constraint: Member must have length less than or equal to 64` (HTTP 400, `Type: User`). Same page.
- `RequestEntityTooLargeException`, 413 (an unmodeled code; the model's `RequestTooLargeException` is the `Invoke` payload error): `Request must be smaller than 70167211 bytes for the CreateFunction operation` and `Zipped size must be smaller than 52428800 bytes`. Same page.
- `AccessDeniedException` 403 for another account's function ARN (`function_arn_other_account_exc`). Same page.

## 3. Names, ARNs and qualifiers

- Function name grammar (CreateFunction, 1..140 chars; the 64-char cap applies to the bare name): `^(arn:(aws[a-zA-Z-]*)?:lambda:)?((eusc-)?[a-z]{2}((-gov)|(-iso([a-z]?)))?-[a-z]+-\d{1}:)?(\d{12}:)?(function:)?([a-zA-Z0-9-_]+)(:(\$LATEST|[a-zA-Z0-9-_]+))?$` ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)); bare name limited to 64 chars ([API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html)). Read-side operations (GetFunction, Invoke, AddPermission, GetPolicy, Delete) use the wider `NamespacedFunctionName` (1..256, name allows `.`, qualifier allows `$LATEST.PUBLISHED`). Same model.
- Accepted forms: `my-function`, `my-function:v1`, full ARN, `123456789012:function:my-function` ([API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html)).
- Qualifier (query parameter): `^\$(LATEST(\.PUBLISHED)?)|[a-zA-Z0-9-_$]+$`, 1..128 ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)). Function URL qualifier must be an alias name, not a version number and not `$LATEST` (`((?!^\d+$)^[0-9a-zA-Z-_]+$)`), same model; REC shows `ValidationException` for `$LATEST`, `1`, `2` on `CreateFunctionUrlConfig`.
- Alias name: `(?!^[0-9]+$)([a-zA-Z0-9-_]+)`, 1..128. Version string `^(\$LATEST|[0-9]+)$`. Same model.
- Function ARN in responses: `arn:aws:lambda:<region>:<account>:function:<name>` for `$LATEST` via Create/GetFunctionConfiguration without qualifier; `...:function:<name>:<version>` for versions; `...:<name>:$LATEST` when `$LATEST` was addressed explicitly, and in `ListFunctions?FunctionVersion=ALL` and `ListVersionsByFunction` for the `$LATEST` row ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json), `test_publish_version_on_create`, `test_list_functions`).
- Mismatches recorded from AWS: name derives a qualifier that differs from the `Qualifier` param: `InvalidParameterValueException` `The derived qualifier from the function name does not match the specified qualifier.` Region mismatch in ARN: `ResourceNotFoundException` `Functions from 'ap-southeast-1' are not reachable in this region ('us-east-1')`. Same page.

## 4. CreateFunction

### 4.1 Input validation

All from [SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json) `CreateFunctionRequest` unless noted.

| Field | Required | Constraint |
|---|---|---|
| FunctionName | yes | see section 3 |
| Role | yes | `^arn:(aws[a-zA-Z-]*)?:iam::\d{12}:role/?[a-zA-Z_0-9+=,.@\-_/]+$`, max 10000. Bad value gives `ValidationException ... at 'role'` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)). Terraform retries `InvalidParameterValueException` messages `The role defined for the function cannot be assumed by Lambda` and `The provided execution role does not have permissions` ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go), `retryFunctionOp`), i.e. real Lambda checks the role is assumable; whether understudy should is a decision (section 12) |
| Code | yes | structure `FunctionCode`, below |
| Runtime | zip only | enum, below. "Specifying a runtime results in an error if you're deploying a function using a container image" ([docs in model](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)) |
| Handler | zip only | 0..128, `^[^\s]+$` |
| PackageType | no | `Zip` (default) or `Image` |
| Description | no | 0..256 |
| Timeout | no | model 1..5400; documented default 3, max 900 for standard functions ([quotas](https://docs.aws.amazon.com/lambda/latest/dg/gettingstarted-limits.html)) |
| MemorySize | no | model 128..32768; default 128; documented range 128..10240 in 1 MB steps ([quotas](https://docs.aws.amazon.com/lambda/latest/dg/gettingstarted-limits.html)) |
| Publish | no | bool, default false. "Set to true to publish the first version of the function during creation" |
| Architectures | no | list length exactly 1..1 of `x86_64` / `arm64`; default `x86_64`. Uppercase gives `ValidationException` (REC above) |
| Environment.Variables | no | key `^[a-zA-Z]([a-zA-Z0-9_])+$` (so at least 2 chars, starts with a letter); total 4 KB; reserved keys rejected ([configuration-envvars](https://docs.aws.amazon.com/lambda/latest/dg/configuration-envvars.html)). 4 KB message: `Lambda was unable to configure your environment variables because the environment variables you have provided exceeded the 4KB limit. String measured: {...}` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)). Reserved-key message: 400 `InvalidParameterValueException` "Lambda was unable to configure your environment variables because the environment variables you have provided contains reserved keys that are currently not supported for modification. Reserved keys used in this request: AWS_REGION" (recorded 2026-10-14, `testdata/parity/lambda/R13/05-env-aws-region.json`) |
| Layers | no | list of layer version ARNs, max 5 (`Cannot reference more than 5 layers.`, REC); ARN pattern `^arn:...:lambda:<region>:<acct>:layer:<name>:<n>$` |
| Tags | no | map; key `^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$` 1..128, value same pattern 0..256; `Number of tags exceeds resource tag limit.` (REC; limit of 50 UNVERIFIED) |
| EphemeralStorage.Size | no | 512..32768 in model; documented 512..10240 ([quotas](https://docs.aws.amazon.com/lambda/latest/dg/gettingstarted-limits.html)) |
| ImageConfig | image only | `EntryPoint` list max 1500, `Command` list max 1500, `WorkingDirectory` max 1000 |
| VpcConfig, FileSystemConfigs (max 1), DeadLetterConfig.TargetArn, KMSKeyArn, TracingConfig.Mode (`Active`/`PassThrough`), SnapStart.ApplyOn (`PublishedVersions`/`None`), LoggingConfig, CodeSigningConfigArn | no | accept and store |
| LoggingConfig | no | `LogFormat` `JSON`/`Text`, `ApplicationLogLevel` `TRACE..FATAL`, `SystemLogLevel` `DEBUG/INFO/WARN`, `LogGroup` 1..512 `^[\.\-_/#A-Za-z0-9]+$` |

`FunctionCode`: exactly one source in practice. `ZipFile` (blob; base64 on the wire, SDKs handle it), or `S3Bucket` (3..63, `^[0-9A-Za-z\.\-_]*(?<!\.)$`) + `S3Key` (1..1024) + optional `S3ObjectVersion`, or `ImageUri` (string). Plus `S3ObjectStorageMode` `COPY`/`REFERENCE` and `SourceKMSKeyArn`. Terraform sends exactly one of `ZipFile` / `ImageUri` / `S3Bucket`+`S3Key` ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go)).

Always-sent by Terraform: `Description` (possibly empty string), `MemorySize`, `Timeout`, `Role`, `PackageType`, `Publish`, `Tags`. For zip it also sends `Handler` and `Runtime`. So understudy sees explicit `Timeout: 3`, `MemorySize: 128`, `Description: ""` ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go)).

### 4.2 Runtime enum and deprecation

The model's `Runtime` enum has 53 values, including long-dead ones: `nodejs`, `nodejs4.3`, ..., `go1.x`, `provided`, `provided.al2`, `provided.al2023`, `python3.6`..`python3.15`, `nodejs12.x`..`nodejs26.x`, `java8`..`java25`, `java8.al2023`, `java11.al2023`, `java17.al2023`, `dotnetcore*`, `dotnet6/8/10`, `ruby2.5`..`ruby4.0` ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)). The real service accepts only a subset for create:

- Supported, with base images (AL2023 unless noted): `nodejs22.x`, `nodejs24.x`, `nodejs26.x` (preview), `python3.12`, `python3.13`, `python3.14`, `python3.15` (preview), `python3.10`/`python3.11` (AL2), `java21`, `java25`, `java8.al2023`/`java11.al2023`/`java17.al2023`, `java8.al2`/`java11`/`java17` (AL2), `dotnet8`, `dotnet10`, `ruby3.3`, `ruby3.4`, `ruby4.0`, `provided.al2023` ([lambda-runtimes](https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtimes.html)).
- Deprecated: create already blocked or soon blocked. For a deprecated runtime, AWS returns `InvalidParameterValueException` (400): `The runtime parameter of go1.x is no longer supported for creating or updating AWS Lambda functions. We recommend you use a supported runtime while creating or updating functions.` Recorded for `dotnetcore3.1`, `go1.x`, `java8`, `nodejs12.x`, `nodejs14.x`, `provided`, `python3.7`, `ruby2.7` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)). Block dates are in the [deprecated table](https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtimes.html) (e.g. `python3.9` create blocked from 2027-07-29, so still creatable today; `provided.al2` deprecated 2026-07-31, create blocked 2027-07-29). The doc says the enum rejection for an unknown or wrong-case value (e.g. `PYTHON3.9`) is the `Member must satisfy enum value set` message (REC).
- All supported runtimes support both architectures ([lambda-runtimes](https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtimes.html)).
- Go: use `provided.al2023` (or `provided.al2`); `go1.x` is deprecated ([lambda-golang](https://docs.aws.amazon.com/lambda/latest/dg/lambda-golang.html)). Phase 1 already targets `provided.al2023`.

### 4.3 Zip package limits and errors

- 50 MB zipped via API, 250 MB unzipped including layers, 5 layers, `/tmp` 512..10240 MB, container image 10 GB uncompressed, image settings 16 KB ([quotas](https://docs.aws.amazon.com/lambda/latest/dg/gettingstarted-limits.html)).
- Recorded errors: bad zip `InvalidParameterValueException` `Could not unzip uploaded file. Please check your file, then try to upload again.`; over unzipped: `InvalidParameterValueException` `Unzipped size must be smaller than 262144000 bytes`; over zipped: `RequestEntityTooLargeException` 413 `Zipped size must be smaller than 52428800 bytes`; S3 source missing: `InvalidParameterValueException` `Error occurred while GetObject. S3 Error Code: NoSuchBucket. S3 Error Message: The specified bucket does not exist` / `... NoSuchKey. S3 Error Message: The specified key does not exist.` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)).
- Zip extraction must be zip-slip safe. Files must be readable by the Lambda user; the image requirement is "The default Lambda user must be able to read all the files required" ([images-create](https://docs.aws.amazon.com/lambda/latest/dg/images-create.html)). Executable bits matter for `bootstrap` ("If the `bootstrap` file doesn't exist or isn't executable, your function returns a `Runtime.InvalidEntrypoint` error upon invocation", [runtimes-custom](https://docs.aws.amazon.com/lambda/latest/dg/runtimes-custom.html)).

### 4.4 Container image functions

- `PackageType: Image`, `Code.ImageUri`. Handler and Runtime must be omitted. The package type cannot be changed later. Updating a Zip function with `ImageUri` gives `Please don't provide ImageUri when updating a function with packageType Zip.`; updating an Image function without it gives `Please provide ImageUri when updating a function with packageType Image.` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json); package-type rule from [images-create](https://docs.aws.amazon.com/lambda/latest/dg/images-create.html)).
- Image requirements: implement the Runtime API; run on a read-only root filesystem with writable `/tmp`; Linux only; single-architecture manifests only; Docker v2 schema 2 or OCI manifests; max 10 GB uncompressed ([images-create](https://docs.aws.amazon.com/lambda/latest/dg/images-create.html)).
- Lifecycle: after create the function stays `Pending` while Lambda "optimizes" the image, then `Active`; a deleted image or revoked permission moves it to `Failed` ([images-create](https://docs.aws.amazon.com/lambda/latest/dg/images-create.html), [functions-states](https://docs.aws.amazon.com/lambda/latest/dg/functions-states.html)).
- `GetFunction.Code` for images carries `RepositoryType: "ECR"`, `ImageUri` and `ResolvedImageUri` (digest-resolved) ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json), `FunctionCodeLocation`; `ECR` literal UNVERIFIED). For zip, recorded `Code` is `{"Location": "<presigned S3 url>", "RepositoryType": "S3"}` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)).
- `ImageConfigResponse` echoes `ImageConfig` and an `Error` sub-structure `{ErrorCode, Message}` ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)).
- ImageConfig semantics: `EntryPoint` and `Command` override Dockerfile `ENTRYPOINT`/`CMD`, `WorkingDirectory` overrides `WORKDIR` ([model docs](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json): "Container image configuration values that override the values in the container image Dockerfile"). In AWS base images the handler is the single CMD argument (section 8.2).

### 4.5 CreateFunction response and defaults

The 201 body is a `FunctionConfiguration`. Recorded real response for a zip function created with only required fields (defaults visible) ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json), `test_function_state`):

```json
{"Architectures":["x86_64"],"CodeSha256":"...","CodeSize":123,"Description":"",
 "EphemeralStorage":{"Size":512},
 "FunctionArn":"arn:aws:lambda:us-east-1:111111111111:function:fn","FunctionName":"fn",
 "Handler":"handler.handler","LastModified":"2026-...+0000",
 "LoggingConfig":{"LogFormat":"Text","LogGroup":"/aws/lambda/fn"},
 "MemorySize":128,"PackageType":"Zip","RevisionId":"<uuid>",
 "Role":"arn:aws:iam::111111111111:role/r","Runtime":"python3.12",
 "RuntimeVersionConfig":{"RuntimeVersionArn":"arn:aws:lambda:us-east-1::runtime:<hash>"},
 "SnapStart":{"ApplyOn":"None","OptimizationStatus":"Off"},
 "State":"Pending","StateReason":"The function is being created.","StateReasonCode":"Creating",
 "Timeout":3,"TracingConfig":{"Mode":"PassThrough"},"Version":"$LATEST"}
```

Notes: `LastUpdateStatus` is absent in the create response and `Environment` appears only when supplied (REC shows `"Environment":{"Variables":{}}` when an empty map was sent). `LastModified` format is ISO-8601 `YYYY-MM-DDThh:mm:ss.sTZD`, e.g. `2023-11-15T00:37:46.592+0000` ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json) `LastModified` doc; layer sample in [adding-layers](https://docs.aws.amazon.com/lambda/latest/dg/adding-layers.html)). `FunctionEventInvokeConfig.LastModified` is instead an epoch-seconds float timestamp (`1573686021.479`, [invocation-async-configuring](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async-configuring.html)). `RevisionId` is a UUID and changes on every modification (REC `test_publish_with_update`). `CodeSha256` is the base64 SHA-256 of the package. `Environment` response is `{Variables, Error}` where `Error` is `{ErrorCode, Message}`.

Duplicate create: HTTP 409 `ResourceConflictException` message `Function already exist: <name>` (name only, not ARN) ([REC via Zappa placebo](https://github.com/zappa/Zappa/blob/master/tests/placebo/TestZappa.test_cli_aws/lambda.CreateFunction_3.json); same string in [LocalStack provider](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/localstack-core/localstack/services/lambda_/provider.py)).

## 5. State machine

### 5.1 State and LastUpdateStatus

Model enums ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)):

- `State`: `Pending`, `Active`, `Inactive`, `Failed`, `Deactivating`, `Deactivated`, `ActiveNonInvocable`, `Deleting`.
- `LastUpdateStatus`: `Successful`, `Failed`, `InProgress`.
- `StateReasonCode` (40 values) includes `Idle`, `Creating`, `Restoring`, `InvalidConfiguration`, `InternalError`, `ImageDeleted`, `ImageAccessDenied`, `InvalidImage`, `InvalidRuntime`, `InvalidZipFileException`, `FunctionError`, `FunctionError.InitTimeout`, `FunctionError.RuntimeInitError`, `FunctionError.InvalidEntryPoint`, `FunctionError.InvalidWorkingDirectory`, `FunctionError.PermissionDenied`, `FunctionError.InitResourceExhausted`, `KMSKeyAccessDenied`, `KMSKeyNotFound`, `DisabledKMSKey`, VPC/EFS codes. `LastUpdateStatusReasonCode` is the same set minus `Idle`, `Creating`, `Restoring`, `DrainingDurableExecutions`.

Semantics ([functions-states](https://docs.aws.amazon.com/lambda/latest/dg/functions-states.html)):

- `Pending`: after create, until resources are provisioned. "Lambda does not invoke a function during pending state. Any invocations or other API actions that operate on the function fail." Invoke, UpdateFunctionCode, UpdateFunctionConfiguration and PublishVersion all fail while creation is pending.
- `Active`: the only state in which invoke succeeds.
- `Failed`: "you must delete and recreate the function".
- `Inactive`: idle long enough that resources were reclaimed; an invoke "fails and Lambda sets the function to pending state until the function resources are recreated"; also used when the source image or S3 object is lost.
- During an update: `State` stays `Active`, `LastUpdateStatus` is `InProgress`; "Invocations continue to use the function's previous code and configuration until the update completes"; UpdateFunctionCode, UpdateFunctionConfiguration, PublishVersion and TagResource fail; on failure `State` stays `Active`, `LastUpdateStatus` is `Failed`, and invocations keep using the previous code and configuration.

Recorded real values:

- Create: `State Pending`, `StateReason "The function is being created."`, `StateReasonCode Creating`. After activation, `GetFunction` shows `State Active`, `LastUpdateStatus Successful` and no `StateReason` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json), `test_function_state`).
- UpdateFunctionCode / UpdateFunctionConfiguration response: `LastUpdateStatus InProgress`, `LastUpdateStatusReason "The function is being created."`, `LastUpdateStatusReasonCode Creating` (yes, the same wording as creation); after completion `LastUpdateStatus Successful` with no reason ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json), `test_function_lifecycle`).
- `ListVersionsByFunction` and `ListFunctions` items omit `State`, `StateReason*`, `LastUpdateStatus*` and `RuntimeVersionConfig` (REC `test_publish_version_on_create`, `list_versions_result`).
- Terraform's code tolerates an empty `LastUpdateStatus` by treating it as `InProgress`, and accepts `Active` or `ActiveNonInvocable` as creation targets ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go), `statusFunctionConfigurationLastUpdateStatus`, `waitFunctionCreated`).

### 5.2 Conflict behavior and exact messages

- Update during an update: HTTP 409 `ResourceConflictException`, message `The operation cannot be performed at this time. An update is in progress for resource: arn:aws:lambda:<region>:<acct>:function:<name>` (ARN is the unqualified function ARN for `$LATEST` operations; REC shows `...:function:<name>:1` for a version-qualified call) ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json), `update-during-in-progress-update-exc`). Clients match on the substring `An update is in progress for resource` ([aws-toolkit-vscode](https://github.com/aws/aws-toolkit-vscode/blob/master/packages/core/src/shared/clients/lambdaClient.ts), [sidecar](https://github.com/aarondfrancis/sidecar/blob/main/src/Clients/LambdaClient.php)). Terraform retries all `ResourceConflictException` on create/update config and `ResourceConflictException` containing `in progress` on PublishVersion ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go)).
- Invoke while `Pending`: HTTP 409 `ResourceConflictException`, message `The operation cannot be performed at this time. The function is currently in the following state: Pending` ([LocalStack provider](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/localstack-core/localstack/services/lambda_/invocation/lambda_service.py) and client retry matchers in [sidecar](https://github.com/aarondfrancis/sidecar/blob/main/src/Clients/LambdaClient.php) which also match `is currently in the following state: 'Pending'`). Two spellings are in the wild; AWS sends the unquoted one above, with `"Type":null` (recorded 2026-10-14 for a DryRun invoke, `testdata/parity/lambda/R13/04-dryrun-pending.json`).
- Other `ResourceConflictException` messages (REC): `Alias already exists: <alias ARN>`; `The statement id (s3) provided already exists. Please provide a new statement id, or remove the existing statement.`; `Failed to create function url config for [functionArn = <arn>]. Error message:  FunctionUrlConfig exists for this Lambda function` (two spaces before `FunctionUrlConfig`).

### 5.3 Waiters (what SDKs poll)

From the Smithy `smithy.waiters#waitable` traits ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)):

| Waiter | API | Success | Failure | Retry | min/max delay |
|---|---|---|---|---|---|
| FunctionExists | GetFunction | any 2xx | none | `ResourceNotFoundException` | 1 / 20 s |
| FunctionActive | GetFunctionConfiguration | `State == Active` | `State == Failed` | `State == Pending` | 5 / 300 |
| FunctionUpdated | GetFunctionConfiguration | `LastUpdateStatus == Successful` | `Failed` | `InProgress` | 5 / 300 |
| PublishedVersionActive | GetFunctionConfiguration | `State == Active` | `Failed` | `Pending` | 5 / 1560 |
| FunctionActiveV2 | GetFunction | `Configuration.State == Active` | `Failed` | `Pending` | 1 / 300 |
| FunctionUpdatedV2 | GetFunction | `Configuration.LastUpdateStatus == Successful` | `Failed` | `InProgress` | 1 / 300 |

Consequence: while `State` is `Inactive`, `Deactivating` etc. these waiters match no acceptor and keep polling until timeout. understudy should only emit `Pending`, `Active`, `Failed` (and `Deleting` is observed only transiently) for phase 1.

## 6. Reading and updating

### 6.1 GetFunction / GetFunctionConfiguration / ListFunctions

- `GetFunction` returns `{Configuration, Code, Tags, TagsError, Concurrency}`. `Concurrency` is `{ReservedConcurrentExecutions}` present only when reserved concurrency is set and no `Qualifier` is given. `Tags` returned only if the caller has `lambda:ListTags` ([SMITHY docs](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)). Terraform relies on both: with a qualifier it falls back to `GetFunctionConcurrency`, and it reads tags from `GetFunction.Tags` ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go)). If no reserved concurrency, TF sets `-1`.
- `Code.Location` is a presigned URL of the package ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)). Terraform does not download it.
- Missing function: 404 `ResourceNotFoundException` `Function not found: arn:aws:lambda:<region>:<acct>:function:<name>[:<qualifier>]` (body key `Message`, `Type: User`). Missing version `...:1221` same format. Missing alias: GetAlias `Cannot find alias arn: <aliasArn>`; UpdateAlias `Alias not found: <aliasArn>`; GetFunction with missing alias qualifier `Function not found: ...:<alias>` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)).
- `ListFunctions`: pagination with `Marker`/`NextMarker`; "returns a maximum of 50 items in each response, even if you set [MaxItems] higher"; `MaxItems` 1..10000 in the model. Default returns `$LATEST` configs with the unqualified ARN; `FunctionVersion=ALL` returns all versions, `$LATEST` row with `:$LATEST` ARN; invalid value gives `ValidationException` (enum `[ALL]`) ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json), [REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)).
- `ListVersionsByFunction`: sorted oldest to newest, `$LATEST` first ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go) `findLatestFunctionVersionByName` takes the last element: "List is sorted from oldest to latest"; REC shows `$LATEST` first then `1`). Terraform's `qualified_arn`/`version` equal the *last* entry, so after `Publish=true` it is version `N`; without any published version the last entry is `$LATEST`.

### 6.2 UpdateFunctionConfiguration

- Partial update: omitted fields keep their value. `Environment` is replaced wholesale: "the entire contents of the `Variables` structure is replaced" ([configuration-envvars](https://docs.aws.amazon.com/lambda/latest/dg/configuration-envvars.html)). Terraform clears env by sending `Environment.Variables = {}`, DLQ by `TargetArn: ""`, layers by `[]`, VPC by empty lists, ImageConfig by `{}` ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go)).
- Only `$LATEST` is mutable: "You can't modify the configuration of a published version" ([model docs](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)).
- `RevisionId` precondition: mismatch gives 412 `PreconditionFailedException`: `The Revision Id provided does not match the latest Revision Id. Call the GetFunction/GetAlias API to retrieve the latest Revision Id` (for AddPermission/RemovePermission the text says `Call the GetPolicy API`) ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)).
- Response is the full `FunctionConfiguration` with `LastUpdateStatus: InProgress` (section 5.1).

### 6.3 UpdateFunctionCode

- Zip: `ZipFile` or `S3Bucket`/`S3Key`/`S3ObjectVersion`; Image: `ImageUri`. Also `Architectures`, `Publish`, `PublishTo`, `DryRun` ("validate the request parameters and access permissions without modifying the function code"), `RevisionId`, `SourceKMSKeyArn` ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)).
- `Publish=true` is equivalent to a separate PublishVersion; the response then describes the new version (REC `test_publish_with_update`: `Version "1"`, `FunctionArn` with `:1`).
- "For a function defined as a container image, Lambda resolves the image tag to an image digest... if you update the image tag to a new image, Lambda does not automatically update the function" ([model docs](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)). So understudy should resolve and store the image ID at create/update time.
- Terraform: sends only the code source plus changed `Architectures`; waits via `waitFunctionUpdated` ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go)).

### 6.4 DeleteFunction

204. With `Qualifier` deletes that version only ("You can't delete a version that an alias references"); without it deletes all versions and aliases ([model docs](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)). `$LATEST` as qualifier: `InvalidParameterValueException` `$LATEST version cannot be deleted without deleting the function.` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)). Terraform waits until `GetFunction` 404s ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go) `waitFunctionDeleted`), so deletion should be effectively immediate or pass through `Deleting`. Delete does not remove the CloudWatch log group (UNVERIFIED primary; widely known behavior).

## 7. Versions, aliases, permissions, concurrency, tags, URLs, async config

### 7.1 Versions

- PublishVersion: 201, snapshots current `$LATEST` code and config as an immutable numbered version (1, 2, ...), "Lambda doesn't publish a version if the function's configuration and code haven't changed since the last version" ([model docs](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)). When nothing changed the call still returns 201 with the existing latest version (REC `repeated_publish_response`: `Version "1"`, same `RevisionId`).
- `CodeSha256` precondition: mismatch gives 400 `InvalidParameterValueException` `CodeSHA256 (<x>) is different from current CodeSHA256 in $LATEST (<actual>). Please try again with the CodeSHA256 in $LATEST.` `RevisionId` mismatch gives 412 (section 6.2). `Description` overrides the description for the version ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json), model docs).
- Publishing while `Pending` or `InProgress` fails with `ResourceConflictException` (section 5).
- Published versions have `State: Active`, `LastUpdateStatus: Successful` once ready and carry their own `RevisionId`. A published version is `Pending` immediately after publish (REC `test_publish_with_update`, `get_function_version_result`, `State Pending`, `StateReasonCode Creating`) until activated; the `PublishedVersionActive` waiter exists for this ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)).
- `FunctionArn` of a version ends in `:N`. Environment, handler, memory, timeout, layers, role etc. are frozen per version. Tags, reserved concurrency and the DLQ are function-level ("Function versions use the same dead-letter queue settings as the unpublished version", [invocation-async-retain-records](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async-retain-records.html); tags: "Tags on function aliases and versions are not supported. Please specify a function ARN.", REC).

### 7.2 Aliases

- CreateAlias 201: `{AliasArn, Name, FunctionVersion, Description, RoutingConfig, RevisionId}`; Get 200; Update 200; Delete 204; List returns `{Aliases, NextMarker}` and filters by `FunctionVersion` ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)).
- `RoutingConfig.AdditionalVersionWeights`: map version to weight in 0.0..1.0 (keys must match `[0-9]+`, so `$LATEST` is rejected). Recorded rules: at most 1 additional version (`Number of items in AdditionalVersionWeights cannot be greater than 1`); the additional version may not equal the alias's primary version (`Invalid function version 1. Function version 1 is already included in routing configuration.`); `$LATEST` can't be the target of a weighted alias (`$LATEST is not supported for an alias pointing to more than 1 version`); alias name that is all digits is invalid ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)). Phase 1 scope says "basic" aliases; weighted routing can be a stored-config feature plus probabilistic choice at invoke (the clock/fault seed should drive the choice).
- An alias can point to `$LATEST`. Invoking `fn:alias` reports `X-Amz-Executed-Version` as the resolved version ([API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html): "When you invoke a function with an alias, this indicates which version the alias resolved to").
- Missing target version: `ResourceNotFoundException` `Function not found: arn:...:function:<name>:10` (REC).

### 7.3 Permissions and policy (AddPermission, GetPolicy, RemovePermission)

AddPermission request ([API_AddPermission](https://docs.aws.amazon.com/lambda/latest/api/API_AddPermission.html), [SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)):

| Field | Constraint |
|---|---|
| StatementId | required, 1..100, `^([a-zA-Z0-9-_]+)$`. Bad value gives `ValidationException` (`example.com` is invalid, REC) |
| Action | required, `^(lambda:[*]|lambda:[a-zA-Z]+|[*])$` |
| Principal | required, `^[^\s]+$`, max 2048. `The provided principal was invalid. Please check the principal and try again.` for malformed (REC) |
| SourceArn | optional ARN; "Lambda configures the comparison using the `StringLike` operator" per the API page, but the stored condition is `ArnLike` (REC, TF below) |
| SourceAccount | optional, `\d{12}` |
| PrincipalOrgID | optional, `^o-[a-z0-9]{10,32}$`, 12..34 |
| EventSourceToken | optional (Alexa), `[a-zA-Z0-9._\-]+` max 256 |
| FunctionUrlAuthType | `NONE` / `AWS_IAM` |
| InvokedViaFunctionUrl | bool |
| Qualifier (query) | version or alias; "Lambda does not support adding policies to version $LATEST": `InvalidParameterValueException` `We currently do not support adding policies for $LATEST.` (REC). If qualified, the invoker must use the qualified ARN |
| RevisionId | precondition, 412 on mismatch |

Response 201 `{"Statement": "<JSON string of the statement>"}` (the CLI pretty-prints it as an object, [CLI add-permission](https://docs.aws.amazon.com/cli/latest/reference/lambda/add-permission.html)). Recorded statement shapes ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json), `test_add_lambda_permission_fields`):

```json
{"Sid":"sns","Effect":"Allow","Principal":{"Service":"sns.amazonaws.com"},
 "Action":"lambda:InvokeFunction","Resource":"arn:aws:lambda:us-east-1:111111111111:function:fn",
 "Condition":{"ArnLike":{"AWS:SourceArn":"arn:aws:sns:us-east-1:111111111111:t"},
              "StringEquals":{"AWS:SourceAccount":"111111111111"}}}
```

- Principal rendering: a service principal becomes `{"Service": "<domain>"}`; an account id or IAM ARN becomes `{"AWS": "arn:aws:iam::<acct>:root"}` / the ARN (but AWS refused the 12-digit account id `123456789012` with 400 `InvalidParameterValueException` "The provided principal was invalid. Please check the principal and try again.", recorded 2026-10-14, `testdata/parity/lambda/R07/02-add-permission-account.json`; the rewrite stays unrecorded); `*` stays the string `"*"` (REC `add_permission_principal_*`, [CLI example](https://docs.aws.amazon.com/cli/latest/reference/lambda/add-permission.html)). Terraform reads Principal as either string or an object with `AWS` or `Service` ([TF permission.go](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/permission.go)).
- Condition keys and operators (what Terraform parses back): `StringEquals`: `AWS:SourceAccount`, `lambda:FunctionUrlAuthType`, `aws:PrincipalOrgID`, `lambda:EventSourceToken`; `ArnLike`: `AWS:SourceArn`; `Bool`: `lambda:InvokedViaFunctionUrl` = `"true"` (string) ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/permission.go)). Resource is the function ARN, with `:qualifier` appended when a qualifier was given. `Resource`, `Action` are strings, not arrays (TF's struct requires strings).
- A `Condition` block exists only when the request carried condition inputs: in the recorded tests `SourceAccount` was passed explicitly for the `*`, service and ARN principals (so `AWS:SourceAccount` appears) and omitted for the account principal (so no `Condition`) ([test inputs](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.py), `test_add_lambda_permission_fields`). Do not synthesize conditions.
- GetPolicy: 200 `{"Policy": "<JSON string>", "RevisionId": "<uuid>"}`. Policy document: `{"Version":"2012-10-17","Id":"default","Statement":[...]}` ([CLI get-policy](https://docs.aws.amazon.com/cli/latest/reference/lambda/get-policy.html)). Statement order is insertion order. `RevisionId` changes on each Add/Remove.
- Errors: GetPolicy on a function without a policy gives 404 `ResourceNotFoundException` `The resource you requested does not exist.` (REC for URL config; the same text for GetPolicy, with capital `Message` and `Type` `User`, recorded 2026-10-14, `testdata/parity/lambda/R07/02-get-policy-none.json`); RemovePermission with no policy: `No policy is associated with the given resource.`; RemovePermission unknown sid: `Statement non-existent is not found in resource policy.`; RemovePermission on a missing function: `No policy found for: arn:...:function:doesnotexist` (REC). Duplicate statement id: 409 (section 5.2). Policy size limit 20 KB (`PolicyLengthExceededException`, [quotas](https://docs.aws.amazon.com/lambda/latest/dg/gettingstarted-limits.html)).
- RemovePermission statement id pattern is wider than AddPermission: `^([a-zA-Z0-9-_.]+)$` ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)).
- Terraform serializes `AddPermission` calls per function with a mutex because of an acknowledged service bug with parallel calls, and retries `ResourceConflictException` and `ResourceNotFoundException` on create ([TF permission.go](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/permission.go)). understudy should make policy mutations atomic per function and bump `RevisionId`.
- Phase 1 does not enforce IAM, so these statements are stored, returned and (for function URLs with `AuthType NONE`) optionally evaluated (section 11).

### 7.4 Concurrency

- `PutFunctionConcurrency` `{ReservedConcurrentExecutions >= 0}` returns `{ReservedConcurrentExecutions}`; Get returns the same (empty object when unset); Delete 204. Reserved concurrency is function-level: `put` with a qualified function name gives `InvalidParameterValueException` `This operation is permitted on Lambda functions only. Aliases and versions do not support this operation. Please specify either a function name or an unqualified function ARN.` ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json), [REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)).
- Effect on invoke: reserved 0 or exhausted gives sync invoke 429 `TooManyRequestsException` with `Reason: ReservedFunctionConcurrentInvocationLimitExceeded` and message `Rate Exceeded.`; account-level exhaustion has `Reason: ConcurrentInvocationLimitExceeded` ([API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html), REC `test_reserved_concurrency`). With reserved concurrency 0 and async invoke, events go straight to the on-failure destination/DLQ with condition `ZeroReservedConcurrency` and `approximateInvokeCount 0`, without retries ([invocation-async-retain-records](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async-retain-records.html), REC `msg`).
- Account limits: 1,000 concurrent executions default ([quotas](https://docs.aws.amazon.com/lambda/latest/dg/gettingstarted-limits.html)). `GetAccountSettings` returns `AccountLimit {TotalCodeSize, CodeSizeUnzipped (262144000), CodeSizeZipped (52428800), ConcurrentExecutions, UnreservedConcurrentExecutions}` and `AccountUsage {TotalCodeSize, FunctionCount}`. Setting reserved above `unreserved - 100` is rejected: `Specified ReservedConcurrentExecutions for function decreases account's UnreservedConcurrentExecution below its minimum value of [<n>].` (REC; the 100 minimum is UNVERIFIED from this page, widely documented).
- Phase 1 says "concurrency settings (stored)". Enforcing the 429 path is cheap and testable; recommended for reserved concurrency (section 12).

### 7.5 Tags

TagResource `POST /2017-03-31/tags/{Resource}` body `{"Tags": {...}}` → 204 (overwrites existing keys); UntagResource `DELETE ...?tagKeys=A&tagKeys=B` → 204 (untagging a nonexistent key is not an error); ListTags `{"Tags": {...}}`. `{Resource}` must be a function ARN without a qualifier (or `$LATEST`); version/alias ARNs give `Tags on function aliases and versions are not supported. Please specify a function ARN.` Missing function: `Function not found: arn:...`. Empty `Tags` on tag: `An error occurred and the request cannot be processed.` Missing `tagKeys`: `ValidationException` `Value null at 'tagKeys' failed to satisfy constraint: Member must not be null` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json), resource ARN pattern in [SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)). Tagging fails while an update is `InProgress` ([functions-states](https://docs.aws.amazon.com/lambda/latest/dg/functions-states.html)).

### 7.6 Function URLs

Control plane ([API_CreateFunctionUrlConfig](https://docs.aws.amazon.com/lambda/latest/api/API_CreateFunctionUrlConfig.html), [SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)):

- Create: `AuthType` required (`NONE`/`AWS_IAM`); optional `Cors`, `InvokeMode` (`BUFFERED` default, `RESPONSE_STREAM`). Response 201: `FunctionUrl` (string, 40..100 chars), `FunctionArn`, `AuthType`, `Cors`, `CreationTime`, `InvokeMode`. Get adds `LastModifiedTime`.
- `Cors`: `AllowCredentials` bool, `AllowHeaders` ≤100 (each ≤1024), `AllowMethods` ≤6, `AllowOrigins` ≤100 (each 1..253), `ExposeHeaders` ≤100, `MaxAge` 0..86400.
- Qualifier must be an alias name (section 3). One URL config per function or alias; duplicate gives 409 (section 5.2). Not-found: `ResourceNotFoundException` `The resource you requested does not exist.` (REC `get_function_url_config`). `ListFunctionUrlConfigs` `MaxItems` 1..50 ([SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)).
- URL format: `https://<url-id>.lambda-url.<region>.on.aws` ([urls-invocation](https://docs.aws.amazon.com/lambda/latest/dg/urls-invocation.html)). The `url-id` is 32 lowercase alphanumerics in practice (example `pfn5bdb2dl5mzkbn6eb2oi3xfe0nthdn` in [LocalStack models](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/localstack-core/localstack/services/lambda_/invocation/lambda_models.py); AWS ids are 32 characters from `[a-z2-7]` with `0` at index 26, recorded 2026-10-14, `testdata/parity/lambda/R13/00-create-url-1.json` to `00-create-url-10.json`). "Once you create a function URL, its URL endpoint never changes." The Smithy `FunctionUrl` requires 40..100 chars, and the real URL ends with a trailing `/` (Terraform docs; recorded 2026-10-14, `testdata/parity/lambda/R13/00-create-url-1.json`).
- A request-time `Host` header routes to the function: LocalStack routes on `<api_id>.lambda-url.<region>.<server>` ([urlrouter.py](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/localstack-core/localstack/services/lambda_/urlrouter.py)). understudy needs host-based routing on its single port.
- Auth: with `AuthType NONE`, "your function's resource-based policy is always in effect and must grant public access before your function URL can receive requests"; absence gives 403 ([urls-auth](https://docs.aws.amazon.com/lambda/latest/dg/urls-auth.html)). Recorded 403 body: `{"Message":"Forbidden. For troubleshooting Function URL authorization issues, see: https://docs.aws.amazon.com/lambda/latest/dg/urls-auth.html"}` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json), `test_lambda_permission_url_invocation`).
- Required policy statements for a public URL, since October 2025 ([urls-auth](https://docs.aws.amazon.com/lambda/latest/dg/urls-auth.html)):

```json
[{"Sid":"FunctionURLAllowPublicAccess","Effect":"Allow","Principal":"*","Action":"lambda:InvokeFunctionUrl",
  "Resource":"arn:aws:lambda:us-east-2:123456789012:function:my-function",
  "Condition":{"StringEquals":{"lambda:FunctionUrlAuthType":"NONE"}}},
 {"Sid":"FunctionURLInvokeAllowPublicAccess","Effect":"Allow","Principal":"*","Action":"lambda:InvokeFunction",
  "Resource":"arn:aws:lambda:us-east-2:123456789012:function:my-function",
  "Condition":{"Bool":{"lambda:InvokedViaFunctionUrl":"true"}}}]
```

  Console/SAM create these automatically; API/CLI/CloudFormation/Terraform callers must add both via `AddPermission` (`--function-url-auth-type NONE` for the first, `--invoked-via-function-url` for the second). "If you delete a function URL with auth type `NONE`, Lambda doesn't automatically delete the associated resource-based policy" (same page). `AWS_IAM` requires SigV4 on the request and both IAM actions ([urls-invocation](https://docs.aws.amazon.com/lambda/latest/dg/urls-invocation.html)).

### 7.7 Async invoke configuration and destinations

- `PutFunctionEventInvokeConfig` (PUT, overwrites; omitted settings are removed), `UpdateFunctionEventInvokeConfig` (POST, partial), Get, Delete, List. Qualifier optional (function, version or alias). `MaximumRetryAttempts` 0..2 (default 2), `MaximumEventAgeInSeconds` 60..21600 (default 6 h), `DestinationConfig.{OnSuccess,OnFailure}.Destination` ARN ≤350 ([invocation-async-configuring](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async-configuring.html), [SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json)).
- Response: `{LastModified (epoch float), FunctionArn (qualified, `:$LATEST` when unqualified), MaximumRetryAttempts, MaximumEventAgeInSeconds, DestinationConfig: {OnSuccess: {}, OnFailure: {}}}`. The empty `DestinationConfig` objects are always present; unset numeric fields are omitted ([invocation-async-configuring](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async-configuring.html), [REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda_api.snapshot.json)).
- Errors (REC): no settings given: `You must specify at least one of error handling or destination setting.`; destination is the function itself: `You can't specify the function as a destination for itself.`; missing destination function: `The destination ARN arn:...:function:doesnotexist is invalid.`; wrong service ARN: `The provided destination config DestinationConfig(onSuccess=OnSuccess(destination=<arn>), onFailure=null) is invalid.`; missing config: 404 `The function arn:...:function:<name>:$LATEST doesn't have an EventInvokeConfig`; missing function on Put: `The function doesn't exist.`
- Destination types: SQS standard queue, SNS standard topic, Lambda function, EventBridge bus, S3 bucket (on-failure only). FIFO queues/topics unsupported and produce a `DestinationDeliveryFailures` metric ([invocation-async-retain-records](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async-retain-records.html)). Invocation record:

```json
{"version":"1.0","timestamp":"2019-11-14T18:16:05.568Z",
 "requestContext":{"requestId":"e4b46cbf-...","functionArn":"arn:aws:lambda:us-east-1:123456789012:function:my-function:$LATEST",
                   "condition":"RetriesExhausted","approximateInvokeCount":3},
 "requestPayload":{...},
 "responseContext":{"statusCode":200,"executedVersion":"$LATEST","functionError":"Unhandled"},
 "responsePayload":{"errorMessage":"..."}}
```

  Source: [invocation-async-retain-records](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async-retain-records.html). Conditions seen: `RetriesExhausted`; `ZeroReservedConcurrency` (REC); `EventAgeExceeded` (name from AWS blog usage; UNVERIFIED on the docs page). SQS/SNS receive the record as `Message`; Lambda as the payload; EventBridge as `detail` with `source: "lambda"` and `detail-type` `Lambda Function Invocation Result - Success|Failure`; S3 key `aws/lambda/async/<function-name>/YYYY/MM/DD/YYYY-MM-DDTHH.MM.SS-<uuid>` (same page).
- DLQ (function-level `DeadLetterConfig.TargetArn`, SQS or SNS standard): message body is the original event; message attributes `RequestID` (String), `ErrorCode` (Number, the HTTP status), `ErrorMessage` (String, first 1 KB). On send failure the event is deleted and `DeadLetterErrors` is emitted (same page).

## 8. Invoke

### 8.1 Request and response

([API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html), [SMITHY](https://github.com/aws/api-models-aws/blob/f3c23808b1414b9e9e23373dc40d3fc2bbca3608/models/lambda/service/2015-03-31/lambda-2015-03-31.json))

```
POST /2015-03-31/functions/{FunctionName}/invocations?Qualifier={Qualifier}
X-Amz-Invocation-Type: Event | RequestResponse | DryRun     (default RequestResponse)
X-Amz-Log-Type: None | Tail                                 (sync only)
X-Amz-Client-Context: <base64, up to 3,583 bytes>           (sync only; passed to the function)
X-Amz-Tenant-Id, X-Amz-Durable-Execution-Name               (ignore in phase 1)
<payload bytes>

HTTP/1.1 200 (RequestResponse) | 202 (Event) | 204 (DryRun)
X-Amz-Function-Error: <string>        present only on function errors
X-Amz-Log-Result: <base64 of the last 4 KB of the execution log>   (LogType Tail)
X-Amz-Executed-Version: <$LATEST | N>
<response payload>
```

- Recorded success shapes: RequestResponse has `ExecutedVersion`, `StatusCode 200`; Event returns `StatusCode 202` with empty body; DryRun returns `204` with empty body (no `ExecutedVersion` recorded); with `LogType Tail`, `LogResult` is present ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json), `test_invocation_type_*`, `test_invocation_with_logs`). `DryRun` "Validate[s] parameter values and verif[ies] that the user or role has permission to invoke the function" ([API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html)). A dry run does not execute code; it fails with 409 while the function is `Pending` (recorded 2026-10-14, `testdata/parity/lambda/R13/04-dryrun-pending.json`).
- The payload is JSON. AWS accepts an empty payload and a `null` payload with 200 (recorded 2026-10-14, `testdata/parity/lambda/R13/04-payload-empty.json`, `04-payload-null.json`); what the function receives for an empty one is UNVERIFIED; LocalStack substitutes `b"{}"` ([lambda_service.py](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/localstack-core/localstack/services/lambda_/invocation/lambda_service.py)). Invalid JSON body: 400 `InvalidRequestContentException` message `Could not parse request body into json: Could not parse payload into json: <jackson message>` (REC `test_lambda_invoke_payload_encoding_error`). `ClientContext` bad base64 is also `InvalidRequestContentException` ([API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html) describes `InvalidRequestContentException` as body or header invalid).
- Missing function: 404 `ResourceNotFoundException` `Function not found: arn:aws:lambda:<region>:<acct>:function:<name>:$LATEST` for an unqualified Invoke, unlike the read operations, which name the unqualified ARN (REC `test_invoke_exceptions`, re-recorded 2025-11; the older `invoke_function_doesnotexist` capture shows the unqualified ARN).
- Non-JSON content type: `UnsupportedMediaTypeException` 415 (`The content type of the Invoke request body is not JSON`, [API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html)). In practice SDKs send `application/octet-stream`/none for blob payloads, so understudy must not reject on content type (UNVERIFIED; recommended).
- `Qualifier` and name-qualifier combos follow section 3. `NoPublishedVersionException` when `$LATEST.PUBLISHED` is requested with no versions ([API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html)).
- `X-Amzn-RequestId` is returned on every response and is the `Lambda-Runtime-Aws-Request-Id` the function sees (REC `test_request_id_invoke`; the same id appears in the `START`/`END`/`REPORT` lines).
- Retries and logs for Event invokes: each retry produces its own `START ... END ... REPORT` set (REC `test_invocation_type_event_error` shows two attempts back to back in the log stream, with `Init Duration` only on the first).

### 8.2 Payload limits

- Sync: 6 MB each for request and response. The response limit is 6,291,556 bytes, the figure in its error: `Response payload size exceeded maximum allowed payload size (6291556 bytes).`; the request limit is 6,291,456 bytes (6 MiB), see the oversized-request item below. Async: 1 MB ([quotas](https://docs.aws.amazon.com/lambda/latest/dg/gettingstarted-limits.html), [API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html)); streamed responses 200 MB. Request line plus headers 1 MB combined (quotas).
- Oversized sync *response*: the *invoke succeeds with a function error*: `X-Amz-Function-Error: Unhandled`, status 200, payload `{"errorMessage":"Response payload size exceeded maximum allowed payload size (6291556 bytes).","errorType":"Function.ResponseSizeTooLarge"}` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json), `test_lambda_too_large_response`; the RIE has the same constant `Function.ResponseSizeTooLarge`, [fatalerror.go](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/internal/lambda/fatalerror/fatalerror.go)).
- Oversized *request*: 413 with the unmodeled `RequestEntityTooLargeException` (as for CreateFunction), not the model's `RequestTooLargeException`: `Request must be smaller than 6291456 bytes for the InvokeFunction operation`, a limit of 6,291,456 bytes. Source: AWS's own Lambda test tool, which mirrors the front end ([aws-lambda-dotnet LambdaTestTool-v2 LambdaRuntimeAPI.cs](https://github.com/aws/aws-lambda-dotnet/blob/master/Tools/LambdaTestTool-v2/src/Amazon.Lambda.TestTool/Services/LambdaRuntimeAPI.cs)); no recording against AWS. An Event payload over 1 MB is recorded (R13, 2026-10-14): 413 `{"Message":"1048688 byte payload is too large for the Event invocation type (limit 1048576 bytes)"}`, naming the payload's size (`testdata/parity/lambda/R13/04-event-over-1mb.json`). For CreateFunction the frontend message is `Request must be smaller than 70167211 bytes for the CreateFunction operation` (REC).

### 8.3 Function errors: what is returned

`X-Amz-Function-Error` header is present and the body is the error object; HTTP status stays 200 ([API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html): "The status code in the API response doesn't reflect function errors"). Every recorded case uses the value `Unhandled` (handler exception, runtime import failure, runtime exit, timeout, oversized response) ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json)). The value `Handled` is described historically but not observed; treat it as UNVERIFIED and never emit it.

Recorded real payloads (REC `test_lambda.snapshot.json`):

| Cause | Payload |
|---|---|
| Python handler raises | `{"errorMessage":"Handler fails","errorType":"Exception","requestId":"<uuid>","stackTrace":["  File \"/var/task/lambda_handler_error.py\", line 2, in handler\n    raise Exception(\"Handler fails\")\n"]}` |
| Python module import fails | same shape with `"requestId":""` |
| Timeout | `{"errorType":"Sandbox.Timedout","errorMessage":"RequestId: <uuid> Error: Task timed out after 1.00 seconds"}` |
| Runtime process exits | `{"errorType":"Runtime.ExitError","errorMessage":"RequestId: <uuid> Error: Runtime exited without providing a reason"}`; with a code: `... Error: Runtime exited with error: exit status 127` |
| Segfault/hang | reported as timeout (`Sandbox.Timedout ... 30.00 seconds`) |
| Response too large | `Function.ResponseSizeTooLarge` (above) |

The timeout payload has been recorded in two generations: the older `{"errorMessage": "<date> <request-id> Task timed out after 1.00 seconds"}` (no `errorType`; `test_lambda_invoke_timed_out_environment_reuse`) and the current `{"errorType":"Sandbox.Timedout","errorMessage":"RequestId: <id> Error: Task timed out after 1.00 seconds"}` (`test_lambda_invoke_with_timeout`, `test_lambda_runtime_exit_segfault`). Emit the current one; the old one matches the "old style" log wording in [lambda-runtime-environment](https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtime-environment.html). That same recording confirms the reset semantics in section 9.6: after the timeout, the in-memory counter restarted at 0 while the file written to `/tmp` was still present.

Shapes by runtime differ: the Python RIC adds `requestId` and `stackTrace`; the Go library emits `{"errorMessage":"...","errorType":"<go type>"}` with an optional `stackTrace` object ([aws-lambda-go messages](https://github.com/aws/aws-lambda-go/tree/41118539f90fa1989458560031d82a16b3686722/lambda/messages), `reportFailure` in [invoke_loop.go](https://github.com/aws/aws-lambda-go/blob/41118539f90fa1989458560031d82a16b3686722/lambda/invoke_loop.go)). The Runtime API accepts any JSON body for `/error`; the platform forwards it unmodified as the Invoke payload ([runtimes-api](https://docs.aws.amazon.com/lambda/latest/dg/runtimes-api.html)).

Important subtlety: aws-lambda-go does **not** set the `Lambda-Runtime-Function-Error-Type` header on `/error`; it only defines it as an HTTP *trailer* for mid-stream errors ([runtime_api_client.go](https://github.com/aws/aws-lambda-go/blob/41118539f90fa1989458560031d82a16b3686722/lambda/runtime_api_client.go)). So the error-type header is optional and the platform must classify any POST to `/error` as a function error regardless of headers. Header values are normalized: pattern `(Runtime|Function)\.[A-Z][a-zA-Z]+` is kept, otherwise `Runtime.Unknown`/`Function.Unknown` ([fatalerror.go](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/internal/lambda/fatalerror/fatalerror.go), [runtimes-api](https://docs.aws.amazon.com/lambda/latest/dg/runtimes-api.html)).

Init failures at invoke time: for a failed init the invoke returns the runtime's init-error body with `X-Amz-Function-Error: Unhandled` (UNVERIFIED for header; LocalStack snapshot `test_lambda_runtime_error` shows `FunctionError Unhandled`, `ExecutedVersion $LATEST`, status 200 and the Python import traceback).

### 8.4 Other invoke errors (before the function runs)

From the Invoke error list ([API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html)): 400 `InvalidParameterValueException`, `InvalidRequestContentException`, `ModeNotSupportedException`, `NoPublishedVersionException`, `RecursiveInvocationException`; 404 `ResourceNotFoundException`; 409 `ResourceConflictException` (function not `Active`); 413 `RequestTooLargeException`; 415 `UnsupportedMediaTypeException`; 429 `TooManyRequestsException`; 500 `ServiceException`; 502 `InvalidRuntimeException`, `InvalidZipFileException`, `KMS*Exception`, etc.; `ResourceNotReadyException` 502. 429 has `Reason`, a `Retry-After` header and `retryAfterSeconds`.

### 8.5 LogType Tail

`X-Amz-Log-Result` = base64 of the *last 4 KB* of the invocation's log, including the `START`, function output, `END` and `REPORT` lines. Recorded decoded content for a Python function: `START RequestId: <id> Version: $LATEST\n{}\nEND RequestId: <id>\nREPORT RequestId: <id>\tDuration: <x> ms\tBilled Duration: <y> ms\tMemory Size: 128 MB\tMax Memory Used: <z> MB\tInit Duration: <i> ms\t\n` ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json), `test_invocation_with_logs`; "last 4 KB, base64-encoded" per [API_Invoke](https://docs.aws.amazon.com/lambda/latest/api/API_Invoke.html)). Applies to sync invokes only. Whether truncation lands on a line boundary: UNVERIFIED.

### 8.6 Async semantics

- `Event` invoke validates, enqueues, returns 202 with an empty body; if the event can't be queued the error is returned ([invocation-async](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async.html)).
- Function errors (including timeouts) retry up to 2 more times: "one-minute wait between the first two attempts, and two minutes between the second and third attempts". Throttling (429) and system errors (5xx): the event goes back to the queue and is retried "for up to 6 hours by default", with exponential retry interval "from 1 second after the first attempt to a maximum of 5 minutes". Events can be delivered more than once even without errors. Expired or exhausted events are discarded, or sent to DLQ/destination ([invocation-async-error-handling](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async-error-handling.html)).
- `MaximumRetryAttempts` and `MaximumEventAgeInSeconds` are configurable per function/version/alias (section 7.7). Unqualified invokes use the `$LATEST` config (UNVERIFIED; implied by the `$LATEST`-qualified ARN in the config response).
- Retries and request ids: "A single request ID might result in multiple invocation attempts, each with its own unique invocation ID" ([runtimes-api](https://docs.aws.amazon.com/lambda/latest/dg/runtimes-api.html)). So the same `Lambda-Runtime-Aws-Request-Id` is reused across retries of one async event and each attempt gets a new `Lambda-Runtime-Invocation-Id`. REC `test_request_id_async_invoke_with_retry` shows two `END` lines for one async invoke (ids normalized in the snapshot, so reuse of the id is inferred from the docs, not observed).
- Delays on the emulator clock: 60 s and 120 s between function-error attempts. Under the controllable clock these are skippable.

## 9. Execution environment

### 9.1 Runtime API (version 2018-06-01)

All from [runtimes-api](https://docs.aws.amazon.com/lambda/latest/dg/runtimes-api.html) unless noted. Base URL: `http://${AWS_LAMBDA_RUNTIME_API}/2018-06-01`.

| Endpoint | Method | Behavior |
|---|---|---|
| `/runtime/invocation/next` | GET | Blocks until an event. Body = event payload. Response headers: `Lambda-Runtime-Aws-Request-Id`, `Lambda-Runtime-Deadline-Ms` (unix ms, e.g. `1542409706888`), `Lambda-Runtime-Invoked-Function-Arn` (the function, version or alias ARN used), `Lambda-Runtime-Trace-Id` (X-Ray, e.g. `Root=1-5bef4de7-ad49b0e87f6ef6c87fc2e700;Parent=9a9197af755a6419;Sampled=1`), `Lambda-Runtime-Client-Context`, `Lambda-Runtime-Cognito-Identity`, `Lambda-Runtime-Invocation-Id`. "Do not set a timeout on the GET request." |
| `/runtime/invocation/{AwsRequestId}/response` | POST | Body = response payload. 202 `{"status":"OK"}`. Optional `Lambda-Runtime-Invocation-Id` echo; mismatch gives 400 `InvalidInvocationId` |
| `/runtime/invocation/{AwsRequestId}/error` | POST | Header `Lambda-Runtime-Function-Error-Type` (recommended `<Category.Reason>`, e.g. `Runtime.NoSuchHandler`); body `{"errorMessage":string,"errorType":string,"stackTrace":[string]}`. Responses 202, 400, 403, 500 |
| `/runtime/init/error` | POST | Same body/header. Responses 202, 403, 500 |
| `/runtime/restore/next`, `/runtime/restore/error` | GET,POST | SnapStart only; ignore |

Streaming responses add `Lambda-Runtime-Function-Response-Mode: streaming`, chunked encoding and error trailers ([runtimes-custom](https://docs.aws.amazon.com/lambda/latest/dg/runtimes-custom.html)). aws-lambda-go sends the error trailers but not the mode header, and names the streaming format only in its `Content-Type`, `application/vnd.awslambda.http-integration-response`. understudy reads a stream whole; what a `RESPONSE_STREAM` function URL makes of it is `lambda-events.md` 7.5.

PROBE of RIE's `/next` headers (RIE v1.37 in image): `Content-Type: application/json`, `Lambda-Runtime-Aws-Request-Id`, `Lambda-Runtime-Deadline-Ms`, `Lambda-Runtime-Invoked-Function-Arn: arn:aws:lambda:us-east-1:012345678912:function:<name>`. No `Lambda-Runtime-Trace-Id` unless the caller sends `X-Amzn-Trace-Id` ([handlers.go](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/internal/lambda/rie/handlers.go)). `POST /response` returns `202 {"status":"OK"}` (PROBE).

### 9.2 Official base images

- `public.ecr.aws/lambda/<runtime>:<tag>`; OS-only: `public.ecr.aws/lambda/provided:al2023` ([images-create](https://docs.aws.amazon.com/lambda/latest/dg/images-create.html), [gallery.ecr.aws/lambda/provided](https://gallery.ecr.aws/lambda/provided)). AL2023 images use `microdnf`; running AL2023 images locally needs Docker 20.10.10+ (same page). Multi-arch manifests; images in this session pulled as linux/amd64.
- PROBE of `provided:al2023`: `ENTRYPOINT ["/lambda-entrypoint.sh"]`, `WORKDIR /var/task`, no CMD, env `LANG=en_US.UTF-8 TZ=:/etc/localtime PATH=/var/lang/bin:/usr/local/bin:/usr/bin/:/bin:/opt/bin LD_LIBRARY_PATH=/var/lang/lib:/lib64:/usr/lib64:/var/runtime:/var/runtime/lib:/var/task:/var/task/lib:/opt/lib LAMBDA_TASK_ROOT=/var/task LAMBDA_RUNTIME_DIR=/var/runtime`; labels `com.amazonaws.lambda.platform.kernel=k510ga`; RIE binary at `/usr/local/bin/aws-lambda-rie`. `python:3.13` is identical in shape and runs `/var/lang/bin/python3.13 /var/runtime/bootstrap.py` from `/var/runtime/bootstrap`, with `AWS_EXECUTION_ENV=AWS_Lambda_python3.13` and optional `AWS_LAMBDA_EXEC_WRAPPER`. The Python image bundles boto3 `1.42.97`, which honors `AWS_ENDPOINT_URL` ([feature-ss-endpoints](https://docs.aws.amazon.com/sdkref/latest/guide/feature-ss-endpoints.html) lists Boto3, Go v2, JS v3, CLI v2 as supporting it).
- `/lambda-entrypoint.sh` verbatim (PROBE, extracted from the image without running it):

```sh
if [ $# -ne 1 ]; then
  echo "entrypoint requires the handler name to be the first argument" 1>&2
  exit 142
fi
export _HANDLER="$1"
RUNTIME_ENTRYPOINT=/var/runtime/bootstrap
if [ -z "${AWS_LAMBDA_RUNTIME_API}" ]; then
  exec /usr/local/bin/aws-lambda-rie $RUNTIME_ENTRYPOINT
else
  exec $RUNTIME_ENTRYPOINT
fi
```

  So the handler is the one container argument (Docker `CMD`), exactly one is required, and `_HANDLER` is set from it. A zip function maps to `docker run image <Handler>`.
- `provided:al2023`'s `/var/runtime/bootstrap` (PROBE) sets `AWS_EXECUTION_ENV=AWS_Lambda_provided.al2023` unless already set, then runs the first existing executable among `/var/task/bootstrap`, `/opt/bootstrap` with the handler as `$@`; if neither exists it POSTs `Runtime.InvalidEntrypoint` (`no bootstrap found at /var/task/bootstrap or /opt/bootstrap`) to `/runtime/init/error` and exits 1. Matches the docs' custom-runtime rule that `bootstrap` is looked up in the package, then layers ([runtimes-custom](https://docs.aws.amazon.com/lambda/latest/dg/runtimes-custom.html)).

### 9.3 How code reaches the container

- Zip code is available at `/var/task` (= `LAMBDA_TASK_ROOT`, also the working directory), layers at `/opt` merged in the order added ("The order in which you add the layers is the order in which Lambda merges the layer content", [adding-layers](https://docs.aws.amazon.com/lambda/latest/dg/adding-layers.html)); `/opt` as the extraction target is documented in the custom-runtime and env-var pages (`/opt/bootstrap`, `PATH` includes `/opt/bin`, `LD_LIBRARY_PATH` includes `/opt/lib`, [runtimes-custom](https://docs.aws.amazon.com/lambda/latest/dg/runtimes-custom.html), [configuration-envvars](https://docs.aws.amazon.com/lambda/latest/dg/configuration-envvars.html)).
- The root filesystem is read-only in Lambda; `/tmp` is the only writable path, 512..10,240 MB and persists across warm invocations including after an invoke-failure reset ([images-create](https://docs.aws.amazon.com/lambda/latest/dg/images-create.html), [lambda-runtime-environment](https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtime-environment.html)).
- PROBE: bind-mounting an extracted zip directory read-only at `/var/task` works for both Go-style `bootstrap` and Python modules (`-v <dir>:/var/task:ro`). Hot reload from a local directory is therefore a bind mount of a host directory instead of an extracted copy. LocalStack's equivalent is a `HotReloadingCode` model with `host_path` and `code_sha256 = "hot-reloading-hash-not-available"` ([lambda_models.py](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/localstack-core/localstack/services/lambda_/invocation/lambda_models.py)); its API trigger convention (bucket name `hot-reload`) is UNVERIFIED here.

### 9.4 Environment variables inside the function

Reserved (cannot be set in function configuration), from [configuration-envvars](https://docs.aws.amazon.com/lambda/latest/dg/configuration-envvars.html): `_HANDLER`, `_X_AMZN_TRACE_ID` (not defined for `provided` runtimes; per-invocation), `AWS_DEFAULT_REGION`, `AWS_REGION`, `AWS_EXECUTION_ENV` (not defined for the `provided` family per this page, but the `provided.al2023` image sets `AWS_Lambda_provided.al2023`, PROBE), `AWS_LAMBDA_FUNCTION_NAME`, `AWS_LAMBDA_FUNCTION_MEMORY_SIZE`, `AWS_LAMBDA_FUNCTION_VERSION`, `AWS_LAMBDA_INITIALIZATION_TYPE` (`on-demand`, `provisioned-concurrency`, `snap-start`, `lambda-managed-instances`), `AWS_LAMBDA_LOG_GROUP_NAME`, `AWS_LAMBDA_LOG_STREAM_NAME`, `AWS_ACCESS_KEY`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `AWS_LAMBDA_RUNTIME_API` (custom runtime), `LAMBDA_TASK_ROOT`, `LAMBDA_RUNTIME_DIR`, `AWS_LAMBDA_MAX_CONCURRENCY` (managed instances), `AWS_LAMBDA_METADATA_API`, `AWS_LAMBDA_METADATA_TOKEN`. Unreserved defaults: `LANG=en_US.UTF-8`, `PATH=/usr/local/bin:/usr/bin/:/bin:/opt/bin`, `LD_LIBRARY_PATH=/var/lang/lib:/lib64:/usr/lib64:$LAMBDA_RUNTIME_DIR:$LAMBDA_RUNTIME_DIR/lib:$LAMBDA_TASK_ROOT:$LAMBDA_TASK_ROOT/lib:/opt/lib`, `TZ=:UTC`, `AWS_XRAY_CONTEXT_MISSING=LOG_ERROR`, `AWS_XRAY_DAEMON_ADDRESS`. Env key rule: starts with a letter, ≥2 chars, letters/digits/underscore, total ≤4 KB (same page).

PROBE of the RIE environment (container started with `-e AWS_LAMBDA_FUNCTION_TIMEOUT=4 -e AWS_LAMBDA_FUNCTION_NAME=probe -e AWS_REGION=eu-west-1 -e FOO=bar`, no credentials): the runtime saw `AWS_ACCESS_KEY_ID=`, `AWS_SECRET_ACCESS_KEY=`, `AWS_SESSION_TOKEN=` as **empty strings**, `AWS_EXECUTION_ENV=AWS_Lambda_provided.al2023`, `AWS_LAMBDA_FUNCTION_MEMORY_SIZE=3008`, `AWS_LAMBDA_FUNCTION_NAME=probe`, `AWS_LAMBDA_FUNCTION_TIMEOUT=4`, `AWS_LAMBDA_FUNCTION_VERSION=$LATEST`, `AWS_LAMBDA_LOG_GROUP_NAME=/aws/lambda/Functions`, `AWS_LAMBDA_LOG_STREAM_NAME=$LATEST`, `AWS_LAMBDA_METADATA_API=127.0.0.1:9001`, `AWS_LAMBDA_METADATA_TOKEN=<uuid>`, `AWS_LAMBDA_RUNTIME_API=127.0.0.1:9001`, `AWS_REGION=eu-west-1`, `FOO=bar`, `_HANDLER=my.handler`, `LAMBDA_RUNTIME_DIR=/var/runtime`, `LAMBDA_TASK_ROOT=/var/task`, `TZ=:/etc/localtime`, `PWD=/var/task`. Not set: `AWS_DEFAULT_REGION`, `AWS_LAMBDA_INITIALIZATION_TYPE`, `AWS_XRAY_*`, `_X_AMZN_TRACE_ID`. Python image: also `AWS_EXECUTION_ENV=AWS_Lambda_python3.13`; context `memory_limit_in_mb` followed `AWS_LAMBDA_FUNCTION_MEMORY_SIZE`; `get_remaining_time_in_millis()` followed the RIE timeout (4957 ms with timeout 5). RIE-SRC: container env is forwarded verbatim to the function; RIE-specific knobs are `AWS_LAMBDA_FUNCTION_TIMEOUT` (default 300 s), `AWS_LAMBDA_FUNCTION_VERSION`, `AWS_LAMBDA_FUNCTION_NAME` (default `test_function`), `AWS_LAMBDA_FUNCTION_MEMORY_SIZE` (default 3008), `AWS_LAMBDA_FUNCTION_HANDLER` or `_HANDLER`, `LOG_LEVEL`, CLI flags `--log-level`, `--runtime-api-address`, `--runtime-interface-emulator-address` (default `0.0.0.0:8080`) ([handlers.go](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/internal/lambda/rie/handlers.go), [run.go](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/internal/lambda/rie/run.go), [README](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/README.md)).

### 9.5 Credentials and endpoint inside the container

- Real Lambda injects temporary credentials from the execution role into `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN` ([configuration-envvars](https://docs.aws.amazon.com/lambda/latest/dg/configuration-envvars.html)). RIE passes through whatever is in the container environment ([README](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/README.md): "You can configure your credentials by setting `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `AWS_REGION`"). Empty strings (the RIE default) are not usable credentials, so understudy must set all three plus `AWS_REGION`.
- SDK endpoint redirection: `AWS_ENDPOINT_URL` (all services) and `AWS_ENDPOINT_URL_<SERVICE_ID>` take precedence in the order explicit client config, service-specific env, global env, then config file; supported by AWS CLI v2, Go v2, JS v3, Boto3 and others, not by Go v1, JS v2, Java v1 ([feature-ss-endpoints](https://docs.aws.amazon.com/sdkref/latest/guide/feature-ss-endpoints.html)). Setting `AWS_ENDPOINT_URL` in the function container therefore redirects `aws-sdk-go-v2`, boto3 and JS v3 calls inside functions "automatically" with no code change. Function-level `Environment.Variables` must be applied after understudy's own so that a user-supplied `AWS_ENDPOINT_URL*` wins (UNVERIFIED desired order).
- Reaching the host from a container: Docker's `--add-host host.docker.internal=host-gateway` makes `host.docker.internal` resolve to the host's address; Docker Desktop resolves the name automatically ([docker run reference](https://docs.docker.com/reference/cli/docker/container/run/)). Whether the `host-gateway` IP is reachable depends on the listener binding; understudy's default is 127.0.0.1, which is not reachable from a bridge-network container. See section 12 item 5.
- Also useful from the same page: `--label`, `--init`, `--read-only`, `--tmpfs`, `--memory`, `--cpus`, `--network`.

### 9.6 Init, invoke, timeout and shutdown semantics

([lambda-runtime-environment](https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtime-environment.html))

- Init phase: extensions, runtime bootstrap, function static code. Limited to **10 s**; if it doesn't finish, "Lambda retries the `Init` phase at the time of the first function invocation with the configured function timeout" (so init can use the full function timeout on the retry). Failed or timed-out init emits `INIT_REPORT Init Duration: 1236.04 ms Phase: init Status: timeout` (or `Status: error Error Type: <type>`).
- Invoke phase: the function timeout bounds the whole invoke. After a crash or timeout, "Lambda resets the execution environment" (shutdown, then re-init on the next invoke) and the next invoke does a **suppressed init**: no separate INIT is logged, its duration is folded into the next `REPORT` duration. `/tmp` is not cleared by the reset.
- A crash belongs to the invocation it happened in (guide, read 2026-12-28): "The invoke phase ends after the runtime and all extensions signal that they are done by sending a `Next` API request", and after a crash "If this environment is used for a new invocation, Lambda re-initializes the extension and runtime together with the next invocation." So a runtime that posts `/error` and then exits (Go after a panic, 9.8; Node.js after an uncaught exception) does not fail the invocation that follows. UNVERIFIED by a recording. understudy runs that invocation in another environment, so its `/tmp` is empty and its log has an `INIT_START`.
- Shutdown: 0 ms with no extensions, 500 ms internal extension, 2000 ms external; processes still alive get SIGKILL. Environments are retained "for some time" then terminated "every few hours".
- Between invocations the environment is frozen; background work resumes on thaw. In a Docker emulation the equivalent is `docker pause`/`unpause` (UNVERIFIED as desirable) or simply leaving it running; the RIE does neither.
- Warm reuse: objects outside the handler persist. REC `test_lambda_invoke_timed_out_environment_reuse` records that after a timeout the next invoke runs in a new environment but `/tmp` content survives.
- Exact RIE behavior (PROBE): after a timeout it logs `Reset initiated: Timeout`, SIGKILLs the runtime, and the next invoke logs `INIT START(type: on-demand, phase: invoke)`: a suppressed init, new runtime process, same container. After a crash the same. After a failed init (bootstrap exits 1) the response is 502 and the following requests re-run init each time.

### 9.7 Log format

Text format (default). Lines written by the platform to the function's log stream, then CloudWatch Logs ([monitoring-cloudwatchlogs](https://docs.aws.amazon.com/lambda/latest/dg/monitoring-cloudwatchlogs.html), [monitoring-cloudwatchlogs-logformat](https://docs.aws.amazon.com/lambda/latest/dg/monitoring-cloudwatchlogs-logformat.html), [lambda-runtime-environment](https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtime-environment.html), recorded lines from [REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json) `test_invocation_type_event_error`):

```
INIT_START Runtime Version: python:3.10.v11\tRuntime Version ARN: arn:aws:lambda:us-east-1::runtime:<hash>\n    (cold start, first event of the stream)
START RequestId: <uuid> Version: $LATEST\n
<function output lines>
END RequestId: <uuid>\n
REPORT RequestId: <uuid>\tDuration: 3.01 ms\tBilled Duration: 4 ms\tMemory Size: 128 MB\tMax Memory Used: 36 MB\tInit Duration: 110.10 ms\t\n
```

- `Init Duration` appears only for the invocation that triggered a cold init; `REPORT` ends with `\t` before the newline. `INIT_START` is a platform line and is absent in the RIE output (PROBE). New-style failure `REPORT` adds `Status: error Error Type: Runtime.ExitError` or `Status: timeout`; older style writes `RequestId: <id> Error: Runtime exited without providing a reason` / `<ts> <id> Task timed out after 3.00 seconds` before `END` ([lambda-runtime-environment](https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtime-environment.html)). Which style a region emits is mid-rollout; choose the new style.
- Log group `/aws/lambda/<function-name>` ([monitoring-cloudwatchlogs](https://docs.aws.amazon.com/lambda/latest/dg/monitoring-cloudwatchlogs.html): "stored in a log group named /aws/lambda/{function-name}"; the page does not define the stream name). Stream name format `YYYY/MM/DD/[$LATEST]<32 hex chars>` (the bracketed part is the version, `[$LATEST]` or `[N]`). No AWS page defines it; it is observed in real log events captured as fixtures by third parties: `2019/09/25/[$LATEST]d6c10ebbd9cb48dba94a7d9b874b49bb` ([DataDog test_enhanced_lambda_metrics.py](https://github.com/DataDog/datadog-serverless-functions/blob/master/aws/logs_monitoring/tests/test_enhanced_lambda_metrics.py)) and `2023/04/18/[$LATEST]abcdef123456` ([aws-sam-cli test](https://github.com/aws/aws-sam-cli/blob/develop/tests/unit/lib/remote_invoke/test_lambda_invoke_executors.py)). The `[N]` form for published versions is UNVERIFIED here. The model confirms `LoggingConfig.LogGroup` default `/aws/lambda/<name>` (REC create response). The `AWS_LAMBDA_LOG_STREAM_NAME` value used in the PROBE (`2026/10/08/[$LATEST]abc`) was my own input.
- An environment that ends while idle writes nothing: "Lambda freezes the execution environment when the runtime and each extension have completed and there are no pending events", and the shutdown phase of "A function with no registered extensions" lasts 0 ms, after which "Lambda ends the process using a `SIGKILL` signal" ([lambda-runtime-environment](https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtime-environment.html), read 2026-12-28). So the runtime never sees its `GET /next` fail. A runtime that is not frozen does: in understudy's containers, observed 2026-12-26, python3.13 prints `[ERROR] [<ms>] LAMBDA_RUNTIME Failed to get next invocation. ...` with a traceback, and nodejs22.x two lines. That an invocation creates a deleted log group again is UNVERIFIED primary; widely known behavior.
- Python text-mode app logs via `logging`: `[INFO]\t2026-10-08T03:51:42.185Z\t<request-id>\tvia logging module` (PROBE). Uncaught exceptions: `[ERROR] ValueError: kaboom\r...` with traceback (PROBE). Go's `log` package writes plain lines (no prefix). The RIE itself prints `START`, `END`, `REPORT` to stdout; `END`/`REPORT` printed by the RIE use `Max Memory Used = Memory Size` always (RIE-SRC comment: "not a clean way to get this information").
- JSON format (`LoggingConfig.LogFormat = JSON`): system logs as `{"time":"2024-03-13T18:56:24.046Z","type":"platform.initStart","record":{"initializationType":"on-demand","phase":"init","runtimeVersion":"python:3.12.v18","runtimeVersionArn":"arn:aws:lambda:eu-west-1::runtime:<hash>"}}`; app logs `{"timestamp":"2024-10-27T19:17:45.586Z","level":"INFO","message":"some log message","requestId":"79b4f56e-..."}` ([monitoring-cloudwatchlogs-logformat](https://docs.aws.amazon.com/lambda/latest/dg/monitoring-cloudwatchlogs-logformat.html)). Other platform event types (`platform.start`, `platform.report`, ...) follow the Telemetry API schema (page links to it; field list not captured here: UNVERIFIED). Setting JSON without a level defaults both levels to INFO; for Python in text mode the default level is WARN (same page).
- IAM permissions needed by the role for logs: `logs:CreateLogGroup`, `logs:CreateLogStream`, `logs:PutLogEvents` ([monitoring-cloudwatchlogs](https://docs.aws.amazon.com/lambda/latest/dg/monitoring-cloudwatchlogs.html)). Phase 1 does not enforce IAM, so understudy's log delivery is platform-side and does not need role permissions.

### 9.8 Go on provided.al2023

([lambda-golang](https://docs.aws.amazon.com/lambda/latest/dg/lambda-golang.html), [runtimes-custom](https://docs.aws.amazon.com/lambda/latest/dg/runtimes-custom.html))

- Go is deployed on the OS-only `provided` family; the executable must be named `bootstrap`, at the root of the zip (or in a layer), executable. `provided.al2023` deprecates 2029-06-30. Package-level `Handler` is not meaningful for `provided` but the API still requires a non-empty `Handler` for zip functions in Terraform (`handler` is required when `package_type = Zip`; [TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go) `checkHandlerRuntimeForZipFunction`). The value reaches the process as `_HANDLER`; `aws-lambda-go` ignores it ([runtime_api_client.go](https://github.com/aws/aws-lambda-go/blob/41118539f90fa1989458560031d82a16b3686722/lambda/runtime_api_client.go) uses only `AWS_LAMBDA_RUNTIME_API`).
- `aws-lambda-go` loop: `GET next`, set `_X_AMZN_TRACE_ID` from `Lambda-Runtime-Trace-Id`, build context from `Lambda-Runtime-Invoked-Function-Arn`, `Lambda-Runtime-Client-Context` (JSON), `Lambda-Runtime-Cognito-Identity`, `Lambda-Runtime-Deadline-Ms` (parse failure is reported as an error), `POST /response` with `Content-Type: application/octet-stream` (or the response's `ContentType()`), `POST /error` with `Content-Type: application/json` and an X-Ray cause header `Lambda-Runtime-Function-Xray-Error-Cause`; expects 202 for both, else the library errors ([invoke_loop.go](https://github.com/aws/aws-lambda-go/blob/41118539f90fa1989458560031d82a16b3686722/lambda/invoke_loop.go), [runtime_api_client.go](https://github.com/aws/aws-lambda-go/blob/41118539f90fa1989458560031d82a16b3686722/lambda/runtime_api_client.go)). It never sets a client timeout (`Timeout: 0`) and bypasses proxies. A 202 is mandatory; a 200 from a fake API would be treated as an error.
- Panics: the library posts the error JSON then exits the process (`ShouldExit`), so the container's runtime process dies and the platform sees `Runtime.ExitError` after the error response (invoke result is the posted error, plus a restart on next invoke).

### 9.9 RIE behavior reference (source and probe)

Endpoint: single route `POST /2015-03-31/functions/function/invocations` on `0.0.0.0:8080` ([http.go](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/internal/lambda/rie/http.go)); it ignores `X-Amz-Invocation-Type` and `Qualifier`, honors `X-Amz-Client-Context` (must be valid base64 or the handler returns 500 with empty body), `X-Amzn-RequestId`, `X-Amzn-Trace-Id`, `X-Amzn-Segment-Id`, `X-Amz-Tenant-Id`, `X-Amz-Cognito-Identity` ([handlers.go](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/internal/lambda/rie/handlers.go)). Init runs lazily on the first invoke, not at container start (PROBE log: `START` printed, then `INIT START`). Request ID defaults to a new UUID when no header is given.

PROBE transcripts (each against a fresh `docker run` with label `understudy.dev/test=1`, container removed after):

| Scenario | RIE HTTP response |
|---|---|
| success | `200`, `Content-Type: text/plain; charset=utf-8` (Go content sniffing), body = runtime's response |
| runtime POSTs `/error` | **`200`**, body = the error JSON verbatim, **no** `X-Amz-Function-Error`, no error-type header |
| Python handler raises | `200`, `{"errorMessage": "kaboom", "errorType": "ValueError", "requestId": "<id>", "stackTrace": [...]}` (note the space after colons: Python `json.dumps`) |
| Python non-JSON event | `200`, `{"errorMessage": "Unable to unmarshal input: Expecting value: line 1 column 1 (char 0)", "errorType": "Runtime.UnmarshalError", "requestId": "<id>", "stackTrace": []}` |
| timeout (`AWS_LAMBDA_FUNCTION_TIMEOUT=3`) | **`200`**, `Content-Type: text/plain`, body `Task timed out after 3.00 seconds`; wall time 3.11 s; log `Reset initiated: Timeout`, runtime SIGKILLed; `REPORT ... Duration: 3000.00 ms Billed Duration: 3000 ms` |
| runtime exits non-zero mid-invoke | `502`, `{"errorType":"Runtime.ExitError","errorMessage":"RequestId: <id> Error: Runtime exited with error: exit status 3"}` |
| bootstrap exits during init after POSTing `/init/error` | `502`, body = the posted init-error JSON |
| no bootstrap present | `502`, `{"errorMessage":"no bootstrap found at /var/task/bootstrap or /opt/bootstrap","errorType":"Runtime.InvalidEntrypoint"}` (that message comes from the image's own `/var/runtime/bootstrap`, not RIE) |
| second request while one is in flight | **RIE panics** (`nil pointer dereference` at `rapidcore/server.go:666` after `ReserveFailed: AlreadyReserved`), process exits, both HTTP connections get `Empty reply from server`. [server.go](https://github.com/aws/aws-lambda-runtime-interface-emulator/blob/3ccddd7d980cb7d0f12e8a44adce139b0176a2a5/internal/lambda/rapidcore/server.go) lines 627-740 show `reserveResp.Token` dereferenced after a failed `Reserve` |

Consequences for classification when using RIE as the invoke endpoint: success versus function-error is **not** distinguishable by status or headers; only by `502` (crash, init failure) or by sniffing the body for the `errorType` key. Sniffing is unsound: a function can legitimately return `{"errorType": ...}` (section 12 item 1).

Memory and CPU are not emulated: "Max Memory Used" repeats the configured memory (RIE-SRC). Docker `--memory`/`--cpus` can enforce the limit; AWS gives about one vCPU at 1,769 MB ([quotas](https://docs.aws.amazon.com/lambda/latest/dg/gettingstarted-limits.html)).

## 10. Function URL request and response (payload format 2.0)

Source: [urls-invocation](https://docs.aws.amazon.com/lambda/latest/dg/urls-invocation.html), [API Gateway payload format](https://docs.aws.amazon.com/apigateway/latest/developerguide/http-api-develop-integrations-lambda.html). A function URL uses the API Gateway HTTP API 2.0 schema with these Function-URL-specific values.

Event passed to the function:

```json
{"version":"2.0","routeKey":"$default","rawPath":"/my/path",
 "rawQueryString":"parameter1=value1&parameter1=value2&parameter2=value",
 "cookies":["cookie1","cookie2"],
 "headers":{"header1":"value1","header2":"value1,value2"},
 "queryStringParameters":{"parameter1":"value1,value2","parameter2":"value"},
 "requestContext":{"accountId":"123456789012","apiId":"<url-id>","authentication":null,
   "authorizer":{"iam":{"accessKey":"AKIA...","accountId":"111122223333","callerId":"AIDA...",
                        "cognitoIdentity":null,"principalOrgId":null,
                        "userArn":"arn:aws:iam::111122223333:user/example-user","userId":"AIDA..."}},
   "domainName":"<url-id>.lambda-url.us-west-2.on.aws","domainPrefix":"<url-id>",
   "http":{"method":"POST","path":"/my/path","protocol":"HTTP/1.1","sourceIp":"123.123.123.123","userAgent":"agent"},
   "requestId":"id","routeKey":"$default","stage":"$default",
   "time":"12/Mar/2020:19:03:58 +0000","timeEpoch":1583348638390},
 "body":"Hello from client!","pathParameters":null,"isBase64Encoded":false,"stageVariables":null}
```

- Header names are lowercased; duplicate headers and duplicate query values are joined with commas; all `Cookie` headers go into `cookies`, one element per cookie; `queryStringParameters` is absent when there is no query (shape not documented; recorded 2026-10-14, `testdata/parity/logs/R13/01-logged-events.json`) ([API Gateway payload format](https://docs.aws.amazon.com/apigateway/latest/developerguide/http-api-develop-integrations-lambda.html)).
- `routeKey`, `stage` are `$default`; `authentication` is `null`; `authorizer` is `null` unless `AWS_IAM`; `pathParameters` and `stageVariables` are `null` or absent; `rawQueryString` supports characters `a-z A-Z 0-9 . _ - % & = +`; `requestContext.apiId` is the URL id; `requestContext.requestId` is the invocation request id; `time` format `07/Sep/2021:22:50:22 +0000`; `timeEpoch` is epoch ms ([urls-invocation](https://docs.aws.amazon.com/lambda/latest/dg/urls-invocation.html)).
- `body` is base64 with `isBase64Encoded: true` "if the content type of the request is binary". The documented text does not define "binary"; `text/plain` and `application/json` arrive as text, `application/octet-stream`, `image/png` and gzip-encoded bodies as base64 (recorded 2026-10-14, `testdata/parity/logs/R13/01-logged-events.json`); the full rule is UNVERIFIED. LocalStack's recorded form-data upload shows a `multipart/form-data` body arriving base64-encoded, and JSON arriving as plain text ([REC](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json), `test_lambda_url_form_payload`, `test_lambda_url_echo_http_fixture_default`). Real recorded request headers also include `x-amzn-tls-cipher-suite`, `x-amzn-tls-version`, `x-amzn-trace-id`, `x-forwarded-for`, `x-forwarded-port`, `x-forwarded-proto`, and `host: <url-id>.lambda-url...` (same snapshot).
- Response mapping: the function returns `{"statusCode", "headers", "body", "cookies", "isBase64Encoded"}`. If the function returns valid JSON without `statusCode`, Lambda infers `statusCode 200`, `content-type: application/json`, `body` = the JSON-serialized return value, `isBase64Encoded false`. Valid `statusCode` is 100..599. Cookies must be returned in `cookies`, becoming one `set-cookie` header each; do not set `set-cookie` in `headers`. Docs vs recorded behavior disagree on string returns: the docs example maps the function output `"Hello, world!"` to a 15-byte body (quotes kept, `content-length: 15`), while the recorded real response for a Python function returning the JSON string `"hello"` has `Content-Length: 5` (body `hello`, no quotes), `Content-Type: application/json`, status 200. Other recorded returns: dict `{"hello": "world"}` → `Content-Length: 17` (re-serialized compactly, `{"hello":"world"}`); list `["hello", 3, True]` → 16 bytes `["hello",3,true]`; integer `3` → body `3`; a structured `{statusCode, body}` return → the `body` string verbatim, still `Content-Type: application/json` when no `headers` set ([urls-invocation](https://docs.aws.amazon.com/lambda/latest/dg/urls-invocation.html), [REC snapshot](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.snapshot.json) `test_lambda_url_invocation[*]` with [test inputs](https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/lambda_/test_lambda.py)). Prefer the recorded behavior: parse the function output as JSON; a JSON string becomes the raw string body, any other non-structured JSON is re-serialized compactly. Floats/booleans were recorded but not inspected here.
- The response includes the `x-amzn-RequestId` header (REC `test_request_id_invoke_url`).
- Function error on a URL: the platform returns 502 with the plain 21-byte body `Internal Server Error` and `Content-Type: application/json`, not JSON (recorded 2026-10-14, `testdata/parity/lambda/R13/02-resp-raise.json`). Throttle: 429. Timeout: 502, same body (`02-resp-timeout.json`).
- CORS: when `Cors` is configured the platform answers preflight and adds the CORS response headers; function-set CORS headers are ignored/duplicated? UNVERIFIED. Fields as in section 7.6.
- Size limits: payload 6 MB for BUFFERED (`API_CreateFunctionUrlConfig` text); streaming 200 MB ([API_CreateFunctionUrlConfig](https://docs.aws.amazon.com/lambda/latest/api/API_CreateFunctionUrlConfig.html)).

## 11. What Terraform and SDKs actually call (Lambda subset)

Terraform `aws_lambda_function` ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go)):

- Create: `CreateFunction` → retry-until-found `GetFunction` → wait `State` leaves `Pending` (poll `GetFunction`, initial delay 5 s) → optional `PutFunctionConcurrency` → Read.
- Read: `GetFunction` (+ `GetFunctionConcurrency` when qualified) → `ListVersionsByFunction` (paginated, MaxItems set by the provider) → `GetFunctionCodeSigningConfig` for Zip functions when the partition/region is commercial and the signer service is "available" (true for `us-east-1`). No tags call (uses `GetFunction.Tags`).
- Update: `UpdateFunctionConfiguration` (retry on `ResourceConflictException`) → wait `LastUpdateStatus Successful` → `UpdateFunctionCode` → wait → optional `PutFunctionConcurrency`/`DeleteFunctionConcurrency` → optional `PublishVersion` (retry on conflict containing `in progress`) → wait on the new version via `GetFunctionConfiguration` with qualifier = version. Tags via `TagResource`/`UntagResource` (generic tag service).
- Delete: `DeleteFunction` → wait until `GetFunction` returns 404.
- Read-back fidelity: the provider stores `source_code_hash` from state not from the API ("d.Set("source_code_hash", d.Get("source_code_hash"))"), `code_sha256` from `CodeSha256`, `source_code_size` from `CodeSize`, `invoke_arn` computed client-side, `tracing_config` defaulting to `PassThrough` when absent, `memory_size`, `timeout`, `architectures`, `ephemeral_storage`, `layers`, `environment`, `logging_config`, `vpc_config`, `snap_start`, `image_config` from `ImageConfigResponse`, `kms_key_arn`, `role`, `runtime`, `handler`, `description`, `package_type`, `last_modified`, `arn` (all from `GetFunction.Configuration`). Any field understudy omits or changes (e.g. omitting `LoggingConfig` when Terraform sent none) can create a perpetual diff, so defaults in section 4.5 must be returned verbatim. Provider treats `source_code_hash` as the trigger for code updates: `filename` + `source_code_hash` differences cause `UpdateFunctionCode`; understudy's `CodeSha256` must be base64(SHA-256(zip bytes)) so users can compare with `filebase64sha256()` ([TF](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function.go); base64 SHA-256 encoding of `CodeSha256` is standard Lambda behavior, UNVERIFIED on a fetched page).

Other Lambda resources and calls (sources in the same directory of the provider):

- `aws_lambda_permission`: `AddPermission` (retries 409/404 until create timeout), reads back via `GetPolicy` and parses statements; delete: `RemovePermission` then polls `GetPolicy` until the statement is gone ([TF permission.go](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/permission.go)).
- `aws_lambda_function_url`: `CreateFunctionUrlConfig`, then for `AuthType NONE` the provider itself calls `AddPermission` twice: `{Action: lambda:InvokeFunctionUrl, Principal: "*", FunctionUrlAuthType: NONE, StatementId: FunctionURLAllowPublicAccess}` and `{Action: lambda:InvokeFunction, Principal: "*", InvokedViaFunctionUrl: true, StatementId: FunctionURLAllowInvokeAction}` (with the same `Qualifier` as the URL), and ignores a `ResourceConflictException` whose message contains `The statement id (FunctionURLAllowPublicAccess) provided already exists` (resp. `...FunctionURLAllowInvokeAction...`). Also `GetFunctionUrlConfig`, `UpdateFunctionUrlConfig`, `DeleteFunctionUrlConfig` ([TF function_url.go](https://github.com/hashicorp/terraform-provider-aws/blob/972faab3f6e4e37aff0453fe05366f3bd3fc2b97/internal/service/lambda/function_url.go)). So the duplicate-statement error text `The statement id (<sid>) provided already exists. Please provide a new statement id, or remove the existing statement.` is load-bearing for idempotent applies.
- `aws_lambda_alias`, `aws_lambda_function_event_invoke_config`, `aws_lambda_event_source_mapping`, `aws_lambda_invocation` (Invoke): all use only the operations in sections 6-8 plus ESM (other researcher). CORRECTED (G6): complete for those resources' operations, but silent on `aws_lambda_provisioned_concurrency_config`, whose `PutProvisionedConcurrencyConfig` (202), `GetProvisionedConcurrencyConfig` and `DeleteProvisionedConcurrencyConfig` (all `?Qualifier=`, `/2019-09-30/functions/{name}/provisioned-concurrency`) appear in no section here, and on the read-back traps of these resources: `GetAlias` must omit `RoutingConfig` unless weights exist (an empty `{}` is a perpetual diff), `GetFunctionEventInvokeConfig` must omit `MaximumEventAgeInSeconds` when unset and key the config by (function, qualifier), provisioned concurrency must report `Allocated` equal to the request at `READY` and costs a provider-side 5 s wait. Observed on provider 6.68.0: [tf-remaining.md section 4](tf-remaining.md).

AWS SDK behavior worth matching: Go SDK v2 and boto3 expose `FunctionError` and `LogResult` as response fields and treat `StatusCode`/payload as opaque; `aws lambda invoke` writes the payload to the output file and prints `{"StatusCode":200,"ExecutedVersion":"$LATEST"}` (plus `FunctionError` when set) ([invocation-async](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async.html) shows the CLI output `{"StatusCode": 202}` for async). SDK waiters in section 5.3.

## 12. Implications for understudy

Decisions the architecture and implementation owners should record. Each is grounded above.

1. **Execution topology: host the Runtime API in understudy, not behind the RIE.** Because the RIE cannot report `X-Amz-Function-Error`, cannot return AWS-shaped timeout/crash payloads, hard-codes the invoked ARN, reports fake memory, and crashes on concurrent requests (sections 1, 9.9), build per-function "execution environment" objects where understudy runs the Runtime API server for each container and sets `AWS_LAMBDA_RUNTIME_API` so the official entrypoint `exec`s the runtime directly (section 9.2). This still uses the official base images and the official runtime interface clients. It reproduces: `Lambda-Runtime-*` headers (including `Lambda-Runtime-Invocation-Id`), `Lambda-Runtime-Deadline-Ms` as wall-clock epoch ms (`dispatch_wall_ms + Timeout`; G4 correction, this said "from the emulator clock", which makes aws-lambda-go hand handlers a dead context when the header is stale: observed in [lambda-runtime-contract.md](lambda-runtime-contract.md) section 4), `X-Amz-Function-Error: Unhandled` for any `/error` or init error, `Sandbox.Timedout` (`RequestId: <id> Error: Task timed out after N.NN seconds`), `Runtime.ExitError` messages, `Function.ResponseSizeTooLarge`, accurate `Invoked-Function-Arn` and the START/END/REPORT lines with real wall-clock Durations (section 8.3, 9.7). Keep the RIE path available only as a fallback for a custom image whose entrypoint is not `lambda-entrypoint.sh`-compatible, or document that it is not used. This deviates from the phase 1 wording ("with the Runtime Interface Emulator") only in who serves the Runtime API; flag it for an ADR. If the architect rejects it, the fallback rules are: one in-flight request per RIE; treat `502` as function error with synthesized payload; treat timeouts by detecting the exact RIE text; for `200` bodies set `Unhandled` only when the body parses as a JSON object containing both `errorMessage` and `errorType`, accepting the false-positive risk.
2. **Single in-flight invocation per container; scale by containers.** Runtime API clients are strictly sequential (`next` returns one event at a time; managed instances is the only concurrent mode, [runtimes-api](https://docs.aws.amazon.com/lambda/latest/dg/runtimes-api.html)). Maintain a pool per (function, version, config hash): reuse an idle warm container; otherwise cold-start another up to the concurrency limit; excess gives 429 (sync) or queues (async). With RIE fallback, serialization is mandatory (crash otherwise).
3. **Function state machine on the emulator clock.** Create returns `Pending` / `The function is being created.` / `Creating`; flip to `Active` after a configurable (default small) interval; for `Image` functions stay `Pending` until the image is resolved and present locally, `Failed` with `ImageAccessDenied`/`InvalidImage`... on pull failure. Updates set `LastUpdateStatus InProgress` (reason `The function is being created.`, code `Creating`) and block conflicting operations with the exact `ResourceConflictException` text (section 5.2) until `Successful`. Terraform's 5 s initial wait means the default transition delay can be 0 to a few ms without affecting correctness; keep it configurable so tests can freeze `Pending` with the clock (`FunctionActive` waiter semantics). Emit only `Pending`, `Active`, `Failed`, `Deleting` in phase 1.
4. **Validation: generate from Smithy, then override documented limits.** Generated validators from the pinned model give pattern/length/enum checks, but: (a) real AWS reports them as `ValidationException` (no `Type`, camelCase member names, `1 validation error detected: ...`) for most members and as `InvalidParameterValueException` for `runtime`, `functionName` length 64 and several semantic checks (section 2.1); (b) tighten `Timeout` to 1..900, `MemorySize` to 128..10240, `EphemeralStorage` to 512..10240 and the 4 KB env limit (section 4.1); (c) reject deprecated runtimes with the exact message in section 4.2, using the dates in the docs table and the emulator clock; (d) the model's `Runtime` enum is a superset of what creates succeed on.
5. **Container networking.** Functions need to reach understudy for AWS API calls via `AWS_ENDPOINT_URL` and for the Runtime API. A listener on 127.0.0.1 is unreachable from a bridge-network container. Options: (i) additionally bind a listener on the Docker bridge gateway address (the IP behind `host-gateway`) on an ephemeral port, used for both the Runtime API and the AWS API endpoint given to containers, with the main API still on 127.0.0.1 by default; (ii) `--network host` (Linux only); (iii) per-container user-defined network. Option (i) honors the "bind 127.0.0.1 by default" security rule only if the second listener is opt-out-able and bound to the bridge gateway, not 0.0.0.0, and restricted to a per-container secret path or token (the Runtime API has no auth in AWS). Add `--add-host host.docker.internal:host-gateway` to every Lambda container ([docker run reference](https://docs.docker.com/reference/cli/docker/container/run/)); on Podman/Docker Desktop verify the name resolves. Open question for the architect.
6. **Credentials inside functions.** Inject `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`/`AWS_SESSION_TOKEN`, `AWS_REGION`, `AWS_DEFAULT_REGION`, `AWS_ENDPOINT_URL`. Since understudy derives the account from the access key, mint an access key that encodes the function's account (and, for the access recorder, the role) so that API calls from the function record the right principal. Session token: any opaque value. Do not log them (security default). Apply user `Environment.Variables` last for non-reserved keys; reserved keys must be rejected at API time. The exact rejection message for reserved keys is UNVERIFIED; fail with `InvalidParameterValueException` and a clear message until a recorded string is found.
7. **Environment fidelity checklist for every container** (section 9.4): set `AWS_LAMBDA_FUNCTION_NAME`, `AWS_LAMBDA_FUNCTION_VERSION` (`$LATEST` or number), `AWS_LAMBDA_FUNCTION_MEMORY_SIZE`, `AWS_LAMBDA_LOG_GROUP_NAME` (`/aws/lambda/<name>` or the configured `LogGroup`), `AWS_LAMBDA_LOG_STREAM_NAME`, `AWS_LAMBDA_INITIALIZATION_TYPE=on-demand`, `AWS_REGION`, `AWS_DEFAULT_REGION`, `_HANDLER`, `LAMBDA_TASK_ROOT`, `LAMBDA_RUNTIME_DIR`, `TZ=:UTC`, `AWS_LAMBDA_RUNTIME_API`. Set Docker `--memory`/`--cpus` from the configuration, `--read-only` root with a tmpfs or bind-mounted writable `/tmp` sized from `EphemeralStorage`, `--init`, and the label `understudy.dev/...` for cleanup. Mount code at `/var/task` read-only, layers at `/opt`.
8. **Logs.** Capture the container's stdout/stderr (Docker log stream) and write `INIT_START` (cold only), `START`, application lines, `END`, `REPORT` into `/aws/lambda/<name>` / a generated stream, honoring `LogFormat` and levels. Compute `Duration`/`Billed Duration` (rounded up to ms; billing granularity per the REC `Duration: 3.01 ms` → `Billed Duration: 4 ms`), `Memory Size`, `Max Memory Used` (from cgroup stats or the configured value), `Init Duration` on cold starts. For `LogType: Tail` return the base64 of the last 4 KB of that invocation's lines. Filter out RIE-internal `[INFO] (rapid)` lines if the fallback RIE path is used (they go to the same stdout, PROBE).
9. **Invoke contract.** Implement RequestResponse (200 + `X-Amz-Executed-Version`), Event (202, empty body, background queue with retry schedule 60 s, 120 s on the emulator clock, 6 h age default, destinations/DLQ), DryRun (204). Always emit `X-Amzn-RequestId`. Preserve the three limits (6,291,556 B sync response, 1 MB async request, 6,291,456 B sync request). Treat a body larger than the limit as `RequestEntityTooLargeException` 413 (section 8.2). Never reject non-JSON `Content-Type`. Accept empty payload. `ClientContext` is base64 JSON passed through as `Lambda-Runtime-Client-Context` (decoded JSON string).
10. **Event-invoke config and destinations (phase 1 stretch goal).** Store per qualifier; always return `DestinationConfig` with empty `OnSuccess`/`OnFailure` objects; implement the invocation-record format in section 7.7 for SQS/SNS/Lambda/EventBridge targets, S3 on-failure only; wire into the causal journal. Reserved concurrency 0 + async routes to on-failure with `ZeroReservedConcurrency`.
11. **Permissions are stored policy documents.** Store as structured statements, render `GetPolicy` as the JSON string `{"Version":"2012-10-17","Id":"default","Statement":[...]}` with insertion order, bump `RevisionId` on every change, serialize Add/Remove per function, enforce statement-id uniqueness, the `$LATEST` restriction, the 20 KB cap. IAM-enforcement-free phase 1 still evaluates the **function URL public-access check** (policy must grant `lambda:InvokeFunctionUrl` plus `lambda:InvokeFunction` with `InvokedViaFunctionUrl` to `*`/with `FunctionUrlAuthType NONE`) because it changes observable behavior (403 `Forbidden. For troubleshooting Function URL authorization issues, see: ...`). Decide whether to implement the October 2025 two-statement rule or accept either statement (the REC snapshots add only the `InvokeFunctionUrl` statement and predate the change); recommend requiring both, because `aws_lambda_function_url` adds both itself (section 11) and the current docs require both. Mind the Terraform idempotence path: the provider tolerates a duplicate-statement error whose text contains `The statement id (FunctionURLAllowPublicAccess) provided already exists`.
12. **Function URL data plane.** Route by `Host` header `<url-id>.lambda-url.<region>.<suffix>` on the main port; generate 32-char lowercase alphanumeric ids; return `FunctionUrl` as `https://...` only if TLS is served, else `http://<id>.lambda-url.<region>.localhost:<port>/` (decision; `*.localhost` resolves to loopback on glibc/systemd-resolved but not everywhere; Go's resolver follows the system). Build payload v2.0 events exactly per section 10, mark `isBase64Encoded` for non-text content types, apply response inference rules, split `cookies` into `set-cookie` headers, enforce 100..599. `AWS_IAM` auth: SigV4 validation is opt-in in understudy; decode the access key to fill `authorizer.iam` when present. Answer a `RESPONSE_STREAM` URL buffered: the whole stream, its prelude decoded (`lambda-events.md` 7.5).
13. **Versions and aliases.** Immutable snapshots of config+code (keep the extracted code directory content-addressed), numbering monotonic per function and never reused after deletion (deleting the latest version 2 and publishing gave 3; recorded 2026-10-14, `testdata/parity/lambda/R13/06-delete-version-2.json`, `06-publish-after-delete.json`), `PublishVersion` no-op when unchanged, `CodeSha256`/`RevisionId` preconditions, `ListVersionsByFunction` oldest-first with `$LATEST` first, ARN formats per section 3, `ExecutedVersion` resolution for aliases and weighted routing seeded by the fault/clock seed.
14. **Round-trip fidelity for Terraform.** Return every defaulted field exactly as in section 4.5 (including `LoggingConfig`, `EphemeralStorage`, `SnapStart`, `TracingConfig`, `RuntimeVersionConfig` for runtime-based zip functions, `Architectures`), keep `CodeSha256` = base64 SHA-256 of the zip, implement `ListVersionsByFunction`, `GetFunctionCodeSigningConfig` (both fields are `required` in the model, yet with no config AWS answers both as null, recorded: `testdata/parity/lambda/R07/01-get-code-signing-config.json`; understudy leaves both out), `GetFunctionConcurrency` (empty object when unset), `GetRuntimeManagementConfig` (`{UpdateRuntimeOn: "Auto", FunctionArn}`), `GetFunctionRecursionConfig` (`{RecursiveLoop: "Terminate"}`), `GetAccountSettings`. Tags in `GetFunction.Tags`.
15. **Image handling.** Docker Engine API only: pull `ImageUri` if absent (it can be a plain local reference such as `my-fn:latest`; a real ECR URI would fail offline), store `ResolvedImageUri` as the image ID/digest, `Code.RepositoryType = "ECR"`, `Code.ImageUri`. Apply `ImageConfig.EntryPoint`/`Command`/`WorkingDirectory` as container overrides. Reject non-Linux images and multi-arch selection mismatches (architecture must match host or run under emulation; document).
16. **Clock integration.** G4 correction (this item said all durations come from the emulator clock; see [lambda-runtime-contract.md](lambda-runtime-contract.md) section 3 for evidence). On the emulator clock: async retry delays and max event age, `LastModified`, `FunctionEventInvokeConfig.LastModified`, state transition delays, ESM batching windows. On wall time (a monotonic timer from dispatch): function timeout enforcement, `Lambda-Runtime-Deadline-Ms`, `Duration`, `Billed Duration` (ceil to 1 ms), `Init Duration`, init limit and idle reaping, because the container runs on the kernel clock and the RICs subtract the header from it. A frozen or scaled emulator clock therefore never fires, shortens or lengthens a function timeout.
17. **Zip handling safety and speed.** Extract once per code SHA into a content-addressed directory with zip-slip checks, preserve mode bits (executable `bootstrap`), mount read-only at `/var/task`. Reject `Unzipped size must be smaller than 262144000 bytes`; `Zipped size must be smaller than 52428800 bytes` (413 `RequestEntityTooLargeException`); body-size cap of 70,167,211 bytes on CreateFunction.

### Open questions and UNVERIFIED items

- Closed (recorded 2026-10-14): the reserved-key message (`testdata/parity/lambda/R13/05-env-aws-region.json`) and the `Timeout` > 900 message (`05-timeout-901.json`).
- Exact message for `MemorySize` > 10240 on a standard function (the free-plan recording hit the 3008 account quota first, `05-memory-10241.json`).
- `Type` field value on 5xx error bodies; casing differences in `ValidationException` (no `Type`) across all operations.
- RESOLVED: whether `GetFunctionCodeSigningConfig` returns an empty `CodeSigningConfigArn` string for none: it returns null for both members (recorded: `testdata/parity/lambda/R07/01-get-code-signing-config.json`).
- Closed (recorded 2026-10-14): `GetPolicy` 404 text (`testdata/parity/lambda/R07/02-get-policy-none.json`).
- Function URL CORS handling details and the full base64 content-type rule. Recorded 2026-10-14 (`testdata/parity/lambda/R13/`): the 502 body on function error and timeout, the url-id alphabet, the trailing slash, and the content types above.
- Closed (recorded 2026-10-14): `DryRun` while `Pending` answers 409 (`testdata/parity/lambda/R13/04-dryrun-pending.json`); empty and `null` payloads are accepted (`04-payload-empty.json`, `04-payload-null.json`).
- `Handled` value of `X-Amz-Function-Error` (never observed).
- Stream name format is corroborated only by third-party fixtures (section 9.7); the `[N]` form for published versions and the full set of JSON `platform.*` records are unconfirmed.
- Whether the Oct 2025 two-statement function URL permission requirement is enforced for URLs created before the change, and whether pre-change single-statement policies still work.
- Closed (recorded 2026-10-14): version numbers are not reused after deleting the latest version (`testdata/parity/lambda/R13/06-publish-after-delete.json`).
- Closed: weighted alias routing reports the sampled version in `X-Amz-Executed-Version` (4, 4, 4, 5, 5, 5 at weight 0.5; recorded 2026-10-14, `testdata/parity/lambda/R13/04-invoke-alias-1.json` to `04-invoke-alias-6.json`).

## 13. Recording queue

Agents never run these. A maintainer runs them in the recording-kit shell ([recording-kit.md](../recording-kit.md) sections 1 and 2), where `$P`, `$R`, `$A`, `$REC`, `rec` and `recreq` exist and the session keys are exported. Each entry lists what it settles, its commands, cost, time and teardown. The steps record under the backlog item they follow up, so `scripts/distill-parity` adds them beside that item's fixtures.

### 13.1 R13 follow-up: refusals of an `AWS_IAM` function URL

R13 recorded only `AuthType NONE` URLs (`testdata/parity/lambda/R13/`). This entry settles the last sentence of 7.6's "Auth" bullet ("`AWS_IAM` requires SigV4 on the request"): AWS's status, `x-amzn-ErrorType` and body for a request signed with a wrong secret, with an unknown access key, and with a malformed `Authorization` header, next to a correctly signed and an unsigned request. understudy refuses every malformed or unsigned request with the `NONE` URL's 403 `Forbidden` body, and an out-of-scope credential with `InvalidSignatureException` texts it marks UNVERIFIED for function URLs (`internal/service/lambda/urls_runtime.go`, `signed` and `scoped`); steps 06 and 07 check those two texts while the URL exists. Mark the 7.6 line, and the "Function URL error responses" item under Open questions, recorded with the fixtures.

`recurl` always signs with the session's own keys, so `urlreq` calls curl itself and takes the signing in its arguments. The unknown key is AWS's documented example key; the kit's redaction rewrites it to `AKIAREDACTED`, which loses nothing, since it is no one's key.

```sh
mkdir -p "$REC/_work/R13-iam" && cd "$REC/_work/R13-iam"
printf 'def handler(event, context):\n    return {"statusCode": 200, "body": "ok"}\n' >urliam.py
zip -q urliam.zip urliam.py
aws iam create-role --role-name "$P-urliam-role" --assume-role-policy-document \
  '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}' >/dev/null
aws iam attach-role-policy --role-name "$P-urliam-role" \
  --policy-arn arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole
until aws lambda create-function --function-name "$P-urliam" --runtime python3.13 --handler urliam.handler \
    --role "arn:aws:iam::$A:role/$P-urliam-role" --zip-file fileb://urliam.zip >/dev/null; do sleep 10; done   # IAM propagation
aws lambda wait function-active-v2 --function-name "$P-urliam"
FU=$(aws lambda create-function-url-config --function-name "$P-urliam" --auth-type AWS_IAM --query FunctionUrl --output text)
OR=us-west-2; [ "$R" = us-west-2 ] && OR=us-east-1   # a Region other than the URL's, for step 07
FAKE_SECRET=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY

urlreq() {  # urlreq <step> <curl args...>: GET the AWS_IAM URL $FU; signing, if any, is in the args
  local out="$REC/R13/$1"; shift
  mkdir -p "$(dirname "$out")"
  recreq "$out" "$@"
  curl -sS -i -v --http1.1 "$@" "$FU" >"$out.http" 2>"$out.trace"
}
NOW=$(date -u +%Y%m%dT%H%M%SZ)
urlreq iam-01-signed --aws-sigv4 "aws:amz:$R:lambda" \
  --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY" -H "x-amz-security-token: $AWS_SESSION_TOKEN"
urlreq iam-02-unsigned
urlreq iam-03-wrong-secret --aws-sigv4 "aws:amz:$R:lambda" \
  --user "$AWS_ACCESS_KEY_ID:$FAKE_SECRET" -H "x-amz-security-token: $AWS_SESSION_TOKEN"
urlreq iam-04-unknown-key --aws-sigv4 "aws:amz:$R:lambda" --user "AKIAIOSFODNN7EXAMPLE:$FAKE_SECRET"
urlreq iam-05-malformed-authorization -H 'Authorization: AWS4-HMAC-SHA256 garbage' -H "X-Amz-Date: $NOW"
urlreq iam-06-wrong-service --aws-sigv4 "aws:amz:$R:execute-api" \
  --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY" -H "x-amz-security-token: $AWS_SESSION_TOKEN"
urlreq iam-07-wrong-region --aws-sigv4 "aws:amz:$OR:lambda" \
  --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY" -H "x-amz-security-token: $AWS_SESSION_TOKEN"
cd - >/dev/null
```

What each step settles:

- `iam-01-signed`: the control. A 200 with body `ok` shows the caller may invoke the URL, so a refusal in a later step is about the signature, not a missing permission. If it is refused, stop: the refusals below would not be distinguishable.
- `iam-02-unsigned`: whether an unsigned request gets the `NONE` URL's 403 `AccessDeniedException` body or a different one.
- `iam-03-wrong-secret`: the signature-mismatch answer (a SigV4 front end usually says `InvalidSignatureException` with "The request signature we calculated does not match ..."; whether a function URL does is the question).
- `iam-04-unknown-key`: the unknown-key answer (`UnrecognizedClientException`, `InvalidClientTokenId`, or the plain 403).
- `iam-05-malformed-authorization`: the answer to an `Authorization` header that does not parse (`IncompleteSignatureException`, or the plain 403).
- `iam-06-wrong-service` and `iam-07-wrong-region`: whether AWS uses the scope texts `scoped` returns ("Credential should be scoped to correct service: 'lambda'. ", "Credential should be scoped to a valid region, not '<region>'. "), or the plain 403.

In `notes.md`, per step, write the status, `x-amzn-ErrorType` and the body verbatim. Expected cost USD 0 (one Lambda invocation, within the free tier), about 10 minutes. Teardown:

```sh
aws lambda delete-function-url-config --function-name "$P-urliam"
aws lambda delete-function --function-name "$P-urliam"
aws logs delete-log-group --log-group-name "/aws/lambda/$P-urliam" 2>/dev/null   # only if step 01 ran the function
aws iam detach-role-policy --role-name "$P-urliam-role" \
  --policy-arn arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole
aws iam delete-role --role-name "$P-urliam-role"
rm -r "$REC/_work/R13-iam"
```

### 13.2 R13 follow-up: a `RESPONSE_STREAM` function URL

R13 recorded `BUFFERED` URLs only. This entry settles the choices `lambda-events.md` 7.5 marks INFERRED or UNVERIFIED: the switches `lambda.url.stream-without-prelude`, `lambda.url.stream-prelude-defaults`, `lambda.url.stream-never-written` and `lambda.url.stream-malformed-prelude`, a streaming handler behind a `BUFFERED` URL, and a handler that does not stream behind a `RESPONSE_STREAM` one. One function streams what the path names; a second does not stream. Both URLs are public (`AuthType NONE`) until the teardown.

```sh
mkdir -p "$REC/_work/R13-stream" && cd "$REC/_work/R13-stream"
cat >stream.js <<'JS'
exports.handler = awslambda.streamifyResponse(async (event, out) => {
  const from = (meta) => awslambda.HttpResponseStream.from(out, meta);
  switch (event.rawPath) {
    case "/prelude": out = from({ statusCode: 201, headers: { "Content-Type": "text/html", "X-A": "1" }, cookies: ["a=1", "b=2"] }); out.write("body"); break;
    case "/text": out.setContentType("text/plain"); out.write("plain text"); break;
    case "/untyped": out.write("untyped"); break;
    case "/json": out.setContentType("application/json"); out.write('{"statusCode":418,"body":"tea"}'); break;
    case "/no-status": out = from({ headers: { "Content-Type": "text/html" } }); out.write("body"); break;
    case "/no-type": out = from({ statusCode: 201 }); out.write("body"); break;
    case "/no-write": out = from({ statusCode: 204, headers: { "X-A": "1" } }); break;
    case "/end-text": out = from({ statusCode: 404, headers: { "Content-Type": "text/plain", "X-A": "1" } }); out.end("Not Found"); return;
    case "/bad-status": out = from({ statusCode: 99, headers: { "Content-Type": "text/html" } }); out.write("body"); break;
    case "/number-header": out = from({ statusCode: 200, headers: { "Content-Type": "text/html", "X-N": 1 } }); out.write("body"); break;
    case "/throw-first": throw new Error("before the first byte");
    case "/throw-later": out.setContentType("text/plain"); out.write("partial "); await new Promise((r) => setTimeout(r, 1000)); throw new Error("mid-stream");
  }
  out.end();
});
JS
printf 'exports.handler = async () => ({ statusCode: 418, headers: { "X-A": "1" }, body: "tea" });\n' >plain.js
zip -q stream.zip stream.js; zip -q plain.zip plain.js
aws iam create-role --role-name "$P-urlstream-role" --assume-role-policy-document \
  '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}' >/dev/null
aws iam attach-role-policy --role-name "$P-urlstream-role" \
  --policy-arn arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole
for f in stream plain; do
  until aws lambda create-function --function-name "$P-url$f" --runtime nodejs22.x --handler "$f.handler" --timeout 10 \
      --role "arn:aws:iam::$A:role/$P-urlstream-role" --zip-file "fileb://$f.zip" >/dev/null; do sleep 10; done   # IAM propagation
  aws lambda wait function-active-v2 --function-name "$P-url$f"
  aws lambda add-permission --function-name "$P-url$f" --statement-id url --action lambda:InvokeFunctionUrl \
    --principal '*' --function-url-auth-type NONE >/dev/null
  aws lambda add-permission --function-name "$P-url$f" --statement-id url-invoke --action lambda:InvokeFunction \
    --principal '*' --invoked-via-function-url >/dev/null
done
FU=$(aws lambda create-function-url-config --function-name "$P-urlstream" --auth-type NONE \
  --invoke-mode RESPONSE_STREAM --query FunctionUrl --output text)
FP=$(aws lambda create-function-url-config --function-name "$P-urlplain" --auth-type NONE \
  --invoke-mode RESPONSE_STREAM --query FunctionUrl --output text)

geturl() {  # geturl <step> <url>: GET a public URL
  local out="$REC/R13/$1"
  mkdir -p "$(dirname "$out")"
  curl -sS -i -v --http1.1 --raw "$2" >"$out.http" 2>"$out.trace"
}
sleep 10   # the permissions reach the URL
n=0
for p in prelude text untyped json no-status no-type no-write end-text bad-status number-header throw-first throw-later; do
  n=$((n + 1)); geturl "$(printf 'stream-%02d' $n)-$p" "$FU$p"
done
geturl stream-13-not-streamed "$FP"
aws lambda update-function-url-config --function-name "$P-urlstream" --invoke-mode BUFFERED >/dev/null; sleep 10
geturl stream-14-buffered-prelude "${FU}prelude"
geturl stream-15-buffered-text "${FU}text"
geturl stream-16-buffered-json "${FU}json"
cd - >/dev/null
```

What each step settles, all by its status, `Content-Type`, framing headers and body:

- `stream-01-prelude`: the control, the documented prelude.
- `stream-02-text`, `stream-03-untyped`, `stream-04-json`: a stream without a prelude, and whether its JSON is read as a response (`lambda.url.stream-without-prelude`).
- `stream-05-no-status`, `stream-06-no-type`: the prelude's defaults (`lambda.url.stream-prelude-defaults`).
- `stream-07-no-write`: metadata the runtime never sends, a common shape for a 204 or a redirect; understudy answers an empty 200 without it (`lambda.url.stream-never-written`).
- `stream-08-end-text`, `stream-09-bad-status`, `stream-10-number-header`: preludes understudy answers 502 (`lambda.url.stream-malformed-prelude`).
- `stream-11-throw-first`, `stream-12-throw-later`: an error before and after the first byte.
- `stream-13-not-streamed`: a buffered handler behind a `RESPONSE_STREAM` URL.
- `stream-14` to `stream-16`: a streaming handler behind a `BUFFERED` URL.

Expected cost USD 0 (16 invocations, within the free tier), about 10 minutes. Teardown:

```sh
for f in stream plain; do
  aws lambda delete-function-url-config --function-name "$P-url$f"
  aws lambda delete-function --function-name "$P-url$f"
  aws logs delete-log-group --log-group-name "/aws/lambda/$P-url$f"
done
aws iam detach-role-policy --role-name "$P-urlstream-role" \
  --policy-arn arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole
aws iam delete-role --role-name "$P-urlstream-role"
rm -r "$REC/_work/R13-stream"
```
