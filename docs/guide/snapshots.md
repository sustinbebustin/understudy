# Snapshots and persistence

understudy's whole state saves to one archive: every resource in every service, account and region, object bodies and Lambda code, the clock, the fault rules, and the positions of the seeded identifier streams. Load it to return to that moment. The archive is deterministic, so the same state written by the same build gives the same bytes: you can commit snapshots as test fixtures and diff them.

## Save, load, inspect, diff

```sh
understudy snapshot save before.tar
aws sqs create-queue --queue-name extra
understudy snapshot save after.tar.gz
understudy snapshot diff before.tar after.tar.gz
understudy snapshot load before.tar
```

A name ending in `.gz` or `.tgz` is gzipped. `--include-journal` adds the [journal](journal.md), which is history and left out by default.

`inspect` prints the manifest without loading anything:

```text
writer        understudy dev
models        api-models-aws@1cfdfb4bb9ea858e65623e66d73af04bec353201
format        archive format version 0
clock         2027-01-01T00:01:35.021498914Z running
seed          none
journal next  52
blobs         embedded
late data     dynamodb
fault rules   saved in the archive
journal       not saved
sections      6
  services/iam/000000000000.json  v1  sha256:808513a96fbf  0 blob(s)
  services/s3/buckets/demo-bucket.json  v1  sha256:0ad7ef8f4211  2 blob(s)
  ...
```

`diff` compares two archives section by section and prints each resource-level change:

```text
+ services/sqs/000000000000/us-east-1.json /data/queues/extra: {"attributes":{...},"name":"extra"}
```

Two saves with calls between them also differ in the manifest's counters, which are not resource state: `manifest.json /journalNext`, the id the journal assigns next, and under `serve --seed` the `manifest.json /positions/<stream>` of each identifier stream the calls drew from. `diff` adds a `note:` line explaining each.

`diff --normalize` masks what differs between two runs of one workload (request ids, receipt handles, wall times, hosts, accounts, event ids, `journalNext`), so two runs of a seeded test should show no differences. It keeps the stream positions, which one seed and one workload reproduce. The wall times include `manifest.json /cutWall`, the wall time a `serve --persist` checkpoint records and `snapshot save` does not, so two checkpoints of the same state compare equal:

```text
$ understudy snapshot diff a.snapshot b.snapshot
~ manifest.json /clock/at: "2026-11-13T20:13:56.916283974Z" -> "2026-11-13T20:14:02.15004406Z"
~ manifest.json /cutWall: "2026-11-13T20:13:56.916360254Z" -> "2026-11-13T20:14:02.15020598Z"
$ understudy snapshot diff --normalize a.snapshot b.snapshot
the archives are identical
```

Loading replaces all state, stops running Lambda environments, and sets the clock to the snapshot's time, even if that is earlier. It leaves the journal as it is: the journal is history, not state (`docs/ARCHITECTURE.md` 10). DynamoDB tables are exported through DynamoDB Local when the snapshot is saved and re-created from the archive when it is loaded.

Work the archive holds goes on as soon as it is loaded. A message visible in a queue with an event source mapping reaches its function, and a Lambda invocation that was running for a Step Functions task or an asynchronous invoke when the snapshot was saved runs again from its start; `understudy settle` after the load waits for them. A message that was in flight at the save returns to its queue when its visibility timeout ends, counted from its receive before the save.

Text a request stored that is not UTF-8, such as a Latin-1 byte in a parameter value, is saved with U+FFFD in place of each invalid byte. Of two entries of one map, such as two tags, whose keys become equal that way, one is kept. A running Step Functions execution goes on after the load with the replaced text.

An archive is capped at 1 GiB, counted decompressed. A save that would pass the cap is refused with nothing saved, and a larger archive is refused on load, at start or under `--persist`. Raise the cap up to 4 GiB with `serve --snapshot-max-bytes` (`UNDERSTUDY_SNAPSHOT_MAX_BYTES`, file key `snapshotMaxBytes`).

## Snapshots as fixtures

Build an expensive state once (a Terraform apply, a seeded dataset), save it, and start every test run from it:

```sh
understudy serve --load-snapshot fixtures/base.tar
```

or load it between tests with `understudy snapshot load`. A client that is still writing when the load runs, overwriting or deleting the fixture's objects, does not fail the load. The load does not hold that client's requests back, though: one that arrives while the state is being replaced can be answered that its resource does not exist (`NoSuchBucket` for a `PutObject` to a bucket both states hold), and one that arrives after the load changes the loaded state. An item written to a DynamoDB table while the load replaces it can be in the table and not in its stream; writes after the load stream as usual. Stop what writes before the load when a test needs the fixture exactly.

The archive format is version 0 until the first release. An archive whose service sections were written by a schema version this understudy does not read is refused with a message naming the versions, never loaded wrongly. DynamoDB, Lambda and SES also read the sections some earlier versions wrote, so their saved state survives an upgrade.

## Persistence across restarts

Persistence is off by default. With `--persist`, understudy keeps its state in a directory and restores it at the next start:

```sh
understudy serve --persist ./.understudy
```

It writes a checkpoint every 30 seconds of wall time while state changes (`--persist-every`) and on a clean shutdown, so a crash loses at most that interval. Object bodies, stream records and the like are on disk before a checkpoint names them; when the disk refuses one, the log gets a warning and the checkpoint writes it again. If the disk refuses it once more the checkpoint fails, also with a warning, the last saved state stays, and the next checkpoint tries again. A change is anything a restart restores: resources, fault rules, the clock's mode or a frozen clock's time, a seeded id draw, or a journaled event, so any API call counts, read-only ones included. Emulator time passing on a running or scaled clock, and an advance of one, are not changes on their own: an idle server writes nothing, and such an advance is saved with the next change or at shutdown. On a restart, a running clock keeps its offset from wall time at the last checkpoint, so an `understudy clock advance` survives however long the server was stopped; a frozen clock holds its time, and a scaled one resumes from its saved time. `snapshot load` keeps the archive's time in every mode. The directory is locked while a server uses it. Under `--persist`, DynamoDB Local keeps its tables in the same directory. It writes them as they change rather than at checkpoints, so after a crash understudy and DynamoDB Local can disagree about a table created or deleted since the last one: a created table keeps its items but loses its tags, TTL setting and stream until you delete it and create it again, and a deleted one is gone though `understudy resources` still lists it.

A stop ends the Lambda functions that are running, and most work that waits on one has its function invoked again from the start after the restart, so the function can do its work twice:

- A Step Functions execution is still `RUNNING`, with no failure in its history.
- An asynchronous invocation is still queued, with no retry spent and nothing sent to its on-failure destination or dead-letter queue.
- A batch of a Kinesis or DynamoDB stream mapping is read again from the mapping's checkpoint, and is not discarded.

A function that fails while understudy stops counts as ended by the stop, because it may have failed on a call understudy no longer answered. A function that returned its result before the stop reached it is not invoked again.

An SQS event source mapping receives nothing more once the stop begins, so a backlog stays in its queue. The batch it had already received is the exception: it has spent a receive, and SQS has no way to take one back. A message whose function the stop ended, or that was waiting for its batching window to close, returns to the queue when its visibility timeout ends, and goes to the dead-letter queue if that was the last receive `maxReceiveCount` allows. With a `maxReceiveCount` of 1, each stop can dead-letter such a batch though its function never failed.

With persistence on, `--on-server` saves to and loads from the server's own `<dir>/snapshots/`, which avoids sending the archive over the connection:

```sh
understudy snapshot save fixtures/a.tar --on-server
understudy snapshot load fixtures/a.tar --on-server
```

`GET /_understudy/v1/snapshots` lists the archives there (`admin.Client.Snapshots` in Go); without `--persist` it answers `503`:

```sh
curl -s http://127.0.0.1:4566/_understudy/v1/snapshots
```

```json
{"snapshots":[{"path":"fixtures/a.tar","bytes":3072,"modified":"2026-10-26T21:33:34.758371515Z"}]}
```

After a crash, `understudy cleanup --persist ./.understudy` removes the containers the crashed server left; it refuses while a server is still running there.

## Resetting

```sh
understudy reset
understudy reset --service sqs --account 111111111111 --region eu-west-1
understudy reset --clock --faults
```

A reset drops state, all of it or for the services, accounts and regions named, and keeps the clock and fault rules unless `--clock` or `--faults` is given. It is faster than a restart: pulled images stay, and DynamoDB Local keeps running with its tables dropped.

The deliveries understudy accepted and has not made yet, such as an SNS fan-out still on its way to its queues or a delivery waiting for a retry, are state too, held under the service name `outbox`. A reset of everything drops them and none is attempted afterwards, so a queue created after the reset under a name used before it receives nothing from before it. CloudWatch stores nothing about them after the reset either: no point of `AWS/SNS` `NumberOfNotificationsFailed` for a delivery that failed before it, and no `Action` history item of an alarm's notification. You do not need to settle first:

```sh
aws sns publish --topic-arn arn:aws:sns:us-east-1:000000000000:orders --message before-the-reset
understudy reset
aws sqs create-queue --queue-name work
understudy settle
aws sqs get-queue-attributes --queue-url http://127.0.0.1:4566/000000000000/work --attribute-names ApproximateNumberOfMessages
```

```json
{
    "Attributes": {
        "ApproximateNumberOfMessages": "0"
    }
}
```

A Lambda invocation still running when the reset arrives finishes first, and its log lines go with the state it ran in: `/aws/lambda/<function>` does not come back. `understudy reset --service lambda` keeps the log groups, those lines included. A reset that covers Lambda removes the function containers of the accounts and regions it names before it answers, the one of an invocation it waited for included: `docker ps --filter label=understudy.dev/function` lists none of them afterwards.

A reset or a snapshot load that arrives while understudy is still taking in the deliveries of an earlier call, such as a publish to a topic with hundreds of subscriptions, waits for the rest, so they are dropped with the others. The wait ends after 5 seconds, which takes clients that publish without a pause: the reset or load then goes on, the server logs `the state was replaced before the effects of earlier writes, such as deliveries, had run` with the count, and those deliveries can reach the new state.

A reset that leaves Lambda out does not wait for it. After `understudy reset --service sfn` a function that a Step Functions Task invoked runs on, and its answer is dropped with the execution that invoked it: an execution started after the reset under the same state machine and execution names invokes the function itself and takes that invocation's result.

Two limits. A delivery to a queue, topic, event bus, bucket or state machine either took effect before the reset, and was dropped with the rest of the state, or does not happen; one a latency [fault rule](faults.md) is still holding does not happen. The exception is an event S3, Parameter Store or a CloudWatch alarm sends to the default event bus while a latency rule holds `eventbridge.PutServiceEventInternal`: it reaches the bus when the hold ends, and an EventBridge rule created after the reset receives it. But work a delivery has already started outside understudy's state is not recalled: an HTTP POST to an `http` or `https` subscription that is on the wire when the reset arrives still reaches its endpoint, and nothing is retried or dead-lettered for it. And `--service` resets only the services named: `understudy reset --service sqs` leaves the deliveries pending into SQS, which are then attempted against the queues that exist when they fall due. Name `outbox` as well, `understudy reset --service sqs --service outbox`, to drop them; CloudWatch, which that does not name, keeps its alarms and metrics, but a delivery that ended just as the reset arrived can be missing its `NumberOfNotificationsFailed` point or `Action` history item, with nothing logged. `understudy resources --service outbox` lists what is pending.

A snapshot load replaces state the same way: the deliveries pending before the load are not attempted after it, and those the archive holds are.

## Treat archives as secrets

A snapshot or a `--persist` directory holds everything needed to read every secret and object understudy stores, including KMS key material. Keep them out of public places when they hold real-looking data.
