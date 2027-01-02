# SDKs and the AWS CLI

Every current AWS SDK and the AWS CLI v2 read `AWS_ENDPOINT_URL`, so `eval "$(understudy env)"` is the whole setup for code that builds its clients from the default configuration. The snippets below were run that way; none of them names understudy.

The one setting no variable carries is S3 path-style addressing in the Go and JS SDKs:

- At the `http://127.0.0.1:4566` endpoint `understudy env` prints, both SDKs already address S3 path style, since a bucket name cannot go in front of an IP address. The setting in the snippets below changes nothing there.
- At a host-name endpoint such as `http://localhost:4566`, the SDKs address S3 virtual-hosted (`http://my-bucket.localhost:4566/`). That works only where `*.localhost` names resolve, which `understudy doctor` checks; everywhere else, set path style.
- At any other host name, such as the Compose service name in `http://understudy:4566`, set path style, or [make the name a base domain](#s3-at-a-host-name).

## S3 at a host name

A client in another container reaches understudy by a name such as `understudy`, and an SDK left on virtual-hosted addressing then sends S3 requests to `my-bucket.understudy`. understudy reads a Host as a bucket only in front of a base domain: `localhost`, `s3.localhost` and the names `s3.baseDomains` adds in the [configuration file](../configuration.md):

```json
{"s3": {"baseDomains": ["understudy"]}}
```

With it, `my-bucket.understudy` is the bucket `my-bucket`, and `<api-id>.execute-api.understudy` an API Gateway API. Three things to know:

- A name that does not resolve to loopback by itself needs a listener beyond loopback, which is the default inside a container. `serve` refuses to start otherwise. It never looks the name up.
- Each `my-bucket.understudy` must resolve in the client's network. understudy runs no DNS server; path style needs no such name.
- A web page is still refused at such a name. Browsers use `localhost`, a name under it, or an IP address.

Without it, understudy reads the request as path style, so the bucket is taken from the path, and the call fails, typically with `NoSuchBucket` or an unknown operation. Once a client has also used `understudy` itself as the host, understudy logs a warning and journals a `host-not-base-domain` advisory, once for each such host, naming both fixes:

```sh
understudy journal --kind advisory
```

## Go (aws-sdk-go-v2)

```go
cfg, err := config.LoadDefaultConfig(ctx) // reads AWS_ENDPOINT_URL, credentials and region
if err != nil {
	log.Fatal(err)
}

s3c := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
_, err = s3c.PutObject(ctx, &s3.PutObjectInput{
	Bucket: aws.String("go-demo"), Key: aws.String("hello.txt"), Body: strings.NewReader("hello"),
})

sqsc := sqs.NewFromConfig(cfg)
q, err := sqsc.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("go-demo")})
```

### Go tests with `understudytest`

The `understudytest` package starts an in-process understudy per test on a free loopback port, with its own state, and stops it when the test ends. Tests can run in parallel. This test sends a message with a 15-minute delay and receives it without waiting:

```go
func TestDelayedMessage(t *testing.T) {
	ctx := t.Context()
	emu := understudytest.Start(t, understudytest.Options{
		Clock:  understudytest.Frozen{At: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		Docker: understudytest.DockerDisabled{},
	})
	for k, v := range emu.Env() {
		t.Setenv(k, v)
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	client := sqs.NewFromConfig(cfg)

	q, err := client.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("jobs")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SendMessage(ctx, &sqs.SendMessageInput{
		QueueUrl: q.QueueUrl, MessageBody: aws.String("later"), DelaySeconds: 900,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := emu.Admin().ChangeClock(ctx, admin.Advance{By: 15 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	out, err := client.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: q.QueueUrl})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 1 {
		t.Fatalf("got %d messages, want 1", len(out.Messages))
	}
}
```

`emu.Admin()` is an `admin.Client` with the whole admin API: clock, faults, journal, snapshots, resources, IAM usage. `emu.Settle(ctx)` waits until deliveries and invocations are done. Both packages are public and experimental until the first release. To run understudy as a container from a testcontainers-go, Python or Node suite instead, see [Testcontainers](testcontainers-modules.md).

## Python (boto3)

boto3 needs nothing beyond the environment, and uses path-style S3 with a custom endpoint by default:

```python
import io

import boto3

s3 = boto3.client("s3")
sqs = boto3.client("sqs")

s3.create_bucket(Bucket="py-demo")
s3.upload_fileobj(io.BytesIO(b"x" * (20 * 1024 * 1024)), "py-demo", "big.bin")  # a multipart upload

url = sqs.create_queue(QueueName="py-demo")["QueueUrl"]
sqs.send_message(QueueUrl=url, MessageBody="hello")
print(sqs.receive_message(QueueUrl=url)["Messages"][0]["Body"])
```

Tests in any language can drive the clock and the other admin features over HTTP:

```sh
curl -s -X POST http://127.0.0.1:4566/_understudy/v1/clock -H 'Content-Type: application/json' -d '{"op":"advance","by":"90s"}'
curl -s 'http://127.0.0.1:4566/_understudy/v1/settle?timeout=5s'
curl -s -X POST http://127.0.0.1:4566/_understudy/v1/reset -H 'Content-Type: application/json' -d '{}'
```

[examples/python-worker](../../examples/python-worker/) has a pytest suite built this way.

## JavaScript (AWS SDK v3)

```js
import { S3Client, CreateBucketCommand, PutObjectCommand } from "@aws-sdk/client-s3";
import { SQSClient, CreateQueueCommand, SendMessageCommand, ReceiveMessageCommand } from "@aws-sdk/client-sqs";

const s3 = new S3Client({ forcePathStyle: true });
await s3.send(new CreateBucketCommand({ Bucket: "js-demo" }));
await s3.send(new PutObjectCommand({ Bucket: "js-demo", Key: "hello.txt", Body: "hello" }));

const sqs = new SQSClient({});
const { QueueUrl } = await sqs.send(new CreateQueueCommand({ QueueName: "js-demo" }));
await sqs.send(new SendMessageCommand({ QueueUrl, MessageBody: "hello" }));
const { Messages } = await sqs.send(new ReceiveMessageCommand({ QueueUrl }));
console.log(Messages[0].Body);
```

This runs unchanged under Node and Bun.

## AWS CLI

```sh
eval "$(understudy env --sdk cli)"
aws s3 mb s3://demo-bucket
aws s3 cp hello.txt s3://demo-bucket/hello.txt
aws sns create-topic --name orders
aws sqs create-queue --queue-name orders-worker
```

The CLI's shorthand syntax cannot hold JSON values, so pass attributes such as a filter policy as JSON:

```sh
aws sns subscribe --topic-arn arn:aws:sns:us-east-1:000000000000:orders --protocol sqs \
  --notification-endpoint arn:aws:sqs:us-east-1:000000000000:orders-worker \
  --attributes '{"RawMessageDelivery":"true","FilterPolicy":"{\"kind\":[\"order\"]}"}'
```

## IAM and STS clients built with `aws-global`

AWS's Java samples build their IAM clients with the pseudo-region `aws-global`:

```java
IamClient iam = IamClient.builder().region(Region.AWS_GLOBAL).build();
```

On AWS such a client signs its requests for `us-east-1`. With `AWS_ENDPOINT_URL` set it signs for `aws-global` itself, which is no region. understudy accepts that from IAM and STS clients, of any SDK and the CLI, and serves the request in `us-east-1`:

```sh
aws iam create-user --user-name ada --region aws-global --query User.Arn --output text
# arn:aws:iam::000000000000:user/ada
aws sts get-caller-identity --region aws-global --query Arn --output text
# arn:aws:iam::000000000000:root
understudy journal --service iam
# 45     2026-12-30T00:29:32.322326840Z  api-call       000000000000/us-east-1 iam.CreateUser ok
```

IAM is global, so a client of any other region sees the same user. Under `--sigv4 verify` the signature is checked against the scope the client sent. A request that signs the name for any other service is not accepted: `aws sqs list-queues --region aws-global` is refused like any unknown region, with a message naming the `regions` array of [the configuration file](../configuration.md#accounts-and-regions). S3 clients are not affected, since they sign `us-east-1` for `aws-global` at any endpoint. `understudy env --region aws-global` prints the variables with a note that says which requests are served.

understudy accepts the scope for IAM and STS on its own judgement: what AWS answers a request that really carries it is not recorded, since no SDK sends one there ([differences](differences.md#signatures)).

## TLS

Some SDK behavior only happens over HTTPS: the Go SDK, boto3 and the AWS CLI send streaming S3 uploads with `aws-chunked` checksum trailers there, and with a signed payload hash and checksum headers over plain HTTP. To test the HTTPS path, start a second listener, whose certificate a local CA issues, and point the clients at it:

```sh
understudy serve --tls
eval "$(understudy env --tls)"
```

The TLS listener is on port 4567 unless `--tls-listen` moves it. `env --tls` asks the server's health for the listener's URL, so it finds one on any port; with `--tls-listen 127.0.0.1:4599` it prints `export AWS_ENDPOINT_URL='https://127.0.0.1:4599'`. Its default comes from health, and `--tls-endpoint URL` overrides it; for a server whose health names no TLS listener, or cannot be read, it tries the endpoint's host at port 4567. `env --tls` writes the CA certificate to the user cache directory (or `--ca-file`) and sets `AWS_CA_BUNDLE`, and `NODE_EXTRA_CA_CERTS` for Node. Without `--persist` the CA and its certificates are new at every start, so run `env --tls` again after a restart. With `--persist` they are kept in the data directory (`tls.crt`, and `tls.key` readable by its owner only) and the CA bundle keeps working across restarts. A start replaces kept certificates that are unreadable, expire within a day, or differ from the ones this build issues, as after an upgrade from 0.3.0 or earlier, and logs why at warn level:

```
level=WARN msg="replaced the stored TLS certificate with a new one; a CA bundle written before this start is stale, so run understudy env --tls again" reason="tls.crt and tls.key are not a certificate and its key: tls: failed to find any PEM data in certificate input" dir=...
```

The AWS SDK for Rust reads neither variable. Its default HTTPS client trusts the certificates `SSL_CERT_FILE` names, in place of the system's, so set it for the program alone:

```sh
SSL_CERT_FILE="$AWS_CA_BUNDLE" cargo run
```

The listener has two certificates from that CA: one covers `localhost`, `127.0.0.1` and `::1`, the other, for S3 addressed virtual-hosted, `<bucket>.localhost`. Go, Java, Ruby, boto3 and the AWS CLI accept that last form. The TLS clients of the JavaScript, Rust, .NET and PHP SDKs accept no wildcard directly under `localhost`, so at `https://localhost:4567` they need path style; at the `https://127.0.0.1:4567` that `env --tls` prints, every SDK uses it by itself.

The CA certificate can vouch for no DNS name outside `localhost`. It is not limited in the IP addresses it can vouch for, since bun refuses a CA that is. understudy discards the CA's key once it has signed, so nobody can use that. `env --tls` refuses a listener whose CA has other constraints, and connects to nothing but this machine's loopback. It cannot tell understudy from another program on this machine that listens there with a CA of the same shape and keeps its key, so point it only at an understudy you started, and set the variables only for the programs that use understudy.

## S3 copy sources

S3 form-decodes the `CopySource` of `CopyObject`: `+` is a space and `%2B` is a `+`. understudy reads that of `UploadPartCopy` the same way, which is inferred ([differences](differences.md#s3)). The AWS CLI and boto3 escape the key for you:

```sh
aws s3api create-bucket --bucket docs
echo hello | aws s3 cp - 's3://docs/annual report+notes.txt'
aws s3api copy-object --bucket docs --key copy.txt --copy-source 'docs/annual report+notes.txt'
```

The Go, JavaScript and Rust SDKs send the string you give them, so escape it yourself:

```go
CopySource: aws.String(url.QueryEscape("docs/annual report+notes.txt")) // docs%2Fannual+report%2Bnotes.txt
```

```js
CopySource: `docs/${key.split("/").map(encodeURIComponent).join("/")}` // docs/annual%20report%2Bnotes.txt
```

Without the escaping, a key holding a `+` is not found: `CopyObject` fails with `NoSuchKey`, here as on AWS.

## S3 SSE-C and Object Lock

AWS refuses SSE-C (customer-provided keys) over plain HTTP, and, since April 2026, on every new bucket until its encryption configuration unblocks it. understudy does both, so SSE-C needs the TLS listener and an unblocked bucket:

```sh
understudy serve --tls
eval "$(understudy env --tls --sdk cli)"
aws s3api create-bucket --bucket ssec-demo
aws s3api put-bucket-encryption --bucket ssec-demo --server-side-encryption-configuration \
  '{"Rules":[{"BlockedEncryptionTypes":{"EncryptionType":["NONE"]}}]}'
aws s3api put-object --bucket ssec-demo --key secret.txt --body secret.txt \
  --sse-customer-algorithm AES256 --sse-customer-key 0123456789abcdef0123456789abcdef
aws s3api get-object --bucket ssec-demo --key secret.txt \
  --sse-customer-algorithm AES256 --sse-customer-key 0123456789abcdef0123456789abcdef out.txt
```

`get-object` writes the object to `out.txt` and echoes the algorithm and the key's MD5 (trimmed):

```text
    "SSECustomerAlgorithm": "AES256",
    "SSECustomerKeyMD5": "hRasmdxgYDKV3nvbahU1MA=="
```

The refusals are AWS's:

| Request | Error |
|---|---|
| `put-object` with SSE-C into a bucket that still blocks it | `AccessDenied` "Access Denied" |
| `put-object` or `get-object` with SSE-C headers over plain HTTP, blocked or not | `InvalidArgument` "Requests specifying Server Side Encryption with Customer provided keys must be made over a secure connection." |
| `get-object` without the key | `InvalidRequest` "The object was stored using a form of Server Side Encryption. The correct parameters must be provided to retrieve the object." |
| `get-object` with another key | `AccessDenied` |

understudy never stores the key. It keeps a salted HMAC of the key to check reads, and stores the object's bytes as sent, unencrypted.

Object Lock retention runs on the [emulator clock](clock.md), so a test moves the clock past the retain-until date instead of waiting for it:

```sh
understudy serve --clock frozen@2026-01-01T00:00:00Z
eval "$(understudy env --sdk cli)"
aws s3api create-bucket --bucket lock-demo --object-lock-enabled-for-bucket
VERSION=$(aws s3api put-object --bucket lock-demo --key report.csv --body report.csv \
  --object-lock-mode COMPLIANCE --object-lock-retain-until-date 2026-01-02T00:00:00Z \
  --query VersionId --output text)
aws s3api delete-object --bucket lock-demo --key report.csv --version-id "$VERSION"  # AccessDenied
understudy clock advance 24h
aws s3api delete-object --bucket lock-demo --key report.csv --version-id "$VERSION"  # deleted
```

The first delete and the clock advance print:

```text
An error occurred (AccessDenied) when calling the DeleteObject operation: Access Denied because object protected by object lock.
2026-01-02T00:00:00Z frozen
```

- **Refused deletes:** until the clock reaches the date, the versioned delete fails with 403 `AccessDenied`, as above. A delete without `--version-id` succeeds, because it only adds a delete marker.
- **Bypass:** `--bypass-governance-retention` lifts GOVERNANCE retention but never COMPLIANCE retention. understudy makes no separate bypass decision: the header alone bypasses once the call is admitted, and under `--iam-enforce enforce` a principal denied `s3:BypassGovernanceRetention` is refused the whole call ([differences](differences.md#s3)).
- **Legal holds:** `put-object-legal-hold --legal-hold Status=ON` blocks deletes, bypass or not, until the hold is set to `OFF`.
- **Default retention:** a bucket default from `put-object-lock-configuration` dates each new version from its creation. A `put-object` into such a bucket needs `Content-MD5` or a checksum, which the AWS CLI and current SDKs send by default.
- **Reset:** `understudy reset` drops locked versions along with everything else, so COMPLIANCE retention never outlives a test run.

## S3 events on EventBridge

A bucket whose notification configuration has an `EventBridgeConfiguration` puts its object events on the default EventBridge bus of the bucket owner's account, in the bucket's Region. A rule on `source` `aws.s3` receives them:

```sh
aws sqs create-queue --queue-name object-events
aws events put-rule --name object-events --event-pattern '{"source":["aws.s3"],"detail":{"bucket":{"name":["uploads"]}}}'
aws events put-targets --rule object-events --targets Id=q,Arn=arn:aws:sqs:us-east-1:000000000000:object-events
aws s3api create-bucket --bucket uploads
aws s3api put-bucket-notification-configuration --bucket uploads --notification-configuration '{"EventBridgeConfiguration":{}}'
aws s3 cp hello.txt s3://uploads/in/hello.txt
aws s3 rm s3://uploads/in/hello.txt
aws sqs receive-message --queue-url "$AWS_ENDPOINT_URL/000000000000/object-events" --max-number-of-messages 10 \
  --wait-time-seconds 5 --query 'Messages[].Body' --output json | jq -r '.[]' | jq .
```

The queue holds one event per change. The first, with the second's `detail` after it:

```text
{
  "version": "0",
  "id": "eb90a683-818f-4013-bfcc-5d56e12dcdb6",
  "detail-type": "Object Created",
  "source": "aws.s3",
  "account": "000000000000",
  "time": "2026-12-24T20:29:54Z",
  "region": "us-east-1",
  "resources": [
    "arn:aws:s3:::uploads"
  ],
  "detail": {
    "version": "0",
    "event-version": "1.3",
    "bucket": {
      "name": "uploads"
    },
    "object": {
      "key": "in/hello.txt",
      "size": 6,
      "etag": "b1946ac92492d2347c6235b4d2611184",
      "sequencer": "0018F44A9E4097C3AE"
    },
    "request-id": "7VGVDQDGYZDWSMFK",
    "requester": "000000000000",
    "source-ip-address": "127.0.0.1",
    "reason": "PutObject"
  }
}
```

```text
  "detail-type": "Object Deleted",
  "detail": {
    "version": "0",
    "event-version": "1.3",
    "bucket": {
      "name": "uploads"
    },
    "object": {
      "key": "in/hello.txt",
      "sequencer": "0018F44A9EDFBA748F"
    },
    "request-id": "DE2E389KJP1KDTXZ",
    "requester": "000000000000",
    "source-ip-address": "127.0.0.1",
    "reason": "DeleteObject",
    "deletion-type": "Permanently Deleted"
  }
```

- **Which changes:** `Object Created` (`reason` `PutObject`, `CopyObject` or `CompleteMultipartUpload`), `Object Deleted` (`deletion-type` `Permanently Deleted` or `Delete Marker Created`), `Object Tags Added`, `Object Tags Deleted` and `Object Retention Updated`. A refused request sends nothing. No event type is selected and no key filter applies: every change of the bucket is sent, beside whatever its queue, topic and function configurations deliver. AWS's fourth `reason`, `POST Object`, never appears: understudy does not serve browser form uploads.
- **Not sent:** `Object Multipart Upload Part Created` for `UploadPart` and `UploadPartCopy`, and `Object Multipart Upload Aborted` for `AbortMultipartUpload`, which AWS sends; [differences](differences.md#s3) says why. The other detail-types on AWS's list report operations understudy does not implement.
- **Timing:** the event is on the bus before the request answers, and its `time` is the instant the change committed, the object's `LastModified`, however long the upload took to arrive. AWS starts sending about five minutes after EventBridge is enabled; understudy sends from the next change.
- **Evidence:** no recording of these events exists. The envelope and the details above follow AWS's documentation; what it does not show is inferred, and `understudy coverage --switches` lists each choice under `s3.eventbridge.`.

## Accounts in tests

A 12-digit access key id selects that account, so separate test suites can share one server without seeing each other's resources:

```sh
eval "$(understudy env --account 111111111111)"
```
