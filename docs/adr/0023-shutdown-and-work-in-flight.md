# ADR 0023: The shutdown order and what a stop does to work in flight

Status: accepted, 2026-12-30.

## Context

`Server.Serve` shuts down gracefully when its context ends, which SIGINT and SIGTERM cause (`internal/server/server.go`, `cmd/understudy/main.go`). The order of that shutdown was written in the package comment of `internal/server` and in no ADR. Four ADRs each hold a piece of it: how much the last checkpoint may have to flush (ADR 0009, amendment 2026-12-28 on blobs), the deadline of the journal file's close (ADR 0007, second amendment of 2026-11-11), that a write DynamoDB Local does not answer ends before the shutdown cuts it off (ADR 0014, amendment 2026-12-29), and that an outbox attempt makes no further call once the kernel stopped (ADR 0015, second amendment of 2026-12-24). None gives the order, or says what a stop does to a function that is running.

The order removes the Lambda environments before it stops the kernel. So the kernel still runs, and still commits, while functions are being cut short. Step Functions told an invocation the stop cut short from one that failed by the context of its tracked work, which ends only with the kernel. That context was still live, so the `Lambda.ServiceException` the stop itself caused was applied as the task's failure: the execution failed, or its `Catch` ran, or a `Retry` attempt was spent, and its status change event went out. Under `--persist` the last checkpoint saved that. A crash did better: a restart that finds the task in flight in the last checkpoint invokes the function again.

AWS has no counterpart, since stopping the emulator is not an AWS event. The contract is understudy's own, and the `StartExecution` coverage note states it.

## Decision

The order stays, and the kernel says when a stop has begun.

### The order

`Server.shutdown` runs these steps, each after the one before it has returned:

1. `Kernel.BeginStop` marks the kernel as stopping. Nothing stops yet.
2. Readiness drops, every request's context ends, so parked long polls end at once, and the listeners close. Requests in flight get 5 s (`shutdownGrace`), and those still running then are cut off.
3. The background work stops and is waited for: the pool's watch, the checkpoint loop, the sweep of what earlier runs left and the background start of DynamoDB Local. It stops before the containers go, so that a DynamoDB Local start it began is stopped with the container and does not launch after it.
4. The Lambda environments and DynamoDB Local are removed, with 40 s for the orderly removal (`drainTimeout`) and 10 s for a last sweep of what it left (`removeOwnTimeout`, both in `internal/server/wire.go`). A container create that Docker has not answered is waited for 30 s from the end of its start (`CreateTimeout`, `internal/service/lambda/launcher` and `internal/service/dynamodb/ddblocal`), and what it may have made is then removed by name. A test in `internal/server/containers_test.go` keeps at least 10 s of the 40 for that. The 10 s hold when the create's 30 s start with the drain. They do not when something before it in the step spends the time: a DynamoDB Local start is stopped only after Lambda's environments are gone, and idle environments are removed before Lambda's starts are ended, so on a daemon that answers neither, a create can still be unanswered when the drain ends. The shutdown then reports the error, and a container Docker finishes creating after the last sweep stays until the next `serve` or `understudy cleanup`. The kernel still runs. `Execution.Close` (`internal/service/lambda/invoke.go`) starts no invocation from then on and ends those running.
5. The kernel stops. `Kernel.Run` ends the context of all tracked work and returns once all of it has returned.
6. Under `--persist` the last checkpoint is written.
7. What the server opened is released, the journal last, so that it records the rest closing. The ready file is removed.

### The mark

- `Kernel.BeginStop` sets a mark and stops nothing, and `Kernel.Stopping` reads it (`internal/kernel/kernel.go`). The mark is one atomic value and is never cleared: a kernel runs once.
- The server sets it first, before the listeners close, not just before the environments go. Once the listeners are closed a function's calls to understudy fail, and a function that fails on one has failed by the stop's doing as much as one whose environment was removed.
- `Kernel.Run` sets it again when its context ends, before it ends the context of any tracked work. Work that sees its context end therefore also sees the mark, and a kernel that runs without the server is covered (`TestStoppingIsMarkedBeforeWorkEnds`, `internal/kernel`).
- The mark states a fact and decides nothing. Its reader decides: work that would save a function's failure as the function's own leaves its state as it was, for `Rearm` to start again.

### Step Functions reads the mark

- From the mark on, `onInvoke` (`internal/service/sfn/task.go`) starts no Lambda task, since Lambda would refuse a synchronous invocation or cut it short. A task with `InvocationType` `Event`, which Lambda would only queue, is held back too. The task stays in flight in state.
- A failed answer that arrives once the mark is set is discarded whole, a Lambda service error and a function error alike. It adds no history event, runs no `Catch`, spends no `Retry` attempt and sends no status change event.
- A result is applied whenever it arrives, also after the kernel's context has ended. `Run` waits for tracked work, and shutdown waits for `Run` before the last checkpoint, so the checkpoint holds the result.
- After a restart under `--persist`, `Rearm` arms the `sfn.invoke` timer of every task in flight (`internal/service/sfn/stateful.go`), and the function is invoked again from the start.
- The mark does not replace the claim an invocation holds on its task. An answer whose execution a reset, a load or the retention expiry dropped is still dropped, at the latest inside the cell write, a result included (`TestStoppingDropsTheAnswerOfAnExecutionAResetDropped`, `internal/service/sfn`).
- Step Functions is the only reader (until the amendment of 2026-12-30). The outbox's `attempt.overtaken` (ADR 0015) still learns that the kernel stopped from the attempt's own context.

## Alternatives considered

- Stop the kernel before the environments are removed. The old check would then have held, since the context of the task's work ends with the kernel. But the removal starts work the kernel has to run: an environment's last log lines are delivered as tracked work (`startDelivery`, `internal/service/lambda/logs_delivery.go`), which a stopped kernel no longer starts. And an invocation made by tracked work ends with that work's context (`outliveCaller`, `internal/service/lambda/invoke.go`), so a function that would have finished before its environment went would lose its result.
- Set the mark just before the environments are removed. A function can fail sooner than that: from the closed listeners on, on its next call to understudy.
- A distinct Lambda error for an invocation the stop refused or ended. It covers those invocations and not a function that fails on a refused call, and it gives every caller of Lambda an error AWS does not have.
- Discard only `Lambda.ServiceException`. It misses a function that failed on a refused call or in a dying runtime, and that answer cannot be told from an error of the function's own.
- Discard every answer from the mark on. A function that finished would run again for nothing.

## Consequences

- A stop gives a Step Functions Lambda task at-least-once, as a crash and a snapshot load do. The function is invoked again from the start, so it can do its work twice (`docs/guide/snapshots.md`).
- A function that really fails while understudy stops is invoked again after the restart. Its failure cannot be told from one the stop caused.
- A function that catches its refused call and returns a value has a result, and the result is kept. Nothing tells it from any other.
- `Run` has no deadline of its own. It returns when all tracked work has, which is what lets a late result reach the checkpoint.
- Other callers of Lambda can read the mark, and none does (until the amendment of 2026-12-30). A message whose function the stop ended under an SQS event source mapping has spent a receive, and so has one the mapping's poller receives while Lambda already refuses invocations. It returns to the queue when its visibility timeout ends, or goes to the dead-letter queue if that was the last receive `maxReceiveCount` allows (`docs/guide/snapshots.md`). Closing that for a function the stop ended means taking back a receive SQS has already counted, which the mark alone does not do. Lambda's asynchronous queue and its stream mappings do not read the mark either, so a function error during the stop counts there as any other.
- A result applied after the kernel's context has ended still puts its status change event on the bus (`TestShutdownKeepsAResult`, `internal/service/sfn`). A delivery that event causes is an outbox insert, so the checkpoint saves it and `Rearm` attempts it after the restart (ADR 0015, amendment 2026-10-08); a probe test that is not kept showed such a delivery made once, after a load. An event queued behind it at that moment is not sent: the rest of the queue is left to tracked work (`drain`, `internal/serviceevent/queue.go`), which the kernel no longer starts, and the queue is in no snapshot. That needs a second execution to end in the kernel's last moments, and is read from the code, not reproduced.

## Amendment 2026-12-30: Lambda's asynchronous queue and event source mappings read the mark

This replaces two statements above: that Step Functions is the only reader of the mark, and the consequence that other callers of Lambda can read it and none does.

That consequence named the messages a mapping's poller receives while Lambda refuses invocations without their number. A refused batch had the poller step again at once, so it received as fast as it could from the moment Lambda closed until the kernel stopped, which is as long as DynamoDB Local takes to be removed. With 1,000 messages waiting, a batch size of 5 and `maxReceiveCount` 1, one clean stop put 980 messages in the dead-letter queue, 975 of which their function never saw; with DynamoDB off it was 20. At `maxReceiveCount` 3 none is dead-lettered by one stop, but each has spent a receive and is hidden for its visibility timeout.

- From the mark on, no step of an event source mapping's poller starts (`onPoll`, `internal/service/lambda/esm_runtime.go`), and an SQS step already under way makes no further receive (`receive`, `esm_batch.go`). Pollers keep the same rule while a drain holds invocations.
- The batch an SQS step has already received keeps its spent receive. When the stop cuts its invocation short, or it still waits for its batching window, its messages return to the queue after their visibility timeout or go to the dead-letter queue. SQS has no operation that takes a receive back, and at-least-once delivery allows the loss. A batch whose function finishes during the stop is deleted.
- For a stream mapping a read costs nothing, since only a success or a discard moves its checkpoint. So it needs no check of its own before a read. A batch that fails after the mark is not discarded, whatever its `MaximumRetryAttempts` (`failStream`, `esm_stream_poller.go`): its checkpoint stays, and the next start reads and invokes it again, with its retries counted from zero, as after any restart. Under `ReportBatchItemFailures` the records before the lowest reported one are a result, and the checkpoint moves past them.
- No asynchronous attempt starts from the mark on (`onAsync`, `async.go`). An attempt that ends after it with a function error, or that was cut short or refused, leaves the event exactly as it was queued. A success, and an event that can never run, settle as ever.

Alternatives rejected:

- Give the poller a backoff after a refused invocation. It bounds the loss and still spends receives on messages nobody will process.
- Set the messages' visibility timeout to 0 when the stop ends their batch. They return at once, but the receive stays counted, so `maxReceiveCount` 1 still dead-letters them.
- An internal SQS operation that uncounts a receive. AWS has none, so queue state would hold a transition no AWS queue makes, for the one batch in flight.
- Treat an asynchronous failure during the stop as a throttle, which requeues the event. The requeue adds to its backoff, and one whose next attempt would come at its maximum age is discarded with `EventAgeExceeded`. An attempt that was only cut short was discarded that way before.

Consequence: a function that really fails while understudy stops is attempted once more than its configuration allows, as a Step Functions task is.
