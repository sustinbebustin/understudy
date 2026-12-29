package kernel

import (
	"context"
	"fmt"
	"strings"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// Target says where and as whom an internal call runs.
type Target struct {
	// Scope is the target resource's account and region.
	Scope aws.Scope
	// As is whom AWS would authorize the call as.
	As  PrincipalMode
	Via ref.Via
	// At is the admission instant of deferred work: a timer's due instant.
	// Zero means the parent call's admission instant.
	At clock.Instant
	// Resume is a stored cause the call continues, such as an outbox
	// entry's source call (ARCHITECTURE.md 10: state carries causes across
	// time). The call's journal parent and trace come from it instead of
	// from the parent call, whose TimerFired event only scheduled the work.
	// Zero means the parent call's event and trace.
	Resume ref.Cause
	// Links are related events the call continues besides its parent, as
	// an event source mapping's invocation links the batch's other
	// messages' enqueue events (ADR 0007).
	Links []ref.EventID
	// OnLatency, when set, is called once if a request-phase latency rule
	// holds the call: after the rules are evaluated and their hits
	// journaled, before the call waits out the latency. The outbox uses it
	// to let the next delivery attempt start while this one waits (ADR 0018,
	// amendment 2026-11-11). It runs on the call's goroutine and must not
	// block. Calls the handler makes do not inherit it.
	OnLatency func()
	// Withdrawn, when set, reports whether the caller no longer wants the
	// call. It is asked each time a request-phase latency hold of the call
	// ends, before the rules after it and the handler run, and at every
	// Write the call makes, before the write's function runs. A withdrawn
	// call answers RequestAborted there and changes nothing, as a call whose
	// client left during a hold does. The outbox uses it to stop the call of
	// a delivery that a reset or snapshot load dropped after the attempt
	// last checked.
	//
	// A Write asks under the gate's shared side and the cell's lock, so a
	// reset or load, which retire cells under the exclusive side, cannot
	// land between the answer and the write. Withdrawn must therefore take
	// no lock: an atomic read, such as store.Cell.Retired. A handler that
	// writes nothing, or does its work outside a Write (a function it waits
	// for, a request on the network), is not stopped once it has started.
	// Calls the handler makes do not inherit it.
	Withdrawn func() bool
}

// PrincipalMode says whom AWS authorizes an internal call as.
//
//sumtype:decl
type PrincipalMode interface{ isPrincipalMode() }

// AsCaller is a forward-access call charged to the original principal: S3,
// Secrets Manager, SSM Parameter Store, SQS, DynamoDB and CloudWatch Logs
// calling KMS, STS reading the role AssumeRole names, and Lambda reading a
// package from S3. The original principal can be a service principal's
// delivery (Call.ForwardedDelivery).
type AsCaller struct{}

// AsExecutionRole is a call made as an execution role: event source
// mapping polls and Lambda log writes as a function's, and Scheduler
// deliveries as a schedule's (scheduler.md 14.4.4).
type AsExecutionRole struct {
	Role aws.ARN
	// ID is the role's AROA... id the session carries, "" when unknown.
	ID string
	// Session is the role session name; "" is "understudy".
	Session string
}

// AsService is a delivery a service principal makes, gated by the target's
// resource policy. Source is the resource the delivery comes from (the
// topic, bucket or rule), which the access recorder pairs with the target's
// policy.
type AsService struct {
	Name   string // "sns.amazonaws.com"
	Source aws.ARN
	// SourceAccount is the aws:SourceAccount the delivery sends; zero when
	// it sends none (iam-enforcement-surfaces.md 8.1, 12.4).
	SourceAccount aws.AccountID
}

// AsPlatform is a call a service makes on its own behalf, which AWS
// authorizes no principal or resource policy for: an event source mapping
// invoking its function, S3 checking that a notification destination exists
// (iam-enforcement-surfaces.md 12.4) and DynamoDB's TTL sweep deleting
// expired items (dynamodb-local.md 5.1). It runs as the service principal
// Name; the access recorder leaves it out and step 8 does not ask about it,
// since no policy needs to grant it.
type AsPlatform struct{ Name string }

func (AsCaller) isPrincipalMode()        {}
func (AsExecutionRole) isPrincipalMode() {}
func (AsService) isPrincipalMode()       {}
func (AsPlatform) isPrincipalMode()      {}

// HoldingError is an Invoke or a nested Write made while a call holds a cell
// lock (ARCHITECTURE.md 8 rule 1).
type HoldingError struct {
	// Attempted is what the call tried: "kernel.Invoke of sqs.SendMessage"
	// or "kernel.Write".
	Attempted string
	// Holder is the call holding the lock.
	Holder string
}

func (e *HoldingError) Error() string {
	return fmt.Sprintf("%s from %s while %s holds a cell lock; a handler holds at most one cell lock and calls other services before kernel.Write or as an effect after it",
		e.Attempted, e.Holder, e.Holder)
}

// TargetError is an internal call the kernel cannot build.
type TargetError struct {
	Op     ref.OperationID
	Reason string
}

func (e *TargetError) Error() string {
	return fmt.Sprintf("kernel.Invoke of %s: %s", e.Op, e.Reason)
}

// Invoke runs an internal call through the full pipeline minus the wire
// codec and auth: journal, validation, faults, the handler, access record.
// The call is the parent's child in the journal, runs in t.Scope as the
// principal t.As resolves to, and is admitted at t.At, or at the parent's
// admission instant when t.At is zero. It returns Internal, never panics,
// when parent holds a cell lock.
func Invoke[In, Out any](ctx context.Context, k *Kernel, parent *Call, op Op[In, Out], t Target, in *In) (*Out, *awserr.Error) {
	c, out, err := k.invoke(ctx, parent, op.desc, t, in)
	if err != nil {
		return nil, err
	}
	typed, ok := out.(*Out)
	if !ok {
		k.discard(ctx, c, out)
		return nil, awserr.Internalf(&TargetError{Op: op.desc.ID, Reason: fmt.Sprintf("the handler's output is %T, want %T", out, (*Out)(nil))})
	}
	return typed, nil
}

// invoke is Invoke without its type parameters, so its body is compiled
// once rather than per operation (ADR 0001's binary budget): it returns
// the internal call and the output its handler answered, which Invoke
// checks is an *Out.
func (k *Kernel) invoke(ctx context.Context, parent *Call, desc *registry.Operation, t Target, in any) (*Call, any, *awserr.Error) {
	var id ref.OperationID
	if desc != nil {
		id = desc.ID
	}
	switch {
	case parent == nil:
		return nil, nil, awserr.Internalf(&TargetError{Op: id, Reason: "no parent call; internal calls run on behalf of a call or a timer"})
	case parent.holding.Load():
		return nil, nil, awserr.Internalf(&HoldingError{Attempted: "kernel.Invoke of " + id.String(), Holder: parent.label})
	case desc == nil:
		return nil, nil, awserr.Internalf(&TargetError{Reason: "the Op has no descriptor"})
	case t.As == nil:
		return nil, nil, awserr.Internalf(&TargetError{Op: id, Reason: "Target.As is nil; say whom AWS authorizes the call as"})
	case t.Scope.Account.IsZero():
		return nil, nil, awserr.Internalf(&TargetError{Op: id, Reason: "Target.Scope has no account; take it from the target resource"})
	}
	// An AuthorizedAfterResolve parent is asked at its first Invoke, before
	// the call: a denial is what Invoke returns.
	if err := parent.authorizeDeferred(); err != nil {
		return nil, nil, err
	}
	c := k.internalCall(parent, desc.ID, t)
	switch r := k.Dispatch(ctx, c, Ok{In: in, Wire: Synthesized{}}).(type) {
	case Output:
		return c, r.Out, nil
	case Failure:
		return nil, nil, r.Err
	case StatusOKFailure:
		return nil, nil, r.Err
	}
	return nil, nil, awserr.Internalf(&TargetError{Op: id, Reason: "Dispatch returned no result"})
}

// internalCall builds the call Invoke dispatches.
func (k *Kernel) internalCall(parent *Call, id ref.OperationID, t Target) *Call {
	op, _ := k.reg.Operation(id)
	at := t.At
	if at.IsZero() {
		at = parent.admitted
	}
	cause := t.Resume
	if cause == (ref.Cause{}) {
		cause = ref.Cause{Parent: parent.event, Trace: parent.cause.Trace}
	}
	var (
		forwarder    *registry.Service
		forwardedFor AsService
	)
	if _, forward := t.As.(AsCaller); forward && parent.op != nil {
		forwarder = parent.op.Service
		if d, ok := parent.mode.(AsService); ok {
			forwardedFor = d
		}
	}
	return &Call{
		forwarder:    forwarder,
		forwardedFor: forwardedFor,
		k:            k,
		id:           k.ids.RequestID().ForService(string(id.Service)),
		scope:        t.Scope,
		principal:    resolvePrincipal(parent, t.As),
		origin:       ref.Internal{Via: t.Via},
		mode:         t.As,
		op:           op,
		opID:         id,
		label:        id.String(),
		cause:        cause,
		links:        t.Links,
		onLatency:    t.OnLatency,
		withdrawn:    t.Withdrawn,
		admitted:     at,
		endpoint:     parent.endpoint,
		trace:        parent.trace,
		elapsed:      k.clock.Stopwatch(),
	}
}

// resolvePrincipal returns whom an internal call runs as: the parent's
// principal for a forward-access call, a session of the execution role, or
// the service principal.
func resolvePrincipal(parent *Call, m PrincipalMode) identity.Principal {
	switch m := m.(type) {
	case AsCaller:
		return parent.principal
	case AsExecutionRole:
		return executionRole(m)
	case AsService:
		return identity.ServicePrincipal{Name: m.Name}
	case AsPlatform:
		return identity.ServicePrincipal{Name: m.Name}
	}
	return identity.Anonymous{}
}

// defaultSession is the session name of an execution role call that names
// none: a function's execution role, since the access recorder keys on the
// role and no session of a real environment is involved.
const defaultSession = "understudy"

// executionRole is the session m runs internal calls as: the role from its
// ARN (arn:aws:iam::<account>:role<path><name>) with m's role id, under
// m's session name or defaultSession. A Scheduler delivery names its
// invocation's session and the role id IAM resolved (scheduler.md 7.2,
// 14.4.4). An ARN that names no role is anonymous.
func executionRole(m AsExecutionRole) identity.Principal {
	account, err := aws.ParseAccountID(m.Role.Account)
	rest, ok := strings.CutPrefix(m.Role.Resource, "role/")
	if err != nil || !ok || rest == "" {
		return identity.Anonymous{}
	}
	path, name := "/", rest
	if i := strings.LastIndexByte(rest, '/'); i >= 0 {
		path, name = "/"+rest[:i+1], rest[i+1:]
	}
	session := m.Session
	if session == "" {
		session = defaultSession
	}
	return identity.AssumedRole{
		Account: account,
		Role:    identity.RoleRef{Name: name, Path: path, ID: m.ID},
		Session: session,
		Source:  identity.FromAssumeRole{},
	}
}

// modeName is the journal's rendering of how an internal call is
// authorized; empty for external and timer calls.
func modeName(m PrincipalMode) string {
	switch m := m.(type) {
	case AsCaller:
		return "caller"
	case AsExecutionRole:
		return "execution-role"
	case AsService:
		return "service:" + m.Name
	case AsPlatform:
		return "platform:" + m.Name
	}
	return ""
}
