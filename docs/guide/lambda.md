# Lambda

Functions run in containers through the Docker Engine API: zip functions in AWS's official Lambda base images, image functions in your own image. Each container runs the runtime interface client its image ships with, and understudy serves the Lambda Runtime API it talks to (it does not use the Runtime Interface Emulator; [ADR 0010](../adr/0010-lambda-hosted-runtime-api.md) says why). The control plane (create, update, configure, permissions, mappings) works without Docker; invoking needs it.

## Runtimes

Zip functions run in these base images, pinned by digest. Each is pulled the first time a function needs it; `understudy images pull` pulls them ahead of time, which suits CI:

| Runtime | Image |
|---|---|
| `provided.al2023` | `public.ecr.aws/lambda/provided:al2023` |
| `python3.13`, `python3.12` | `public.ecr.aws/lambda/python` |
| `nodejs22.x`, `nodejs20.x` | `public.ecr.aws/lambda/nodejs` |
| `java21` | `public.ecr.aws/lambda/java` |
| `dotnet8` | `public.ecr.aws/lambda/dotnet` |
| `ruby3.3` | `public.ecr.aws/lambda/ruby` |

```sh
understudy images pull --runtime python3.13 --runtime provided.al2023
```

`Architectures` is honored: an `arm64` function on an `x86_64` host needs a QEMU binfmt handler, which `understudy doctor` checks for. An image function can run on an image built for the host instead: see [An image built for another architecture](#an-image-built-for-another-architecture).

## A zip function

```python
# handler.py
import os, boto3

sqs = boto3.client("sqs")

def handler(event, context):
    print("got", event)
    url = sqs.get_queue_url(QueueName="results")["QueueUrl"]
    sqs.send_message(QueueUrl=url, MessageBody="done")
    return {"ok": True, "endpoint": os.environ.get("AWS_ENDPOINT_URL")}
```

```sh
python3 -m zipfile -c function.zip handler.py
aws sqs create-queue --queue-name results
aws iam create-role --role-name worker --assume-role-policy-document \
  '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}'
aws lambda create-function --function-name hello --runtime python3.13 --handler handler.handler \
  --role arn:aws:iam::000000000000:role/worker --zip-file fileb://function.zip
aws lambda invoke --function-name hello --cli-binary-format raw-in-base64-out --payload '{"name":"world"}' out.json
```

The examples below use the same role. By default a function also runs with a role that was never created, but [its calls then carry no role id](#calls-from-inside-a-function).

The function is `Active` when `create-function` returns. The first invoke starts a container (a cold start of a few hundred milliseconds once the image is present); later invokes reuse it while it is warm. Concurrent invokes get separate containers.

A Go function for `provided.al2023` is a binary named `bootstrap`:

```sh
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -tags lambda.norpc -o bootstrap .
python3 -m zipfile -c function.zip bootstrap
aws lambda create-function --function-name go-hello --runtime provided.al2023 --architectures x86_64 \
  --handler bootstrap --role arn:aws:iam::000000000000:role/worker --zip-file fileb://function.zip
```

## A container-image function

understudy has no ECR registry to push to: build or tag the image locally under the `ImageUri` you pass, and understudy finds it in the local Docker image store. [ECR repositories](ecr-repositories.md) are emulated without their images, so an `image_uri` built from an `aws_ecr_repository`'s `repository_url` works the same way, and the URI need not name a repository that exists.

```dockerfile
FROM public.ecr.aws/lambda/python:3.13
COPY app.py ${LAMBDA_TASK_ROOT}/
CMD ["app.handler"]
```

```sh
docker build -t 000000000000.dkr.ecr.us-east-1.amazonaws.com/hello:latest .
aws lambda create-function --function-name img-hello --package-type Image \
  --code ImageUri=000000000000.dkr.ecr.us-east-1.amazonaws.com/hello:latest \
  --role arn:aws:iam::000000000000:role/worker
aws lambda wait function-active-v2 --function-name img-hello
```

An image function is `Pending` until its image is resolved, so wait for `Active` as you would on AWS.

### An image built for another architecture

By default an image function runs only on an image of the architecture it declares: with `--architectures arm64` and a local image for `amd64` alone, the function becomes `Failed` and `StateReason` names both. When the Terraform you deploy says `arm64` but the machine builds `amd64`, set `lambda.architecture` to `host` in `understudy.json` rather than cross-building or editing the Terraform:

```json
{"lambda": {"architecture": "host"}}
```

A function whose image is local only for the Docker daemon's architecture then runs on that image. `Architectures` is returned as declared, so a second `terraform plan` stays empty, and each deployment that runs on another architecture journals one advisory:

```sh
aws lambda create-function --function-name img-hello --package-type Image --architectures arm64 \
  --code ImageUri=000000000000.dkr.ecr.us-east-1.amazonaws.com/hello:latest \
  --role arn:aws:iam::000000000000:role/worker
aws lambda wait function-active-v2 --function-name img-hello
understudy journal --kind advisory
```

```
3      2026-12-29T22:18:09.112392759Z  advisory       000000000000/us-east-1 architecture-substituted: the function declares arm64 but runs as x86_64, because its image 000000000000.dkr.ecr.us-east-1.amazonaws.com/hello:latest is present locally only for x86_64; AWS would run it as arm64 (lambda.architecture: host)
```

- The architecture that counts is the Docker daemon's, not the one understudy runs on, so it also works with a remote daemon.
- A local image for the daemon's architecture is used as it is, even when a registry has the declared one. With no local image, the declared platform is pulled.
- Zip functions are unaffected: they run the base image of the architecture they declare.

## Layers

Publish a layer to understudy and name its version ARN in `Layers`. The function finds the layer's content under `/opt`, as on AWS:

```sh
mkdir -p layer/python
printf 'def hello():\n    return "hello from the layer"\n' > layer/python/greet.py
(cd layer && python3 -m zipfile -c ../layer.zip python)
aws lambda publish-layer-version --layer-name greet --zip-file fileb://layer.zip \
  --compatible-runtimes python3.13 --query LayerVersionArn --output text
```

```text
arn:aws:lambda:us-east-1:000000000000:layer:greet:1
```

```python
# handler.py
import greet

def handler(event, context):
    return {"greeting": greet.hello()}
```

```sh
python3 -m zipfile -c function.zip handler.py
aws lambda create-function --function-name layered --runtime python3.13 --handler handler.handler \
  --role arn:aws:iam::000000000000:role/worker --zip-file fileb://function.zip \
  --layers arn:aws:lambda:us-east-1:000000000000:layer:greet:1 --query Layers
aws lambda invoke --function-name layered out.json && cat out.json
```

```text
[
    {
        "Arn": "arn:aws:lambda:us-east-1:000000000000:layer:greet:1",
        "CodeSize": 264
    }
]
{
    "StatusCode": 200,
    "ExecutedVersion": "$LATEST"
}
{"greeting": "hello from the layer"}
```

- understudy merges a function's layers into `/opt` in the order listed, and mounts the merged tree read-only, or copies it into the container where a bind mount is not possible. A later layer's file replaces an earlier one's at the same path. AWS does not say which layer wins, so this is the fidelity switch `lambda.layers.merge-conflict`. A file in one layer where another has a directory fails the invoke with a `ServiceException` naming the path.
- understudy sets no `PYTHONPATH`, `NODE_PATH` or `PATH`. The runtimes in AWS's base images search `/opt/python`, `/opt/python/lib/python3.x/site-packages`, `/opt/nodejs/node_modules`, `/opt/bin` and `/opt/lib` themselves, and `provided.al2023` runs a layer's `/opt/bootstrap` when the package has none.
- A layer version of another account attaches, and `get-layer-version` and `get-layer-version-by-arn` read it, only when its owner granted your account `lambda:GetLayerVersion` with `add-layer-version-permission`. An ungranted version, and one that does not exist, are refused alike, as AWS refuses them, in every `--iam-enforce` mode (fidelity switch `lambda.layers.cross-account-policy`):

  ```sh
  AWS_ACCESS_KEY_ID=111111111111 aws lambda publish-layer-version --layer-name shared --zip-file fileb://layer.zip \
    --query LayerVersionArn --output text
  aws lambda update-function-configuration --function-name layered \
    --layers arn:aws:lambda:us-east-1:111111111111:layer:shared:1
  ```

  ```text
  arn:aws:lambda:us-east-1:111111111111:layer:shared:1

  An error occurred (AccessDeniedException) when calling the UpdateFunctionConfiguration operation: User: arn:aws:iam::000000000000:root is not authorized to perform: lambda:GetLayerVersion on resource: arn:aws:lambda:us-east-1:111111111111:layer:shared:1 because no resource-based policy allows the lambda:GetLayerVersion action
  ```

  Once the owner grants your account, the version attaches:

  ```sh
  AWS_ACCESS_KEY_ID=111111111111 aws lambda add-layer-version-permission --layer-name shared --version-number 1 \
    --statement-id share --action lambda:GetLayerVersion --principal 000000000000
  aws lambda update-function-configuration --function-name layered \
    --layers arn:aws:lambda:us-east-1:111111111111:layer:shared:1 --query 'Layers[].Arn'
  ```

  ```text
  [
      "arn:aws:lambda:us-east-1:111111111111:layer:shared:1"
  ]
  ```

- Only layers published to understudy exist, because understudy never fetches a layer from AWS. An AWS-published layer such as Powertools is therefore refused as another account's version that does not exist, where AWS attaches a public one:

  ```sh
  aws lambda update-function-configuration --function-name layered \
    --layers arn:aws:lambda:us-east-1:017000801446:layer:AWSLambdaPowertoolsPythonV3-python313-x86_64:7
  ```

  ```text
  An error occurred (AccessDeniedException) when calling the UpdateFunctionConfiguration operation: User: arn:aws:iam::000000000000:root is not authorized to perform: lambda:GetLayerVersion on resource: arn:aws:lambda:us-east-1:017000801446:layer:AWSLambdaPowertoolsPythonV3-python313-x86_64:7 because no resource-based policy allows the lambda:GetLayerVersion action
  ```

  Publish the layer's content to understudy yourself, in your own account or in its owner's (`AWS_ACCESS_KEY_ID=017000801446` signs as that account, then `add-layer-version-permission` with `--principal '*'` shares it), and use the version ARN that returns.
- `--compatible-runtimes` and `--compatible-architectures` filter `list-layers` and `list-layer-versions`. They are not checked when a layer is attached, because AWS's answer to a mismatch is unrecorded (fidelity switch `lambda.layers.compatibility`).
- A deleted layer version stays on the functions that use it and keeps working, but no function can add it.
- The function's code and its layers together may be 250 MB (262,144,000 bytes) unzipped.
- `Content.Location` in `get-layer-version` is a link understudy serves the archive at, not a presigned S3 URL.

## Calls from inside a function

understudy sets `AWS_ENDPOINT_URL` in the function's environment to an address the container can reach, and mints execution-role credentials for the function's role. An SDK built with default configuration therefore calls understudy, as that role, with no code change. Those calls appear in [the journal](journal.md) under the invocation that made them, and in the role's [generated policy](policy.md).

The credentials are a session of the role that carries the role's unique id, as on AWS. For a role IAM holds, `sts:GetCallerIdentity` inside a function `hello` returns a `UserId` such as `AROAFUS2SGX4OYXZVBXMJ:hello`, the role's `RoleId` and the session name. SQS shows the same as a message's `SenderId`, S3 as a notification's `principalId`, and a policy can test it as `aws:userid`. Lambda reads the id when it starts an execution environment:

- A role created with CloudFormation, Terraform or `create-role` has an id. Without `--iam-enforce`, a function may name a role that was never created; it runs, its calls show `:hello`, with no id before the colon, and each environment started adds a failed `iam.ResolveRole` (`NoSuchEntityException`) to the journal, which `understudy journal --errors` lists. Create the role to have neither. That holds under `--iam-assume-role lenient` too, although a client's `assume-role` of such a role then returns an id understudy made up.
- A role deleted and created again has a new id. Environments started before keep the old one until they are replaced: after an update of the function, a function URL or an API created or deleted in its account and Region ([Calling a URL from a function](#calling-a-url-from-a-function)), 10 minutes idle, a timeout or a crash.

understudy links a call to its invocation by the credentials it minted, so a function whose configuration sets its own credentials, such as `AWS_ACCESS_KEY_ID=test`, makes calls that are served as usual but root traces of their own. Where understudy sees the function container's own address on the call, it journals an `unminted-credentials` advisory naming the function for each such call:

```sh
understudy journal --kind advisory
```

That is the Linux bridge network and understudy running in a container ([Networking](#networking)). On Docker Desktop and with a remote daemon the call arrives from another address, and nothing is journaled. Remove the static credentials from the function's environment to link its calls again.

## Invoking

- `RequestResponse` (the default), `Event` and `DryRun` work. Event invocations queue on the emulator clock and retry function errors after 60 s and 120 s of emulator time, as AWS does.
- `--log-type Tail` returns the last 4 KB of the invocation's log, including `START`, `END` and `REPORT` lines.
- Function errors carry `X-Amz-Function-Error: Unhandled` and AWS's error payloads for exits, timeouts and out-of-memory kills.
- Timeouts, the init limit and `REPORT` durations are wall time: a frozen [clock](clock.md) never stops or shortens a running function.

## Destinations and dead-letter queues

When an asynchronous invocation ends, Lambda sends its invocation record to the on-success or on-failure destination, and a failed event also goes to the function's dead-letter queue. understudy does the same:

```python
# orders.py
def handler(event, context):
    raise Exception("order " + event["order"] + " failed")
```

```sh
python3 -m zipfile -c orders.zip orders.py
aws sqs create-queue --queue-name failed-orders
aws sqs create-queue --queue-name orders-dlq
aws lambda create-function --function-name orders --runtime python3.13 --handler orders.handler \
  --role arn:aws:iam::000000000000:role/worker --zip-file fileb://orders.zip \
  --dead-letter-config TargetArn=arn:aws:sqs:us-east-1:000000000000:orders-dlq
aws lambda put-function-event-invoke-config --function-name orders --maximum-retry-attempts 0 \
  --destination-config '{"OnFailure":{"Destination":"arn:aws:sqs:us-east-1:000000000000:failed-orders"}}'
aws lambda invoke --function-name orders --invocation-type Event --cli-binary-format raw-in-base64-out \
  --payload '{"order":"42"}' out.json
understudy settle
aws sqs receive-message --queue-url http://localhost:4566/000000000000/failed-orders \
  --query 'Messages[0].Body' --output text | python3 -m json.tool
```

The on-failure queue's message is the record:

```text
{
    "version": "1.0",
    "timestamp": "2026-10-27T03:49:13.665Z",
    "requestContext": {
        "requestId": "39b8e24a-f937-476b-911a-5e57733aaf6c",
        "functionArn": "arn:aws:lambda:us-east-1:000000000000:function:orders:$LATEST",
        "condition": "RetriesExhausted",
        "approximateInvokeCount": 1
    },
    "requestPayload": {
        "order": "42"
    },
    "responseContext": {
        "statusCode": 200,
        "executedVersion": "$LATEST",
        "functionError": "Unhandled"
    },
    "responsePayload": {
        "errorMessage": "order 42 failed",
        "errorType": "Exception",
        "requestId": "39b8e24a-f937-476b-911a-5e57733aaf6c",
        "stackTrace": [
            "  File \"/var/task/orders.py\", line 2, in handler\n    raise Exception(\"order \" + event[\"order\"] + \" failed\")\n"
        ]
    }
}
```

The dead-letter queue gets the event as it was sent, with the attributes AWS adds:

```sh
aws sqs receive-message --queue-url http://localhost:4566/000000000000/orders-dlq \
  --message-attribute-names All --query 'Messages[0].{Body: Body, Attributes: MessageAttributes}'
```

```text
{
    "Body": "{\"order\":\"42\"}",
    "Attributes": {
        "ErrorCode": {
            "StringValue": "200",
            "DataType": "Number"
        },
        "ErrorMessage": {
            "StringValue": "order 42 failed",
            "DataType": "String"
        },
        "RequestID": {
            "StringValue": "39b8e24a-f937-476b-911a-5e57733aaf6c",
            "DataType": "String"
        }
    }
}
```

- A destination is one of:
  - an SQS queue or an SNS topic;
  - a function, invoked asynchronously;
  - an EventBridge bus, default or custom. The event's `source` is `lambda` and its `detail-type` is `Lambda Function Invocation Result - Success` or `- Failure`;
  - on failure only, an S3 bucket. The key is `aws/lambda/async/<function>/YYYY/MM/DD/YYYY-MM-DDTHH.MM.SS-<uuid>`.

  The dead-letter target is a standard SQS queue or an SNS topic. `create-function` and `update-function-configuration` check it before storing it, as AWS does: a queue or topic that does not exist, a FIFO queue, and an ARN of any other service are refused, and so, under `--iam-enforce enforce`, is a target the execution role may not send to (`sqs:SendMessage`) or publish to (`sns:Publish`). Under `advise` the denial is journaled and the target stored; under `off` it is not asked. `--dead-letter-config TargetArn=` clears the target:

  ```text
  An error occurred (InvalidParameterValueException) when calling the UpdateFunctionConfiguration operation: Error occurred while SendMessage. SQS Error Code: AWS.SimpleQueueService.NonExistentQueue. SQS Error Message: The specified queue does not exist.
  An error occurred (InvalidParameterValueException) when calling the UpdateFunctionConfiguration operation: Invalid dead letter queue ARN: FIFO SQS queue is not supported for dead letter configuration
  An error occurred (InvalidParameterValueException) when calling the UpdateFunctionConfiguration operation: Invalid dead letter queue ARN: The service specified by the TargetArn is not supported for dead letter configuration.
  An error occurred (InvalidParameterValueException) when calling the UpdateFunctionConfiguration operation: The provided execution role does not have permissions to call SendMessage on SQS
  ```

  AWS's answers for a missing topic and for a topic the role may not publish to are unrecorded; understudy's follow the queue's.
- Retries run on the emulator clock first. With the default two retries, the record waits for an attempt 60 s after the first failure and another 120 s after the second; on a frozen or slow clock, move it:

  ```sh
  understudy clock advance 1m --settle
  understudy clock advance 2m --settle
  ```

  The record then has `"approximateInvokeCount": 3`.
- The configuration of the qualifier invoked applies: `$LATEST`'s for an unqualified invoke, an alias's or version's own otherwise. An alias or version without one gets the defaults and no destination, as on AWS (fidelity switch `lambda.async.qualifier-config`). The dead-letter queue is set per function and serves every version.
- A destination function, queue or topic that does not exist is refused when you configure it, as on AWS. A missing bucket is refused in S3's words, and a missing event bus is accepted, as AWS accepts it (fidelity switch `lambda.destination.config-existence-check`):

  ```text
  An error occurred (InvalidParameterValueException) when calling the PutFunctionEventInvokeConfig operation: The destination ARN arn:aws:sqs:us-east-1:000000000000:no-such-queue is invalid.
  ```

- A record over SNS's 256 KB limit (262,144 bytes) reaches a topic with both payloads left out and a `deliveryError` after `responseContext` that gives their sizes as sent and returned, as AWS recorded for an on-success record (fidelity switch `lambda.destination.sns-oversize`). An on-failure record is handled the same way, which is inferred:

  ```text
  {"version":"1.0","timestamp":"...","requestContext":{...},"responseContext":{"statusCode":200,"executedVersion":"$LATEST"},"deliveryError":{"statusCode":413,"errorCode":"RequestEntityTooLargeException","errorMessage":"The total destination payload is too large. RequestPayload size: 300026 bytes, ResponsePayload size: 26 bytes"}}
  ```

- `UpdateFunctionEventInvokeConfig` with one side of `DestinationConfig` keeps the other side, as on AWS.
- A FIFO queue is refused as a destination when you configure it, as on AWS. A FIFO topic is accepted but never delivered to. That failure, and any other failed delivery, is journaled as `dropped` with the metric AWS counts it in, and is not retried:

  ```sh
  understudy journal --kind delivery --errors
  ```

- Records and dead letters are sent as the function's execution role. `understudy iam policy --principal <role ARN>` lists the `sqs:SendMessage`, `sns:Publish`, `lambda:InvokeFunction`, `events:PutEvents`, `s3:ListBucket` and `s3:PutObject` statements the deliveries need ([Policy generation](policy.md)). The role's permission to reach a destination, and the resource policy of a destination in another account, are evaluated only under `--iam-enforce advise`, which journals each denial, or `enforce`, which fails the delivery.
- Synchronous invokes and SQS event source mappings produce no record, as on AWS.

## Logs

Each function writes to the log group `/aws/lambda/<function>`, one stream per execution environment, named as on AWS:

```sh
aws logs describe-log-streams --log-group-name /aws/lambda/hello --query 'logStreams[].logStreamName'
aws logs filter-log-events --log-group-name /aws/lambda/hello --filter-pattern '"got"' --query 'events[].message'
```

As on AWS, the group appears with the first invoke and outlives the function. Delete it after the function and it stays deleted:

```sh
aws lambda delete-function --function-name hello
aws logs delete-log-group --log-group-name /aws/lambda/hello
```

`delete-function` removes the function's idle containers before it answers; one still running an invocation finishes first, and its log lines create the group again if they arrive after it was deleted. Run `understudy settle` before deleting the group when an asynchronous invocation may still run.

## Hot reload

Point a function at a directory on the host and every change to it takes effect on the next invoke:

```sh
understudy lambda hot-reload hello ./fn
```

The directory holds what the zip would: `handler.py`, or a built `bootstrap`. understudy watches it and cold-starts the next invoke after a change. The Lambda API keeps reporting the deployed code (`CodeSha256` is unchanged), so a Terraform `plan` stays empty while you iterate. To bind at startup, list the functions in the configuration file:

```json
{"lambda": {"hotReload": [{"function": "hello", "dir": "/abs/path/to/fn"}]}}
```

While a binding is active it wins over `UpdateFunctionCode`; the update is stored and the journal says the binding shadows it. When understudy runs in a container, the directory must be given as understudy's own container sees it.

`understudy lambda hot-reload` binds only a directory owned by the user understudy runs as, by its path with every symbolic link resolved. On a host with other local users, also list the directories bindings may come from, since on loopback any of them can call the admin API:

```json
{"lambda": {"hotReloadRoots": ["/work/src"]}}
```

A directory that does not resolve under one of them is refused, and nothing is bound:

```console
$ understudy lambda hot-reload hello /work/private
understudy lambda hot-reload: /work/private is not under a directory lambda.hotReloadRoots lists (/work/src); nothing was bound; build under one of those directories, add the directory to lambda.hotReloadRoots, or declare the binding under lambda.hotReload in the configuration file
```

Bindings in `lambda.hotReload` are not checked. See [Hot-reload roots](../configuration.md#hot-reload-roots).

### The `hot-reload` bucket

A configuration written for LocalStack works unchanged: code in the bucket `hot-reload`, with an absolute directory as its key, is that directory, run under a hot-reload binding instead of fetched from S3. AWS has no such bucket; this is understudy's extension.

```sh
aws lambda create-function --function-name hello --runtime provided.al2023 --handler bootstrap \
  --role arn:aws:iam::000000000000:role/worker --code S3Bucket=hot-reload,S3Key=$PWD/fn
```

In Terraform, `s3_bucket = "hot-reload"` and `s3_key = abspath("fn")` do the same. `UpdateFunctionCode` takes the bucket too. Edits cold-start the next invoke, as with any binding. The function reports a `CodeSha256` derived from the path rather than the contents, so it stays the same across edits and a second `plan` stays empty. `GetFunction` reports `RepositoryType` `S3` with no `Location`, since there is no package to download. The directory is saved with snapshots and bound again after a reset or load. A binding made with `understudy lambda hot-reload` or `lambda.hotReload` wins over it.

The directory passes the checks `understudy lambda hot-reload` applies, `lambda.hotReloadRoots` included, since the Lambda API may be reachable by more callers than the admin API. A refused directory stores nothing:

```console
$ aws lambda create-function --function-name bad --runtime provided.al2023 --handler bootstrap \
  --role arn:aws:iam::000000000000:role/worker --code S3Bucket=hot-reload,S3Key=fn
An error occurred (InvalidParameterValueException) when calling the CreateFunction operation: The hot-reload bucket's S3Key names a directory to run, but "fn" is not an absolute path; nothing was stored. To fix it, give the directory's absolute host path, such as $PWD/build.
```

When understudy runs in a container, the key is the path as understudy's own container sees it, as for other bindings.

## Event sources and triggers

- **SQS event source mappings**: batch size, batching window (on the emulator clock), filter criteria, `ReportBatchItemFailures` and redrive to the queue's dead-letter queue after `maxReceiveCount`, as AWS does them.
- **DynamoDB stream and Kinesis stream event source mappings**: `TRIM_HORIZON` or `LATEST`, batch size, batching window, `MaximumRetryAttempts`, `MaximumRecordAgeInSeconds`, `ReportBatchItemFailures` and an SQS or SNS on-failure destination; see [DynamoDB Streams and Kinesis](streams.md). Kinesis stream consumers and `AT_TIMESTAMP` answer 501.
- **SNS subscriptions** with `protocol lambda` invoke asynchronously with the `Records[0].Sns` event.
- **EventBridge rules**, schedules included, invoke their Lambda targets; schedules fire on the emulator clock.
- **S3 event notifications** invoke functions asynchronously.

```sh
aws lambda create-event-source-mapping --function-name hello \
  --event-source-arn arn:aws:sqs:us-east-1:000000000000:jobs --batch-size 10
```

AWS checks a function's resource policy before SNS, S3 or EventBridge may invoke it. understudy checks it too, but by default only journals an advisory when AWS would deny the delivery. Under `--iam-enforce enforce` it refuses the delivery as AWS does ([Enforce](policy.md#enforce)). `understudy iam policy` lists the statements the deliveries need.

## Function URLs

```sh
aws lambda create-function-url-config --function-name hello --auth-type NONE
aws lambda add-permission --function-name hello --statement-id url --action lambda:InvokeFunctionUrl \
  --principal '*' --function-url-auth-type NONE
aws lambda add-permission --function-name hello --statement-id url-invoke --action lambda:InvokeFunction \
  --principal '*' --invoked-via-function-url
```

As on AWS, a public URL needs both statements; without them it answers 403. Payloads use format 2.0.

With `--invoke-mode RESPONSE_STREAM`, the URL answers a streaming function, such as a Node.js `awslambda.streamifyResponse` handler or a Go `http.Handler` behind aws-lambda-go's `lambdaurl`, with its status, headers, cookies and body, but in one piece once the function ends: responses are buffered, not streamed, and limited to 6 MB, where AWS allows 200 MB. A Node.js handler that does not set a status with `awslambda.HttpResponseStream.from` answers 200 with the content type it set. On a `BUFFERED` URL, the default, a stream that is not JSON answers 502. [Function URLs](differences.md#function-urls) lists what else differs from AWS.

The URL has the form `http://<url-id>.lambda-url.us-east-1.localhost:4566/`. Where `*.localhost` does not resolve on your machine, use the path form `http://127.0.0.1:4566/_understudy/lambda-url/<url-id>/`. Inside a function, use the URL as it was returned: see [Calling a URL from a function](#calling-a-url-from-a-function).

The path form shares understudy's own origin, so its answers carry `Content-Security-Policy: sandbox`, replacing any policy the function sets: a page served there runs without scripts or forms. HTTP clients and `fetch` calls are unaffected. Open a browser app on the host form, which is an origin of its own, as on AWS.

### Calling a URL from a function

A function can call another function's URL, or an API Gateway endpoint, exactly as understudy returned it. Pass it in the environment, a payload or a parameter, as you would on AWS:

```python
# handler.py
import urllib.request

def handler(event, context):
    with urllib.request.urlopen(event["url"]) as response:
        return response.read().decode()
```

```sh
url=$(aws lambda get-function-url-config --function-name hello --query FunctionUrl --output text)
aws lambda invoke --function-name caller --cli-binary-format raw-in-base64-out \
  --payload "{\"url\": \"$url\"}" out.json
```

understudy gives each function container a hosts-file entry for every function URL and every API of its account and Region, pointing at the address the function reaches understudy on.

| Where understudy runs | Calling a minted URL from a function |
|---|---|
| Linux host, Docker bridge network | Works; covered by a test that runs containers |
| Docker Desktop (macOS) | Should work, inferred from the address functions already use; not run |
| In a container (the image) | Should work when the published port equals the internal one (`-p 4566:4566`), inferred in the same way; not run |

- **A cold start after a change.** Entries are fixed when a container starts, so after a function URL or an API is created or deleted, the next invocation of each function in that account and Region starts a fresh environment. Otherwise environments stay warm.
- **The port must match.** A URL carries the port its creator called understudy on. If functions reach understudy on another one, because the image's port is published under a different number or the URL was created through the `--tls` listener, the URL stays unreachable from a function.
- **curl ignores the entries.** It sends every name under `localhost` to the container's own loopback. In a function that shells out to curl, add `--connect-to "::<host>:<port>"` with the host and port of `$AWS_ENDPOINT_URL`. Python, Node.js and Go clients read the entries.
- **Not the path form.** On a Linux host the listener functions reach serves the AWS API only and answers 404 for `/_understudy/lambda-url/` and `/_understudy/execute-api/`.
- **Buckets have no entry.** `AWS_ENDPOINT_URL` is an IP address in a function, so SDKs address S3 path style; a `<bucket>.localhost` URL does not work there.

## Networking

understudy detects how containers reach it the first time a function runs, and `understudy doctor` reports what it found:

| Where understudy runs | How functions reach it |
|---|---|
| Linux host, Docker bridge network | A listener on the bridge gateway (such as `172.17.0.1`) serving the AWS API only; `localhost:<port>` URLs inside functions also reach the host |
| Docker Desktop (macOS) | `host.docker.internal`, forwarded to understudy on the host's loopback; functions are handed Desktop's documented address, `192.168.65.254`. Supported, not CI-tested: a manual run on Docker Desktop 4.98.0 (2026-11-06) ran functions from the host and from the image |
| In a container (the image) | understudy's own container network; functions join it |
| Rootless Docker, rootless Podman | Not supported; understudy says so when a function would start |
| Colima (macOS) | Not supported, and never run. understudy finds Colima's Docker context, but takes its daemon for a Linux bridge network whose gateway it cannot bind on the Mac host |

On a Linux host functions reach only the AWS API and the read-only health and clock endpoints. On Docker Desktop and in a container they call the main listener, so function code can reach the whole admin API; [SECURITY.md](../../SECURITY.md) says when an admin token closes that.

`lambda.network` in the configuration file overrides detection: `bridge` with a `bridgeGateway` address, or `disabled` for the control plane only. Each execution environment gets its own Runtime API listener on the same address. Containers are labeled, removed when understudy stops, and swept on the next start or by `understudy cleanup` if understudy crashed.

## Limitations

- An asynchronous invocation's record or dead letter that cannot be delivered is journaled and not retried ([Destinations and dead-letter queues](#destinations-and-dead-letter-queues)).
- `EphemeralStorage` is validated but not enforced. Reserved concurrency is enforced; the provisioned concurrency operations answer 501.
- AWS-published layers, such as Powertools, exist only once you publish their content to understudy ([Layers](#layers)).
- An alias's weighted routing is stored but not applied: an invoke always runs the primary version.
- `VpcConfig` is stored and returned and changes no networking. Any subnet and security group ids are accepted; `VpcId` is returned when EC2 holds every subnet and they share a VPC ([Functions in a VPC](terraform.md#functions-in-a-vpc)).
- A fault rule scoped to a resource matches Lambda's `Invoke` only; scope rules on other Lambda operations by operation, account or region.
