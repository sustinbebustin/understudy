# The journal

understudy records every API call, every delivery between services, every Lambda invocation, every timer that fires and every injected fault, each with the event that caused it. An SNS `Publish` is the parent of the SQS `SendMessage` it caused, which is the ancestor of the Lambda invocation that received the message and of every call the function made. You can query the journal, follow it live, and print any causal tree.

## Querying

```sh
understudy journal --service sqs --since 10m
understudy journal --errors
understudy journal --kind delivery
understudy journal --operation lambda.Invoke
understudy journal --resource 'arn:aws:sqs:*:*:orders*'
understudy journal --principal arn:aws:sts::000000000000:assumed-role/worker/demo
```

`--principal` takes the ARN the call was made as: the account root, an IAM user, or an assumed-role session such as the one above. [`understudy iam usage`](policy.md) groups the same calls by role instead.

Each line is one event: its id, emulator time, kind, account and region, and a summary.

```text
36     2027-01-01T00:00:58.283071835Z  api-call       000000000000/us-east-1 sns.Publish ok
37     2027-01-01T00:00:58.283267095Z  timer-fired    -                      outbox.attempt 000000000000/us-east-1/99f6fe3b-...
39     2027-01-01T00:00:58.283267095Z  api-call       000000000000/us-east-1 sqs.SendMessage ok
40     2027-01-01T00:00:58.283267095Z  delivery       000000000000/us-east-1 sns-to-sqs orders -> orders-worker attempt 1 delivered
42     2027-01-01T00:00:58.638705835Z  delivery       000000000000/us-east-1 sns-to-sqs orders -> orders-worker attempt 0 filtered by {"kind":["order"]}
```

Filters combine. `--since` counts back in emulator time. `--limit N` keeps the newest N matches (1000 by default), asking the journal for them in one request. When older matches were left out, a notice on stderr says so, without counting them:

```text
showing the newest 2 matching events; raise --limit, narrow with --since, --service or --errors, or use --follow
```

`--output json` prints one JSON object per line, with the call's redacted input, its principal, the client's user agent and the request id.

| Kind | Recorded when |
|---|---|
| `api-call` | Any call, from a client or between services, with its outcome |
| `delivery` | A delivery attempt between services, by any of the [delivery mechanisms](faults.md#delivery-faults): delivered, filtered, retrying, dead-lettered, dropped or refused |
| `invocation` | A Lambda invocation ends: cold or warm, duration, outcome |
| `timer-fired` | A timer on the emulator clock fires |
| `state-change` | A resource changes state |
| `fault-injected` | A [fault rule](faults.md) fires |
| `clock-changed` | The [clock](clock.md) is frozen, resumed, scaled, advanced or set, or a reset returns it to how `serve` started it; `op` in the detail says which |
| `advisory` | Something AWS would do differently, such as deny a delivery its resource policy does not allow, or a request that is probably not what the client meant, such as an S3 one that looks [virtual-hosted under a name that is not a base domain](sdks.md#s3-at-a-host-name) |
| `unclaimed` | A request no service claimed, with why each routing rule declined it |
| `gap` | A stream consumer missed events: it fell behind, or resumed with `?after=` past events the journal has since dropped |
| `admin-action` | An admin call changed state: a reset, a snapshot saved or loaded, a [fault rule](faults.md) added or removed; `op` in the detail says which |
| `redrive` | SQS moved messages between queues: a receive past a queue's `maxReceiveCount` moved them to its dead-letter queue, or a step of a message move task moved them on. Its parent is that receive's `api-call` or the move task's `timer-fired`; the detail names both queues, the ids of the moved messages as the source queue held them, and the `reason` (`max-receive-count` with its `count`, or `move-task` with its `taskHandle`) |

An [SNS HTTP delivery](sns-http.md) goes to an endpoint rather than a resource, so its line names the endpoint's host and port, never its path or credentials. Its JSON detail adds an `http` member:

- `status`: the answer's status, left out when none came.
- `class`: how it was classed, `success` (any answer but a 429 or 5xx, which AWS counts as delivered), `retryable` or `refused`.
- `duration`: the wall time the exchange took, in nanoseconds, left out for an attempt a [fault rule](faults.md) answered.

```text
11     2026-10-26T23:44:17.764060058Z  delivery       000000000000/us-east-1 sns-to-http orders -> 127.0.0.1:9000 attempt 1 refused: egress: refused to send to 127.0.0.1:9000 (not-allowed): no entry of sns.httpDelivery.allow allows it; nothing was sent. To allow it, add "127.0.0.1:9000" or "127.0.0.1:*" to sns.httpDelivery.allow.
```

```json
{"from":"arn:aws:sns:us-east-1:000000000000:orders","to":"","endpoint":"127.0.0.1:8080","mechanism":"sns-to-http","attempt":1,"outcome":{"kind":"delivered"},"http":{"status":200,"class":"success","duration":876453}}
```

## From an error to its cause

SDK errors and logs carry the request id. Look the call up by it, or print the whole tree it belongs to:

```sh
understudy journal --request-id 4a64c9b0-4567-4bf6-b010-d11f382b93c7
understudy journal trace --request-id 4a64c9b0-4567-4bf6-b010-d11f382b93c7
understudy journal trace 36
```

```text
36     2027-01-01T00:00:58.283071835Z  api-call       000000000000/us-east-1 sns.Publish ok
  38     2027-01-01T00:00:58.283267095Z  advisory       000000000000/us-east-1 policy-would-deny: arn:aws:sqs:us-east-1:000000000000:orders-worker has no resource policy, which does not allow sns.amazonaws.com to call sqs:SendMessage ...
  39     2027-01-01T00:00:58.283267095Z  api-call       000000000000/us-east-1 sqs.SendMessage ok
  40     2027-01-01T00:00:58.283267095Z  delivery       000000000000/us-east-1 sns-to-sqs orders -> orders-worker attempt 1 delivered
```

A Lambda invocation's tree holds the calls the function made, and the `iam.ResolveRole` with which Lambda read the execution role before it started an environment, so a warm invocation has none:

```text
5      2027-01-01T00:00:05.428108971Z  api-call       000000000000/us-east-1 lambda.Invoke ok
  6      2027-01-01T00:00:05.428108971Z  api-call       000000000000/us-east-1 iam.ResolveRole ok
  7      2027-01-01T00:00:07.384007562Z  api-call       000000000000/us-east-1 sqs.GetQueueUrl ok
  8      2027-01-01T00:00:07.387137248Z  api-call       000000000000/us-east-1 sqs.SendMessage ok
  9      2027-01-01T00:00:07.399522463Z  api-call       000000000000/us-east-1 sts.GetCallerIdentity ok
  10     2027-01-01T00:00:05.428108971Z  invocation     000000000000/us-east-1 hello ok cold 1.122116063s
  11     2027-01-01T00:00:05.428108971Z  api-call       000000000000/us-east-1 logs.CreateLogGroup ok
```

The tree of an asynchronous invocation is the same, under the `lambda.Invoke` that queued it, except for Lambda's log writes: they are under the `lambda.async` timer that ran the attempt.

A function whose role was never created runs too, by default, and the read then shows in `understudy journal --errors`, once for each environment started ([Calls from inside a function](lambda.md#calls-from-inside-a-function)):

```text
26     2026-12-26T22:36:37.955221080Z  api-call       000000000000/us-east-1 iam.ResolveRole failed NoSuchEntityException 404 request-id 0d705eaf-9fa2-44cf-a346-4d6a05e9e789
```

## Comparing two runs

`trace --canonical` prints the tree in a form a test can assert on: positions in place of event ids, siblings in a fixed order, and no wall times, durations or request ids of calls. Where an error message quotes the request id of another service's refusal, it prints `<request-id>`.

```sh
understudy journal trace 36 --canonical
understudy journal trace 36 --canonical --output json
```

For two runs to print the same tree, as text and as JSON:

- Start both servers with the same `--seed`, a frozen clock and the same address ([Configuration](configuration.md#common-setups)).
- Send the same calls in the same order, and run `understudy settle` after each call that starts deliveries, before the next one.

Without them the tree can differ, because it keeps each call's input and the emulator time of each event:

- Without a seed, the ids inside the inputs differ, such as the event id in a message EventBridge sent; on a running clock, the times do.
- Without settling, a call races the deliveries still running for the next id, so its own can differ, and so can what is made from it: a message id, the suffix of a new secret's ARN, or the `x-amz-request-id` an S3 notification repeats in its body.
- Those values also decide the order of siblings of the same kind, operation and resource, so two sends to one queue, one failed and one not, can then swap places in the text form too.

Even with them, some values can differ:

- What the client makes up: the token an SDK sends when you pass none, such as the `ClientRequestToken` of `CreateSecret`, and the AWS CLI's user agent, which names the CLI session.
- The `Signature` and `SigningCertURL` of an SNS notification, which show in the JSON form when a subscription does not use raw message delivery: the signing key is never seeded.
- The id of a fault rule added without `--id`.
- The timer id in the tree of a `lambda.async` timer, when a delivery queued the invocation: it holds the request id of the delivery's `Invoke`.
- Ids drawn by work whose order follows wall time: Lambda functions running at the same time, and deliveries a latency rule holds.

This is what is known to differ, not a promise about everything else.

## Following

```sh
understudy journal --follow --service sqs
understudy journal --errors --follow --output json
```

`--follow` prints the matching events, then new ones as they happen, until interrupted. A consumer that falls behind gets a `gap` event and never slows the emulator down.

## Over HTTP

```sh
curl -s 'http://127.0.0.1:4566/_understudy/v1/journal/events?kind=delivery&limit=1'
```

| Path under `/_understudy/v1` | Answers |
|---|---|
| `/journal/events` | The events matching the CLI's filters, given as query parameters, paged with a cursor. With `tail=N`, the newest N matches in one page, oldest first |
| `/journal/stream` | NDJSON as events are recorded, resumable with `?after=<event id>` |
| `/journal/traces/<id>` | A causal tree, or with `?canonical=1` the form [two runs agree on](#comparing-two-runs) |

Go tests use `admin.Client.JournalEvents`, `JournalTail`, `JournalStream`, `Trace` and `CanonicalTrace`.

```sh
understudy reset --service sqs
curl -s 'http://127.0.0.1:4566/_understudy/v1/journal/events?kind=admin-action&tail=1'
```

```json
{"events":[{"id":1,"cause":{"trace":1},"at":"2026-10-26T21:33:13.757529331Z","wall":"2026-10-26T21:33:13.757529701Z","scope":{"partition":"","account":"","region":""},"kind":"admin-action","detail":{"op":"reset","services":["sqs"]}}]}
```

The [web UI](ui.md) follows the journal this way: it opens the stream, then asks for the newest 500 events, and shows each event once.

## Retention and privacy

The journal is a ring of the newest 100,000 events or 128 MiB, whichever fills first (`journal.capacity` and `journal.maxBytes` in the [configuration file](configuration.md)). Set `journal.file` to append every event to an NDJSON file as well. The journal is history, not state: a snapshot leaves it out unless saved with `--include-journal`.

Inputs are redacted from the AWS models' `sensitive` traits before they are recorded: a secret value appears as `"SecretString":"[redacted]"`, and signatures and session tokens are never stored.

A Step Functions execution's status change event holds its input, output, error and cause, so the journal redacts the whole detail in the `eventbridge.PutServiceEventInternal` record that puts it on the bus. The `state-change` event of the execution's end shows its status, and the record's input still names the execution:

```json
{"Source":"aws.states","DetailType":"Step Functions Execution Status Change","Detail":null,"SensitiveDetail":"[redacted]","Resources":["arn:aws:states:us-east-1:000000000000:execution:m:189a0165-0cf0-417a-b460-88adf2ede0b4"]}
```

Only the journal's copy is redacted: rules and targets receive the event in full. The events of other services, such as an S3 object's, are journaled with their `Detail`.

Redaction is per member and does not follow a value. When a rule sends that event to a queue, or a function passes its input to `sqs:SendMessage` or `sns:Publish`, the journal records the data in that call's `MessageBody` or `Message`, which AWS's models do not mark `sensitive`.
