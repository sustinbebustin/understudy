# The clock

Every time-based behavior in understudy runs on one emulator clock. You can stop it, move it forward, or speed it up, so a test keeps AWS's real settings (a 30-second visibility timeout, a 15-minute delay, a 7-day deletion window) and still finishes in milliseconds.

The clock drives:

- SQS visibility timeouts, delays and retention
- SNS and EventBridge delivery retries
- Lambda batching windows and asynchronous retries
- EventBridge rule schedules, and EventBridge Scheduler schedules and their retries
- CloudWatch alarm evaluation
- DynamoDB TTL, log retention, and Secrets Manager and KMS deletion windows
- S3 Object Lock retention ([example](sdks.md#s3-sse-c-and-object-lock))
- S3 presigned URL expiry under `--sigv4 verify`; without `verify` a presigned URL never expires ([Signature verification](../configuration.md#signature-verification) covers SigV2 URLs)
- the timestamps the APIs return

## Commands

```sh
understudy clock now
understudy clock freeze
understudy clock advance 15m
understudy clock advance 90s --settle
understudy clock set 2026-12-31T23:59:00Z
understudy clock scale 60
understudy clock resume
```

| Command | Effect |
|---|---|
| `now` | Print emulator time and the mode: `running`, `frozen` or `scaled xN` |
| `freeze` | Stop emulator time |
| `advance D` | Move forward by a duration, firing every timer due on the way, in order |
| `set T` | Move forward to an instant; the clock never moves backwards |
| `scale F` | Run F emulator seconds per wall second, up to 10000 |
| `resume` | Run with wall time again, from the current emulator time |

`advance` and `set` print the timers they fired. With `--settle` they then wait until the work those timers started (deliveries, invocations) is done.

## A worked example

A message sent with a 15-minute delay, received 15 emulator minutes later:

```sh
understudy clock freeze
aws sqs create-queue --queue-name slow --attributes VisibilityTimeout=3600
aws sqs send-message --queue-url http://localhost:4566/000000000000/slow --message-body job-1 --delay-seconds 900
aws sqs receive-message --queue-url http://localhost:4566/000000000000/slow
understudy clock advance 15m
aws sqs receive-message --queue-url http://localhost:4566/000000000000/slow
```

The first receive returns nothing; the second returns `job-1`. Receiving it starts its one-hour visibility timeout, which `understudy clock advance 1h` ends.

An EventBridge `rate(5 minutes)` rule invokes its target once when it gets the target, as AWS fires a rate rule at its creation, then twelve more times when the clock advances an hour, each invocation stamped with its own due time; the journal lists thirteen:

```sh
aws events put-rule --name every-5m --schedule-expression 'rate(5 minutes)'
aws events put-targets --rule every-5m --targets Id=hello,Arn=arn:aws:lambda:us-east-1:000000000000:function:hello
understudy clock advance 1h --settle
understudy journal --kind invocation --since 1h
```

## EventBridge Scheduler

A Scheduler schedule fires on the same clock. `advance` delivers every fire it passes over, in order, each with its own `<aws.scheduler.scheduled-time>`, and a `cron()` is evaluated in the schedule's time zone. With the queue and role of [the Scheduler guide](eventbridge-scheduler.md#a-schedule-the-clock-and-the-messages-it-sent), on a clock frozen at 08:00:

```sh
aws scheduler create-schedule --name every-15m --schedule-expression 'rate(15 minutes)' --flexible-time-window Mode=OFF \
  --target '{"Arn":"arn:aws:sqs:us-east-1:000000000000:reminders","RoleArn":"arn:aws:iam::000000000000:role/scheduler-role"}'
understudy clock advance 1h --settle
```

```
2026-11-02T09:00:00Z frozen
fired 8 timer(s):
  scheduler.fire arn:aws:scheduler:us-east-1:000000000000:schedule/default/every-15m
  outbox.attempt 000000000000/us-east-1/23158754-81a6-47b9-b175-93f47b8471e9
  ...
settled: no tracked work is pending
```

A rate schedule without a start date fires once when it is created, so the queue then holds five messages.

Fires that come due while understudy is stopped are skipped after a restart or snapshot load, with an `advisory` in the journal. An application that builds an `at()` from its own wall clock sees it fire on emulator time. [EventBridge Scheduler](eventbridge-scheduler.md) has the details.

## CloudWatch alarms

A metric alarm is evaluated on the emulator clock: once a minute on the minute, every 10 seconds for a 10, 20 or 30-second period, and once an hour when its evaluation periods span more than a day. Creating an alarm does not evaluate it, so `describe-alarms` right after `put-metric-alarm` still shows the initial state. An alarm with an SNS or Lambda action notifies on each state change:

```sh
understudy serve --clock frozen@2026-10-30T12:00:00Z
```

```sh
aws sns create-topic --name alerts
aws sqs create-queue --queue-name alerts-inbox
aws sns subscribe --topic-arn arn:aws:sns:us-east-1:000000000000:alerts --protocol sqs \
  --notification-endpoint arn:aws:sqs:us-east-1:000000000000:alerts-inbox --attributes RawMessageDelivery=true
aws cloudwatch put-metric-alarm --alarm-name high-load --namespace App --metric-name Load \
  --statistic Sum --period 60 --evaluation-periods 1 --threshold 10 --comparison-operator GreaterThanThreshold \
  --alarm-actions arn:aws:sns:us-east-1:000000000000:alerts
aws cloudwatch put-metric-data --namespace App --metric-name Load --value 20
understudy clock advance 1m --settle
```

```
2026-10-30T12:01:00Z frozen
fired 2 timer(s):
  cloudwatch.alarm-evaluation arn:aws:cloudwatch:us-east-1:000000000000:alarm:high-load
  outbox.attempt 000000000000/us-east-1/95226da2-d5d3-4803-a6b0-ecb231ce5b92
settled: no tracked work is pending
```

The evaluation at 12:01 saw the point and moved the alarm to `ALARM` with AWS's reason text, and the notification is in the queue:

```sh
aws sqs receive-message --queue-url http://127.0.0.1:4566/000000000000/alerts-inbox \
  --query 'Messages[0].Body' --output text | jq -c '{AlarmName, NewStateValue, OldStateValue, NewStateReason}'
```

```
{"AlarmName":"high-load","NewStateValue":"ALARM","OldStateValue":"INSUFFICIENT_DATA","NewStateReason":"Threshold Crossed: 1 datapoint [20.0 (30/10/26 12:00:00)] was greater than the threshold (10.0)."}
```

Six more minutes are six more evaluations. The point leaves the alarm's evaluation range after six periods, as on AWS for a one-minute period, and with no data the default `missing` treatment goes to `INSUFFICIENT_DATA`:

```sh
understudy clock advance 6m --settle
aws cloudwatch describe-alarm-history --alarm-name high-load --history-item-type StateUpdate \
  --query 'AlarmHistoryItems[].[Timestamp,HistorySummary]' --output text
```

```
2026-10-30T12:07:00+00:00	Alarm updated from ALARM to INSUFFICIENT_DATA
2026-10-30T12:01:00+00:00	Alarm updated from INSUFFICIENT_DATA to ALARM
```

`set-alarm-state` holds only until the next evaluation recomputes the state, as on AWS. To keep a set state on a clock that runs, give the alarm `--treat-missing-data ignore` and no data.

An alarm with `--extended-statistic`, `--metrics`, a threshold metric, evaluation criteria or a wall-clock window is stored and never evaluated, and the journal says so with an `alarm-not-evaluated` advisory.

`set-alarm-state` still moves such an alarm and runs its actions, which is how to test what a consumer makes of its notification. For an alarm on `--metrics`, such as an error rate, the message's `Trigger` lists the alarm's queries as `Metrics` and has no `MetricName`, `Namespace`, `Statistic` or `Dimensions` of its own:

```sh
aws cloudwatch put-metric-alarm --alarm-name error-rate \
  --metrics '[{"Id":"e1","Expression":"m1/m2*100","Label":"ErrorRate","ReturnData":true},
    {"Id":"m1","MetricStat":{"Metric":{"Namespace":"AWS/Lambda","MetricName":"Errors","Dimensions":[{"Name":"FunctionName","Value":"orders"}]},"Period":60,"Stat":"Sum"},"ReturnData":false},
    {"Id":"m2","MetricStat":{"Metric":{"Namespace":"AWS/Lambda","MetricName":"Invocations","Dimensions":[{"Name":"FunctionName","Value":"orders"}]},"Period":60,"Stat":"Sum"},"ReturnData":false}]' \
  --evaluation-periods 1 --threshold 5 --comparison-operator GreaterThanThreshold \
  --alarm-actions arn:aws:sns:us-east-1:000000000000:alerts
aws cloudwatch set-alarm-state --alarm-name error-rate --state-value ALARM --state-reason 'testing the pipeline'
aws sqs receive-message --queue-url http://127.0.0.1:4566/000000000000/alerts-inbox --max-number-of-messages 10 \
  --query 'Messages[].Body' --output json | jq -c '.[] | fromjson | select(.AlarmName == "error-rate") | .Trigger'
```

```
{"Period":60,"EvaluationPeriods":1,"ComparisonOperator":"GreaterThanThreshold","Threshold":5.0,"TreatMissingData":"","EvaluateLowSampleCountPercentile":"","Metrics":[{"Expression":"m1/m2*100","Id":"e1","Label":"ErrorRate","ReturnData":true},{"Id":"m1","MetricStat":{"Metric":{"Dimensions":[{"value":"orders","name":"FunctionName"}],"MetricName":"Errors","Namespace":"AWS/Lambda"},"Period":60,"Stat":"Sum"},"ReturnData":false},{"Id":"m2","MetricStat":{"Metric":{"Dimensions":[{"value":"orders","name":"FunctionName"}],"MetricName":"Invocations","Namespace":"AWS/Lambda"},"Period":60,"Stat":"Sum"},"ReturnData":false}]}
```

That form is the one of AWS's SDK fixture and of public samples of such messages; no recording covers it, and [the differences page](differences.md#cloudwatch-and-cloudwatch-logs) says which of its details are inferred.

### Alarms on a queue's depth or age

An alarm on a queue's `ApproximateNumberOfMessagesVisible`, `ApproximateNumberOfMessagesNotVisible`, `ApproximateNumberOfMessagesDelayed` or `ApproximateAgeOfOldestMessage` needs no data put: each evaluation samples the queue as it stands at that minute, during an advance too. On a clock frozen at 2026-12-29T12:00:00Z:

```sh
aws sqs create-queue --queue-name orders-dlq
aws cloudwatch put-metric-alarm --alarm-name orders-dlq-has-messages \
  --namespace AWS/SQS --metric-name ApproximateNumberOfMessagesVisible \
  --dimensions Name=QueueName,Value=orders-dlq --statistic Maximum --period 60 \
  --evaluation-periods 1 --threshold 0 --comparison-operator GreaterThanThreshold \
  --treat-missing-data notBreaching
aws sqs send-message --queue-url http://127.0.0.1:4566/000000000000/orders-dlq --message-body stuck
understudy clock advance 10m --settle
aws cloudwatch describe-alarms --alarm-names orders-dlq-has-messages \
  --query 'MetricAlarms[0].[StateValue,StateReason,StateTransitionedTimestamp]'
```

```
[
    "ALARM",
    "Threshold Crossed: 1 datapoint [1.0 (29/12/26 12:00:00)] was greater than the threshold (0.0).",
    "2026-12-29T12:01:00+00:00"
]
```

An alarm on the age of the oldest message fires once the message has waited past the threshold, here five minutes, from the same start:

```sh
aws sqs create-queue --queue-name orders
aws cloudwatch put-metric-alarm --alarm-name orders-too-old \
  --namespace AWS/SQS --metric-name ApproximateAgeOfOldestMessage \
  --dimensions Name=QueueName,Value=orders --statistic Maximum --period 60 \
  --evaluation-periods 1 --threshold 300 --comparison-operator GreaterThanThreshold
aws sqs send-message --queue-url http://127.0.0.1:4566/000000000000/orders --message-body waiting
understudy clock advance 10m --settle
aws cloudwatch describe-alarms --alarm-names orders-too-old \
  --query 'MetricAlarms[0].[StateValue,StateReason,StateTransitionedTimestamp]'
```

```
[
    "ALARM",
    "Threshold Crossed: 1 datapoint [360.0 (29/12/26 12:05:00)] was greater than the threshold (300.0).",
    "2026-12-29T12:06:00+00:00"
]
```

The age counts seconds from when a message entered the queue it is in, so it restarts when a redrive or a message move task moves the message. Delayed and in-flight messages count. As on AWS, a standard queue leaves out a message received three times and not deleted; a queue with no other message reports 0.

The samples are ordinary data, one a minute, which `get-metric-data`, `get-metric-statistics` and `list-metrics` return. Reading a metric never samples it, so a queue no alarm names has no `AWS/SQS` data.

### Alarms on failed SNS deliveries

`AWS/SNS` `NumberOfNotificationsFailed` counts the deliveries of a topic that failed, as they fail. Here the subscribed queue does not exist, on a clock frozen at 2026-12-29T12:00:00Z:

```sh
aws sns create-topic --name orders
aws sns subscribe --topic-arn arn:aws:sns:us-east-1:000000000000:orders --protocol sqs \
  --notification-endpoint arn:aws:sqs:us-east-1:000000000000:orders-inbox
aws cloudwatch put-metric-alarm --alarm-name orders-not-delivered \
  --namespace AWS/SNS --metric-name NumberOfNotificationsFailed \
  --dimensions Name=TopicName,Value=orders --statistic Sum --period 60 \
  --evaluation-periods 1 --threshold 1 --comparison-operator GreaterThanOrEqualToThreshold \
  --treat-missing-data notBreaching
aws sns publish --topic-arn arn:aws:sns:us-east-1:000000000000:orders --message order-1
understudy clock advance 1m --settle
aws cloudwatch describe-alarms --alarm-names orders-not-delivered \
  --query 'MetricAlarms[0].[StateValue,StateReason,StateTransitionedTimestamp]'
```

```
[
    "ALARM",
    "Threshold Crossed: 1 datapoint [1.0 (29/12/26 12:00:00)] was greater than or equal to the threshold (1.0).",
    "2026-12-29T12:01:00+00:00"
]
```

The failure leaves the alarm's evaluation range after six periods, so `understudy clock advance 6m` brings the alarm back to `OK` at 12:07.

As on AWS, a delivery to an http or https endpoint counts every failed attempt, retries included, and one to a queue or function counts once, whether or not its message then reaches the subscription's dead-letter queue. A message a filter policy leaves out is no failure, and neither is a delivery to a host `sns.httpDelivery.allow` does not list, which understudy never sends. Every topic is counted, with or without an alarm; a topic with no failure has no data.

A retry that comes due inside an advance is made once the advance has reached its target. Its failure is stamped with the minute it was due, but the evaluations inside that advance have already passed. To see an alarm follow retries, advance in steps of a minute or less with `--settle`.

### What differs from AWS

- Those five are the only `AWS/*` metrics understudy publishes. An alarm on another, such as `AWS/SQS` `NumberOfMessagesSent`, sees only missing data, so with `--treat-missing-data breaching` it goes to `ALARM` at its first evaluation: `Threshold Crossed: no datapoints were received for 1 period and 1 missing datapoint was treated as [Breaching].` `put-metric-data` refuses `AWS/` namespaces, so test what such an alarm notifies with `set-alarm-state`.
- Data put without `--timestamp` is stamped with emulator time and always lines up with the alarm's windows. Data stamped with wall time does not when the clock is frozen, set or scaled: with the clock at 12:07 a point put with `--timestamp 2026-10-30T00:38:06Z` falls outside the window, and an alarm with `--treat-missing-data notBreaching` on that metric goes to `OK` over a value of 20 against a threshold of 10.

## Starting frozen

```sh
understudy serve --clock frozen@2026-01-01T00:00:00Z
```

`--clock frozen` freezes at the current time, and `--clock-scale 60` starts scaled instead. The variables are `UNDERSTUDY_CLOCK` and `UNDERSTUDY_CLOCK_SCALE`, and the [configuration file](configuration.md) keys `clock` and `clockScale`.

## From a test

The admin API takes the same operations as JSON, so any language can drive it:

```sh
curl -s -X POST http://127.0.0.1:4566/_understudy/v1/clock -H 'Content-Type: application/json' -d '{"op":"freeze"}'
curl -s -X POST http://127.0.0.1:4566/_understudy/v1/clock -H 'Content-Type: application/json' -d '{"op":"advance","by":"90s"}'
```

`op` is `freeze`, `resume`, `advance` (with `by`), `set` (with `to`, RFC 3339) or `scale` (with `factor`). Go tests use `admin.Client.ChangeClock`; see [SDKs](sdks.md#go-tests-with-understudytest).

## What a frozen clock does and does not stop

- Work that is due now still happens. SNS fan-out, S3 notifications, `PutEvents` deliveries, the first attempt of an asynchronous invoke and SQS-to-Lambda polling with no batching window all run on a frozen clock. Only work scheduled for later waits.
- Resources are final before the call that creates them returns, in every mode, so a frozen clock never leaves Terraform waiting for `Active`.
- Wall time still governs what the emulator cannot control: a running function's timeout and its `REPORT` durations, idle container reaping, injected latency, STS credential expiry and the SigV4 clock-skew check. Long polls end after their wait time in wall time too, so a client is never stuck on a frozen clock.
- Code inside a function that reads the system time sees wall time. A function that needs emulator time can read it from `GET /_understudy/v1/clock`, which function containers may call without a token. When an admin token guards the listener functions call (understudy in a container, or on Docker Desktop listening beyond loopback), the clock needs the token too (see [SECURITY.md](../../SECURITY.md)).
- While the clock is frozen or scaled, messages an SQS event source mapping is processing stay invisible until the invocation returns, so a scaled clock cannot make AWS's visibility timeout expire mid-invocation. With a running clock, visibility behaves as on AWS.

## Going back

The clock never moves backwards on its own. `understudy reset --clock` returns it to how `serve` started it, and loading a [snapshot](snapshots.md) restores the snapshot's time.
