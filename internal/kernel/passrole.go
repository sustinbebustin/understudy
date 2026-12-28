package kernel

import (
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// passRoleAction is iam:PassRole, the action of handing a role to a
// service.
func passRoleAction() registry.IAMAction { return registry.IAMAction{Prefix: "iam", Name: "PassRole"} }

// WithPassedRoles declares, from a call's valid input, the IAM roles the
// call passes to the service principal service, such as an EventBridge
// target's RoleArn passed to events.amazonaws.com. Step 8 asks the caller's
// iam:PassRole on each of those roles, and on no other IAM resource the
// call touches, with iam:PassedToService service, and the access record
// keeps the same, so a rendered policy grants the pass to that service
// alone (iam-enforcement-surfaces.md 10.2, 12.6). A call whose input passes
// no role asks and records no iam:PassRole (10.4). The roles are touched
// as WithResources touches them. iam:PassRole must be in the operation's
// generated list, as any action WithActions declares.
//
// The key is supplied as WithConditionKeysFor supplies one, to the
// iam:PassRole pairs alone: the Service Authorization Reference lists
// iam:PassedToService on an operation's iam:PassRole row and on no other
// (10.2), so the call's own action is evaluated without it.
func WithPassedRoles[In any](service string, roles func(c *Call, in *In) []aws.ARN) BindOption {
	passRole := []registry.IAMAction{passRoleAction()}
	return BindOptions(
		WithActions(func(c *Call, in *In) []registry.IAMAction {
			if len(roles(c, in)) == 0 {
				return nil
			}
			return []registry.IAMAction{passRoleAction()}
		}),
		WithResourcesFor(passRole, roles),
		WithConditionKeysFor(passRole, func(c *Call, in *In) ConditionKeys {
			if len(roles(c, in)) == 0 {
				return nil
			}
			return ConditionKeys{"iam:PassedToService": {service}}
		}),
	)
}
