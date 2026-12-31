# Roadmap

Where understudy goes next, in priority order. Nothing here is scheduled.

The order follows from what understudy is for: fast, deterministic, free tests of how AWS services interact, including time, failures and permissions. Its bet is fidelity, so evidence for what it already does comes before new services, and depth in the services an event-driven pipeline uses comes before breadth. What exists today is in the [README](../README.md) and, operation by operation, on the [coverage page](coverage.md).

## Evidence

- **Replay more of the recordings.** `internal/parity` replays part of what is recorded under `testdata/parity/`. The rest needs replay scenarios, including the S3 and Lambda REST steps and the Docker steps the replayer skips.
- **Retire what the recordings settle.** Each `inferred` overlay entry and fidelity switch that a recording now answers becomes recorded behavior, and where the recording contradicts understudy, understudy changes. The coverage page lists them under "pending retirement".

## Permissions

- **The gaps in evaluation:** IAM groups, KMS grants, the policy simulator and S3 Block Public Access. The [policy guide](guide/policy.md#what-is-not-enforced) lists every one.

## Depth in the services that exist

- **API Gateway:** authorizers, REST request validators and models, Velocity mapping templates, and direct integrations with SQS and EventBridge.
- **Step Functions:** Task resources other than Lambda (SQS, SNS, DynamoDB, EventBridge, nested executions), JSONata and variables, Express workflows, task tokens and activities, and Distributed Map.
- **Stream sources for Lambda:** the batches of a stream's shards invoked at once rather than one at a time, `ParallelizationFactor` above 1, `BisectBatchOnFunctionError`, tumbling windows, event filters and S3 on-failure destinations. For Kinesis itself: resharding, enhanced fan-out and encryption.
- **EventBridge Scheduler:** universal targets.
- **SES:** configuration sets and receipt rules.
- **ECR:** stays a control plane with no registry: repositories, tags, settings and policies, so Terraform that defines image functions applies. Pushes, pulls, layers, manifests and authorization tokens are not planned; an image function runs an image from the local Docker image store.
- **EC2:** stays at lookups and security groups, stored-only, with no networking: what Terraform needs in front of a Lambda function's `vpc_config`. A managed `aws_vpc` or `aws_subnet` is the next step if configurations call for one.

## Platform

- SigV4A and signed streaming uploads from the SDKs other than Go.
- A write-ahead log for persistence, in place of whole-state checkpoints.
- A TLS certificate that is reused under `--persist`.
- An admin-token boundary between function containers and the admin API when understudy runs in a container.
- Wildcard DNS for function containers, for the names no host entry covers: virtual-hosted S3 bucket names. Function URLs and `execute-api` endpoints already resolve there.

[ARCHITECTURE.md section 21](ARCHITECTURE.md#21-extension-points) names the seam each of these plugs into.

## Later, and why not sooner

- **ECS.** High demand and a large surface. Fargate `RunTask` and services could reuse the Lambda launcher and land logs in CloudWatch Logs, but a faithful ECS needs VPC, load balancers and service discovery to mean anything in a test, so most of it would be stored-only.
- **RDS.** The engine cannot be emulated. The realistic shape is a control plane over a Postgres or MySQL container, as DynamoDB uses DynamoDB Local. Most teams already run the database from Compose, so the gain is a clean Terraform plan and connection details.
- **Cognito.** A token issuer and a hosted UI, a product of its own.
- **CloudFormation and CDK deploys.** The largest adoption lever and the largest build. It belongs after the services it would create exist.

## How items get in

A service enters with research in `docs/research/`, a pinned model, an overlay with evidence, a conformance file per client and a Terraform lifecycle, as [CONTRIBUTING.md](../CONTRIBUTING.md#adding-a-service) describes. A platform feature enters with an ADR. Anything that would make understudy fake what it does not do stays out.
