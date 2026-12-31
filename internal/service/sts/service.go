package sts

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/stsapi"
	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/authz"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/store"
)

// schemaVersion is the snapshot schema version of STS, which writes no
// sections.
const schemaVersion = 1

// Service is AWS STS. It keeps no state: the identity store holds the
// credentials it mints.
type Service struct {
	k        *kernel.Kernel
	clock    *clock.Clock
	identity *identity.Store
	opts     Options
}

// The service takes part in snapshots and resets, with nothing to save.
var _ kernel.Stateful = (*Service)(nil)

// New binds the STS operations understudy implements. Every other STS
// operation stays unbound and answers 501.
func New(d kernel.ServiceDeps, o Options) *Service {
	s := &Service{k: d.Kernel, clock: d.Clock, identity: d.Identity, opts: o}
	b := stsapi.NewBinder(d.Binder)
	b.GetCallerIdentity(s.getCallerIdentity, registry.Full{}, kernel.NeverAuthorized())
	b.AssumeRole(s.assumeRole, registry.Partial{Note: "the role's trust policy, the caller's sts:AssumeRole permission and the session policies, tags and source identity stored on the session are evaluated only when iam.enforce is advise, which journals each denial, or enforce, which answers it; PolicyArns are not checked to exist in the role's account, which AWS requires (iam-evaluation.md 2.7); a chained session inherits its caller's transitive tags and source identity, and a request that sets a tag key or source identity its caller passes on keeps its own value, where AWS's answer is unrecorded; the inline session policy is validated as an IAM identity policy, whose S3 region rule exempts the regional S3 resource types moto refuses, UNVERIFIED (iam-evaluation.md 10.6); MFA is accepted and not checked; the account root user may assume roles when iam.enforce is off or advise, which AWS refuses, because unminted keys resolve to root (ADR 0012), and is refused when it is enforce; the answer leaves out PackedPolicySize, SessionTokenSize and SessionTokenUtilization, which AWS sends"},
		kernel.WithCheck(checkRoleARN), kernel.WithResources(assumedRole),
		kernel.WithActions(assumeRoleActions), kernel.WithConditionKeys(assumeRoleKeys))
	b.GetAccessKeyInfo(s.getAccessKeyInfo, registry.Partial{Note: "answers the account an AKIA or ASIA key id encodes, whether or not the key exists, as AWS did for a deleted key; a key id that does not decode (another prefix, invalid base32 such as the documentation's AKIAI44QH8DHBEXAMPLE, or a number over twelve digits) is refused with ValidationError in understudy's own text, INFERRED: AWS's answer is unrecorded"})
	b.GetSessionToken(s.getSessionToken, registry.Partial{Note: "MFA is accepted and not checked; credentials from an earlier GetSessionToken are refused"})
	return s
}

// assumeRoleActions are the actions an AssumeRole needs besides
// sts:AssumeRole (AssumeRole, Permissions): sts:TagSession to pass session
// tags, sts:SetSourceIdentity to set a source identity and sts:SetContext
// to pass provided contexts.
func assumeRoleActions(_ *kernel.Call, in *stsapi.AssumeRoleInput) []registry.IAMAction {
	var out []registry.IAMAction
	if len(in.Tags) > 0 {
		out = append(out, registry.IAMAction{Prefix: "sts", Name: "TagSession"})
	}
	if in.SourceIdentity != nil {
		out = append(out, registry.IAMAction{Prefix: "sts", Name: "SetSourceIdentity"})
	}
	if len(in.ProvidedContexts) > 0 {
		out = append(out, registry.IAMAction{Prefix: "sts", Name: "SetContext"})
	}
	return out
}

// checkRoleARN refuses a RoleArn that names no role at validation, before
// authorization asks about it (switch iam.enforce.order,
// iam-enforcement-surfaces.md 5.3).
func checkRoleARN(in *stsapi.AssumeRoleInput) *awserr.Error {
	_, err := parseRoleARN(in.RoleArn)
	return err
}

// assumedRole is the role an AssumeRole names, which step 8 asks
// sts:AssumeRole about against its trust policy (iam-evaluation.md 3.1).
func assumedRole(_ *kernel.Call, in *stsapi.AssumeRoleInput) []aws.ARN {
	target, err := parseRoleARN(in.RoleArn)
	if err != nil {
		return nil
	}
	return []aws.ARN{target.arn}
}

// assumeRoleKeys are the request keys AssumeRole sends that a trust policy
// may test (iam-evaluation.md 3.1, 8.1): sts:RoleSessionName,
// sts:ExternalId, sts:SourceIdentity, sts:TransitiveTagKeys, and
// aws:RequestTag/<key> and aws:TagKeys for the session tags. A key the
// request does not carry has no values, so it evaluates as absent rather
// than unsupplied.
func assumeRoleKeys(_ *kernel.Call, in *stsapi.AssumeRoleInput) kernel.ConditionKeys {
	keys := kernel.ConditionKeys{
		"sts:RoleSessionName":   {in.RoleSessionName},
		"sts:ExternalId":        nil,
		"sts:SourceIdentity":    nil,
		"sts:TransitiveTagKeys": slices.Clone(in.TransitiveTagKeys),
		"aws:TagKeys":           nil,
	}
	if in.ExternalId != nil {
		keys["sts:ExternalId"] = []string{*in.ExternalId}
	}
	if in.SourceIdentity != nil {
		keys["sts:SourceIdentity"] = []string{*in.SourceIdentity}
	}
	for _, t := range in.Tags {
		keys["aws:RequestTag/"+t.Key] = []string{t.Value}
		keys["aws:TagKeys"] = append(keys["aws:TagKeys"], t.Key)
	}
	return keys
}

// Switches lists the service's fidelity switches. The last is the edge's:
// a credential scope naming aws-global is served in us-east-1 for every
// bound operation (sigv4-checksums-endpoints.md 1.4).
func (s *Service) Switches() []fidelity.Entry {
	return []fidelity.Entry{
		s.roleCheck().Entry(), denialReason().Entry(),
		auth.GlobalRegionSwitch(string(stsapi.Service().ID), s.k.Bindings().BoundOps(stsapi.Service())),
	}
}

// denialReason is switch sts.denial.reason: every AssumeRole denial omits
// the reason clause, as each recorded one does: a trust policy that does
// not name the caller, a caller with no identity policy, an explicit deny
// in the trust policy, and an ExternalId wrong or absent
// (iam-enforcement-surfaces.md 4.3, IAM-ENF-16).
func denialReason() fidelity.Switch[string] {
	return fidelity.Switch[string]{
		Name:   "sts.denial.reason",
		Value:  "omitted",
		Label:  evidence.AWSRecorded,
		Ref:    "docs/research/iam-enforcement-surfaces.md#4.3",
		Record: "IAM-ENF-16",
		Ops:    []string{"sts.AssumeRole"},
		Settles: fidelity.NoScenario{
			Reason: "IAM-ENF-16 recorded 2026-11-03 (testdata/parity/sts/IAM-ENF); " + authz.SessionUnreplayed +
				"; sts/R15#06-assume-denied replays the implicit trust denial",
		},
	}
}

// Name returns "sts".
func (*Service) Name() ref.ServiceID { return "sts" }

// SchemaVersion returns the snapshot schema version.
func (*Service) SchemaVersion() int { return schemaVersion }

// Export writes no sections: STS keeps no state.
func (*Service) Export() ([]store.Section, error) { return nil, nil }

// Import accepts only the empty set of sections Export writes.
func (*Service) Import(ss []store.Section) error {
	if len(ss) > 0 {
		return &sectionsError{paths: sectionPaths(ss)}
	}
	return nil
}

// Reset does nothing: STS keeps no state. The sessions it minted live in
// the identity store, which offers no way to revoke a reset account's
// temporary keys, so they outlive the reset.
func (*Service) Reset(kernel.ResetScope) {}

// Rearm does nothing: STS arms no timers.
func (*Service) Rearm(clock.Instant) {}

// Resources lists nothing: STS holds no resources.
func (*Service) Resources(aws.Scope) []kernel.Resource { return nil }

// Scopes returns nothing: STS keeps no state in any account or region.
func (*Service) Scopes() []aws.Scope { return nil }

// sectionsError is a snapshot that holds STS sections, which no build of
// STS writes.
type sectionsError struct{ paths []string }

func (e *sectionsError) Error() string {
	return fmt.Sprintf("sts: the snapshot holds %d STS sections (%s), but STS keeps no state and writes none; the snapshot was edited or written by another program, and none of its STS sections were loaded", len(e.paths), strings.Join(e.paths, ", "))
}

func sectionPaths(ss []store.Section) []string {
	out := make([]string, len(ss))
	for i := range ss {
		out[i] = ss[i].Path
	}
	return out
}

// roleCheck is the iam.assumeRole switch as configured.
func (s *Service) roleCheck() fidelity.Switch[string] {
	return fidelity.Switch[string]{
		Name:  "iam.assumeRole",
		Value: s.opts.AssumeRole.String(),
		Label: s.opts.AssumeRole.label(),
		Ref:   "docs/ARCHITECTURE.md#7-identity-auth-accounts-and-regions",
		Ops:   []string{"sts.AssumeRole"},
		Settles: fidelity.NoScenario{
			Reason: "the switch decides AssumeRole of a role IAM does not hold, which no recording asks; sts/R15#06-assume-denied names a role that exists, refused by its trust policy",
		},
	}
}
