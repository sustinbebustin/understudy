# python-boto3 conformance suite

boto3 and pytest tests that check understudy from the outside. Each test asserts AWS behavior as documented in `docs/research/`, not understudy's current output. A failure means understudy differs from AWS, or the research is silent and the test needs a decision.

## Run

```sh
conformance/python-boto3/run.sh                            # both environments, DynamoDB included
CONFORMANCE_DYNAMODB=0 conformance/python-boto3/run.sh     # both environments, DynamoDB skipped
conformance/python-boto3/run.sh -k sqs -x                  # extra arguments go to pytest
SUITE_GROUPS=modern conformance/python-boto3/run.sh
```

`run.sh` serves with `--sigv4 verify` by default (`SIGV4=verify`), so every request's signature is checked and the signature tests run. `SIGV4=parse` serves without verification and skips them.

`run.sh` builds understudy into its work directory (`.build/conformance/python-boto3/run.XXXXXX/understudy`), serves it on `127.0.0.1:45662` (`CONFORMANCE_PORT`; a value that is not a port number exits 2) with a fresh data directory, waits for the health endpoint, runs pytest through `scripts/sealed`, then stops the server and runs `understudy cleanup` on its data directory. It keeps each environment's pytest output in the work directory as `test-<group>.log` and ends with a summary on stderr, from pytest's short summary: `run.sh: passed=N failed=N skipped=N` over both environments, then a `run.sh: SKIP <group> <file>:<line>: <reason>` line per skipped test. It exits non-zero when any environment fails. On failure it keeps the work directory (server log, data and test output) and prints its path.

The DynamoDB tests run on the DynamoDB Local container, pulled on first use; `run.sh` exits 1 unless the health document reports DynamoDB as `enabled` after startup. `CONFORMANCE_DYNAMODB=0` skips the tests marked `dynamodb` (`tests/conftest.py`) with the reason `DynamoDB opted out (CONFORMANCE_DYNAMODB=0)`, and DynamoDB Local never starts; any other value exits 2 before building.

Docker is required for the DynamoDB and Lambda tests.

To run against a server you started yourself:

```sh
scripts/sealed --endpoint http://127.0.0.1:<port> uv run --frozen pytest tests/test_sqs.py
```

The suite refuses to start unless `AWS_ENDPOINT_URL` is a loopback address.

## Environments

Two dependency groups in `pyproject.toml`, resolved into one `uv.lock`:

| Group | boto3 | Runs | SQS wire protocol |
|---|---|---|---|
| `modern` (default) | current | every test file | JSON |
| `legacy-query` | 1.34.89 | `tests/test_sqs.py` | Query |

1.34.89 is the last botocore that speaks the Query protocol to SQS (`sqs.md` 2.2). It installs and runs on Python 3.14. The pytest header prints the protocol in use.

`legacy-query` exists to exercise SQS's legacy Query protocol, and botocore 1.34.89 predates members that other files send (Lambda's `InvokedViaFunctionUrl`, for one), so it never runs another file. A positional test path given to `run.sh` reaches it only when the path is in `tests/test_sqs.py`; when positional paths are given and none is, `run.sh` skips the environment and says so. An option's value given as the next argument (`--deselect`, `--ignore`, `-k` and the like) stays with its option and is not read as a path.

## Layout

One file per service, so a fix can own one service.

| File | Covers |
|---|---|
| `tests/test_s3.py` | `upload_fileobj` and `download_fileobj` with multipart, `list_objects_v2` paginators, presigned URLs, checksums, conditional requests, addressing styles |
| `tests/test_sqs.py` | send, receive and delete batches, visibility on the emulator clock, FIFO, DLQ and redrive, attribute MD5 |
| `tests/test_sns.py` | publish and batch, filter policies in both scopes, raw and enveloped delivery |
| `tests/test_dynamodb.py` | conditional writes (lock-table pattern), transactions, queries, TTL on the emulator clock |
| `tests/test_dynamodbstreams.py` | the stream a table's StreamSpecification creates: listing, description, records by view type, disable |
| `tests/test_kinesis.py` | streams by shard count or name only, the even hash split, tags, put and read records, the not-found text, the 501 for resharding |
| `tests/test_secretsmanager.py` | versions and stages, deletion window, restore |
| `tests/test_kms.py` | keys, aliases, rotation, encrypt, decrypt, data keys |
| `tests/test_logs.py` | `filter_log_events` pattern syntax, `get_log_events`, retention |
| `tests/test_lambda.py` | invoke, log tail, SQS, DynamoDB stream and Kinesis stream event source mappings, function URLs |
| `tests/test_lambda_layers.py` | layer versions, filters and policies, layers on functions and in `/opt`, event-invoke refusals, invocation records to SQS, SNS and EventBridge destinations |
| `tests/test_sts.py` | `get_caller_identity`, `assume_role` |
| `tests/test_apigatewayv2.py` | HTTP APIs: create defaults, tags by escaped ARN, routes, integrations, stages and deployments, the documented errors, and Lambda proxy invocations in both payload formats through the execute-api path fallback |
| `tests/test_apigateway.py` | REST APIs: create defaults, the recorded refusals, tags by escaped ARN, a MOCK method with literal templates, the live-deployment rule, and a Lambda proxy invocation through the execute-api path fallback |
| `tests/test_events.py` | `put_events` on the default bus; custom buses: lifecycle, default-bus tags, rules and events per bus, the schedule refusal, event bus targets and bus policies |
| `tests/test_scheduler.py` | EventBridge Scheduler: a `rate()` schedule with an SQS target, invoked on the emulator clock |
| `tests/test_ec2.py` | EC2: the default VPC, a security group and its rules, and the 501 of an unimplemented operation |
| `tests/test_cloudwatch.py` | alarm evaluation and `GetMetricStatistics` |
| `tests/test_s3_lock.py` | S3 Object Lock and SSE-C |
| `tests/test_ssm.py` | SSM Parameter Store |
| `tests/test_ecr.py` | ECR: repositories, tags, settings and policies, the empty image list, and the 501 of a pull and a login |
| `tests/test_sfn.py` | Step Functions, Standard workflows: create, validate, run on the emulator clock, history, stop, update, delete, and the refusals |
| `tests/test_ses.py` | SES v1: identities, `SendEmail`, `SendRawEmail`, templates, `SendTemplatedEmail` and the quota |
| `tests/test_ses_localstack_refusals.py` | the SES operations understudy leaves unbound, each answering 501 `NotImplemented` |
| `tests/test_sesv2.py`, `tests/test_sesv2_templates.py` | SES v2: identities and their tags, `GetAccount`, `SendEmail`, email templates and the deprecated v1 email-address operations |
| `tests/test_sigv4.py` | signature verification under `--sigv4 verify`: a wrong secret or an unknown key is refused with each service's own error |
| `tests/test_aws_global.py` | IAM and STS clients built with `region_name="aws-global"`, header-signed and presigned. The client construction works on AWS, where it signs `us-east-1`; that understudy serves the `aws-global` scope such a client signs here is its own leniency, since AWS's answer to that scope is unrecorded (`sigv4-checksums-endpoints.md` 1.4) |

`tests/conftest.py` holds the clients and cleanup fixtures and the `dynamodb` marker; `tests/support.py` holds the admin API client (clock, settle, reset) and shared helpers. Tests that need time to pass move the emulator clock through the admin API rather than sleeping.

Tests marked `docker` need the Docker daemon.
