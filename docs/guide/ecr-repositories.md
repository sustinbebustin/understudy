# ECR

understudy emulates ECR's control plane, not a registry. Repositories, their tags, settings and policies are stored and read back, so Terraform that defines container-image functions applies, plans empty and destroys. There is nothing to push to or pull from: a function runs an image from the local Docker image store.

ECR needs no Docker. The commands below were run with `understudy serve --docker disabled`.

## Repositories

```sh
aws ecr create-repository --repository-name shop/worker \
  --image-scanning-configuration scanOnPush=true --tags Key=team,Value=orders
aws ecr describe-repositories --repository-names shop/worker \
  --query 'repositories[0].repositoryUri' --output text
```

```text
000000000000.dkr.ecr.us-east-1.amazonaws.com/shop/worker
```

The URI has AWS's form, with the account and Region of the call. It is a name, not an address: no server answers there for understudy, and `docker push` or `docker pull` to it goes to AWS.

`understudy resources --service ecr` lists the repositories. Snapshots carry them with their tags, settings and policies, and a reset drops them.

## Stored, without effect

| Setting | What understudy does with it |
|---|---|
| Repository policy | Stored and returned. Never evaluated, under any `--iam-enforce` mode. Identity policies do apply to ECR calls ([Policy generation](policy.md)). |
| Lifecycle policy | Stored and returned. There are no images to expire. |
| Scan on push, tag mutability and its exclusion filters | Stored and returned. There are no pushes to scan or refuse. |
| Encryption configuration | Stored and returned. A KMS key is not looked up or used. |
| `force` on a delete | Accepted. A repository never holds images, so a delete succeeds with or without it. |

## Running an image

Build or tag the image locally under the repository's URI, and pass that URI to Lambda; [the Lambda guide](lambda.md#a-container-image-function) has the commands. In Terraform the URI comes from the repository:

```hcl
resource "aws_ecr_repository" "worker" {
  name = "shop/worker"
}

resource "aws_lambda_function" "worker" {
  function_name = "worker"
  package_type  = "Image"
  image_uri     = "${aws_ecr_repository.worker.repository_url}:latest"
  role          = aws_iam_role.worker.arn
}
```

The name is known before the apply, so tag the image first: `000000000000.dkr.ecr.us-east-1.amazonaws.com/shop/worker:latest`. Without it the function goes to `Failed` with `ImageAccessDenied`, and the reason names the tag to use. An `ImageUri` does not have to name a repository that exists.

## Images are not listed

`DescribeImages` answers an empty list for every repository that exists, including one whose image a function is running, and whatever `--image-ids` asks for:

```sh
aws ecr describe-images --repository-name shop/worker
```

```json
{
    "imageDetails": []
}
```

AWS answers `ImageNotFoundException` for a tag that is not there, so do not use this call to test whether a tag exists. A repository that does not exist is an error, as on AWS:

```text
aws: [ERROR]: An error occurred (RepositoryNotFoundException) when calling the DescribeImages operation: The repository with name 'nope' does not exist in the registry with id '000000000000'
```

## What answers 501

Everything a push or a pull uses, and every other operation: `GetAuthorizationToken` (so `aws ecr get-login-password` too), `BatchGetImage`, `PutImage`, layers, image scans, replication, pull-through caches and registry settings.

```text
aws: [ERROR]: An error occurred (NotImplemented) when calling the GetAuthorizationToken operation: understudy does not implement ecr.GetAuthorizationToken. Run 'understudy coverage --service ecr' for what is supported; to ask for it, see https://github.com/sustinbebustin/understudy/issues?q=ecr.GetAuthorizationToken
```

A deploy script that logs in and pushes needs that step skipped locally: tag the image under the URI instead. [Differences from AWS](differences.md#ecr) lists the rest.
