package lambda

import (
	"context"
	"log/slog"

	"github.com/sustinbebustin/understudy/internal/api/iamapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// checkRoleTrust asks the Authorizer, under iam.enforce advise and enforce,
// whether lambda.amazonaws.com may assume role, the execution role a
// CreateFunction or UpdateFunctionConfiguration passes to the function fn
// names; under off there is no Authorizer and nothing is asked. AWS refuses
// a role whose trust policy does not let Lambda in, or that does not exist,
// with errRoleNotAssumable (iam-enforcement-surfaces.md 4.3, 13.28;
// recorded for CreateFunction only). The caller's iam:PassRole on the role
// is asked before, at step 8, as AWS answered it first (26-no-passrole).
// No role (an update that passes none) is not asked about, nor one that is
// not an IAM ARN, which validation answers. The aws:SourceArn and
// aws:SourceAccount keys, the function and its account, are inferred from
// the confused-deputy keys other service principals send. Call it holding
// no lock.
func checkRoleTrust(ctx context.Context, c *kernel.Call, fn functionRef, role *string) *awserr.Error {
	roleARN, ok := executionRole(role)
	if !ok {
		return nil
	}
	as := kernel.AsService{Name: lambdaService, Source: functionResource(fn.scope, fn.name), SourceAccount: fn.scope.Account}
	q := kernel.AuthzQuery{Pairs: []kernel.Pair{{Action: registry.IAMAction{Prefix: "sts", Name: "AssumeRole"}, Resource: kernel.ResourceARN{ARN: roleARN}}}}
	if err := kernel.AuthorizeAs(ctx, c, as, q); err != nil {
		if _, denied := err.Origin.(awserr.Denial); denied {
			return errRoleNotAssumable()
		}
		return err
	}
	return nil
}

// readRole is the role of r's target as a new execution environment's
// credentials name it: the configured ARN's account, path and name, with
// the unique id IAM holds, which AWS shows as <role id>:<session name>
// wherever the function's own calls name their caller (iam-sts-kms.md
// 4.1). Lambda reads the role itself through IAM's internal ResolveRole,
// so no policy is asked about it. A role IAM does not hold has no id, and
// the function runs as a session of the role its configuration names (ADR
// 0015, amendment 2026-10-31, decides so for Scheduler's sessions). Any
// other failure is understudy's own, an IAM fault or bug the journal has
// as the read's outcome: it is logged, and the function runs without the
// id rather than not at all. The read continues r's cause, as the
// function's own calls do, so the journal shows it in the invocation's
// tree. The error is a configured role that is no IAM role's ARN. Call it
// holding no lock.
func (x *Execution) readRole(ctx context.Context, r *run) (sessionRole, error) {
	role, err := parseRole(r.target.role)
	if err != nil {
		return sessionRole{}, err
	}
	scope := r.target.ref.scope
	scope.Account = role.account
	out, aerr := kernel.Invoke(ctx, x.k, r.parent, iamapi.OpResolveRole,
		kernel.Target{Scope: scope, As: kernel.AsPlatform{Name: lambdaService}, Via: ref.LambdaRole, Resume: r.cause},
		&iamapi.ResolveRoleInput{RoleArn: r.target.role.String()})
	switch {
	case aerr == nil:
		role.ref.ID = out.Role.RoleId
	case aerr.ID.Shape != iamapi.IdentityNoSuchEntityException().Shape:
		x.k.Log().LogAttrs(ctx, slog.LevelError, "Lambda could not read a function's execution role from IAM; the environment runs as the role without its unique id in GetCallerIdentity, SenderId, principalId and aws:userid; see the journal's iam.ResolveRole outcome for the cause",
			slog.String("function", r.target.ref.qualifiedARN()), slog.String("role", r.target.role.String()), slog.String("error", string(aerr.ID.Shape)), slog.String("message", aerr.Message))
	}
	return role, nil
}
