// Package outbox is the delivery engine: a Stateful outbox cell that makes
// delivery attempts on the emulator clock, routes failures to dead-letter
// queues and runs each attempt through kernel.Invoke, or through
// internal/egress for an HTTP endpoint (ARCHITECTURE.md 16, ADR 0015).
//
// # Lifecycle of a delivery
//
// A Deliver effect reaches Outbox.Deliver after the source cell unlocks and
// before the source call returns, so an accepted delivery is state from
// then on. Enqueue inserts an Entry into the cell of the target's account
// and region and arms its TimerAttempt timer at the acceptance instant.
// When the timer fires, the attempt runs as kernel.DeliveryAttempt work,
// which Settle counts:
//
//  1. Delivery-phase fault rules apply; a Drop ends the delivery with no
//     attempt, a Delay holds it for wall time, and an http-status or
//     http-timeout rule answers an HTTP attempt without its endpoint. They
//     are evaluated when the timer fires, before the work starts, so
//     attempts due together hit NextN budgets and seeded Probability draws
//     in firing order. The attempt then joins the sequencer, which runs
//     attempts one at a time in that order, so the request-phase rules and
//     seeded ids of their target calls follow it too.
//  2. When a PolicySource is set, access.Advise checks the target's stored
//     resource policy and a would-deny becomes a journal Advisory; the
//     attempt is made anyway. An events-to-events delivery is not checked:
//     AWS authorizes an event bus target through its RoleArn or the bus
//     policy's grant to the sender account (eventbridge-buses.md 6.2, 6.3),
//     not a grant to events.amazonaws.com. Nor is a Lambda delivery, which
//     AWS authorizes as the function's execution role. Before an
//     events-to-events or events-to-states delivery that runs as its
//     target's RoleArn, the role's trust in events.amazonaws.com is asked;
//     a refusal is dead-lettered with FAILED_TO_ASSUME_ROLE
//     (iam-enforcement-surfaces.md 8.4).
//  3. The target operation (SQS SendMessage, Lambda Invoke, SNS Publish,
//     EventBridge PutEvents, Step Functions StartExecution, S3 PutObject)
//     runs through kernel.Invoke as the delivering service principal, or
//     the role Request.As names, with the mechanism's Via, admitted
//     at the due instant. An HTTP endpoint is POSTed to through the
//     egress client of Options.Egress instead. A Lambda delivery (an
//     asynchronous invocation's record or dead letter, Request.Sender) runs
//     as the function's execution role, and lambda-to-s3 checks the bucket
//     with HeadBucket before the PutObject (lambda-destinations-layers.md
//     2.5, 11.3.2). It never calls a FIFO queue or topic, which Lambda does
//     not deliver to (2.2, 5.1); it makes one attempt, and an undelivered
//     one is Dropped with the metric AWS counts it in,
//     DestinationDeliveryFailures or DeadLetterErrors (4.6, 5.4).
//  4. Success removes the entry. A server-side failure (a retryable or
//     throttling error, a server fault, a 5xx or a 429) is retried on the
//     request's policy; a client-side failure (QueueDoesNotExist,
//     ResourceNotFoundException, any other 4xx) is not (sns.md 7.1). An
//     exhausted or client-side failure goes to the dead-letter queue when
//     one is set and is dropped otherwise. An operation understudy does
//     not implement drops the delivery with its message. An HTTP endpoint's
//     429, 5xx or failed exchange is retried and any other non-2xx answer
//     is permanent (sns-http-delivery.md 6.1); a request egress refuses,
//     or any request with no egress client, ends Refused, never retried or
//     dead-lettered (7.3).
//  5. A journal.Delivery event records the attempt with the source call as
//     its parent; an HTTP attempt's event carries its exchange: the status,
//     the class and egress's wall time.
//  6. A delivery that carries a delivery.AlarmAction, a CloudWatch alarm's
//     SNS notification, is reported to Options.Alarms once it has ended,
//     after the write that removed its entry, so CloudWatch can write its
//     Action history item (AlarmReporter; ADR 0015 amendment of
//     2026-11-13).
//  7. A failed SNS delivery is reported to Options.Notifications, after the
//     write that recorded the attempt, so CloudWatch can count it: each
//     failed attempt at an HTTP endpoint, and the last at any other
//     (NotificationReporter; ADR 0015, second amendment of 2026-12-29).
//
// # Decisions the architecture leaves open
//
// Construction is two-phase, New then Bind, because the kernel takes its
// DeliverSink in kernel.New and the outbox needs that kernel for timers,
// tracked work and Invoke. Bind also takes the fault stage, which the
// kernel does not expose, and the PolicySource, which is built from
// services constructed after the kernel.
//
// The retry policy is persisted beside the request as a policyRecord,
// because delivery.EventBridgeTarget holds a time.Duration, which has no
// JSON form.
//
// Entries are partitioned by the target's scope: every target ARN names an
// account and region (an S3 bucket source does not), the attempt runs
// there, and a reset of an account drops the deliveries pending into it.
// An S3 object and an HTTP endpoint name no ARN with a scope, so their
// deliveries are partitioned by the source's.
//
// Retry delays count from the failed attempt's due instant, never from when
// its goroutine ran, so a retry storm lands on the same instants however an
// Advance interleaves with the attempts. An HTTP attempt's delay counts from
// its end (sns-http-delivery.md 6.3, inferred): the due instant plus the
// wall time its exchange took, scaled by the clock's mode, which on a
// frozen clock is the due instant itself. The schedules:
//
//   - SNSManaged follows sns.md 7.2 without jitter: 3 retries at once, 2 at
//     1 s, 10 at 1 s * 20^(k/9) for k = 0..9 truncated to the millisecond
//     (AWS publishes the ends of the backoff, not the series), then 100,000
//     at 20 s.
//   - EventBridgeTarget doubles from 1 s up to 5 minutes with equal jitter
//     (half the delay fixed, half drawn) and stops after MaxAttempts retries
//     or when the next attempt would come later than MaxAge after
//     acceptance; EventBridge documents 185 attempts over 24 hours with
//     exponential backoff and jitter, not the series.
//   - S3Notification retries 3 times, 1 s, 2 s and 4 s apart, then drops.
//   - SNSHTTP is an http or https subscription's resolved policy
//     (SNSHTTP.Delay): its no-delay, minDelayTarget, backoff and
//     maxDelayTarget phases in order, the backoff stepping linearly whatever
//     its function and without jitter (sns.http.backoff-curves,
//     sns.http.retry-jitter).
//   - None makes one attempt.
//
// Jitter is a pure function of the retry number and a per-delivery seed
// drawn once from the ids.KindJitter stream when an EventBridge target's
// delivery is accepted (Entry.Jitter), so it does not depend on the order
// concurrent attempts run in and a seeded run replays it. Other policies
// have no jitter and draw nothing.
//
// Entries are listed and rearmed by acceptance instant, then by Seq, a
// counter of the outbox drawn under the cell lock at insertion, so the
// fan-out of one publish keeps the order the producer delivered it in;
// Import raises the counter past every loaded entry. Deliveries into one
// message group of a FIFO queue form a lane, ordered by Order, the number
// kernel.Delivery carries, drawn inside the producing write's commit under
// the source cell's lock, so two writes to one topic or bus order their
// deliveries in commit order whichever reaches the outbox first. Import
// raises the kernel's order counter past every loaded entry's too. Only the
// head is armed, a retry keeps the lane blocked, and a terminal outcome
// arms the next, due no earlier than the attempt that ended the previous
// one, so a group arrives in order (sns.md 4.3). A delivery that reaches
// its lane after one committed later takes the head from it while that one
// has no attempt in flight, and a head is not attempted until every
// delivery numbered before it has been handed over (kernel.HandedOver), so
// a delivery still between its write's unlock and the outbox is not
// overtaken. A message group of a standard queue promises no order (sqs.md
// 8.5) and forms no lane.
//
// Attempts run one at a time in firing order on the sequencer, so the same
// seed, rule set and call order give the same fault hits and ids however
// the Go scheduler runs goroutines (ADR 0018). The target calls do not
// block on anything but their target's cell: an SQS SendMessage, an SNS
// Publish, whose own fan-out comes back through the outbox, and an Event
// invoke, which Lambda queues. Three kinds of attempt would hold the
// sequencer for wall time and run on their own goroutine instead, outside
// that order: one a Delivery-phase latency rule delays, whose order
// against the others depends on wall time anyway, a RequestResponse
// invoke, which waits for the function (no producer enqueues one), and a
// POST to an HTTP endpoint, which waits on the network. A request-phase
// latency rule that holds one of an attempt's calls, its target call or
// its dead letter, is decided inside kernel.Invoke; the kernel signals it
// (kernel.Target.OnLatency) after evaluating the rules and before the
// wait, and the sequencer moves on to the next attempt while the held one
// finishes alone. Its fault draws keep the firing order; the ids its
// target draws after the wait fall in wall-time order, as after a
// Delivery-phase delay (ADR 0018).
// A delivery has at most one attempt in flight: the attempt claims its
// entry (Entry.Running) until it records its outcome, so a timer that fires
// again meanwhile, as a Rearm does for every armable entry, starts
// no second attempt. The claim is never saved; an entry a snapshot load
// brings back is attempted afresh.
//
// A reset or snapshot load retires the cells it replaces, and an attempt
// asks whether its cell was retired (attempt.overtaken) before it advises
// or calls its target, after an injected delay, between the HeadBucket and
// the PutObject of a Lambda record for S3, and before its dead letter. An
// attempt still queued on the sequencer, or waiting out a delay, when the
// reset lands therefore makes no call. It still journals the fault hits
// decided for it, whose budgets are spent.
//
// That question and the call after it are two steps, because the call
// takes the gate the reset holds, so the kernel asks again for the attempt
// (kernel.Target.Withdrawn): when a request-phase latency rule's hold on
// the call ends, and at the write the call's handler makes, under the
// gate's shared side, where no reset can come between the answer and the
// write. A call withdrawn at either point changes nothing. Nothing of a
// delivery in a retired cell is therefore committed to a resource created
// after the reset, and a loaded delivery is sent by the attempt Rearm arms,
// not by the stale one as well. What is not recalled is work already under
// way outside a write when the reset lands: a function a synchronous invoke
// waits for, a POST to an HTTP endpoint. Its outcome is discarded.
//
// A delivery whose write has committed but which the kernel has not handed
// over yet is in no cell a reset could retire. The reset and the load
// therefore wait for the kernel's pending effects before they take the gate
// (snapshot.Quiesce), so such a delivery reaches the cell they retire. The
// wait ends after snapshot.EffectsWait of wall time; a delivery handed over
// later than that lands in the new state and is attempted there, and the
// server logs how many effects were left.
//
// What the outbox tells its reporters of an attempt (Options.Alarms,
// Options.Notifications) follows the write that recorded it, so a reset can
// land there too. The attempt's call is withdrawn by the same rule
// (kernel.Call.WithdrawWhen), so no metric or history item of a delivery
// from before the reset is written after it.
//
// An SNS-to-Lambda dead letter is the SQS notification envelope, which only
// SNS can write: SNS builds it and hands it over as
// delivery.Request.DLQMessage, and the outbox sends it as it is (sns.md
// 7.4). Any other dead letter is the payload the target would have
// received: for SQS the body (the SNS envelope, or the raw message with its
// attributes as SQS message attributes, sns.md 7.4) with group and
// deduplication ids kept for a FIFO dead-letter queue; a function's event,
// a topic's message, a state machine execution's input or an HTTP
// endpoint's body otherwise, with a raw HTTP notification's message
// attributes as SQS message attributes, the HTTP form UNVERIFIED
// (sns.http.dlq-body, sns-http-delivery.md 6.5). An HTTP control message
// takes no dead-letter queue (sns.http.control-dlq). An events-to-events
// delivery's dead letter is the forwarded event as the destination bus
// would have received it (delivery.EventEntry.Envelope), which is
// inferred, a cross-region id included (EBB-08). An S3Object delivery, or
// an EventBus one under any other mechanism, takes no dead-letter queue:
// its dead letter's form is not researched. An EventBridge dead letter adds
// the String attributes RULE_ARN, TARGET_ARN, ERROR_CODE, ERROR_MESSAGE
// and, unless the target refused the delivery on its policy, RETRY_ATTEMPTS
// and, when retries ran out, EXHAUSTED_RETRY_CONDITION (eb-rule-dlq;
// iam-enforcement-surfaces.md 8.4). A dead letter the queue refuses is
// dropped, both reasons journaled.
//
// The attempt's journal events (Delivery, Advisory, FaultInjected) and its
// target call carry the source call's cause: the call resumes the entry's
// stored cause through kernel.Target.Resume, so the target call and
// everything it causes stay in the source call's trace, beside the
// Delivery event, rather than under the attempt timer's TimerFired event.
package outbox
