package access

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/policydoc"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// Mode says whom AWS would authorize a call as (ARCHITECTURE.md 3.2,
// PrincipalMode); an Entry's Principal is whom the mode resolved to.
//
//sumtype:decl
type Mode interface{ isMode() }

// Direct is a request a principal made itself, over the wire.
type Direct struct{}

// AsCaller is a forward-access call AWS charges to the original caller: S3,
// Secrets Manager and SQS calling KMS (iam-sts-kms.md 5.8). One made while a
// service principal delivers is that delivery's, an AsService.
type AsCaller struct{}

// AsExecutionRole is a call AWS makes as a function's execution role: event
// source mapping polls and Lambda log writes. It is also a permission a
// service checked the role has before storing a configuration that relies
// on it, such as a Lambda destination (kernel.AuthorizeAs).
type AsExecutionRole struct{}

// AsService is a delivery a service principal makes from Source, gated by
// the target's resource policy, or a call the target forwards to store it,
// such as SQS's to the key of an encrypted queue. SourceAccount is the
// aws:SourceAccount the delivery sends, zero when it sends none
// (iam-enforcement-surfaces.md 8.1).
type AsService struct {
	Source        aws.ARN
	SourceAccount aws.AccountID
}

func (Direct) isMode()          {}
func (AsCaller) isMode()        {}
func (AsExecutionRole) isMode() {}
func (AsService) isMode()       {}

// Outcome is how a recorded call ended. Injected faults are never recorded.
//
//sumtype:decl
type Outcome interface{ isOutcome() }

// Succeeded is a call that returned a result.
type Succeeded struct{}

// Failed is a call that returned an AWS error; its permissions are still
// needed, because the application handles the failure.
type Failed struct{ Code string }

func (Succeeded) isOutcome() {}
func (Failed) isOutcome()    {}

// Entry is one call: the IAM actions it used and every resource it
// touched. Record pairs each action with the touched resources of its own
// service, unless Pairs names the pairs the call needed.
type Entry struct {
	// Principal is a ServicePrincipal when Mode is AsService and an Identity
	// otherwise; a role session is its Role (see Principal).
	Principal Principal
	Mode      Mode
	// Service is the IAM prefix of the operation's service, such as "s3".
	// An action under this prefix with no touched resource of its service
	// is granted on "*"; an action under another prefix (iam:PassRole on
	// CreateFunction) only on a touched resource of its service.
	Service   string
	Actions   []registry.IAMAction
	Resources []aws.ARN
	// Pairs, when non-nil, are the (action, resource) pairs the call needed
	// and replace the pairing of Actions with Resources, so CopyObject's
	// s3:GetObject covers its source alone (iam-enforcement-surfaces.md
	// 12.6); an S3 object is folded into its BucketObjects as for
	// Resources.
	Pairs   []Pair
	Outcome Outcome
	// At is the call's admission instant in emulator time.
	At time.Time
}

// Pair is one action on one scope; Resource is OnResource or AnyResource.
type Pair struct {
	Action   registry.IAMAction
	Resource Scope
	// PassedToService is the iam:PassedToService an iam:PassRole call sent,
	// such as "states.amazonaws.com"; "" when it sent none. A policy grants
	// the pass on that condition (iam-enforcement-surfaces.md 12.6).
	PassedToService string
	// GrantedByResource is a pair the resource's own policy grants every
	// principal of its account, such as an SSE-KMS write under an AWS managed
	// key (iam-evaluation.md 4.3). The record keeps it; Policy leaves it out,
	// since the caller needs no permission of its own.
	GrantedByResource bool
}

// EntryProblem is why Record refused an Entry.
type EntryProblem uint8

// EntryProblem values.
const (
	EntryNoPrincipal EntryProblem = iota + 1
	EntryNoMode
	EntryNoOutcome
	// EntryNoInstant is an Entry whose At is the zero time.
	EntryNoInstant
	// EntryInvalidPrincipal is a Principal whose String ParsePrincipal does
	// not read back as that principal, such as a Role without an account or
	// with a path lacking its slashes.
	EntryInvalidPrincipal
	// EntryModeMismatch is an AsService entry whose Principal is not a
	// ServicePrincipal, or another mode's entry whose Principal is one.
	EntryModeMismatch
	// EntryInvalidAction is an action with an empty Prefix or Name, which
	// would render as an action IAM rejects.
	EntryInvalidAction
	// EntryNoService is an Entry without the IAM prefix of its operation's
	// service, without which an action of another service could not be
	// told from the operation's own.
	EntryNoService
	// EntryNoPairScope is a Pair without a Resource, which no policy
	// statement could name.
	EntryNoPairScope
)

// EntryError is an Entry Record refused; nothing of it was recorded.
type EntryError struct {
	Problem EntryProblem
	// Principal is the entry's principal as text, empty when it had none.
	Principal string
	Actions   []registry.IAMAction
}

// Error describes the refusal and how to complete the entry.
func (e *EntryError) Error() string {
	var problem string
	switch e.Problem {
	case EntryNoPrincipal:
		problem = "it has no Principal; set the IAM identity or service principal the call's mode resolved to"
	case EntryNoMode:
		problem = "it has no Mode; set Direct, AsCaller, AsExecutionRole or AsService"
	case EntryNoOutcome:
		problem = "it has no Outcome; set Succeeded or Failed"
	case EntryNoInstant:
		problem = "its At is the zero time; set the call's admission instant from the emulator clock"
	case EntryInvalidPrincipal:
		problem = "its Principal is malformed, so no request could name it; give a Root, User or Role a 12-digit account, " +
			"a path of \"/\" or \"/<segments>/\" and an IAM name, and a ServicePrincipal a name ending in .amazonaws.com"
	case EntryModeMismatch:
		problem = "its Mode does not fit its Principal; an AsService delivery is attributed to a ServicePrincipal and every other mode to a Root, User or Role"
	case EntryInvalidAction:
		problem = "an action has an empty Prefix or Name, so no policy could grant it; take the actions from the operation's registry descriptor"
	case EntryNoService:
		problem = "it has no Service; set the IAM prefix of the operation's service (registry.Service.IAMPrefix)"
	case EntryNoPairScope:
		problem = "a Pair has no Resource; set OnResource for the resource the action needed, or AnyResource for none"
	default:
		problem = fmt.Sprintf("problem %d", uint8(e.Problem))
	}
	return fmt.Sprintf("access: Record refused the call of %v by %q, so the access record lacks it and earlier records are unchanged: %s",
		e.Actions, e.Principal, problem)
}

// Use aggregates the calls of one principal, in one mode, of one action on
// one resource.
type Use struct {
	Principal Principal
	Mode      Mode
	Action    registry.IAMAction
	Resource  Scope
	// PassedToService is the Pair's: uses of iam:PassRole that pass a role
	// to different services are kept apart.
	PassedToService string
	// GrantedByResource is the Pair's: a use the resource's policy grants is
	// kept apart from one that needs the caller's own permission.
	GrantedByResource bool
	Calls             int // every call, failures included
	Failures          int
	First, Last       time.Time
}

// Scope is what a Use's action was called on.
//
//sumtype:decl
type Scope interface{ isScope() }

// OnResource is an action called on one resource of its own service.
type OnResource struct{ ARN aws.ARN }

// BucketObjects is an action called on objects of one S3 bucket, whose
// ARN is Bucket: every object a call touched (arn:aws:s3:::<bucket>/<key>)
// is recorded under its bucket, so the record grows with the buckets a run
// used rather than its keys, and a policy grants it as
// arn:aws:s3:::<bucket>/*. The journal keeps each call's exact objects.
type BucketObjects struct{ Bucket aws.ARN }

// AnyResource is an action of the operation's own service whose call
// touched no resource of that service, such as sqs:ListQueues; a policy
// grants it on "*".
type AnyResource struct{}

func (OnResource) isScope()    {}
func (BucketObjects) isScope() {}
func (AnyResource) isScope()   {}

// scopeText is the policy Resource text of s, which Usage sorts by. An
// ARN is escaped, because a * or ? in a resource name (an S3 key or a log
// stream may hold them) would otherwise widen the grant to other
// resources; BucketObjects is its escaped bucket ARN followed by /*.
func scopeText(s Scope) string {
	switch s := s.(type) {
	case OnResource:
		return policydoc.Literal(s.ARN.String())
	case BucketObjects:
		return policydoc.Literal(s.Bucket.String()) + "/*"
	case AnyResource:
	}
	return "*"
}

// scopeOf is the scope a touched resource is recorded under: its bucket's
// objects for an S3 object, the resource itself otherwise.
func scopeOf(a aws.ARN) Scope {
	if bucket, object := s3ObjectBucket(a); object {
		return BucketObjects{Bucket: aws.ARN{Partition: a.Partition, Service: "s3", Resource: bucket}}
	}
	return OnResource{ARN: a}
}

// s3ObjectBucket returns the bucket of an S3 object ARN,
// arn:<partition>:s3:::<bucket>/<key>; false for any other ARN, a bucket's
// and an access point's (which carries a region and account) included.
func s3ObjectBucket(a aws.ARN) (string, bool) {
	if a.Service != "s3" || a.Region != "" || a.Account != "" {
		return "", false
	}
	bucket, _, object := strings.Cut(a.Resource, "/")
	return bucket, object && bucket != ""
}

// scopesFor pairs action with the touched resources of its own service,
// because IAM authorizes an action only against its service's resource
// types; STS actions act on IAM roles. An S3 object is paired as its
// bucket's objects (scopeOf). An action with no such resource is
// granted on "*" when it is of the operation's service, opService
// (sqs:ListQueues), and not at all when it is of another (iam:PassRole on
// a CreateFunction that passed no role): the call did not use it.
func scopesFor(action registry.IAMAction, opService string, resources []aws.ARN) []Scope {
	service := action.Prefix
	if service == "sts" {
		service = "iam"
	}
	var out []Scope
	for _, r := range resources {
		if r.Service == service {
			out = append(out, scopeOf(r))
		}
	}
	if len(out) == 0 && action.Prefix == opService {
		out = append(out, AnyResource{})
	}
	return out
}

// Filter selects uses; a zero field matches everything. A malformed
// Principal selects nothing, because Record refuses one.
type Filter struct {
	Principal Principal
	// Service is an IAM action prefix, such as "sqs".
	Service string
}

func (f Filter) matches(u *Use) bool {
	return (f.Principal == nil || canonical(f.Principal) == u.Principal) && (f.Service == "" || f.Service == u.Action.Prefix)
}

// Requirement is a resource-policy statement a delivery needs in AWS: the
// policy of Target must allow Principal to call Action from Source.
type Requirement struct {
	Target    aws.ARN
	Principal ServicePrincipal
	Action    registry.IAMAction
	Source    aws.ARN
	// SourceAccount is the aws:SourceAccount the delivery sends, zero when
	// it sends none, so the statement carries exactly the keys AWS sends
	// (iam-enforcement-surfaces.md 12.6).
	SourceAccount aws.AccountID
}

// Recorder records which IAM actions each principal used. The zero value is
// ready to use, and a Recorder is safe for concurrent use. It keeps one Use
// per distinct (principal, mode, action, resource, PassedToService,
// GrantedByResource), S3 objects counted per bucket (BucketObjects), so
// memory grows with the variety of calls, not their number.
type Recorder struct {
	mu   sync.Mutex
	uses map[useKey]*Use
}

type useKey struct {
	principal Principal
	mode      Mode
	action    registry.IAMAction
	resource  Scope
	passedTo  string
	granted   bool
}

// Record adds a call. It refuses, with an *EntryError and recording
// nothing, an Entry whose Principal, Mode or Outcome is nil, whose At is
// zero, whose Service is empty, whose Principal ParsePrincipal would not
// read back from its String, whose Mode does not fit its Principal, or
// with an action lacking its Prefix or Name: none has a default the kernel
// could rely on without stating it (a zero At would pin Use.First to the
// zero time), and a malformed principal could never be queried.
func (r *Recorder) Record(e Entry) error {
	if err := checkEntry(e); err != nil {
		return err
	}
	principal := canonical(e.Principal)
	failed := false
	switch e.Outcome.(type) {
	case Failed:
		failed = true
	case Succeeded:
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.uses == nil {
		r.uses = map[useKey]*Use{}
	}
	for _, k := range useKeys(principal, e) {
		u, ok := r.uses[k]
		if !ok {
			u = &Use{
				Principal: principal, Mode: e.Mode, Action: k.action, Resource: k.resource,
				PassedToService: k.passedTo, GrantedByResource: k.granted, First: e.At, Last: e.At,
			}
			r.uses[k] = u
		}
		u.Calls++
		if failed {
			u.Failures++
		}
		if e.At.Before(u.First) {
			u.First = e.At
		}
		if e.At.After(u.Last) {
			u.Last = e.At
		}
	}
	return nil
}

// useKeys returns the distinct uses of e by principal, in order: e's Pairs
// when it has them, else each action paired with the touched resources of
// its service. An Entry is one call, so a use it names twice (CopyObject
// onto its own source, or a repeated action) counts once.
func useKeys(principal Principal, e Entry) []useKey {
	var out []useKey
	add := func(p Pair) {
		k := useKey{principal: principal, mode: e.Mode, action: p.Action, resource: p.Resource, passedTo: p.PassedToService, granted: p.GrantedByResource}
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	if e.Pairs != nil {
		for _, p := range e.Pairs {
			if on, ok := p.Resource.(OnResource); ok {
				p.Resource = scopeOf(on.ARN)
			}
			add(p)
		}
		return out
	}
	for _, action := range e.Actions {
		for _, res := range scopesFor(action, e.Service, e.Resources) {
			add(Pair{Action: action, Resource: res})
		}
	}
	return out
}

// checkEntry returns the *EntryError Record refuses e with, or nil.
func checkEntry(e Entry) error {
	refuse := func(p EntryProblem) error {
		text := ""
		if e.Principal != nil {
			text = e.Principal.String()
		}
		return &EntryError{Problem: p, Principal: text, Actions: e.Actions}
	}
	switch {
	case e.Principal == nil:
		return refuse(EntryNoPrincipal)
	case e.Mode == nil:
		return refuse(EntryNoMode)
	case e.Outcome == nil:
		return refuse(EntryNoOutcome)
	case e.At.IsZero():
		return refuse(EntryNoInstant)
	case e.Service == "":
		return refuse(EntryNoService)
	}
	c := canonical(e.Principal)
	if p, err := ParsePrincipal(c.String()); err != nil || p != c {
		return refuse(EntryInvalidPrincipal)
	}
	_, service := e.Principal.(ServicePrincipal)
	_, delivery := e.Mode.(AsService)
	if service != delivery {
		return refuse(EntryModeMismatch)
	}
	invalid := func(a registry.IAMAction) bool { return a.Prefix == "" || a.Name == "" }
	if slices.ContainsFunc(e.Actions, invalid) || slices.ContainsFunc(e.Pairs, func(p Pair) bool { return invalid(p.Action) }) {
		return refuse(EntryInvalidAction)
	}
	if slices.ContainsFunc(e.Pairs, func(p Pair) bool { return p.Resource == nil }) {
		return refuse(EntryNoPairScope)
	}
	return nil
}

// Usage returns the uses f selects, sorted by principal, action, resource
// and mode.
func (r *Recorder) Usage(f Filter) []Use {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Use
	for _, u := range r.uses {
		if f.matches(u) {
			out = append(out, *u)
		}
	}
	slices.SortFunc(out, func(a, b Use) int {
		return cmp.Or(
			cmp.Compare(a.Principal.String(), b.Principal.String()),
			cmp.Compare(a.Action.String(), b.Action.String()),
			cmp.Compare(scopeText(a.Resource), scopeText(b.Resource)),
			cmp.Compare(a.PassedToService, b.PassedToService),
			cmp.Compare(modeRank(a.Mode), modeRank(b.Mode)),
			cmp.Compare(modeSource(a.Mode), modeSource(b.Mode)),
			compareBools(a.GrantedByResource, b.GrantedByResource),
		)
	})
	return out
}

// compareBools orders false before true.
func compareBools(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}

// Policy returns the least-privilege identity policy for principal
// (ARCHITECTURE.md 17): one Allow statement per (service, resource) with the
// exact resource ARN, the MintedPattern of a resource whose id understudy
// minted (so N minted keys under the same actions give one statement),
// arn:aws:s3:::<bucket>/* for the objects of a bucket, or "*" for an action
// of its operation's service without a resource of that service, listing
// every action used there in any mode, failed calls included. An action
// the document grants on "*" without a condition is left out of every
// other statement, an action it grants without a condition on a minted
// pattern is left out of a statement on an exact ARN the pattern matches,
// and a statement left with no action is dropped: the document allows the
// same pairs and is smaller, while the record itself is unchanged.
// sts:GetCallerIdentity is left out: it needs no permission and no policy
// can deny it (iam-enforcement-surfaces.md 5.1, 12.6). So is a use the
// resource's own policy grants (Use.GrantedByResource). A Role's policy
// covers every session of the role. ok is false when principal is nil or
// has no recorded use but those: there is no policy to write, and IAM
// rejects one without statements.
func (r *Recorder) Policy(principal Identity) (doc policydoc.Document, ok bool) {
	if principal == nil {
		return policydoc.Document{}, false
	}
	gs := groupUses(r.Usage(Filter{Principal: principal}))
	onStar := map[string]bool{}
	for g, as := range gs.actions {
		if g.resource == "*" && g.passedTo == "" {
			for _, a := range as {
				onStar[a] = true
			}
		}
	}
	onPattern := patternCover(gs.patterns)
	grants := make([]policydoc.Grant, 0, len(gs.actions))
	for g, as := range gs.actions {
		if g.resource != "*" || g.passedTo != "" {
			as = slices.DeleteFunc(as, func(a string) bool { return onStar[a] })
		}
		if on, ok := gs.exact[g]; ok {
			as = slices.DeleteFunc(as, func(a string) bool { return onPattern(a, on) })
		}
		if len(as) == 0 {
			continue
		}
		grants = append(grants, policydoc.Grant{Actions: as, Resources: []string{g.resource}, Condition: passedToCondition(g.passedTo)})
	}
	return policydoc.Render(grants)
}

// policyGroup is what Policy groups a use's action by: one statement each.
type policyGroup struct{ service, resource, passedTo string }

// policyGroups are the actions of each policyGroup, the ARN of each group
// on one exact resource, and a grant per action used without a condition
// on a minted pattern.
type policyGroups struct {
	actions  map[policyGroup][]string
	exact    map[policyGroup]aws.ARN
	patterns []policydoc.Grant
}

// groupUses groups uses for Policy, leaving out those that need no
// permission of the caller's.
func groupUses(uses []Use) policyGroups {
	gs := policyGroups{actions: map[policyGroup][]string{}, exact: map[policyGroup]aws.ARN{}}
	for i := range uses {
		u := &uses[i]
		if u.GrantedByResource || needsNoPermission(u.Action) {
			continue
		}
		g := policyGroup{service: u.Action.Prefix, resource: renderedScope(u.Mode, u.Resource), passedTo: u.PassedToService}
		gs.actions[g] = append(gs.actions[g], u.Action.String())
		on, isOn := u.Resource.(OnResource)
		if !isOn {
			continue
		}
		if _, minted := MintedPattern(u.Mode, on.ARN); !minted {
			gs.exact[g] = on.ARN
		} else if g.passedTo == "" {
			gs.patterns = append(gs.patterns, policydoc.Grant{Actions: []string{u.Action.String()}, Resources: []string{g.resource}})
		}
	}
	return gs
}

// patternCover reports whether patterns, grants on minted patterns without
// a condition, allow an action on an exact resource.
func patternCover(patterns []policydoc.Grant) func(action string, on aws.ARN) bool {
	doc, ok := policydoc.Render(patterns)
	return func(action string, on aws.ARN) bool {
		if !ok {
			return false
		}
		_, allowed := policydoc.Allows(doc, policydoc.Query{Action: action, Resource: on.String()}).(policydoc.Allowed)
		return allowed
	}
}

// renderedScope is the Resource text Policy renders and groups a use by:
// MintedPattern of a minted resource, scopeText otherwise.
func renderedScope(mode Mode, s Scope) string {
	if on, ok := s.(OnResource); ok {
		if pattern, minted := MintedPattern(mode, on.ARN); minted {
			return pattern
		}
	}
	return scopeText(s)
}

// passedToCondition is the Condition of a grant of iam:PassRole to
// service: StringEquals on iam:PassedToService (iam-enforcement-surfaces.md
// 12.6); none for "".
func passedToCondition(service string) policydoc.Condition {
	if service == "" {
		return nil
	}
	return policydoc.Condition{{
		Operator: policydoc.Operator{Test: policydoc.StringEquals},
		Key:      "iam:PassedToService",
		Values:   []policydoc.Value{policydoc.StringValue(service)},
	}}
}

// needsNoPermission reports whether Policy leaves action out:
// sts:GetCallerIdentity.
func needsNoPermission(action registry.IAMAction) bool {
	return action == registry.IAMAction{Prefix: "sts", Name: "GetCallerIdentity"}
}

// ResourceRequirements returns the resource-policy statements the recorded
// deliveries f selects would need in AWS, one per (target, service
// principal, action, source, source account), sorted by target, principal,
// action, source and source account: deliveries that differ only in the
// aws:SourceAccount they send need separate statements. f.Principal selects
// a service principal. A delivery recorded without a target of its
// action's service is left out: no resource policy gates it.
func (r *Recorder) ResourceRequirements(f Filter) []Requirement {
	var out []Requirement
	uses := r.Usage(f)
	for i := range uses {
		u := &uses[i]
		s, delivery := u.Mode.(AsService)
		service, byService := u.Principal.(ServicePrincipal)
		target, onResource := u.Resource.(OnResource)
		if delivery && byService && onResource {
			out = append(out, Requirement{Target: target.ARN, Principal: service, Action: u.Action, Source: s.Source, SourceAccount: s.SourceAccount})
		}
	}
	slices.SortFunc(out, func(a, b Requirement) int {
		return cmp.Or(
			cmp.Compare(a.Target.String(), b.Target.String()),
			cmp.Compare(a.Principal.Name, b.Principal.Name),
			cmp.Compare(a.Action.String(), b.Action.String()),
			cmp.Compare(a.Source.String(), b.Source.String()),
			cmp.Compare(a.SourceAccount.String(), b.SourceAccount.String()),
		)
	})
	return out
}

// Reset forgets every recorded call.
func (r *Recorder) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uses = nil
}

// modeRank orders modes for sorting.
func modeRank(m Mode) int {
	switch m.(type) {
	case Direct:
		return 0
	case AsCaller:
		return 1
	case AsExecutionRole:
		return 2
	case AsService:
		return 3
	default:
		return 4
	}
}

// modeSource is the delivery source of an AsService mode, then the source
// account it sends; "" otherwise.
func modeSource(m Mode) string {
	if s, ok := m.(AsService); ok {
		return s.Source.String() + " " + s.SourceAccount.String()
	}
	return ""
}
