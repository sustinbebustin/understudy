# Differences from AWS

Recordings of real AWS (`testdata/parity/<service>/<item>/`, each item's `notes.md` lists every field compared) show where understudy answers differently. This page lists those differences by service, with what you will observe and a workaround where one exists. A capture path after an item is relative to `testdata/parity/`. Behavior no recording covers yet is labelled per item on the [coverage page](../coverage.md), and operations understudy does not implement answer 501.

Most differences are in error texts, codes and response details, not in the happy path. A test that asserts an exact AWS error message is the kind most likely to see one.

## SQS

- `Attributes` order: AWS writes a message's `Attributes` as `SenderId`, `ApproximateFirstReceiveTimestamp`, `ApproximateReceiveCount`, `SentTimestamp`, then the FIFO ones; understudy sorts them by name. A client that decodes the JSON is unaffected; one that compares bytes is not (`sqs/R01/02-recv1.json`, `sqs/R01/07-fifo-recv1.json`).
- Receipt handles are 412 characters on AWS's standard queues and 304 on its FIFO queues (`sqs/R01/08-handles.txt`, `sqs/R02/fifo-04-dlq-poll-0s.json`); understudy mints handles of both lengths, though their bytes are its own.
- understudy cancels a message move task at once, so a task never reads `CANCELLING` before `CANCELLED` (`sqs/R02/07-list-after-cancel.json`).
- Query-protocol responses: `Accept: application/json` gets a JSON rendering on AWS; understudy always answers XML (`sqs/R11/05-sqs-query-accept-json.json`, `sqs/R11/05-sqs-query-accept-json-error.json`). Current SDKs use the JSON protocol and are unaffected.
- A Query request without `Version` is SQS's when it is signed for `sqs` or posted to a queue URL, as on AWS (`sqs/R11/x-query-sendmessage-no-version.json`). One that is neither, such as an unsigned request to the endpoint's root, names no service behind the shared endpoint and is declined; AWS knows the service from its host. Send `Version=2012-11-05`.
- On an SSE-KMS queue AWS reuses a data key for `KmsDataKeyReusePeriodSeconds`, so a revoked `kms:GenerateDataKey` grant or a disabled key refuses sends only once the period ends; understudy asks KMS on every send, so the next send is refused. Messages are stored unencrypted.
- Under `--iam-enforce enforce` and `advise`, the KMS call for a delivery into an SSE-KMS queue carries the delivery's `aws:SourceAccount` and `aws:SourceArn`. AWS documents `aws:SourceAccount` for SNS, and the AWS CDK writes key policies on the topic's ARN; the values for S3 (the bucket) and EventBridge (the rule) are inferred, unrecorded, and the key policies AWS publishes for those two have no condition. If AWS sends them other values or none, a key policy conditioned on them passes here and refuses the delivery on AWS; one without a condition works on both.
- A send to an SSE-KMS queue needs `kms:GenerateDataKey` and `kms:Decrypt` on AWS, which decrypts the new data key to verify it. understudy asks KMS for `kms:GenerateDataKey` only, so under `--iam-enforce enforce` a sender or delivering service without `kms:Decrypt` is served here and refused on AWS, and `understudy iam policy` lists `kms:GenerateDataKey` alone. Grant both.

## SNS

- `DeliveryPolicy` malformed JSON gets Jackson's message with its location on AWS; understudy answers "Invalid parameter: DeliveryPolicy: failed to parse JSON." (`sns/R16/x-delivery-policy-malformed.json`, `sns/SNSH/E-malformed.json`).
- Lambda deliveries: AWS orders `MessageAttributes` as a Java HashMap does; understudy sorts them by name (`logs/R16/01-lambda-events.json`).
- The 10,000 filter policies per account quota is not enforced.
- Under `--iam-enforce enforce`, `CreateTopic` and `SetTopicAttributes` with a delivery status role, and `Subscribe` and `SetSubscriptionAttributes` with a `SubscriptionRoleArn`, refuse a caller without `iam:PassRole` on the role. AWS documents the requirement; its answer is not recorded. understudy answers `AuthorizationError` with IAM's message for `iam:PassRole`, before the topic or subscription is looked up (the `sns.passrole.denied` switch).
- HTTP and HTTPS endpoints (`sns/SNSH`, recorded 2026-11-03):
  - AWS's `arithmetic`, `geometric` and `exponential` backoff curves are not linear; understudy steps every curve linearly.
  - AWS waited at least 20 seconds for an answer; understudy gives up after 15.
  - `throttlePolicy.maxReceivesPerSecond` is stored, not applied; AWS's pacing above a burst of 10 is unrecorded (a 10-message burst at rate 1 was not paced, `sns/SNSH` SNSH-20).
  - AWS sent no `Authorization` header, not even after a 401 challenge (possibly the receiver's doing); understudy sends the URL's credentials on every request.
  - AWS refuses a loopback or private endpoint at `Subscribe` ("Not authorized to subscribe internal endpoints"); understudy delivers to the endpoints its allow-list names, which are usually local.
- Filter policy matching and texts: see [Event patterns and filter policies](#event-patterns-and-filter-policies).

## Event patterns and filter policies

SNS filter policies, EventBridge event patterns and Lambda event source mapping filters share one matching engine. Where AWS's answer is unrecorded, understudy chose one and labelled it a fidelity switch (`understudy coverage --switches` lists them). Most items below are where a recording contradicts that choice.

- A Lambda event source mapping filter with a cidr `/32` or `/128` gives HTTP 500 on AWS; understudy refuses it as an invalid filter pattern (`lambda/R03/H9-01-create.json`, `lambda/R03/H9-02-create.json`).
- SNS filter policy quota text on AWS: "Could not complete request: filter policy quota exceeded"; understudy words it differently (`sns/R09/limit-201.json`).
- An SNS filter policy that is not valid JSON ("failed to parse JSON. ...") gets a location line naming SNS's own parser on AWS; understudy leaves it out, as no recording shows the line whole.
- `$or` members that share values: AWS follows Event Ruler's order-dependent result (`{"$or":[{"x":["q"]},{"x":["q","y"]}]}` misses `{"x":"y"}`); understudy matches (`events/R14/H14-*.json`).
- An event or message body with content after the JSON value (`{"a":"x"} {}`) is refused by understudy; Event Ruler reads the first value and ignores the rest, and AWS's answer is not recorded.
- A number matched against a `cidr` rule follows Event Ruler (`{"ip":5}` matches `0.0.0.0/0`); only the IPv6 half of that behavior is recorded against AWS.

## S3

- Every XML body starts with an XML declaration; AWS leaves it off `CompleteMultipartUpload` errors and several others, writes a literal `"` in Complete's `ETag`, and puts `\n\n` after its declaration (`s3/R08/06-complete-without-part-checksums.json`, `s3/R12/03-complete.json`).
- `GetBucketEncryption` writes the rule's elements in the model's order (`ApplyServerSideEncryptionByDefault`, `BucketKeyEnabled`, `BlockedEncryptionTypes`); AWS writes `BucketKeyEnabled` first (`s3/R06/01-get-get-bucket-encryption.json`). Both parse the same.
- `GetBucketPolicyStatus` is not implemented (`s3/R06/01-get-get-bucket-policy-status.json`).
- Browser form uploads ([POST Object](https://docs.aws.amazon.com/AmazonS3/latest/developerguide/RESTObjectPOST.html)) are not implemented: the `multipart/form-data` POST that boto3's `generate_presigned_post` and the JS SDK's `createPresignedPost` prepare answers 501 `NotImplemented` naming POST Object, and nothing is stored. The answer comes before the file is read, so a client still sending a file of several megabytes may report a closed connection instead; the server log and `understudy journal --errors` name `s3.PostObject` either way. The operation is not in AWS's Smithy model, so the [coverage page](../coverage.md) does not list it. Upload with `PutObject` or a presigned PUT URL instead.
- Object Lock event holds (variable retention) are not implemented: an `x-amz-object-lock-event-hold*` header on `PutObject`, `CopyObject` or `CreateMultipartUpload`, or `DefaultEventHold` in `PutObjectLockConfiguration`, answers 501 `NotImplemented` naming it, on every bucket, and nothing is written.
- `x-amz-bypass-governance-retention: true` alone lifts GOVERNANCE retention on `DeleteObject`, `DeleteObjects` and `PutObjectRetention` once the call is admitted. Under `--iam-enforce enforce`, `s3:BypassGovernanceRetention` is authorized with the call's other actions, so a principal denied it is refused the whole call; under `advise` and `off` nothing refuses it. Whether AWS refuses the call or only withholds the bypass is unrecorded. COMPLIANCE retention and legal holds are never lifted, as on AWS.
- A lifecycle rule that moves objects from `ONEZONE_IA` to `GLACIER_IR` is accepted. AWS documents that transition as unsupported (it is missing from "Supported transitions" in [the lifecycle transition guide](https://docs.aws.amazon.com/AmazonS3/latest/userguide/lifecycle-transition-general-considerations.html)), but its refusal is unrecorded, so understudy does not refuse it.
- A lifecycle rule sent without an `ID` is stored under a generated one, as AWS documents: its API reference marks the `ID` optional, and its SDK documentation says S3 generates the missing one. No recording shows AWS accepting such a rule, nor the ID it generates: understudy's is the base64 of a UUID, 48 characters, the form S3 gives a notification configuration sent without an `Id`, and a second put of the same rules generates new IDs. A rule with an empty `<ID></ID>` is refused with `MalformedXML`, and AWS's answer to it is unrecorded. Terraform's deprecated `lifecycle_rule` block of `aws_s3_bucket` sends that empty element when it sets no `id`, so the apply fails here with `MalformedXML`; set an `id`, or use `aws_s3_bucket_lifecycle_configuration`, which requires one.
- Under `--iam-enforce enforce`, `PutBucketReplication` refuses a caller without `iam:PassRole` on the `Role`. AWS documents the requirement; its answer is not recorded. understudy answers `AccessDenied` with IAM's message for `iam:PassRole`, the resource unquoted, after `NoSuchBucket` for a missing bucket (the `s3.passrole.denied` switch).
- A replication rule sent without an `ID` is stored and returned without one. On AWS `GetBucketReplication` returned such a rule with an `ID` S3 generated (LocalStack's AWS-validated `test_replication_config`, which masks the value).
- Event notifications on AWS: `ownerIdentity.principalId` is a 14-character id, and a destination without a queue policy is refused (understudy refuses it only under `--iam-enforce enforce`) (`sqs/R17/02-events-*.json`, `s3/R17/01-config-without-queue-policy.json`).
- Events on EventBridge ([guide](sdks.md#s3-events-on-eventbridge)) are not recorded against AWS; they follow [AWS's event message structure page](https://docs.aws.amazon.com/AmazonS3/latest/userguide/ev-events.html) as fetched on 2026-12-24.
  - A bucket with EventBridge enabled sends `Object Created`, `Object Deleted`, `Object Tags Added`, `Object Tags Deleted` and `Object Retention Updated`. It sends no `Object Multipart Upload Part Created` for `UploadPart` or `UploadPartCopy` and no `Object Multipart Upload Aborted` for `AbortMultipartUpload`, which AWS sends: AWS's one example of each gives the `object` of an unfinished upload a `version-id`, and the part's a `sequencer`, and nothing says what those hold or what a bucket without versioning sends, so they wait for a recording instead of a guess. An `Object Created` never has the `reason` `POST Object`, since understudy does not serve browser form uploads. AWS's other detail-types (`Object ACL Updated`, the restore, storage class, access tier and annotation types, and `Object Deleted` for a lifecycle expiration) report work understudy does not do.
  - Events start with the first change after the configuration is stored; on AWS "it takes around five minutes for the changes to take effect".
  - Inferred, each a fidelity switch under `s3.eventbridge.`: the tagging events carry `key`, `etag` and `version-id` without `size`, `sequencer` or `reason`; `object.key` is the key as stored, not URL-encoded as in a notification record; the `sequencer` is the notification record's, 18 upper-case hex digits; a `CopyObject` event's `has-object-annotation` is `false` and follows `sequencer`; a `retain-until-date` keeps its milliseconds when it has any; an anonymous request's event has no `requester`; on a bucket whose versioning is suspended, the events of the null version and of its null delete marker have no `version-id`, as on a bucket never versioned.
  - The envelope's `time` is the instant the change committed, which is the object's `LastModified` and a notification record's `eventTime` cut to the second.
  - `source-ip-address` is always `127.0.0.1`, as in a notification record. A bucket never carries `aws-generated-tags`.
  - An event is sent once, after the change commits. If EventBridge cannot take it, it is logged as lost and not sent again; the object change stands.

### S3 auth

S3 answers credentials it cannot read with its own error codes in both `--sigv4` modes: `AuthorizationHeaderMalformed`, `AuthorizationQueryParametersError`, `AccessDenied`, `InvalidRequest` for a SigV4 header request without `x-amz-content-sha256`, and `InvalidArgument` for a conflict between two auth mechanisms or an unknown scheme. These codes follow AWS's documented errors and S3-compatible servers; the texts below are not recorded against AWS and may differ:

- "Only one auth mechanism allowed; only the X-Amz-Algorithm query parameter, Signature query string parameter or the Authorization header should be specified" and "Unsupported Authorization Type".
- "Missing required header for this request: x-amz-content-sha256".
- `InvalidToken` "The provided token is malformed or otherwise invalid." and `ExpiredToken` "The provided token has expired.".
- The status of `AccessDenied` for an unreadable SigV2 request time (S3-compatible servers send 400 or 403).
- A credential-scope date that differs from `X-Amz-Date`, which uses the other services' text.

For presigned URLs and the emulator clock, see [Signatures](#signatures).

### Control characters in S3 listings

A listing without `encoding-type=url` writes a control character or U+FFFE/U+FFFF in a key as a numeric reference (`&#x1;`). AWS does the same for U+0001 but writes U+FFFE as its raw UTF-8 bytes, which XML 1.0 forbids (`s3/R12/13-list-without-encoding.json`). How AWS writes tab, LF, CR, the other C0 and C1 controls, DEL and U+FFFF, and error bodies that name such a key, is not recorded. Strict XML parsers reject both forms; list buckets that may hold such keys with `encoding-type=url`.

## DynamoDB

understudy forwards DynamoDB to DynamoDB Local, so its answers carry Local's behavior, apart from the checks understudy makes first.

- A TTL change within an hour of the table's last one is refused with 400 `ValidationException` "Time to live has been modified multiple times within a fixed interval", as on AWS (`dynamodb/R04/03-ttl-disable.json`). understudy measures the hour on the emulator clock, so `understudy clock advance 1h` ends it; when AWS's interval starts and ends to the second is not recorded.
- `Scan` is sequential: DynamoDB Local ignores `Segment` and `TotalSegments`, so there is no parallel scan.
- Under `--iam-enforce`, a `Query` that names an index is decided on the index's ARN, `table/<table>/index/<index>`, as AWS documents. A `Scan` or `DescribeContributorInsights` that names one is decided on the table's ARN and on the index's, which is inferred and may be stricter than AWS: no AWS page says which of the two it evaluates, and the one public report has AWS refusing an index-only policy's `Scan` on the table. No recording covers any of it, the denial's text included (the `dynamodb.authorize.index-resource` switch). A PartiQL statement is decided on any resource, where AWS decides it on the statement's table or index ([DynamoDB indexes](policy.md#dynamodb-indexes)).
- DynamoDB Streams is served from understudy's own stream log. The recorded Streams calls answer as AWS does: `ListStreams` signed for `dynamodb`, and the 400 `InvalidSignatureException` for a call signed for `streams.dynamodb` (`dynamodb/R11/07-streams-signed-dynamodb.json`, `dynamodb/R11/07-streams-signed-streams.dynamodb.json`).
- A new on-demand table's stream has 4 shards on AWS and reads `ENABLING`, with no shards, for about 7 seconds; a disabled one reads `DISABLING` for about 8 (`dynamodb/DDBS-05/`). understudy's stream has one shard and changes status at once.
- AWS replaces each stream shard with a child every 3.5 to 4.5 hours and removes a closed shard whole 24.5 to 26.3 hours after it closed, so an iterator request at a record in it answers `ResourceNotFoundException` "Requested resource not found: Shard does not exist"; no record was trimmed from a shard, and none answered `TrimmedDataAccessException` (`dynamodb/DDBS-14/`, `dynamodb/DDBS-15/`). understudy's one shard never rolls over: it trims each record 24 hours after it arrives and answers `TrimmedDataAccessException`, with the model's text, for a position behind the trim.
- AWS's stream record sequence numbers are 23 digits, far above the shard's 21-digit `StartingSequenceNumber`; understudy's are 21 digits, one above it (`dynamodb/DDBS-09/`).
- `ApproximateCreationDateTime` is `1.793723928E9` on AWS; understudy writes a plain epoch-seconds number (`dynamodb/DDBS-10/`).
- An expired iterator is `com.amazonaws.dynamodb.streams.v20120810#ExpiredIteratorException` on AWS; understudy's `__type` has DynamoDB's namespace (`dynamodb/DDBS-04/04-unused-at-16min.json`).
- The Streams `ShardIteratorType` enum text lists `AT_TIMESTAMP` on AWS; understudy lists four types (`dynamodb/DDBS-02/07-bad-type.json`).
- The rest of the stream's behavior, such as its single shard, is on the coverage page and under [DynamoDB Streams limitations](streams.md#limitations).
- Transactions never conflict. AWS cancels a conflicting transaction with `TransactionCanceledException` and the cancellation reason `TransactionConflict`; inject it with a fault rule whose members set `CancellationReasons` ([fault injection](faults.md#errors-with-members)). A conflict on a single-item write is `TransactionConflictException`, which a rule injects on `PutItem`, `UpdateItem` or `DeleteItem`.

## Kinesis

The only Kinesis recording is of its access-denial answer (`kinesis/IAM-ENF/36-kinesis.json`), so this page lists no difference in Kinesis's own answers; how a Lambda mapping reads a stream's shards is under [Lambda](#lambda), stream mappings. A success body lists each structure's members sorted by name, as every recorded awsJson service does; for Kinesis that order is inferred. What understudy answers that AWS's documentation does not fix, such as most error texts, is labelled per operation on the coverage page, and what it does not do is under [Kinesis limitations](streams.md#kinesis-limitations).

## Lambda

- `AddPermission` with a foreign account principal can be refused on AWS with "The provided principal was invalid."; understudy accepts any 12-digit account (`lambda/R07/02-add-permission-account.json`).
- AWS writes unset members as explicit JSON `null` in several answers where understudy leaves them out, since it cannot write a null for a structure member; SDKs and Terraform read null and absent alike. They are `ListLayers` and `ListLayerVersions` items' `"Description":null`, `"State":null` and `"NextMarker":null` (`lambda/LDL-11/`); a cleared `Layers` and `DeadLetterConfig` (`lambda/LDL-16/`); `"Type":null` in the refusal of layers on an image function (`lambda/LDL-13/03-image-with-layers.json`); and every unset member of an event source mapping answer (`lambda/R03/`, `lambda/ESMS-02/`).
- Mapping filters: see [Event patterns and filter policies](#event-patterns-and-filter-policies).
- Stream mappings: each shard of a Kinesis stream is read and batched on its own, so a batch that keeps failing pauses only its shard, as AWS documents. A mapping still invokes one batch at a time, where AWS documents one batch of each shard in flight at once ("With more shards, there are more batches being processed at once"): a slow invocation of one shard's batch delays the other shards until it returns. No Kinesis mapping is recorded, so this and the per-shard batching window rest on AWS's documentation, the window by inference ([Kinesis limitations](streams.md#kinesis-limitations)).
- Execution role sessions: a function's own calls are the session `<role id>:<function name>` of its role. The session name AWS uses is unrecorded, and so is what a running environment does when its role is deleted and created again; here it keeps the old role id until it is replaced ([Calls from inside a function](lambda.md#calls-from-inside-a-function)). The dead letters and invocation records Lambda itself sends are the session `understudy` of the role, with no id, by design ([ADR 0015](../adr/0015-cross-service-delivery.md), amendment 2026-10-31): their `SenderId` is `:understudy`, where AWS's is `<role id>:awslambda_<number>_<timestamp>` (`sqs/LDL-02/02-receive.json`, `sqs/LDL-03/02-dlq.json`).
- Asynchronous invocation:
  - A record or dead letter that cannot be delivered is journaled `dropped` with the metric AWS counts it in, `DestinationDeliveryFailures` or `DeadLetterErrors`, and not retried; whether AWS retries is unrecorded.
  - Under the default `--iam-enforce off`, the execution role's permission to reach a destination is not checked and no advisory is journaled for it, nor is a destination's or dead-letter queue's resource policy consulted when it is in another account than the function. Under `advise` and `enforce` both are evaluated as the execution role's call.
  - A discarded event with neither an on-failure destination nor a dead-letter queue is only logged.
- Layers:
  - Only layer versions published to understudy exist. An AWS-published layer in another account, such as Powertools, is refused as another account's version that does not exist, with AWS's 403 `AccessDeniedException`, where AWS attaches a public one; an `awslayer` ARN is refused with AWS's "Layer version <arn> does not exist." followed by why. Publish its content to understudy instead.
  - The layer operations accept another account's layer ARN as `LayerName` or `Arn` and act in that account with no check and no advisory: publishing, deleting and changing the permissions of its versions. That AWS refuses them to another account is unverified.
  - `Content.Location` is a link understudy serves the archive at, not a presigned S3 URL.
  - `S3ObjectStorageMode REFERENCE` copies the archive as `COPY` does, the account's code-storage quota is not enforced, and layers are never signed.
  - Two layers with a file and a directory at the same path fail the invoke, since what AWS does is unrecorded.
- A runtime's base image is pulled on a zip function's first invoke, not at `CreateFunction`; `understudy images pull` pulls them ahead.
- After a crash or a timeout the next invocation runs in a new execution environment, with an empty `/tmp`, a log stream of its own and an `INIT_START` line. AWS documents that it may reset the same environment instead, which keeps `/tmp` and logs no separate init.
- A runtime that answers an invocation and then neither asks for another nor exits within the function's timeout, such as a custom runtime that shuts down slowly after an error, fails the next invocation with a 500 `ServiceException` without running it; the one after that runs in a new execution environment. AWS documents that an invocation ends only when the runtime asks for another, so on Lambda that time belongs to the invocation it answered.
- `EphemeralStorage` is not enforced: `/tmp` is an unsized volume.
- Data written to `/tmp` counts against the function's memory until the host writes it to disk. On a host with a slow disk, such as a GitHub-hosted runner, a function that writes a file close to or larger than its memory size without syncing can end in `Runtime.OutOfMemory` where Lambda succeeds. Syncing as it writes (`fsync`), or a larger `MemorySize`, avoids it.

### Function URLs

- An `isBase64Encoded` body that is not valid base64 is decoded leniently: characters outside the base64 alphabet are skipped and the rest decoded. AWS's answer to one such body is recorded (`lambda/R13/02-resp-badb64.json`); the rule beyond it is inferred.
- A URL with `InvokeMode` `RESPONSE_STREAM` sends a stream whole once the function ends, with a `Content-Length` and no chunks. A stream over 6 MB, where AWS allows 200 MB, and one the function fails in the middle of, after AWS has sent the status, answer 502. `InvokeWithResponseStream` is not implemented.
- What AWS answers from such a URL is documented for a handler that uses `awslambda.HttpResponseStream.from`, and recorded for none. Inferred: a stream without that metadata is a 200 with the content type the handler set, or else `application/octet-stream`; metadata without a `statusCode` or a `Content-Type` has the same defaults; malformed metadata is a 502. The Node.js runtime sends the metadata before the first `write`, so a handler that never writes loses it: `end()` alone is an empty 200 and `end("text")` alone a 502, as a user of AWS's runtime client [reports](https://github.com/aws/aws-lambda-nodejs-runtime-interface-client/issues/97).
- A handler that does not stream behind a `RESPONSE_STREAM` URL, such as any Python one, is read as behind a `BUFFERED` one: `{"statusCode": 418, "body": "tea"}` answers 418 `tea`. A streaming handler behind a `BUFFERED` URL is read as a buffered response too: a stream that is not JSON answers 502. AWS's answers to both are unrecorded.

### Function URL refusals

Under `--sigv4 verify`, an `AWS_IAM` function URL refuses credentials with 403 and a JSON body (`{"message": ...}`), as AWS's front end answers its other refusals. That a refused signature is 403 rests on user reports, not a recording. The Lambda API itself answers auth failures with 400, as the other JSON services do; AWS's status is unrecorded.

## EventBridge

- Pattern matching and texts: see [Event patterns and filter policies](#event-patterns-and-filter-policies).
- Under `--iam-enforce enforce`, `PutRule` with a `RoleArn` and `PutTargets` with a target's `RoleArn` refuse a caller without `iam:PassRole` on the role. AWS documents the requirement; its answer is not recorded. understudy answers `AccessDeniedException` with IAM's message for `iam:PassRole`, after validation and before the rule or bus is looked up, and refuses a `PutTargets` whole, storing none of its targets, where AWS may fail the one entry (the `events.passrole.denied` switch).

Custom buses take rules, targets, tags and `PutEvents` as the default bus does, and an event bus target forwards an event one hop, as on AWS. Their differences:

- Under the default `--iam-enforce off`, a bus policy is stored and returned in `DescribeEventBus`'s `Policy`, not evaluated. On AWS a bus takes another account's events only when its policy allows that account; understudy delivers them whatever the policy says. Under `advise` each denial is journaled, and under `enforce` the call is refused ([Policy generation](policy.md#deliveries)). Under `off`, account 111111111111's `PutEvents`, which the policy does not allow, answers an `EventId` and no failed entry:

  ```sh
  aws events create-event-bus --name orders
  aws events put-permission --event-bus-name orders --statement-id only-222 \
    --action events:PutEvents --principal 222222222222
  aws events describe-event-bus --name orders --query Policy --output text
  AWS_ACCESS_KEY_ID=111111111111 aws events put-events --entries \
    '[{"EventBusName":"arn:aws:events:us-east-1:000000000000:event-bus/orders","Source":"shop","DetailType":"order","Detail":"{}"}]'
  ```

  The policy, then the `PutEvents` answer:

  ```text
  {"Version":"2012-10-17","Statement":[{"Sid":"only-222","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::222222222222:root"},"Action":"events:PutEvents","Resource":"arn:aws:events:us-east-1:000000000000:event-bus/orders"}]}
  {
      "FailedEntryCount": 0,
      "Entries": [
          {
              "EventId": "c46d670c-dfa4-49e3-9235-df099230d94c"
          }
      ]
  }
  ```

- An event bus target's `RoleArn` is assumed: under `--iam-enforce enforce` the role must trust `events.amazonaws.com` and allow `events:PutEvents` on the bus, and an event whose role cannot be assumed goes to the dead-letter queue with `ERROR_CODE` `FAILED_TO_ASSUME_ROLE`. The session name, and the `aws:SourceArn` and `aws:SourceAccount` of the trust check, are inferred. The `RoleArn` of a function, queue or topic target is stored, not assumed: those deliveries are decided for `events.amazonaws.com` against the target's policy. So is a bus or state machine target whose `RoleArn` names no IAM role, which AWS fails with `FAILED_TO_ASSUME_ROLE`.
- A Step Functions state machine target ([Starting from an EventBridge rule](stepfunctions.md#starting-from-an-eventbridge-rule)) follows a recording for the refusal without a `RoleArn`, the execution's name and its input. Nothing recorded what AWS does in these cases, so each is a choice:
  - `PutTargets` does not check that the state machine exists; an event for a missing one goes to the dead-letter queue with `ERROR_CODE` `NO_RESOURCE`, not retried.
  - `PutTargets` takes a version or alias ARN, but understudy publishes neither, so every event for one goes to the dead-letter queue with `NO_RESOURCE`.
  - A retried delivery names the same execution, so it never starts a second one. When the first attempt started the execution and then failed, and that execution has ended, the retry goes to the dead-letter queue with `ERROR_CODE` `ERROR_FROM_TARGET` and `Execution Already Exists`, although the event's execution ran.
  - A `PutTargets` without `RoleArn` is refused also on a target that already has one.
  - The dead letter is sent with `aws:SourceAccount` the rule's account, as EventBridge's deliveries to a queue are. An event bus target's is too.
  - A state machine in another account or Region fails its entry with `NotImplemented`; AWS documents no cross-account state machine targets.
- `KmsKeyIdentifier`, `DeadLetterConfig` and `LogConfig` are stored and returned, never applied: events are not encrypted, dead-lettered or logged. As on AWS, the key must exist in understudy's KMS, so create it there first; under `--iam-enforce enforce` its key policy must also allow `events.amazonaws.com` `kms:GenerateDataKey`. An alias that does not exist is refused as a missing key is, which AWS was not recorded doing.
- AWS lets a call that takes a bus name or ARN name another account's or Region's bus by its ARN; another account's bus must allow the call in its policy. understudy answers 501 `NotImplemented` for rule, target and `DescribeEventBus` calls on such a bus; call with the bus owner's credentials in its Region instead.
- Partner event buses (`CreateEventBus` with `EventSourceName`), archives, replays, connections, API destinations and global endpoints answer 501 `NotImplemented`.
- Each bus behavior below is a fidelity switch (`understudy coverage --service eventbridge --switches`). These follow recordings of AWS:
  - `DeleteEventBus` on a bus with rules is refused with `ValidationException` "EventBus can't be deleted since it has rules."
  - `UpdateEventBus` keeps the members it leaves out.
  - `ListEventBuses` sorts by name, the default bus among the rest.
  - The default bus's `CreationTime` is the first EventBridge write in its account and Region; until a write, each call reports its own instant.
  - An event forwarded to a bus in the same account and Region keeps its `id`, `time` and `resources`.
  - `PutTargets` accepts an event bus that does not exist.
  - Removing a bus's last statement removes its `Policy`, and `RemovePermission` with `RemoveAllPermissions` on a bus without one succeeds.

  Unrecorded: an event forwarded to a bus that does not exist is dropped as `PutEvents` drops one.

## API Gateway HTTP APIs

HTTP APIs were recorded against AWS on 2026-11-03 (`testdata/parity/apigatewayv2/`); understudy follows those recordings, and AWS's documentation where they are silent. [API Gateway](apigateway.md) shows each one.

- Error texts are AWS's where recorded (route keys, integrations, stages, deployments, CORS, tags, missing resources) and understudy's elsewhere. AWS pretty-prints some error bodies (`get-api`, `get-stage`, `create-stage`); understudy sends them compact, which a JSON parser does not see. AWS's refusal of a tag key or value over its length limit escapes its quotes as `\'`, which is not JSON, so an AWS SDK reports the whole body as the message; understudy sends the same text as valid JSON, so the SDK's message is the text alone.
- `ApiEndpoint` names understudy (`http://<api-id>.execute-api.<region>.localhost:<port>`). Terraform's `invoke_url` still names `amazonaws.com`, and its `execution_arn` has no account under the provider block in [terraform.md](terraform.md).
- Where AWS's answer is unrecorded, understudy chose one, each a fidelity switch (`understudy coverage --service apigatewayv2 --switches`): an unknown API id and another region's host answer 403 (on AWS the host does not resolve); a named stage's bare `/<stage>` is routed as `/<stage>/`; `HEAD` reaches only `HEAD` and `ANY` routes; of two `{name+}` routes, the one with more segments before its variable wins.
- Under `--iam-enforce enforce`, `CreateIntegration` and `UpdateIntegration` with a `CredentialsArn` are served to a caller without `iam:PassRole` on the role, which AWS lists for both calls; the role is not in the access record or the generated policy ([What is not enforced](policy.md#what-is-not-enforced)).
- AWS passes a 1.0 event's header names in the case the client sent (`X-Forwarded-For`, `User-Agent`; `accept` lower case), although its documentation says they are lowercased. understudy reads the request through Go's HTTP server, which canonicalizes names, so a client that sends `x-custom` sees `X-Custom` where AWS would report `x-custom`.
- The event's `x-amzn-trace-id` (`X-Amzn-Trace-Id` in a 1.0 event) is the `Root=1-<request time>-<id>` API Gateway adds, as recorded. The function's own `_X_AMZN_TRACE_ID` is a trace Lambda derives, with another Root; which Root AWS's function has is unrecorded for an HTTP API, and a REST API's is the event's. A trace header the request itself sends, an empty one included, reaches the event as sent and none is added. AWS documents that only for a REST API (below); what an HTTP API does with it is unrecorded.

## API Gateway REST APIs

REST APIs were recorded against AWS on 2026-11-03 (`testdata/parity/apigateway/APIGW1/`). understudy follows those recordings and LocalStack's recordings of AWS, which tests replay. Where both are silent, understudy chose, and the coverage notes name each choice. [REST APIs](apigateway.md#rest-apis) shows the commands.

- Validation texts are AWS's where recorded (the resource rules, the model and integration URI checks, stage names, the stage patch paths, deployments) and understudy's elsewhere.
- There is no `amazonaws.com` invoke URL. Call an API at `http://<api-id>.execute-api.<region>.localhost:<port>/<stage>/` or `/_understudy/execute-api/<api-id>/<stage>/`; Terraform's `invoke_url` names `amazonaws.com`, and its `execution_arn` has no account under the provider block in [terraform.md](terraform.md).
- Where AWS's answer is unrecorded, understudy chose one, each a fidelity switch (`understudy coverage --service apigateway --switches`): an unknown API id answers `403 {"message":"Forbidden"}` (on AWS the host does not resolve); `ANY` serves `HEAD` when a resource has both `GET` and `ANY`; the Lambda permission's source ARN names the method and the resource path template; of two selection patterns that both match, the one that sorts last wins.
- No mapping template is rendered: a template is used only when it holds none of `$`, `#` and `\`, and any other answers `501`. Request validation, authorizers, API keys, caching and throttling are not applied; where AWS would act on them, understudy answers `501` or, for `apiKeyRequired`, `403` ([What answers 501 in a REST API](apigateway.md#what-answers-501-in-a-rest-api)).
- A resource policy is stored but never evaluated: requests are served under `iam.enforce=off`, recorded as an advisory under `advise`, and answered `501` under `enforce`.
- Under `--iam-enforce enforce`, `PutIntegration` with `credentials` is served to a caller without `iam:PassRole` on the role, which AWS lists for the call; the role is not in the access record or the generated policy ([What is not enforced](policy.md#what-is-not-enforced)).
- An `EDGE` API is served as a `REGIONAL` one, so the event has no CloudFront headers. Header names reach the proxy event in canonical form (`Test-Header`); AWS did the same for `aUThorization`, and other spellings are not recorded.
- The event's `X-Amzn-Trace-Id` is the `Root=1-<request time>-<id>` API Gateway adds, as recorded. On AWS the function runs under that Root and a proxy response carries an `X-Amzn-Trace-Id` header with it; understudy's function has a trace Lambda derives, with another Root in `_X_AMZN_TRACE_ID`, and its responses carry no trace header. A trace header the request itself sends, an empty one included, reaches the event as sent and none is added. AWS documents that it adds the header to "requests that don't already have one" ([X-Ray guide](https://docs.aws.amazon.com/xray/latest/devguide/xray-services-apigateway.html)) and "passes the trace through" ([API Gateway guide](https://docs.aws.amazon.com/apigateway/latest/developerguide/apigateway-xray.html), both as fetched on 2026-12-28); whether the value then gains a part of API Gateway's own, and whether an empty header counts as one, is unrecorded.
- An empty-string template is returned as `""`, where AWS returns `null`.

## Step Functions

Step Functions was recorded against AWS on 2026-11-03 (`testdata/parity/sfn/`). understudy follows those recordings, AWS's documentation, and LocalStack's recordings of AWS, which the history tests replay event by event. Where all are silent, understudy chose, and the coverage notes name each choice with the recording case that would settle it. [Step Functions](stepfunctions.md) shows the commands.

- Error and diagnostic texts are AWS's where recorded and understudy's elsewhere. A definition's problems are all reported, joined as AWS joins them; a role whose trust policy does not allow `states.amazonaws.com` is refused under `--iam-enforce enforce` in understudy's words, where AWS checks no trust at create. Compare codes, not messages.
- AWS nests a `__type` in some members of a success body; understudy does not. A client that decodes the JSON is unaffected (`sfn/ASL-01/01-missing-next.json`).
- `ToleratedFailurePercentage` on an inline Map is refused at create; AWS accepts it (`sfn/ASL-01/14-inline-tolerated.json`).
- JSONPath filters with `&&` or `||` are refused at create; AWS accepts `&&` (`sfn/ASL-19/`). A filter comparing with a path (`[?(@.id == $.pick)]`) and several names in one bracket (`['a', 'b']`) are refused too, although AWS's sample workflows use them, and so is any other filter than one comparison of a member with a value (`[?(@.a)]`, `[?(@.a =~ /x/)]`, `[?(@.a in ['x'])]`): what AWS returns for any of these is unrecorded.
- A deleted machine is gone at once once idle; AWS keeps describing it as `DELETING` for a while (at least 45 seconds after its last execution ended), a time no recording has measured.
- The fidelity switches (`understudy coverage --service sfn --switches`), but for the `sfn.status-event` ones, default to AWS's recorded behavior: a Choice with no matching rule or a missing variable, and a failing intrinsic function, fail the execution `States.Runtime`; a Lambda service error is `Lambda.<code>`; an access denial is 400; deleting a machine fails its running executions at their next step.
- Concurrent Parallel branches and Map iterations write their events in the order understudy runs them, steps due at the same emulator instant in branch or item order. AWS's interleaving differs from run to run, so compare events per branch, not the whole history in order.
- A Task's `lambda:invoke` result carries `SdkHttpMetadata` with AWS's header names, but understudy's `X-Amzn-Trace-Id` value; no X-Ray trace or CloudWatch Logs event is written for an execution, whatever the logging and tracing settings say.
- An execution's [status change events](stepfunctions.md#status-change-events) follow LocalStack's recording of AWS at `RUNNING` and `SUCCEEDED`. At `FAILED`, `TIMED_OUT` and `ABORTED` they follow AWS's documented examples, which `describe-execution` was recorded contradicting twice: the event says `NOT_REDRIVABLE` for an aborted execution, which AWS's redrive guide too counts as redrivable, and `States.Timeout` for a timed-out one that has no error. A timed-out event's `cause` is `null`, an inference: the documented example has a placeholder. Match on `status` rather than on these members. AWS delivers the events on a best-effort basis, perhaps out of order; understudy sends each once, in order. The size at which it leaves out `input` or `output`, 248 KiB of escaped text, is AWS's; that it then sends `null` is inferred. No `PENDING_REDRIVE` event is sent, since redrive answers 501.
- `States.MathRandom` with a seed returns understudy's sequence, never AWS's.
- `States.ArrayUnique` returns the unique elements in first-seen order; AWS returns them in a hash set's order, so compare the result as a set (`sfn/ASL-06/`).
- `describe-execution` gives `REDRIVABLE` for every failed, timed-out and aborted execution but one failed at the history event limit, however long ago it closed, and no `redriveStatus` for a running one; AWS documents `NOT_REDRIVABLE` reasons for those cases that are not recorded. Redrive itself answers 501.

## EventBridge Scheduler

Scheduler was recorded against AWS on 2026-11-03 (`testdata/parity/scheduler/SCH/`; [the research note](../research/scheduler.md) describes each case). understudy's refusal texts, read shapes, payloads and dead letters follow that recording. Where it is silent, understudy chose, and each choice is named in the coverage notes (`understudy coverage --service scheduler`) or is a fidelity switch (`--switches`). [EventBridge Scheduler](eventbridge-scheduler.md) shows the commands.

- Refusal texts are AWS's where recorded: the expression, time zone, window, date, target, input, group and role refusals, and `Schedule <name> does not exist.`. Texts that remain understudy's own include the 500-group quota, a foreign `NextToken`, a role ARN that is not a role, a target ARN that is not an ARN or names the wrong resource, and an event bus in another Region or without `EventBridgeParameters`. Compare codes, not messages, for those.
- AWS checks a universal (`aws-sdk`) target's `Input` against the API at create ("Invalid RequestJson provided. ..."); understudy does not.
- The cron grammar is the EventBridge rules' grammar, except that several spaces or a tab may separate fields, as on AWS. A year outside 1970-2199 is refused with the future-fire text, as on AWS. What `L-n` and a step of 0 fire on is unrecorded: understudy fires `cron(0 12 L-3 * ? *)` on the month's last day minus 3 and `cron(5/0 * * * ? *)` at minute 5 alone, for rules and schedules alike.
- `GetSchedule` leaves out the members that were not sent, where AWS sends each as JSON `null`, and AWS writes members sorted by name. `ListSchedules` lists by group and name with understudy's own `NextToken`; AWS's order is neither by name nor by creation.
- A deleted group is gone at once; AWS keeps it `DELETING` for a few seconds, and refuses a schedule created in it then.
- Unrecorded timing, each a choice: a FLEXIBLE window delays each invocation by a seeded whole-second offset (`scheduler.flexible-window.offset`); an update that leaves the expression, zone, dates, window and `State` unchanged keeps its next fire, and any other update restarts the plan at the write instant. AWS delivers 3 to 41 seconds after the scheduled time; understudy delivers at it.
- When clocks go back, a cron at a repeated local time fires once, at the second pass, as AWS documents for a daily cron (`scheduler.cron.repeated-time`). No recording covers it. Three parts are understudy's reading: a cron that fires more often than daily is silent for the whole first pass; a `StartDate` to `EndDate` window that holds only the first pass is refused as one that "will never schedule an invocation"; and an `at()` in the repeated time fires at the first pass in a zone behind UTC, such as `America/New_York`, and at the second in one ahead, such as `Europe/Berlin`.
- Unrecorded delivery details, each a choice: one execution id covers an invocation and its retries; a dead letter's body for a target other than SQS is the payload after substitution; a Step Functions execution is named after the invocation's execution id; `DELETE` removes a schedule in the write that hands its last invocation over, before any retry.
- `KmsKeyArn` is stored and echoed; the payload is not encrypted. AWS accepted a key that does not exist at create. Under `--iam-enforce enforce` understudy evaluates the caller's `kms:DescribeKey`, `kms:GenerateDataKey` and `kms:Decrypt` at create and update, and the execution role's `kms:Decrypt` before each invocation, against identity policies and the key's policy, for a key understudy's KMS holds. A key it does not hold is accepted with nothing asked, as AWS accepted one at create.
- A denial's `x-amzn-ErrorType` header is `AccessDeniedException:http://internal.amazon.com/coral/com.amazon.coral.service/` on AWS; understudy sends the bare `AccessDeniedException`. SDKs read the name before the colon (`scheduler/IAM-ENF/37-scheduler.json`).
- A repeated create with the same `ClientToken` is a conflict, as on AWS.
- No `AWS/Scheduler` metrics are published.
- Fires that came due while understudy was stopped are skipped after a restart or snapshot load, each schedule journaling one `advisory`; AWS has no such gap. A `DELETE` schedule the skip leaves with no invocation, such as a past-due `at()`, is deleted then, not invoked.

## CloudWatch and CloudWatch Logs

- Dashboards are not implemented (`cloudwatch/R07/*.json`).
- `PutMetricData` with `StrictEntityValidation` false stores the data and answers more than two `EntityMetricData` entries with `X-Amzn-Failure-Message: EntitySizeTooLarge`. That count is the only entity error understudy checks; AWS's other values (`InvalidEntity`, `InvalidKeyAttributes`, `InvalidAttributes`, `InvalidTypeValue`, `MissingRequiredFields`) are never sent.
- understudy publishes no `AWS/*` metrics, so an alarm on one sees only missing data; put the data with `PutMetricData` instead. Data stamped with wall time can fall outside alarm windows while the clock is frozen, set or scaled; leave `Timestamp` out ([CloudWatch alarms](clock.md#cloudwatch-alarms)).
- Alarms on an `ExtendedStatistic`, `Metrics`, a `ThresholdMetricId` or `EvaluationCriteria`, or with a wall-clock window, are stored and never evaluated. EC2, Auto Scaling, Systems Manager and investigation actions are journaled and never run. `DescribeAlarmHistory` records no `Action` item for a Lambda action, a form no recording shows; SNS actions' items are recorded (`cloudwatch/CWA-16/*.json`). `GetMetricStatistics` answers `ExtendedStatistics` with 501, alone or beside `Statistics`.
- Alarms with a 10, 20 or 30-second period read the bins up to the 10-second division of each evaluation; AWS reads a window one period further back and was recorded taking 69 seconds to first evaluate (`cloudwatch/CWA-02/hr-history.json`). An alarm in warm-up reports no `EvaluationState`, where AWS reports `IN_WARM_UP`, a value the pinned API model lacks (`cloudwatch/CWA-22/00-created.json`).
- Over awsJson 1.0, AWS's `GetMetricStatistics` refusals carry `__type` `com.amazon.coral.service#InvalidParameterCombinationException` and `#InvalidParameterValueException`, where understudy writes CloudWatch's own namespace; and AWS writes whole doubles as `5.0`, where understudy writes `5` (`cloudwatch/CWA-19/`). A client that decodes the JSON and matches the error name after `#` is unaffected. Which other CloudWatch errors use which namespace is unrecorded.
- AWS's `FilterLogEvents` answer carries a `searchStatistics` member, outside the pinned API model, holding `approximateTotalLogStreamCount` and `completedLogStreamCount` (both 0 in the recording); understudy does not send it (`logs/R10/03-filter-01.json`).
- Alarm notifications to a FIFO topic get a deduplication id derived from the alarm ARN and the call or evaluation that made the change; AWS's is a random UUID (`sqs/CWA-13/receive-1.json`).
- An alarm's publish to a topic carries `aws:SourceOwner`, the alarm's account, which is what lets a topic that still has its default policy take the notification under `--iam-enforce enforce` and `advise`, and what the `policy-would-deny` advisory of `off` reads. AWS delivered through such a topic (`cloudwatch/CWA-16/hist-ok.json`) and lists CloudWatch among the services that set the key when publishing to SNS; no recording shows the key or its value (switch `cloudwatch.alarm.sns.source-owner`). If AWS sends another value, a topic policy that names `aws:SourceOwner` decides differently there.

## SES

SES was recorded against AWS on 2026-11-03 from a sandbox account with no verified sender (`testdata/parity/ses/SES-*`), so the answers to sends that pass the sender check are unrecorded and labelled per item on the [coverage page](../coverage.md#ses). Recorded differences:

- `GetSendQuota` spells its numbers `200.0`, `1.0` and `0.0` and lists `SentLast24Hours` first; understudy writes `200`, `1`, `0` in the model's order. SDKs read both the same (`ses/SES-15/02-quota.json`).
- v2 answers send unset members as explicit `null` and the GET answers carry `Content-Type: application/x-amz-json-1.1`; understudy omits unset members and sends `application/json` (`ses/SES-13`, `ses/SES-15/01-account.json`). A v2 send without `FromEmailAddress` is `BadRequestException` with `{"message":null}` on AWS; understudy sends a message text (`ses/SES-23/03-no-from.json`).

By design:

- No mail is sent and no `Send`, `Delivery`, `Bounce`, `Complaint` or `Reject` event or notification is produced, mailbox simulator addresses included. Accepted sends are recorded for `understudy ses messages` and `GET /_understudy/v1/ses/messages` ([SES](ses-email.md#reading-messages)).
- An identity is verified only by opening its verification link or by `ses.verifiedIdentities`, never by DNS or a click elsewhere; a domain outside the list stays `Pending` and fails after 72 hours of emulator time.
- No DKIM key is generated and nothing is signed: a v2 domain's DKIM status stays `PENDING`, and `PutEmailIdentityDkimSigningAttributes` changes `NextSigningKeyLength` while `CurrentSigningKeyLength`, the tokens and `LastKeyGenerationTimestamp` stay as the creation left them. AWS documents that it refuses the key length already configured, and a second change within 24 hours; understudy accepts both, because the error is unrecorded.
- `SigningHostedZone` follows the AWS General Reference's table of DKIM domains by Region, recorded for us-east-2 only. A Bring Your Own DKIM domain and a domain v1 created name none, which is unrecorded. A domain that shares another Region's keys (Deterministic Easy DKIM, a signing origin such as `AWS_SES_US_EAST_1`) is accepted and reads back as a plain `AWS_SES` domain with tokens of its own.
- `GetEmailIdentity` answers an empty `VerificationInfo` for every identity, as AWS does for a `PENDING` one (`ses/SES-13`). What it holds for a verified or failed identity is unrecorded.
- The list operations page with understudy's own `NextToken`, which names the next item, so a listing read in pages neither skips nor repeats an item while others are created or deleted. Identities list by name descending, as the one recorded page did (`ses/SES-14`), and ascending under a v2 `Filter`; templates and configuration sets list in creation order. AWS's order for templates and configuration sets, what its pages hold while the listing changes, and its answer to a token it did not issue are unrecorded.
- A raw message is recorded as received, without the `Message-ID` and `Date` headers SES would substitute.
- `MaxSendRate` is reported but not enforced.
- A templated send renders only `{{name}}` and dotted paths; any other Handlebars construct, a value the data lacks and a value whose rendering on SES is unrecorded leave their part unrendered and are listed as render gaps, where AWS would render the part or, for a rendering failure, drop the mail after accepting it ([SES](ses-email.md#templated-sends)).
- Unrecorded, and so possibly different from AWS's: a send's invalid-address answers other than an empty `Source`, recipient-count answers, the daily quota error, the production quota values -1 and 14, and a v2 send's answer for a missing configuration set, `NotFoundException` with v1's recorded text "Configuration set <name> does not exist." (v1's, checked before the sender, is recorded and matched: `ses/SES-17/02-unverified.json`). The order of the identities in the unverified-identity `MessageRejected` text follows a rule inferred from two recorded lists (`ses/SES-03`).
- Under `--iam-enforce`, a send that names a configuration set is decided on its sender's identity and on the set's ARN, and one that names none on the identity alone, also when the identity has a default configuration set. AWS's guide says SES checks permission for a default set on every send, so there understudy lets through a send AWS would refuse, and `understudy iam policy` leaves the set out; an answer on AWS re:Post says the default set is not evaluated. Each send through a default set journals a `check-not-run` advisory. A recipient's identity is not asked about either, where AWS's guide says SES checks permissions for recipient identities in the sandbox, so a policy on the sender's identity alone sends to a verified recipient; nor is a template's ARN. None of this is recorded, nor are the text of a refusal on a set, the order of identity and set, and the answers for a set that does not exist and for an empty set name, which understudy treats as a set that does not exist ([SES](ses-email.md#policies-on-sends), the `ses.authorize.configuration-set` switch).
- A v2 `SendEmail` with `EndpointId`, which the SDKs sign with SigV4A, answers `sesv2`'s unknown operation, since understudy does not accept SigV4A; AWS would route it to a multi-region endpoint.

## KMS, Secrets Manager, IAM and STS

- AWS refuses a policy naming a principal that does not exist: IAM a trust policy naming a missing role with 400 `MalformedPolicyDocument` "Invalid principal in policy: ...", SQS a queue policy naming a missing user with 400 `InvalidAttributeValue` "Invalid value for the parameter Policy." (`iam/IAM-EVAL-24/01-missing-role.json`, `sqs/IAM-EVAL-24/05-sqs-missing-user.json`). AWS also shows a principal deleted after the save as its `AROA...` unique id (`iam/IAM-EVAL-24/03-after-delete.json`). understudy stores and shows such a policy as sent, so policies naming roles never created in understudy keep working.
- `GetKeyPolicy` on AWS returns the policy re-laid out with two-space indents and `" : "` separators; understudy returns it in the layout sent (`kms/IAM-EVAL-27/06-account-id-principal.json`). Both store a bare account id principal as `arn:aws:iam::<account>:root`.
- Under `--iam-enforce enforce`, the first use of an AWS managed key (`alias/aws/<service>`) is checked against the policy the key is about to have, and a refused one creates no key. Whether AWS creates the key before it refuses the call is unknown. AWS publishes the key policy for `aws/secretsmanager`; understudy gives every other managed key the same one, scoped to its own service.
- IAM's own denial message continues after the reason with ". Go to https://us-east-1.console.aws.amazon.com/iam/home?region=us-east-1#/authorization-details/<id> for complete details, or call the GetRequestAuthorizationDetails API with the following authorization id: <id>"; understudy's ends at the reason (`iam/IAM-ENF/10-get-role.json`).
- `GetUser` for the root caller sends empty `<Path/>` and `<UserName/>`, which AWS leaves out.
- An IAM user holds no SSH public key, MFA device, signing certificate, service-specific credential or password, since the operations that create them answer 501. `ListSSHPublicKeys`, `ListMFADevices`, `ListVirtualMFADevices`, `ListSigningCertificates` and `ListServiceSpecificCredentials` therefore always answer an empty list, and `DeleteLoginProfile` always answers 404 `NoSuchEntity`, which is what a client that empties a user before deleting it needs (Terraform's `force_destroy`). AWS documents the empty list for three of the listings; for the two MFA listings it is inferred, as is the text "Login Profile for User <name> cannot be found." Without `UserName` the five that take one act on the calling user; a role session, which has none, is answered 400 `ValidationError` "Must specify userName when calling with non-User credentials", as `ListAccessKeys` answers it, and that too is inferred. So is the resource a denial of `ListVirtualMFADevices` names under `--iam-enforce enforce`, `arn:aws:iam::<account>:mfa/`. No recording covers any of them. `ListServiceSpecificCredentials` with `AllUsers` or `ServiceName` answers 501, and so does `DeleteLoginProfile` without `UserName` from the account root, where AWS needs an `AssumeRoot` session.
- AWS managed policies come from the catalogue shipped in `third_party/aws-managed-policies`, taken from the AWS Managed Policy Reference Guide on the date its `SOURCE.json` records: a policy AWS published later answers `NoSuchEntity`. Each has only its default version, dated the policy's `UpdateDate`; dates have minute precision; `PolicyId` is derived from the ARN; every one shows `IsAttachable` `true` and attaches, service-linked role policies included, though the IAM model documents `PolicyNotAttachable` for those and AWS's answer is unrecorded; and `ListPolicies` listing both kinds orders them by name regardless of case, then by ARN.
- `AssumeRole` refuses a role that does not trust the caller only under `--iam-enforce enforce`, where AWS always answers 403 `AccessDenied` (`sts/R15/06-assume-denied.json`). Under `off`, the default, such a role is assumed. Under `advise` it is assumed too, and the denial is journaled. Under `off` and `advise`, the account root may also assume a role, which AWS refuses. Its answer leaves out `PackedPolicySize`, `SessionTokenSize` and `SessionTokenUtilization`, which AWS sends even without a session policy, so an SDK reads them as unset (`sts/R15/06-assume-ok.json`).

## SSM Parameter Store

Real AWS was recorded for SSM on 2026-11-03 (`testdata/parity/ssm/`), and understudy answers as recorded except where an item below or the [coverage page](../coverage.md) says otherwise. The [SSM guide](ssm.md) shows each item below.

- AWS serves the legacy Query protocol, a POST with `?Action=GetParameter` in the query string and no `X-Amz-Target`, answering with the parameter (recorded in LocalStack's API Gateway SSM tests, 2024-07-12). understudy answers 501 `NotImplemented` naming the protocol, for every SSM operation, and answers a form-encoded POST with `Action` in the body the same way (AWS's answer to that form is unrecorded). Send the JSON 1.1 request the SDKs and the CLI send.
- AWS public parameters (`/aws/service/...`) and Secrets Manager references (`/aws/reference/secretsmanager/...`) answer 501 `NotImplemented` on every Parameter Store operation. Read the value from its own source, or store a copy under a name of your own.
- Parameter policies, `DataType` `aws:ec2:image`, an Advanced-tier SecureString and an `AllowedPattern` Go's RE2 cannot compile answer 501 `NotImplemented`; nothing is stored.
- AWS answers `AccessDeniedException` for a name under `/aws/service/` it does not publish (`ssm/SSM-02/05-public.json`); understudy answers 501 there.
- AWS's recording leaves three `Parameter Store Change` cases open, which understudy infers: `DeleteParameters` sends one `Delete` event per parameter it deletes, a parameter without a description sends `"description": ""`, and `UnlabelParameterVersion` sends no event. AWS emits these events on a best-effort basis; understudy sends every one.
- The default parameter tier is always Standard, since the service settings answer 501.
- `GetParametersByPath` and `DescribeParameters` list in name order across pages. AWS orders each page by name but not the listing as a whole (`ssm/SSM-19/01-default-page.json`, `ssm/SSM-20/01-default-page.json`); a client that reads every page sees the same set.
- AWS lists `InvalidLabels` and `TagList` in an order of its own; understudy lists refused labels in request order and tags in the order they were first set.
- A `{{...}}` value's refusal leaves out the value AWS's message quotes, since understudy never puts a parameter value in a message.
- Under `--iam-enforce enforce`, an identity policy that explicitly denies `kms:Encrypt` or `kms:Decrypt` on the default key `alias/aws/ssm` refuses the SecureString call, as it does for a customer managed key. AWS was recorded for the customer managed key only.

## Signatures

These apply to every service; S3's own refusals are under [S3 auth](#s3-auth).

- Under `--sigv4 verify`, SQS's JSON protocol refuses a request signed outside the 15-minute window with 403, as recorded (`sqs/R18/03-sqs-json-skew-16min.json`); its status for a wrong signature or an unknown key is not recorded, and understudy answers those 400, as DynamoDB does.
- Under `verify`, a header-signed request to a service other than S3 is not refused for leaving an `x-amz-*` header unsigned. AWS's answer for those services is not recorded, so understudy does not check. S3 refuses such requests, header-signed or presigned, as AWS does.
- A SigV2 presigned URL carries only its expiry instant, so it expires as intended only while the emulator clock stays at wall time; presign with SigV4 when a test moves the clock ([Signature verification](../configuration.md#signature-verification)).
- Under `verify`, a clock change takes effect for presigned URLs from the next whole second, so an admin answer can wait up to one second.
- The texts services other than S3 use for unsigned headers, expired session tokens and conflicting auth mechanisms are not recorded against AWS, so understudy's may differ.
