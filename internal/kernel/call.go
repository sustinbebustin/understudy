package kernel

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// Call is the context of one operation invocation, external or internal.
// The edge (NewCall), Invoke and the timer dispatch build it; handlers read
// it through accessors and may Touch resources. A Call belongs to one
// pipeline run and is not reused.
type Call struct {
	k     *Kernel
	id    ids.RequestID
	scope aws.Scope
	// region is where an external request asserts its region from; nil
	// for internal and timer calls, which assert none.
	region    aws.RegionSource
	principal identity.Principal
	// verified is the credentials the edge verified; nil unless SigV4
	// verification is on and passed.
	verified auth.Auth
	// signer is how the identity store resolved the signing access key, in
	// both sigv4 modes; nil when no key signed the call.
	signer identity.Resolution
	origin ref.Origin
	// mode is how an internal call is authorized; nil for external and
	// timer calls.
	mode PrincipalMode
	// forwarder is the service of the call that made this forward-access
	// call (AsCaller); nil for every other call.
	forwarder *registry.Service
	// forwardedFor is the delivery whose call made this forward-access
	// call; the zero AsService for every other call.
	forwardedFor AsService
	op           *registry.Operation // nil only for an operation the service does not model
	opID         ref.OperationID
	// label names the call in diagnostics: its operation, or the timer kind
	// of a timer callback.
	label string
	event ref.EventID
	cause ref.Cause
	// link is what the Linker found about an external call; nil for every
	// other call and without a Linker.
	link Link
	// links are the related events an internal call's Target named; the
	// call's journal event carries them.
	links []ref.EventID
	// onLatency is the internal call's Target.OnLatency; nil for every
	// other call, and once called.
	onLatency func()
	// withdrawn is the internal call's Target.Withdrawn, or what
	// WithdrawWhen set; nil for every other call.
	withdrawn func() bool
	admitted  clock.Instant
	endpoint  Endpoint
	trace     string
	headers   http.Header
	elapsed   func() time.Duration

	holding atomic.Bool
	// deferred is the authorization an AuthorizedAfterResolve binding's
	// call owes, set at step 8; nil for every other call.
	deferred *deferred
	// scoped is what the binding's WithResourcesFor options resolved, set
	// once at step 7 before the handler runs; nil without the option.
	scoped scoping
	// keys are the binding's WithConditionKeys for the input, set once at
	// step 8.
	keys ConditionKeys
	// actionKeys are the binding's WithConditionKeysFor for the input, set
	// once at step 8 beside keys; nil without the option. The access
	// record keeps the iam:PassedToService an iam:PassRole pair carries
	// from the two.
	actionKeys ActionKeys
	// denialResource is the binding's WithDenialResource for the input,
	// set once at step 7; "" without the option.
	denialResource string
	// chosenPrimary is the binding's WithPrimaryAction for the input, set
	// once at step 7; the zero action without the option (primary).
	chosenPrimary registry.IAMAction

	mu      sync.Mutex
	touched []aws.ARN
	// paired is what touched held when step 8, or a deferred
	// authorization, formed the call's pairs (fixPairing); nil until then,
	// and for a call that is never asked, whose record pairs with every
	// touched resource.
	paired []aws.ARN
	// authorized are the pairs the handler asked about through Authorize,
	// in order, without repeats, each with the keys it was first asked
	// with.
	authorized []askedPair
	// roleAsked are the questions the handler asked through AuthorizeAs
	// about an execution role, in order.
	roleAsked []roleAsk
	// success are the response headers the handler set with
	// SetSuccessHeader; nil until it sets one.
	success http.Header
}

// askedPair is a pair a handler asked about through Authorize and the
// condition keys it supplied; the access record keeps iam:PassedToService
// from them.
type askedPair struct {
	pair Pair
	keys ConditionKeys
}

// roleAsk is a question a handler asked through AuthorizeAs about an
// execution role: the role session the mode resolved to and the query.
type roleAsk struct {
	principal identity.Principal
	query     AuthzQuery
}

// Endpoint is a scheme and host the emulator is reached at, as
// emulator-minted URLs carry it (ADR 0013).
type Endpoint struct {
	Scheme string // "http" or "https"
	Host   string // the request's Host header as received, or understudy's own listener address; with its port, if any
}

// String returns scheme://host.
func (e Endpoint) String() string { return e.Scheme + "://" + e.Host }

// ID returns the request id: x-amzn-RequestId for external calls.
func (c *Call) ID() ids.RequestID { return c.id }

// Scope returns the account and region the call runs in.
func (c *Call) Scope() aws.Scope { return c.scope }

// RegionSource returns where the call's region came from (ARCHITECTURE.md
// 7): the credential scope a SigV4 request signed for, or aws.None for a
// SigV2 or anonymous request and for every internal and timer call, whose
// region is the scope it was given.
func (c *Call) RegionSource() aws.RegionSource {
	if c.region == nil {
		return aws.None{}
	}
	return c.region
}

// Principal returns who makes the call.
func (c *Call) Principal() identity.Principal { return c.principal }

// VerifiedAuth returns the credentials the edge verified the request's
// signature with, and false when it verified none: under sigv4 parse, for
// an anonymous request and for every internal and timer call. S3 reads it
// for the payload hash the signature covers, which a presigned URL may
// carry in its query, and to verify aws-chunked chunk signatures
// (ARCHITECTURE.md 7).
func (c *Call) VerifiedAuth() (auth.Auth, bool) { return c.verified, c.verified != nil }

// SigningKey returns how the identity store resolved the access key that
// signed the request, and false when no key did (anonymous, internal and
// timer calls). Unlike VerifiedAuth it is set under sigv4 parse too, so a
// service can tell a temporary credential from a long-term one in both
// modes.
func (c *Call) SigningKey() (identity.Resolution, bool) { return c.signer, c.signer != nil }

// Origin returns where the call came from.
func (c *Call) Origin() ref.Origin { return c.origin }

// Mode returns how an internal call is authorized (Target.As); nil for
// external and timer calls.
func (c *Call) Mode() PrincipalMode { return c.mode }

// ForwardedBy returns the service whose call made this forward-access call
// (AsCaller), as kms:ViaService names it, and false for every other call
// and for one a timer callback made.
func (c *Call) ForwardedBy() (*registry.Service, bool) { return c.forwarder, c.forwarder != nil }

// ForwardedDelivery returns the delivery this forward-access call
// (AsCaller) is made for, when the call that made it is one a service
// principal delivers (AsService): KMS generating the data key SQS needs to
// store what SNS delivers. The original principal is then the service
// principal, and the source keys it sent are its own
// (iam-enforcement-surfaces.md 8.1). It is false for every other call.
func (c *Call) ForwardedDelivery() (AsService, bool) {
	return c.forwardedFor, c.forwardedFor != (AsService{})
}

// Op returns the operation's descriptor. It is nil only for a request that
// names an operation its service does not model, which never reaches a
// handler.
func (c *Call) Op() *registry.Operation { return c.op }

// OperationID returns the operation the call names, modeled or not.
func (c *Call) OperationID() ref.OperationID { return c.opID }

// Event returns the call's journal event, the parent of everything the call
// causes.
func (c *Call) Event() ref.EventID { return c.event }

// Links returns the related events an internal call's Target named besides
// its parent; nil for every other call.
func (c *Call) Links() []ref.EventID { return c.links }

// Cause returns the call's parent event and trace; a root call has a zero
// parent.
func (c *Call) Cause() ref.Cause { return c.cause }

// Admitted returns the admission instant: the journal time and request time
// of the call. Deferred work carries the instant that triggered it.
// State deadlines use the commit instant Write passes instead.
func (c *Call) Admitted() clock.Instant { return c.admitted }

// Endpoint returns the scheme and host the client addressed. An internal
// call inherits its parent's, and a timer's call, which every delivery runs
// under, has understudy's own (Options.Endpoint).
func (c *Call) Endpoint() Endpoint { return c.endpoint }

// Trace returns the X-Amzn-Trace-Id the request carried, or the parent
// call's, so a delivery chain keeps one trace.
func (c *Call) Trace() string { return c.trace }

// WithdrawWhen makes every later Write of the call ask gone first, as a
// Write of an internal call asks its Target.Withdrawn, under the same terms:
// a Write that finds gone true answers RequestAborted and changes nothing.
// It is for a timer callback that recorded its outcome in one Write and
// describes it in another cell with a second: a reset or snapshot load
// between the two drops what the second would describe. Only the goroutine
// that runs the call may use it, between two Writes.
func (c *Call) WithdrawWhen(gone func() bool) { c.withdrawn = gone }

// Withdrawn reports whether the call's caller no longer wants it
// (Target.Withdrawn, WithdrawWhen). A callee whose Write failed asks it to
// tell a withdrawal, which is no fault, from a failure.
func (c *Call) Withdrawn() bool { return c.withdrawn != nil && c.withdrawn() }

// Header returns one of the unmodeled request headers the kernel keeps for
// handlers (CallHeaders), and false when the request did not send it or the
// header is not kept. For a presigned SigV4 request the edge passes the
// x-amz-* query parameters as sent headers (auth.HoistedHeader).
func (c *Call) Header(name string) (string, bool) {
	v := c.headers.Values(name)
	if len(v) == 0 {
		return "", false
	}
	return v[0], true
}

// SetSuccessHeader sets a response header that the call sends only if it
// succeeds, replacing a value set before. It is for a header AWS sends
// beside a modeled output that is not a member of it, such as S3's
// x-amz-bucket-region on ListObjectsV2. An overlay cannot add such a
// member (ADR 0002). The kernel hands the headers on in the call's Output,
// and the edge writes them beside the codec's answer on every protocol.
// When the call fails anyway, through the handler's error, a deferred
// denial, an after-commit fault or a strict refusal, the headers are
// dropped with the output, so an error carries only its own
// awserr.Error.Headers. An internal caller of Invoke receives the output
// alone and never sees them (ARCHITECTURE.md 3).
func (c *Call) SetSuccessHeader(name, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.success == nil {
		c.success = http.Header{}
	}
	c.success.Set(name, value)
}

// Touch records resources the call reads or changes. The journal lists
// them on the call's event and fault rules match on them. The access
// recorder pairs the operation's IAM actions only with the resources
// touched by the time step 8 (or the deferred authorization) formed its
// pairs, or with every touched resource for a call that is never asked
// (ARCHITECTURE.md 17); a Touch after that reaches the journal only.
func (c *Call) Touch(arns ...aws.ARN) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range arns {
		if !slices.Contains(c.touched, a) {
			c.touched = append(c.touched, a)
		}
	}
}

// Record journals d as an event the call caused, at its admission instant
// in scope (the affected resource's, which a cross-scope effect makes
// differ from the call's). The kernel stamps the cause, the call's event
// and trace, so a handler describes what happened but never links it
// (ARCHITECTURE.md 10). The journal refuses only a malformed detail, a
// caller bug, which is logged while the call goes on, as for the
// pipeline's own events. A record that describes a state change belongs on
// the Write that makes it: Tx.Record.
func (c *Call) Record(ctx context.Context, scope aws.Scope, d journal.Detail) {
	if err := c.k.record(c.effectCause(), c.admitted, scope, d); err != nil {
		c.k.log.LogAttrs(ctx, slog.LevelWarn, "journal refused an event a handler recorded",
			slog.String("op", c.label), slog.String("request_id", string(c.id)), slog.String("error", err.Error()))
	}
}

func (k *Kernel) record(cause ref.Cause, at clock.Instant, scope aws.Scope, d journal.Detail) error {
	_, err := k.journal.Append(journal.Event{Cause: cause, At: at, Scope: scope, Detail: d})
	return err
}

// Touched returns the resources the call has touched so far, in first-touch
// order.
func (c *Call) Touched() []aws.ARN {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.touched)
}

// successHeaders returns a copy of the headers set with SetSuccessHeader;
// nil when none were set.
func (c *Call) successHeaders() http.Header {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.success.Clone()
}

// fixPairing returns the resources the call has touched so far and fixes
// them as the ones the access record pairs its actions with; a later call
// returns the same set.
func (c *Call) fixPairing() []aws.ARN {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paired == nil {
		c.paired = append([]aws.ARN{}, c.touched...)
	}
	return slices.Clone(c.paired)
}

// pairingResources returns the resources the access record pairs the
// call's actions with: those fixPairing fixed, else every touched one.
func (c *Call) pairingResources() []aws.ARN {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paired != nil {
		return slices.Clone(c.paired)
	}
	return slices.Clone(c.touched)
}

// effectCause is the cause of an event or delivery the call produces: the
// call's event, in its trace.
func (c *Call) effectCause() ref.Cause { return ref.Cause{Parent: c.event, Trace: c.cause.Trace} }

// asked keeps p, a pair the handler asked about through Authorize with
// keys, for the access record.
func (c *Call) asked(p Pair, keys ConditionKeys) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.ContainsFunc(c.authorized, func(a askedPair) bool { return a.pair == p }) {
		c.authorized = append(c.authorized, askedPair{pair: p, keys: keys})
	}
}

// authorizedPairs returns the pairs the handler asked about through
// Authorize, in order, with their keys.
func (c *Call) authorizedPairs() []askedPair {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.authorized)
}

// askedAsRole notes that the handler asked through AuthorizeAs whether the
// execution role session p may perform q's pairs.
func (c *Call) askedAsRole(p identity.Principal, q AuthzQuery) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roleAsked = append(c.roleAsked, roleAsk{principal: p, query: q})
}

// roleAsks returns the questions the handler asked through AuthorizeAs
// about an execution role, in order.
func (c *Call) roleAsks() []roleAsk {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.roleAsked)
}

// CallHeaders is the closed set of unmodeled request headers a Call keeps
// for its handler: the trace header SQS copies into AWSTraceHeader, the
// query-compatibility mode, the client's user agent, and the four headers
// S3 reads to decode an aws-chunked body (Content-Encoding, which
// UploadPart does not model, its framing mode, declared trailer and
// decoded length).
func CallHeaders() []string {
	return []string{
		"Content-Encoding", "User-Agent", "X-Amz-Content-Sha256", "X-Amz-Decoded-Content-Length", "X-Amz-Trailer",
		"X-Amzn-Query-Mode", "X-Amzn-Trace-Id",
	}
}

// ExternalCall describes a request the edge admitted.
type ExternalCall struct {
	RequestID ids.RequestID
	// Operation is what the request names; the kernel resolves it against
	// the registry, and a name the service does not model gives a Call whose
	// Op is nil.
	Operation ref.OperationID
	Scope     aws.Scope
	// RegionSource is where the request asserts its region from (ARCHITECTURE.md
	// 7): the SigV4 credential scope, or none for SigV2 and anonymous
	// requests. nil is read as aws.None.
	RegionSource aws.RegionSource
	Principal    identity.Principal
	// Verified is the credentials whose signature the edge verified; the
	// edge sets it only after a successful verification under sigv4
	// verify, and nil means none was verified.
	Verified auth.Auth
	// Signer is how the identity store resolved the signing access key,
	// whether or not the edge verified the signature; nil means no key.
	Signer   identity.Resolution
	Origin   ref.External
	Admitted clock.Instant
	Endpoint Endpoint
	// Header is the request's header; the call keeps CallHeaders only.
	Header http.Header
}

// NewCall builds the Call of an external request. When a Linker ties the
// principal to a running invocation, the call becomes that invocation's
// child; otherwise it roots its own trace, and when the Linker finds it
// came from a function container with unminted credentials, journal begin
// journals an Advisory it causes.
func (k *Kernel) NewCall(e ExternalCall) *Call {
	op, _ := k.reg.Operation(e.Operation)
	kept := http.Header{}
	for _, name := range CallHeaders() {
		if v := e.Header.Values(name); len(v) > 0 {
			kept[name] = slices.Clone(v)
		}
	}
	src := e.RegionSource
	if src == nil {
		src = aws.None{}
	}
	c := &Call{
		k:         k,
		id:        e.RequestID,
		scope:     e.Scope,
		region:    src,
		principal: e.Principal,
		verified:  e.Verified,
		signer:    e.Signer,
		origin:    e.Origin,
		op:        op,
		opID:      e.Operation,
		label:     e.Operation.String(),
		admitted:  e.Admitted,
		endpoint:  e.Endpoint,
		trace:     kept.Get("X-Amzn-Trace-Id"),
		headers:   kept,
		elapsed:   k.clock.Stopwatch(),
	}
	if k.linker != nil {
		c.link = k.linker.Link(e.Principal, e.Origin.RemoteAddr)
		if l, ok := c.link.(Linked); ok {
			c.cause = l.Cause
		}
	}
	return c
}
