package outbox

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/sustinbebustin/understudy/internal/access"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/authz"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/egress"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/store"
)

// onAttempt is TimerAttempt's handler. It must not block, so it claims the
// entry (Entry.Running), evaluates the Delivery-phase fault rules and hands
// the attempt due at due to tracked work, which Settle counts until it
// ends. A timer whose entry is gone, rescheduled or already being attempted
// is stale and does nothing.
//
// The clock dispatches timers one at a time in firing order, and the
// outbox keeps that order: the Delivery-phase rules are evaluated here, and
// the attempt joins the sequencer, which makes the target calls one at a
// time in the order onAttempt queued them. Attempts due together then
// spend a NextN budget, draw from a seeded Probability stream and draw
// seeded ids in that order, in both fault phases, not in the order
// goroutines happen to run. An attempt that would hold the sequencer for
// wall time runs on its own goroutine instead (attempt.blocks).
//
// The claim is a plain cell update, not a kernel.Write: it has no effects,
// and Write would create the cell of a scope a reset just dropped. It
// leaves the revision alone, since Running is never saved.
func (e *engine) onAttempt(c *kernel.Call, key clock.TimerKey, due clock.Instant) {
	scope, id, ok := parseTimerID(key.ID)
	if !ok {
		e.k.Log().LogAttrs(context.Background(), slog.LevelError, "outbox timer names no delivery", slog.String("timer", key.ID))
		return
	}
	cell, ok := e.cells.Lookup(scope)
	if !ok {
		return
	}
	var handOver <-chan struct{}
	entry := store.Update(cell, func(st *State) (*Entry, bool) {
		en, ok := st.entries[id]
		if cell.Retired() || !ok || en.Running || en.NextAt.Compare(due) != 0 {
			return nil, false
		}
		if l, inLane := laneOf(&en); inLane {
			if head, _ := st.nextInLane(l); head.ID != id {
				// An earlier commit's delivery took the head after this
				// timer was armed; its end arms this one.
				return nil, false
			}
			if ok, changed := e.k.HandedOver(en.Order); !ok {
				handOver = changed
				return nil, false
			}
		}
		en.Running = true
		st.update(en)
		return &en, false
	})
	if handOver != nil {
		e.k.Go(kernel.DeliveryAttempt, func(ctx context.Context) { e.awaitHandOver(ctx, handOver, cell, key, id, due) })
		return
	}
	if entry == nil {
		return
	}
	a := &attempt{e: e, c: c, cell: cell, scope: scope, entry: *entry, due: due, ended: due, decision: e.evaluateFaults(scope, entry)}
	switch {
	case a.blocks():
		e.k.Go(kernel.DeliveryAttempt, a.do)
	default:
		e.sequence(&e.ready, a)
	}
}

// awaitHandOver re-arms the attempt of lane head id, due at due, once the
// kernel hands over another delivery (changed), so onAttempt asks again
// whether every delivery committed before it has reached the outbox. A
// delivery that did may take the lane's head (enqueue), and the timer then
// finds this one no longer the head. The re-arm keeps the due instant, so
// the attempt is stamped as if it had not waited; it is skipped when the
// kernel stopped or the entry was reloaded, reset or moved on meanwhile.
func (e *engine) awaitHandOver(ctx context.Context, changed <-chan struct{}, cell *store.Cell[State], key clock.TimerKey, id ids.DeliveryID, due clock.Instant) {
	select {
	case <-changed:
	case <-ctx.Done():
		return
	}
	store.Read(cell, func(st *State) struct{} {
		if en, ok := st.entries[id]; ok && !cell.Retired() && !en.Running && en.NextAt.Compare(due) == 0 {
			e.k.Timers().Scheduler().Arm(key, due)
		}
		return struct{}{}
	})
}

// evaluateFaults returns the Delivery-phase fault decision for the attempt
// of en into scope, None when the outbox has no fault stage.
func (e *engine) evaluateFaults(scope aws.Scope, en *Entry) fault.Decision {
	if e.faults == nil {
		return fault.None{}
	}
	req := en.Request
	var touched []aws.ARN
	if to := deliveredTo(req); to != (aws.ARN{}) {
		touched = []aws.ARN{to}
	}
	return e.faults.Evaluate(fault.DeliveryAttempt, fault.MatchInput{
		Service:   req.Mechanism.Target(),
		Mechanism: req.Mechanism,
		Touched:   touched,
		Scope:     scope,
		Origin:    ref.Internal{Via: req.Mechanism.Via()},
	})
}

// attempt is one attempt of a delivery: its entry as it was when the
// attempt became due, the cell it was read from, the scope of its target,
// the due instant, which stamps every call and journal event it makes, and
// the fault decision onAttempt made for it.
type attempt struct {
	e *engine
	c *kernel.Call
	// cell is the cell the entry was read from; once a reset or snapshot
	// load retires it, the attempt makes no further call (overtaken) and
	// its outcome is stale (finish).
	cell     *store.Cell[State]
	scope    aws.Scope
	entry    Entry
	due      clock.Instant
	decision fault.Decision
	// took is the wall time an HTTP attempt's exchange took through egress:
	// 0 for an injected answer. exchange is the HTTP attempt's account for
	// its Delivery event, nil for every other attempt and for one a rule
	// dropped.
	took     time.Duration
	exchange *journal.HTTPExchange
	// ended is the emulator instant the attempt ended: due, or later for an
	// HTTP attempt whose exchange took time (attemptEnd).
	ended clock.Instant
	// failure is how the attempt failed when it ended the delivery
	// undelivered (deadLetter); nil otherwise.
	failure failure
	// onLatency hands the sequencer on when a request-phase latency rule
	// holds one of the attempt's calls (kernel.Target.OnLatency); nil for an
	// attempt on its own goroutine or on a sequencer that does not release.
	onLatency func()
}

// blocks reports whether the attempt would hold the sequencer for wall
// time: a Delivery-phase latency rule holds it, it invokes a function
// synchronously, which waits for the function to run, or it posts to an
// HTTP endpoint, which waits on the network. Such an attempt runs on its
// own goroutine, so its target call is not ordered with the others. One a
// rule drops, or answers in place of its HTTP endpoint, makes no target
// call, so it stays on the sequencer, and its dead letter keeps the firing
// order.
func (a *attempt) blocks() bool {
	switch a.decision.(type) {
	case fault.Delay:
		return true
	case fault.Drop, fault.RespondHTTP, fault.TimeOutHTTP:
		return false
	case fault.None, fault.Fail, fault.FailAfterCommit, fault.FailStatusOK, nil:
	}
	switch t := a.entry.Request.Target.(type) {
	case delivery.LambdaFunction:
		return t.Invocation == delivery.InvocationRequestResponse
	case delivery.HTTPEndpoint:
		return true
	case delivery.SQSQueue, delivery.SNSTopic, delivery.EventBus, delivery.S3Object, delivery.StateMachine:
	}
	return false
}

// do makes the attempt and records its outcome.
func (a *attempt) do(ctx context.Context) {
	// finish ends the claim with the outcome; this releases it when the
	// kernel stopped first or the attempt panicked, so the next Rearm can
	// attempt the delivery again.
	defer a.release()
	if outcome, ok := a.run(ctx); ok && a.finish(ctx, a.counted(outcome)) {
		// A reporter's write comes after finish's, so a reset or load can
		// land between the two: the report is then of a delivery that is
		// gone, and the kernel refuses the write.
		a.c.WithdrawWhen(a.cell.Retired)
		a.report(ctx, outcome)
		if a.e.notifications != nil && a.countsAsFailed(outcome) {
			a.e.notifications.NotificationFailed(ctx, a.c, a.entry.Request.Source, a.ended)
		}
	}
}

// countsAsFailed reports whether the attempt, which ended as outcome, adds
// one to the NumberOfNotificationsFailed of the topic it came from
// (cloudwatch-alarms.md 3.9): every failed attempt at an HTTP endpoint does
// (SNSH-05), and at any other endpoint only the one SNS stops at, whether
// the message is then dead-lettered (IAM-ENF-18) or discarded. A failed
// confirmation message counts as a notification does, which is inferred. A
// request egress refused adds none: understudy chose not to send it, and a
// refusal is never reported as an AWS failure (sns-http-delivery.md 7.3).
func (a *attempt) countsAsFailed(outcome journal.DeliveryOutcome) bool {
	m := a.entry.Request.Mechanism
	if m.Via() != ref.SNSDelivery {
		return false
	}
	switch outcome.(type) {
	case journal.Dropped, journal.DeadLettered:
		return true
	case journal.Retrying:
		return m == delivery.SNSToHTTP
	case journal.Delivered, journal.Refused, journal.Filtered:
	}
	return false
}

// report tells Options.Alarms how a delivery that carries an AlarmAction
// ended, once finish has removed its entry; a retry is no end. The
// outcome is told by the last attempt's failure (deadLetter): a refusal
// by the target's policy, another target error, or, when no target call
// answered, the journal's reason.
func (a *attempt) report(ctx context.Context, outcome journal.DeliveryOutcome) {
	req := a.entry.Request
	if req.AlarmAction == nil || a.e.alarms == nil {
		return
	}
	var o delivery.Outcome
	switch out := outcome.(type) {
	case journal.Retrying:
		return
	case journal.Delivered:
		o = delivery.Delivered{}
	case journal.Dropped:
		o = a.undelivered(out.Reason)
	case journal.Refused:
		o = a.undelivered(out.Reason)
	case journal.DeadLettered:
		o = a.undelivered("dead-lettered to " + out.DLQ.String())
	case journal.Filtered:
		o = a.undelivered("filtered by " + out.Rule)
	}
	a.e.alarms.ActionEnded(ctx, a.c, req, a.due, o)
}

// undelivered is the Outcome of a delivery that ended undelivered, by how
// its last attempt failed; reason is the journal's, for an attempt no
// target call answered.
func (a *attempt) undelivered(reason string) delivery.Outcome {
	switch f := a.failure.(type) {
	case targetRefusal:
		return delivery.Denied{}
	case targetError:
		return delivery.TargetFailed{Message: f.err.Message}
	case endpointError, senderRefusal, nil:
	}
	return delivery.Undelivered{Reason: reason}
}

// counted is outcome with, for a Lambda delivery that ends undelivered, the
// metric AWS counts it in: DestinationDeliveryFailures for a destination
// record (lambda-destinations-layers.md 4.6), DeadLetterErrors for a dead
// letter, whose event Lambda then deletes (5.4). A Lambda delivery makes
// one attempt and has no dead-letter queue (checkSender), so every such
// outcome is Dropped.
func (a *attempt) counted(outcome journal.DeliveryOutcome) journal.DeliveryOutcome {
	s := a.entry.Request.Sender
	d, dropped := outcome.(journal.Dropped)
	if s == nil || !dropped {
		return outcome
	}
	switch s.Carries {
	case delivery.DestinationRecord:
		d.Reason += "; Lambda counts it in " + s.Carries.Metric()
	case delivery.DeadLetter:
		d.Reason += "; Lambda deletes the event and counts it in " + s.Carries.Metric()
	}
	return d
}

// fifoRefusal is why Lambda does not make a's target call: the target is a
// FIFO queue or topic, which Lambda never delivers a record or dead letter
// to (lambda-destinations-layers.md 2.2, 5.1, 11.3.6); false for any other
// delivery.
func (a *attempt) fifoRefusal() (string, bool) {
	if a.entry.Request.Sender == nil {
		return "", false
	}
	switch t := a.entry.Request.Target.(type) {
	case delivery.SQSQueue:
		if isFIFO(t.ARN) {
			return t.ARN.String() + " is a FIFO queue, which Lambda does not deliver to (lambda-destinations-layers.md 2.2, 5.1)", true
		}
	case delivery.SNSTopic:
		if isFIFO(t.ARN) {
			return t.ARN.String() + " is a FIFO topic, which Lambda does not deliver to (lambda-destinations-layers.md 2.2, 5.1)", true
		}
	case delivery.LambdaFunction, delivery.EventBus, delivery.S3Object, delivery.HTTPEndpoint, delivery.StateMachine:
	}
	return "", false
}

// release ends the attempt's claim on its entry if it still holds it: the
// cell is live and the entry is pending at the attempt's number. After
// finish it finds the entry gone or moved on and does nothing.
func (a *attempt) release() {
	id := a.entry.ID
	store.Update(a.cell, func(st *State) (struct{}, bool) {
		cur, ok := st.entries[id]
		if a.cell.Retired() || !ok || !cur.Running || cur.Attempt != a.entry.Attempt {
			return struct{}{}, false
		}
		cur.Running = false
		st.update(cur)
		return struct{}{}, false
	})
}

// overtaken reports whether the attempt's delivery is no longer its own to
// make: the kernel stopped, which leaves the delivery pending for the next
// Rearm, or a reset or snapshot load retired the cell the entry was read
// from, which dropped the delivery or handed it to the loaded state for
// Rearm to attempt afresh. Either way the attempt makes no further call:
// its outcome would be discarded (finish), so a call would act for a
// delivery that is gone or will be made again.
//
// The answer does not hold across the call that follows: the call takes
// the gate itself, so the gate cannot be held over it. The kernel therefore
// asks again on the attempt's behalf (as, kernel.Target.Withdrawn): when a
// request-phase latency rule's hold on the call ends, and at the write its
// handler makes, under the gate, where no reset can come between the
// answer and the write. What a reset cannot recall is a call doing its work
// outside a write when the reset lands: a function a synchronous invoke
// waits for, a POST to an HTTP endpoint.
func (a *attempt) overtaken(ctx context.Context) bool {
	return ctx.Err() != nil || a.retired()
}

// retired reports whether a reset or snapshot load retired the cell the
// attempt's entry was read from. It reads Retired under the gate's shared
// side, whose exclusive side Reset and Import retire cells under, so an
// attempt that asks during a reset or load waits for it and sees the
// retirement.
func (a *attempt) retired() bool {
	return store.Read(a.cell, func(*State) bool { return a.cell.Retired() })
}

// run makes the attempt and returns how it ended; false when the attempt
// was overtaken first.
//
// An attempt overtaken while still queued neither advises nor calls its
// target: kernel.Invoke does not refuse a done context, so after a stop the
// call would commit while its outcome is discarded, and Rearm would deliver
// it again; after a reset or snapshot load the kernel would refuse a write
// (kernel.Target.Withdrawn), but not work done outside one. It journals only
// the fault hits onAttempt decided for it, whose budgets are spent.
func (a *attempt) run(ctx context.Context) (journal.DeliveryOutcome, bool) {
	if a.overtaken(ctx) {
		a.journalSpent(ctx, a.decision)
		return nil, false
	}
	if outcome, decided, ok := a.faults(ctx); !ok || decided {
		return outcome, ok
	}
	if reason, refused := a.fifoRefusal(); refused {
		return journal.Dropped{Reason: reason}, true
	}
	a.advise(ctx)
	if outcome, ok, done := a.authorizeInvocation(ctx); done {
		return outcome, ok
	}
	return a.send(ctx, rendered(a.entry.Request, a.entry.Attempt+1))
}

// rendered is req's target as attempt number attempt sends it: a Scheduler
// delivery's payload rendered from its invocation, whose
// <aws.scheduler.attempt-number> counts this attempt (scheduler.md 6.3,
// 14.4.2), and any other target unchanged. An EventBus target carries one
// entry (checkEventBus), whose Detail is the payload.
func rendered(req delivery.Request, attempt int) delivery.Target {
	inv := req.Invocation
	if inv == nil {
		return req.Target
	}
	payload := inv.Payload(attempt)
	switch t := req.Target.(type) {
	case delivery.SQSQueue:
		t.Body = payload
		return t
	case delivery.LambdaFunction:
		t.Event = []byte(payload)
		return t
	case delivery.SNSTopic:
		t.Message = payload
		return t
	case delivery.EventBus:
		entries := slices.Clone(t.Entries)
		for i := range entries {
			entries[i].Detail = payload
		}
		t.Entries = entries
		return t
	case delivery.StateMachine:
		t.Input = payload
		return t
	case delivery.S3Object, delivery.HTTPEndpoint:
	}
	return req.Target
}

// end is the outcome of an attempt whose target call answered err, nil
// when it delivered; false when the kernel stopped first, or a reset or
// load overtook the attempt before its dead letter (overtaken).
func (a *attempt) end(ctx context.Context, err *awserr.Error) (journal.DeliveryOutcome, bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	switch {
	case err == nil:
		return journal.Delivered{}, true
	case unimplemented(err):
		return journal.Dropped{Reason: describe(err)}, true
	case denied(err):
		// A refusal by the target's policy is a client-side error, whatever
		// status the target's denial identity carries: SNS does not retry
		// it and EventBridge sends it straight to the dead-letter queue
		// (iam-enforcement-surfaces.md 8.2, 8.4, aws-doc).
		return a.permanent(ctx, a.refusal(err))
	case a.entry.Request.Mechanism == delivery.EventsToLambda && err.ID.Shape == lambdaapi.IdentityResourceNotFoundException().Shape:
		return a.permanent(ctx, a.refusal(goneFunctionDenial(a.entry.Request)))
	case retryable(err.ID):
		return a.retry(ctx, targetError{err: err}, a.due)
	default:
		return a.permanent(ctx, targetError{err: err})
	}
}

// refusal is the failure of an attempt its target refused with err, a
// denial. An EventBridge dead letter names the refused call's request id in
// its message (eventBridgeAttributes), so one is drawn, in the form the
// target service writes its ids (ids.RequestID.ForService), for a target
// whose SDK client EventBridge is recorded to use; any other delivery
// leaves the ids stream as it was.
func (a *attempt) refusal(err *awserr.Error) targetRefusal {
	r := targetRefusal{err: err}
	req := a.entry.Request
	if _, ok := eventBridgeClient(req.Target); ok && req.Mechanism.Via() == ref.EventsTarget {
		r.requestID = a.e.k.IDs().RequestID().ForService(string(req.Mechanism.Target()))
	}
	return r
}

// goneFunctionDenial is Lambda's denial of an EventBridge delivery to the
// function req names, which Lambda answered ResourceNotFoundException: no
// policy admits events.amazonaws.com to a function that does not exist, so
// AWS dead-letters it NO_PERMISSIONS with this text, the implicit denial in
// authz.GrammarIAM, whatever the iam.enforce mode, which decides nothing
// here (aws-recorded, testdata/parity/sqs/IAM-ENF/22-dlq-gone.json;
// iam-enforcement-surfaces.md 8.2).
func goneFunctionDenial(req delivery.Request) *awserr.Error {
	const action = "lambda:InvokeFunction"
	message := "User: " + servicePrincipal(req.Mechanism) + " is not authorized to perform: " + action +
		" on resource: " + deliveredTo(req).String() + " because no " + authz.ResourceBased.String() + " allows the " + action + " action"
	return &awserr.Error{ID: lambdaapi.DenialError(), Message: message, Origin: awserr.Denial{}}
}

// permanent ends an attempt the target failed with a client-side error:
// it is dead-lettered at once, except that a Scheduler delivery under
// scheduler.retry.permanent-errors retried is retried as a server-side
// error is, until its policy runs out (scheduler.md 7.1, 14.5.2). Which
// target errors Scheduler counts as permanent is UNVERIFIED (SCH-08).
func (a *attempt) permanent(ctx context.Context, f failure) (journal.DeliveryOutcome, bool) {
	if inv := a.entry.Request.Invocation; inv != nil && inv.OnPermanent == delivery.PermanentRetried {
		return a.retry(ctx, f, a.due)
	}
	return a.deadLetter(ctx, f, refused)
}

// endHTTP is the outcome of an HTTPEndpoint attempt that ended as r; false
// when the kernel stopped first, or a reset or load overtook the attempt
// before its dead letter (overtaken). By the reading sns-http-delivery.md 6.1
// recommends and SNSH-05 recorded, 429, 5xx and a failed or timed-out
// exchange are retried; any other answer delivers, 3xx and 4xx included.
// 6.1 leaves UNVERIFIED whether a connection-level failure is retried
// (SNSH-24); it is, under sns.http.connection-failure. A request egress
// refused, or one with no client to send it, is Refused:
// never retried or dead-lettered (7.3). The retry delay runs from the end
// of the attempt (attemptEnd), waited of wall time after due. The exchange
// is kept for the attempt's Delivery event.
func (a *attempt) endHTTP(ctx context.Context, r httpResult, waited time.Duration) (journal.DeliveryOutcome, bool) {
	a.exchange = exchangeOf(r, a.took)
	a.ended = a.due
	if waited > 0 {
		a.ended = attemptEnd(a.e.k.Clock().Mode(), a.due, waited)
	}
	if ctx.Err() != nil {
		return nil, false
	}
	switch r := r.(type) {
	case httpAccepted:
		return journal.Delivered{}, true
	case httpRetry:
		return a.retry(ctx, endpointError{reason: r.reason}, a.ended)
	case httpRefused:
		return journal.Refused{Reason: r.reason}, true
	}
	return journal.Dropped{Reason: "the HTTP attempt reported no result"}, true
}

// retry arms the delivery's next attempt when its retry policy allows
// one, its delay running from ended, and otherwise dead-letters it, f
// being how this attempt failed.
func (a *attempt) retry(ctx context.Context, f failure, ended clock.Instant) (journal.DeliveryOutcome, bool) {
	if next, ok := nextAttempt(&a.entry, ended); ok {
		return journal.Retrying{Next: next}, true
	}
	return a.deadLetter(ctx, f, exhausted)
}

// faults applies the attempt's Delivery-phase decision: it journals each
// rule hit, waits out a delay, drops the attempt or answers an HTTP attempt
// without its endpoint, an injected status as a real answer of that status
// and an injected timeout as a timed-out exchange (sns-http-delivery.md 8.2
// item 2). Neither waits or records a duration, but an injected timeout's
// retry is scheduled from the end of the 15-second deadline it stands for
// (3.1), as a real timeout's is under a running or scaled clock; on a
// frozen clock that end is the due instant. decided is true when a rule
// decided the attempt; ok is false when the attempt was overtaken during an
// injected delay, which it waits out on its own goroutine, where a reset or
// load does not find it.
func (a *attempt) faults(ctx context.Context) (outcome journal.DeliveryOutcome, decided, ok bool) {
	decision := a.decision
	for {
		switch d := decision.(type) {
		case fault.Drop:
			a.journal(ctx, journal.FaultInjected{Rule: d.Rule, Hit: d.Hit, Of: d.Of})
			return journal.Dropped{Reason: fmt.Sprintf("fault rule %s dropped the attempt", d.Rule)}, true, true
		case fault.RespondHTTP:
			a.journal(ctx, journal.FaultInjected{Rule: d.Rule, Hit: d.Hit, Of: d.Of})
			outcome, ok := a.endHTTP(ctx, statusResult(d.Status), 0)
			return outcome, true, ok
		case fault.TimeOutHTTP:
			a.journal(ctx, journal.FaultInjected{Rule: d.Rule, Hit: d.Hit, Of: d.Of})
			outcome, ok := a.endHTTP(ctx, httpRetry{reason: fmt.Sprintf("fault rule %s timed out the attempt", d.Rule)}, egress.DefaultTimeout)
			return outcome, true, ok
		case fault.Delay:
			a.journal(ctx, journal.FaultInjected{Rule: d.Rule, Hit: d.Hit, Of: d.Of})
			a.wait(ctx, d.Wall)
			if a.overtaken(ctx) {
				a.journalSpent(ctx, d.Then)
				return nil, false, false
			}
			decision = d.Then
		case fault.None, fault.Fail, fault.FailAfterCommit, fault.FailStatusOK, nil:
			return nil, false, true
		}
	}
}

// journalSpent journals the hits Evaluate decided after a delay the
// attempt abandoned: their budgets are spent.
func (a *attempt) journalSpent(ctx context.Context, decision fault.Decision) {
	for {
		switch d := decision.(type) {
		case fault.Drop:
			a.journal(ctx, journal.FaultInjected{Rule: d.Rule, Hit: d.Hit, Of: d.Of})
			return
		case fault.RespondHTTP:
			a.journal(ctx, journal.FaultInjected{Rule: d.Rule, Hit: d.Hit, Of: d.Of})
			return
		case fault.TimeOutHTTP:
			a.journal(ctx, journal.FaultInjected{Rule: d.Rule, Hit: d.Hit, Of: d.Of})
			return
		case fault.Delay:
			a.journal(ctx, journal.FaultInjected{Rule: d.Rule, Hit: d.Hit, Of: d.Of})
			decision = d.Then
		case fault.None, fault.Fail, fault.FailAfterCommit, fault.FailStatusOK, nil:
			return
		}
	}
}

// wait holds the attempt for d of wall time, which a frozen clock cannot
// stretch, or until the kernel stops.
func (a *attempt) wait(ctx context.Context, d time.Duration) {
	clk := a.e.k.Clock()
	<-clk.Until(ctx, clk.WallDeadline(clk.Wall().Add(d)))
}

// advise journals an Advisory when the target's stored resource policy
// would not let the delivering service make the call in AWS. understudy
// delivers anyway (ARCHITECTURE.md 16).
//
// An events-to-events delivery gets none: AWS authorizes an event bus
// target through its RoleArn, or the sender account against the receiving
// bus's policy (eventbridge-buses.md 6.2, 6.3), not through a grant to
// events.amazonaws.com, so this model would misreport every same-account
// forward. Nor does a delivery sent as an execution role (req.Sender), which
// AWS authorizes as that role, not as a service principal a resource policy
// names (lambda-destinations-layers.md 2.5, 11.3.2); across accounts the
// destination's resource policy must grant the role as well
// (iam-evaluation.md 2.4). A Scheduler delivery (req.As) runs as a session
// of the schedule's execution role too, which needs no grant in the
// target's resource policy (scheduler.md 1 item 1, 14.4.4), and so does an
// events-to-states delivery, whose state machine has no resource policy.
// Under iam.enforce the attempt's calls are decided as the principal as()
// names:
// an event bus target with a RoleArn as a session of that role
// (iam-enforcement-surfaces.md 8.4), one without as events.amazonaws.com
// against the receiving bus's policy.
//
// The advice reads the account keys the delivery sends: the
// aws:SourceAccount of the request, and the aws:SourceOwner the enforcer
// would supply for the same call (authz.SourceOwner), so a topic's default
// policy is advised on under off as it is decided under enforce.
func (a *attempt) advise(ctx context.Context) {
	req := a.entry.Request
	if a.e.policies == nil || req.Mechanism == delivery.EventsToEvents || req.Sender != nil || req.As != nil {
		return
	}
	target := deliveredTo(req)
	op := operationOf(req.Target)
	if op == nil || len(op.IAM) == 0 {
		return
	}
	doc, ok := a.e.policies.ResourcePolicy(target)
	if !ok {
		return
	}
	principal := access.ServicePrincipal{Name: servicePrincipal(req.Mechanism)}
	sent := access.SourceKeys{Account: req.SourceAccount, Owner: authz.SourceOwner(principal.Name, op, req.Source)}
	if d, ok := access.AdviseWith(doc, principal, op.IAM[0], req.Source, sent, target).(access.WouldDeny); ok {
		a.journal(ctx, journal.Advisory{Kind: journal.AdvisoryPolicyWouldDeny, Resource: target, Text: d.Reason})
	}
}

// as is how every call of the attempt runs: in scope, as the delivering
// service on behalf of the source, with the aws:SourceAccount the request
// says it sends, as the function's execution role for a Lambda delivery
// (lambda-destinations-layers.md 2.5, 11.3.2), or as the role session
// Request.As names, a schedule's execution role (scheduler.md 14.4.4) or an
// EventBridge target's RoleArn (asTargetRole), admitted at the due instant
// and caused by the source call, like the attempt's Delivery event. A dead
// letter is sent as deadLetterAs says. A request-phase latency on any of
// these calls, the dead letter's included, hands the sequencer on
// (sequencer). Every call is withdrawn once a reset or load has retired the
// attempt's cell (kernel.Target.Withdrawn): the kernel asks when such a hold
// ends and again at the handler's write, under the gate, so the target
// commits nothing for a delivery that is gone, and the attempt records no
// outcome for the answer it gets (finish).
func (a *attempt) as(scope aws.Scope) kernel.Target {
	req := a.entry.Request
	var as kernel.PrincipalMode = kernel.AsService{Name: servicePrincipal(req.Mechanism), Source: req.Source, SourceAccount: req.SourceAccount}
	if req.Sender != nil {
		as = kernel.AsExecutionRole{Role: req.Sender.Role}
	}
	switch p := req.As.(type) {
	case delivery.ExecutionRole:
		as = kernel.AsExecutionRole{Role: p.Role, ID: p.RoleID, Session: p.Session}
	case nil:
	}
	return kernel.Target{
		Scope:     scope,
		As:        as,
		Via:       req.Mechanism.Via(),
		At:        a.due,
		Resume:    a.entry.Cause,
		OnLatency: a.onLatency,
		// The atomic flag, not retired: the kernel asks under the gate.
		Withdrawn: a.cell.Retired,
	}
}

// deadLetterAs is how the delivery's dead letter is sent: as every call of
// the attempt (as), except that an event bus or state machine target's dead
// letter is sent as events.amazonaws.com even when the delivery runs as its
// RoleArn: the queue's policy grants EventBridge, not the role
// (eb-rule-dlq.html; iam-enforcement-surfaces.md 8.1). It then carries the
// rule's account as aws:SourceAccount, which the delivery to the target does
// not, so one queue policy admits the dead letters of all of a rule's
// targets. That an EventBridge dead letter carries the key is inferred from
// its deliveries to queues (events.delivery.source-account-sqs): the page
// names only aws:SourceArn. A Scheduler dead letter is sent as the execution
// role (scheduler.md 14.4.4).
func (a *attempt) deadLetterAs(scope aws.Scope) kernel.Target {
	t := a.as(scope)
	if req := a.entry.Request; asTargetRole(req.Mechanism) {
		t.As = kernel.AsService{Name: servicePrincipal(req.Mechanism), Source: req.Source, SourceAccount: accountOf(req.Source)}
	}
	return t
}

// deadLetter sends the delivery's dead letter to its dead-letter queue, or
// drops it when it has none or the queue refuses it. f is how the last
// attempt failed and end why it was not retried again. false when the
// attempt was overtaken: its target call can have taken wall time, or
// failed because a reset dropped the target, and a delivery that is gone
// or reloaded sends no dead letter.
func (a *attempt) deadLetter(ctx context.Context, f failure, end ending) (journal.DeliveryOutcome, bool) {
	a.failure = f
	why := end.reason(f)
	dlq := a.entry.Request.DLQ
	if dlq == nil {
		return journal.Dropped{Reason: "no dead-letter queue is set and " + why}, true
	}
	scope, scopeErr := scopeOf(*dlq)
	if scopeErr != nil {
		return journal.Dropped{Reason: fmt.Sprintf("%s; the dead-letter queue %s: %v", why, unservedScope, scopeErr)}, true
	}
	m, msgErr := deadLetterOf(&a.entry, *dlq, f, end)
	if msgErr != nil {
		return journal.Dropped{Reason: fmt.Sprintf("%s; its dead letter for %s could not be written: %v", why, dlq, msgErr)}, true
	}
	if a.overtaken(ctx) {
		return nil, false
	}
	sendErr := a.sendSQS(ctx, a.deadLetterAs(scope), m)
	if ctx.Err() != nil {
		return nil, false
	}
	if sendErr != nil {
		return journal.Dropped{Reason: fmt.Sprintf("%s; the dead-letter queue %s refused it with %s", why, dlq, describe(sendErr))}, true
	}
	return journal.DeadLettered{DLQ: *dlq}, true
}

// finish records the outcome: the entry is rescheduled when retrying and
// removed otherwise, then the attempt is journaled with the source call as
// its parent. In a FIFO lane either outcome arms the lane's head, due no
// earlier than this attempt, so a later message never carries an earlier
// instant than the one it waited for.
//
// A Delivery event claims the state change it describes, so it is
// journaled only when the write made that change. The write is stale, and
// changes and journals nothing, when the cell the entry came from was
// retired (a reset or snapshot load replaced it, even with an entry of the
// same id and attempt, which Rearm attempts afresh), or when the entry is
// gone or no longer at this attempt's number. The event is appended
// inside the write, before it commits: the write arms the next attempt's
// timer under the cell's lock, and that attempt could otherwise journal
// its own outcome before this one, so the journal would show a retry after
// the delivery it led to. The write can fail only on a zero HandledKind,
// which Bind rules out; if it ever fails, the error is logged. The outcome
// is then recorded but the next attempt's timer is not armed, so the next
// Rearm arms it. finish reports whether the write recorded the outcome.
func (a *attempt) finish(ctx context.Context, outcome journal.DeliveryOutcome) bool {
	id := a.entry.ID
	req := a.entry.Request
	event := journal.Delivery{
		From: req.Source, To: deliveredTo(req), Endpoint: endpointOf(req.Target),
		Mechanism: req.Mechanism, Attempt: a.entry.Attempt + 1, Outcome: outcome, HTTP: a.exchange,
	}
	changed, err := kernel.Write(a.c, a.e.cells, a.scope, func(st *State, _ clock.Instant, tx *kernel.Tx) (bool, *awserr.Error) {
		// Import and Reset retire cells under the gate's exclusive side and
		// Write holds its shared side, so the check cannot race them.
		cur, ok := st.entries[id]
		if a.cell.Retired() || !ok || cur.Attempt != a.entry.Attempt {
			tx.Unchanged()
			return false, nil
		}
		a.journal(ctx, event)
		r, retry := outcome.(journal.Retrying)
		if retry {
			// The claim ends in the write that arms the retry, so a retry
			// due at once finds the entry free when its timer fires.
			cur.Attempt++
			cur.NextAt = r.Next
			cur.Running = false
			st.update(cur)
		} else {
			st.remove(id)
		}
		// In a lane the head goes next, which after a retry is another
		// entry when an earlier commit's delivery arrived during the
		// attempt: enqueue left it for this write to arm.
		next, ok := cur, retry
		if l, inLane := laneOf(&cur); inLane {
			next, ok = st.nextInLane(l)
		}
		if !ok {
			return true, nil
		}
		if next.NextAt.Compare(a.due) < 0 {
			next.NextAt = a.due
			st.update(next)
		}
		tx.Arm(a.e.attempt, timerID(a.scope, next.ID), next.NextAt)
		return true, nil
	})
	if err != nil {
		a.e.k.Log().LogAttrs(ctx, slog.LevelError, "outbox could not record a delivery attempt; the delivery stays pending for the next Rearm",
			slog.String("delivery", string(id)), slog.String("error", describe(err)))
		return false
	}
	if !changed {
		a.e.k.Log().LogAttrs(ctx, slog.LevelDebug, "outbox discarded the outcome of a delivery attempt: the delivery was reset, reloaded or moved on while the attempt ran",
			slog.String("delivery", string(id)), slog.Int("attempt", a.entry.Attempt+1))
	}
	return changed
}

// journal records d at the due instant, caused by the source call.
func (a *attempt) journal(ctx context.Context, d journal.Detail) {
	_, err := a.e.k.Journal().Append(journal.Event{Cause: a.entry.Cause, At: a.due, Scope: a.scope, Detail: d})
	if err != nil {
		a.e.k.Log().LogAttrs(ctx, slog.LevelWarn, "journal refused a delivery event",
			slog.String("delivery", string(a.entry.ID)), slog.String("error", err.Error()))
	}
}

// servicePrincipal is the AWS service principal that makes deliveries by m;
// "" for the Lambda and ESM mechanisms, which run as the function's
// execution role (delivery.Request.Sender), never as a service principal.
func servicePrincipal(m delivery.Mechanism) string {
	switch m {
	case delivery.SNSToSQS, delivery.SNSToLambda, delivery.SNSToHTTP:
		return "sns.amazonaws.com"
	case delivery.S3ToSQS, delivery.S3ToSNS, delivery.S3ToLambda:
		return "s3.amazonaws.com"
	case delivery.EventsToLambda, delivery.EventsToSQS, delivery.EventsToSNS, delivery.EventsToEvents, delivery.EventsToStates:
		return eventsPrincipal
	case delivery.CloudWatchToSNS:
		// The topic policy grants cloudwatch.amazonaws.com SNS:Publish
		// (cloudwatch-alarms.md 5.3).
		return "cloudwatch.amazonaws.com"
	case delivery.CloudWatchToLambda:
		// The function policy names lambda.alarms.cloudwatch.amazonaws.com
		// (cloudwatch-alarms.md 6.1).
		return "lambda.alarms.cloudwatch.amazonaws.com"
	case delivery.LambdaToSQS, delivery.LambdaToSNS, delivery.LambdaToLambda, delivery.LambdaToEvents, delivery.LambdaToS3,
		delivery.ESMToSQS, delivery.ESMToSNS:
	case delivery.SchedulerToLambda, delivery.SchedulerToSQS, delivery.SchedulerToEvents, delivery.SchedulerToSNS, delivery.SchedulerToStates:
		// Scheduler delivers as the schedule's execution role
		// (delivery.Request.As, scheduler.md 14.4.4).
	}
	return ""
}

// retryable reports whether a target error is server-side, which the
// delivering service retries: a server fault, a 5xx, a 429 or a throttling
// error. Anything else is client-side (the queue or function is gone, the
// message is invalid for it) and is not retried (sns.md 7.1).
func retryable(id awserr.Identity) bool {
	return id.Retryable || id.Fault == awserr.Receiver || id.Status >= 500 || id.Status == 429
}

// unimplemented reports whether err says understudy does not implement the
// target operation; retrying cannot help, so the delivery is dropped with
// that message.
func unimplemented(err *awserr.Error) bool {
	_, ok := err.Origin.(awserr.Unimplemented)
	return ok
}

// denied reports whether err is the target refusing the delivery on its
// policy: an authorization denial under iam.enforce=enforce.
func denied(err *awserr.Error) bool {
	_, ok := err.Origin.(awserr.Denial)
	return ok
}

// describe renders a target error for a journal reason: its shape and
// message.
func describe(err *awserr.Error) string {
	if err.Message == "" {
		return string(err.ID.Shape)
	}
	return string(err.ID.Shape) + ": " + err.Message
}
