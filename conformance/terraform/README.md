# Terraform conformance suite

Checks that the Terraform AWS provider can manage the resources of every service under [Layout](#layout) against understudy as it would against AWS. For each service the suite runs:

1. `apply` of the initial configuration, then `check-create` for the services that have one: for `apigatewayv2` and `apigateway`, requests to its routes or methods through the path fallback; for `dynamodb`, a table with indexes taken to the other billing mode and back, with a plan after each apply that must report no changes; for `ecr`, an invocation of the function whose `image_uri` is built from `repository_url`; for `ec2`, the function's `VpcId` from Lambda and an apply of `unsupported/ec2.tf`, which must fail with the 501's message;
2. `plan -detailed-exitcode`, which must report no changes (read fidelity);
3. `apply` of an update that changes several attributes of every resource, then `check-update` for the same services;
4. `plan -detailed-exitcode` again, which must report no changes;
5. `destroy`;
6. a check that the Terraform state is empty and that understudy holds nothing in the service's account. The only exceptions are the ones AWS also keeps after a delete: customer managed KMS keys in `PendingDeletion`, AWS managed keys, and a deleted table's stream, which AWS deletes 24 hours after its table (`dynamodb-streams.md` 5.4). The VPC and subnets `run.sh` declares under `ec2.vpcs` are not Terraform's and stay too.

Expected behavior comes from the research in `docs/research/` (`tf-messaging.md`, `tf-storage.md`, `tf-compute.md`, `tf-remaining.md`, `apigateway-http.md` 9 for `apigatewayv2` and `apigateway-rest.md` 9 for `apigateway`), which documents what provider 6.68.0 sends and what it needs back. The suite asserts AWS behavior, never an understudy quirk.

## Running

```sh
conformance/terraform/run.sh                               # every service
CONFORMANCE_DYNAMODB=0 conformance/terraform/run.sh        # every service but DynamoDB
conformance/terraform/run.sh sqs lambda                    # only these services
```

`run.sh`:

- exits 2 before building when `CONFORMANCE_DYNAMODB` is set to anything but `0`, and when `terraform version`, run through `scripts/sealed`, fails (naming the binary and its exit status);
- builds understudy from the repository into the run's own directory, `.build/conformance/terraform/run.XXXXXX/understudy`;
- starts it on `127.0.0.1:45670` (`CONFORMANCE_PORT`) with a fresh temporary data directory (`--persist`) and no `UNDERSTUDY_*` or `AWS_*` setting from your shell, and waits for the health endpoint; unless DynamoDB is opted out, it exits 1 unless DynamoDB reports `enabled`;
- runs each service through the lifecycle above in its own working directory, its own state and its own account, with up to 11 services in parallel;
- always stops the server, sweeps the containers labeled with its owner, and deletes the data directory;
- prints one line per test, then a summary on stderr (`run.sh: passed=N failed=N skipped=N` and a `run.sh: SKIP <service>/<phase>: <reason>` line per skip), and exits non-zero when any test fails.

Every Terraform and AWS CLI call goes through `scripts/sealed`, so no real AWS setting or credential is used.

Requirements: Go, Terraform 1.16 or later, Docker (for Lambda), `uv` (for `scripts/sealed`), `jq`, `curl`, GNU `timeout`, `openssl` and `python3`. The SNS configuration's https subscription goes to an HTTPS receiver `run.sh` starts on `127.0.0.1:45671` (`CONFORMANCE_PORT` + 1, or `CONFORMANCE_SNS_RECEIVER_PORT`), with a certificate `openssl` makes and understudy trusts through `--sns-http-delivery-ca-bundle`; the receiver confirms the subscription through its SubscribeURL. The first run downloads the providers from the Terraform registry and pulls the Lambda base images; later runs reuse the provider cache in `.build/conformance/terraform/plugin-cache`. The Go worker is built for `x86_64`.

| Variable | Effect |
|---|---|
| `CONFORMANCE_DYNAMODB=0` | Skips the `dynamodb` and `dynamodbstreams` tests with the reason `DynamoDB opted out (CONFORMANCE_DYNAMODB=0)`. Unset, they run on DynamoDB Local, pulled on first use. |
| `CONFORMANCE_JOBS` | Services run in parallel (default 11). |
| `CONFORMANCE_PHASE_TIMEOUT` | Seconds before one Terraform command is interrupted (default 900). |
| `CONFORMANCE_PORT` | Port understudy listens on (default 45670); a value that is not a port number exits 2. The SNS receiver takes the next port, 45671, unless `CONFORMANCE_SNS_RECEIVER_PORT` names another. |
| `TF_LOG` | Turns on Terraform's debug log, written next to each phase log. |

## Layout

| Path | Contents |
|---|---|
| `provider.tf` | Provider and Terraform settings, and the variables every service shares. |
| `<service>.tf` | One self-contained configuration per service: `sqs`, `sns`, `s3`, `dynamodb`, `kms`, `secretsmanager`, `iam`, `lambda`, `logs`, `events` (EventBridge), `cloudwatch` (metric alarms), `apigatewayv2` (API Gateway HTTP APIs), `dynamodbstreams` (a table's stream read by a Lambda event source mapping), `ssm` (Parameter Store), `sfn` (Step Functions), `kinesis` (a Kinesis data stream read by a Lambda event source mapping), `ses` (email identities), `apigateway` (API Gateway REST APIs), `scheduler` (EventBridge Scheduler: a schedule group and a rate schedule sending to SQS), `ecr` (repositories, both policies, the data source and an image function) and `ec2` (VPC and subnet lookups, security groups and their rules, and a Lambda function attached to them). Resources from other services that a configuration needs, such as the queue an S3 notification targets, are declared in that file and marked as fixtures. |
| `unsupported/ec2.tf` | A managed `aws_vpc` and `aws_subnet`, which understudy answers 501. |
| `.terraform.lock.hcl` | Pinned provider checksums, copied into every working directory (`init -lockfile=readonly`). |
| `functions/go-worker` | The Go worker for `provided.al2023`, standard library only, its own module. |
| `functions/python-handler` | The Python handler for `python3.13`. |
| `functions/python-layer` | The layer the Python function uses: a module under `python/`, which Lambda extracts to `/opt/python`. |
| `functions/python-http-api` | The Python handler behind `apigatewayv2`'s routes and `apigateway`'s Lambda proxy methods, answering either payload format with the route (or REST resource), stage and payload format it saw. |

The `step` variable selects the scenario: `create` is the initial configuration and `update` the changed one. Each file's header says what the update changes.

Resource names start with `tfc-<service>`. Each service signs with a 12-digit access key from which understudy derives a separate account (`100000000001` to `100000000021`, in the order of `all_services` in `run.sh`). So one service never sees another's resources, and the leftover check can ask understudy for exactly one account.

The provider is configured as the research documents for a custom endpoint (`tf-messaging.md` 1.2): the endpoint comes from `AWS_ENDPOINT_URL`, set by `scripts/sealed`, and the provider block sets `skip_credentials_validation`, `skip_requesting_account_id`, `skip_metadata_api_check` and `s3_use_path_style`. The endpoint is an IP literal, so S3 must use path style.

With `skip_credentials_validation` the provider has no account id, so `aws_apigatewayv2_api.execution_arn` reads `arn:aws:execute-api:<region>::<api-id>` (`apigateway-http.md` 9.7). Dropping the flag gives the provider the account, and then every `aws_s3_bucket` fails on the S3 Control host `<account>.127.0.0.1`. So `apigatewayv2.tf` asserts the account-less `execution_arn` and builds its `aws_lambda_permission` source ARN from `data.aws_caller_identity`. It reads the API id from `api_endpoint`, since `invoke_url` always names `amazonaws.com`. `apigateway.tf` builds its source ARN the same way and reads the REST API id from the `aws_api_gateway_rest_api` resource; its stage's `invoke_url` names `amazonaws.com` too (`apigateway-rest.md` 9.2). `ec2.tf` gives the one rule that references a security group a provider block of its own without the skip flags, since `referenced_security_group_id` reads back with the account otherwise (`ec2.md` 2).

understudy's ECR has no registry, so nothing is pushed for `ecr`: when the run includes it, `run.sh` builds an image holding only the Go worker and tags it in the local Docker image store as the URI `ecr.tf` builds from `repository_url`, then removes that image at the end.

## Results and evidence

Everything a run produces is under its own directory, `.build/conformance/terraform/run.XXXXXX/` (called `run/` below). A passing run removes it; a failing run keeps it and prints its path. Runs on different ports do not share it.

- `results.tsv`: one line per test, `<service>/<phase>`, the status (`PASS`, `FAIL` or `SKIP`) and the evidence for a failure. Evidence is the Terraform error, or the changes a plan wanted to make.
- `logs/<service>/<phase>.log`: the full output of each Terraform command. `nothing-left.log.resources.json` holds what understudy still listed after destroy.
- `logs/server.log`: understudy's JSON log. `logs/journal-errors.json`: every failed call in understudy's journal, taken before shutdown.

To work on one service, run `run.sh <service>` and read its logs. When the run fails, the working directory `run/work/<service>` stays in place, with its state.
