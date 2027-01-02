# Terraform

The Terraform AWS provider reads `AWS_ENDPOINT_URL`, so a configuration written for AWS applies to understudy with three provider settings. The goal for every resource type understudy supports: `apply` succeeds, a second `plan` shows no changes, and `destroy` leaves nothing behind. [conformance/terraform](../../conformance/terraform/) checks exactly that for each service with provider 6.68.0.

## Provider

```hcl
terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }
}

# The endpoint and credentials come from 'understudy env'.
provider "aws" {
  s3_use_path_style           = true
  skip_credentials_validation = true
  skip_requesting_account_id  = true
}
```

Both skip settings are required at the `http://127.0.0.1:4566` endpoint `understudy env` prints, because the provider must not learn an account id there:

- With an account id, the provider reads S3 bucket tags through S3 Control at `<account>.<endpoint host>`, which cannot resolve for an IP address, and the refresh fails.
- The provider has no account id only with both settings. With credential validation on, it takes the account from its startup `sts:GetCallerIdentity`, which understudy answers with the account the access key selects, whatever `skip_requesting_account_id` says. With `skip_requesting_account_id` alone, the configuration below fails at its bucket with `dial tcp: lookup 000000000000.127.0.0.1: no such host`.

`s3_use_path_style` is optional there, since the provider addresses S3 path style at an IP address anyway. If `*.localhost` names resolve on your machine (`understudy doctor` says) and you set `AWS_ENDPOINT_URL=http://localhost:4566` yourself, none of these settings is needed.

## Apply, plan, destroy

```sh
eval "$(understudy env --sdk terraform)"
terraform init
terraform apply -auto-approve
terraform plan -detailed-exitcode
terraform destroy -auto-approve
```

`plan -detailed-exitcode` exits 0 when nothing would change. An exit of 2 against understudy, for a resource type it supports, is a fidelity bug worth reporting with the plan output.

A small configuration this was run with: an SQS queue with a dead-letter queue, an SNS topic with a filtered raw-delivery subscription to the queue, a KMS key, and an S3 bucket encrypted with it by default.

```hcl
resource "aws_sqs_queue" "dlq" {
  name = "orders-dlq"
}

resource "aws_sqs_queue" "orders" {
  name = "orders"
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = 3
  })
}

resource "aws_sns_topic" "events" {
  name = "events"
}

resource "aws_sns_topic_subscription" "orders" {
  topic_arn            = aws_sns_topic.events.arn
  protocol             = "sqs"
  endpoint             = aws_sqs_queue.orders.arn
  raw_message_delivery = true
  filter_policy        = jsonencode({ kind = ["order"] })
}

resource "aws_kms_key" "data" {
  description = "bucket key"
}

resource "aws_s3_bucket" "data" {
  bucket = "orders-data"
}

resource "aws_s3_bucket_server_side_encryption_configuration" "data" {
  bucket = aws_s3_bucket.data.id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm     = "aws:kms"
      kms_master_key_id = aws_kms_key.data.arn
    }
  }
}
```

[examples/sns-sqs-lambda-terraform](../../examples/sns-sqs-lambda-terraform/) adds a Lambda function fed by the queue.

## Functions in a VPC

A Lambda function with a `vpc_config` usually looks its VPC and subnets up and creates a security group. understudy answers the lookups and stores the group and its rules; there is no network behind them ([differences](differences.md#ec2)).

Every account and Region has a default VPC with three subnets, so `data "aws_vpc"` with `default = true`, and an `aws_security_group` without `vpc_id`, need no setup. Declare any other VPC your configuration names in `understudy.json`, with the ids and tags it has in AWS ([every member](../configuration.md#declared-vpcs)):

```json
{"ec2": {"vpcs": [{
  "id": "vpc-0a1b2c3d4e5f60718", "cidr": "10.0.0.0/16", "tags": {"Name": "prod"},
  "subnets": [
    {"id": "subnet-0a1b2c3d4e5f60718", "cidr": "10.0.1.0/24", "availabilityZone": "us-east-1a", "tags": {"Tier": "private"}},
    {"id": "subnet-0b2c3d4e5f6071829", "cidr": "10.0.2.0/24", "availabilityZone": "us-east-1b", "tags": {"Tier": "private"}}
  ]
}]}}
```

```hcl
data "aws_vpc" "prod" {
  tags = { Name = "prod" }
}

data "aws_subnets" "private" {
  filter {
    name   = "vpc-id"
    values = [data.aws_vpc.prod.id]
  }
  tags = { Tier = "private" }
}

resource "aws_security_group" "worker" {
  name   = "worker"
  vpc_id = data.aws_vpc.prod.id

  egress {
    from_port   = 443
    to_port     = 443
    protocol    = "tcp"
    cidr_blocks = ["0.0.0.0/0"]
  }
}

resource "aws_lambda_function" "worker" {
  function_name = "worker"
  role          = aws_iam_role.worker.arn
  runtime       = "python3.13"
  handler       = "handler.handler"
  filename      = "worker.zip"

  vpc_config {
    subnet_ids         = data.aws_subnets.private.ids
    security_group_ids = [aws_security_group.worker.id]
  }
}

resource "aws_iam_role" "worker" {
  name = "worker"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Action = "sts:AssumeRole", Principal = { Service = "lambda.amazonaws.com" } }]
  })
}
```

`aws_vpc_security_group_ingress_rule` and `aws_vpc_security_group_egress_rule` work too. A managed `aws_vpc` or `aws_subnet` fails with a 501:

```text
api error NotImplemented: understudy does not implement ec2.CreateVpc. Run 'understudy coverage --service ec2' for what is supported; ...
```

## Why some resources take seconds

understudy answers every call at once, and resources are in their final state before the creating call returns (`Active` functions, `ENABLED` TTL, readable bucket subresources). What remains is the provider's own polling, which it does against any backend:

| Resource | Provider behavior | Time |
|---|---|---|
| `aws_sqs_queue` create or update | polls `GetQueueAttributes` until six reads in a row match | about 25 s |
| `aws_sqs_queue` destroy | polls until fifteen reads in a row find no queue | about 42 s |
| `aws_s3_bucket_lifecycle_configuration` create or update | waits 10 s, then needs ten identical reads 5 s apart | about 55 s |

The provider retries throttling errors up to 25 times, which matters when you [inject faults](faults.md) into a Terraform run.

## Accounts

Give each workspace or test its own account with a 12-digit access key, so runs never see each other's resources:

```sh
eval "$(understudy env --sdk terraform --account 100000000001)"
```

## Known gaps

- `terraform import` of an SQS queue fails: the provider accepts only `https://sqs.<region>.<host>/...` queue URLs, and understudy's are `http://localhost:4566/...`. Create, read and destroy work.
- Resource types outside the emulated services fail with the 501 the provider receives for their first call. So do the resource types of an emulated service whose operations it does not implement, such as `aws_vpc` ([Functions in a VPC](#functions-in-a-vpc)).
- `referenced_security_group_id` of an `aws_vpc_security_group_ingress_rule` or `_egress_rule` shows a change on every plan, from `<account>/sg-...` to `sg-...`. EC2 returns the referenced group's account, and the provider drops it only when it knows that the account is its own, which the two skip settings keep it from learning. Give those rules a second provider block without the settings: `provider "aws" { alias = "account" }`, and `provider = aws.account` in the rule. Security groups in an `aws_security_group`'s inline rules are not affected.
- The `terraform-aws-modules/eventbridge/aws` module (seen with 4.4.1) fails to apply with its default inputs: it creates an `aws_cloudwatch_log_delivery_source` for the bus, and CloudWatch Logs `PutDeliverySource` answers 501. Set `create_log_delivery = false`.
- `aws_ses_domain_identity_verification` waits up to 45 minutes and fails unless its domain is listed in `ses.verifiedIdentities`, since understudy never checks DNS ([SES](ses-email.md#terraforms-45-minute-wait)).
- Without an account id, the provider writes an API Gateway API's `execution_arn` as `arn:aws:execute-api:us-east-1::<api-id>`, so a Lambda permission built from it never matches; build the source ARN from `data.aws_caller_identity` ([API Gateway](apigateway.md#terraform)). A stage's `invoke_url` names `amazonaws.com`; call an HTTP API at `api_endpoint` and a REST API at its local invoke URL ([Calling a REST API](apigateway.md#calling-a-rest-api)).
- An `aws_apigatewayv2_api` with `body` fails to apply: the provider creates the API, then imports the OpenAPI definition with `ReimportApi`, which answers 501. The API is left tainted, and `destroy` removes it.
- An `aws_s3_bucket` whose deprecated `lifecycle_rule` block sets no `id` fails to apply with `MalformedXML`: the provider sends the rule with an empty `<ID></ID>`, which understudy refuses, and AWS's answer to it is unrecorded. Give the block an `id`, or use `aws_s3_bucket_lifecycle_configuration`, whose rules require one ([Differences](differences.md#s3)).
- Deleted KMS keys stay listed in `PendingDeletion` until their deletion window passes on the [emulator clock](clock.md), as on AWS.
- `aws_iam_user` with `force_destroy = true` destroys, access keys made outside Terraform included: the provider removes the user's policies and access keys, and understudy answers its listings of SSH public keys, MFA devices, signing certificates and service-specific credentials with empty lists and its `DeleteLoginProfile` with `NoSuchEntity`, since no user can hold any of them ([Differences from AWS](differences.md#kms-secrets-manager-iam-and-sts)). The resource types that would give a user one, `aws_iam_user_login_profile`, `aws_iam_user_ssh_key`, `aws_iam_virtual_mfa_device`, `aws_iam_signing_certificate` and `aws_iam_service_specific_credential`, fail at create with 501.
