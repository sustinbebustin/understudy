package ec2

import (
	"fmt"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/ec2tag"
)

// The codes are AWS's; no recording holds the texts or statuses, which
// follow moto's where it has them (ec2.md 5).

// issuesURL is where users ask for what understudy does not implement.
const issuesURL = "https://github.com/sustinbebustin/understudy/issues"

// errNotImplemented answers a call that needs what is not built, what
// naming it.
func errNotImplemented(what, operation string) *awserr.Error {
	return ec2api.ErrNotImplemented("understudy does not implement " + what + " (ec2 " + operation + "); nothing was changed. " +
		"EC2 here is lookups and security groups, stored only. Ask for it at " + issuesURL + ".")
}

// dryRun answers a call that asks only whether it would be allowed; it runs
// after authorization, so the caller is.
func dryRun(flag *bool) *awserr.Error {
	if flag == nil || !*flag {
		return nil
	}
	return ec2api.ErrDryRunOperation("Request would have succeeded, but DryRun flag is set.")
}

func errMissing(parameter string) *awserr.Error {
	return ec2api.ErrMissingParameter("The request must contain the parameter " + parameter)
}

func errInvalidValue(message string) *awserr.Error { return ec2api.ErrInvalidParameterValue(message) }

func errInvalidFilter(name string) *awserr.Error {
	return errInvalidValue("The filter '" + name + "' is invalid")
}

func errInvalidToken() *awserr.Error {
	return ec2api.ErrInvalidNextToken("The token is not one this operation returned")
}

func errVPCMissing(id string) *awserr.Error {
	return ec2api.ErrInvalidVpcIDNotFound("The vpc ID '" + id + "' does not exist")
}

func errSubnetMissing(id string) *awserr.Error {
	return ec2api.ErrInvalidSubnetIDNotFound("The subnet ID '" + id + "' does not exist")
}

func errZoneInvalid(name string) *awserr.Error {
	return errInvalidValue("Invalid availability zone: [" + name + "]")
}

func errInterfaceMissing(id string) *awserr.Error {
	return ec2api.ErrInvalidNetworkInterfaceIDNotFound("The networkInterface ID '" + id + "' does not exist")
}

func errGroupMissing(id string) *awserr.Error {
	return ec2api.ErrInvalidGroupNotFound("The security group '" + id + "' does not exist")
}

func errGroupMalformed(id string) *awserr.Error {
	return ec2api.ErrInvalidGroupIdMalformed("The security group ID '" + id + "' is malformed")
}

func errGroupDuplicate(name, vpc string) *awserr.Error {
	return ec2api.ErrInvalidGroupDuplicate("The security group '" + name + "' already exists for VPC '" + vpc + "'")
}

func errGroupIsDefault(id string) *awserr.Error {
	return ec2api.ErrCannotDelete("the specified group: \"" + id + "\" name: \"" + defaultGroupName + "\" cannot be deleted by a user")
}

func errRuleMissing(id string) *awserr.Error {
	return ec2api.ErrInvalidSecurityGroupRuleIdNotFound("The security group rule ID '" + id + "' does not exist")
}

func errPermissionMissing() *awserr.Error {
	return ec2api.ErrInvalidPermissionNotFound("The specified rule does not exist in this security group")
}

func errPermissionDuplicate(t traffic) *awserr.Error {
	return ec2api.ErrInvalidPermissionDuplicate(fmt.Sprintf("the specified rule \"peer: %s, %s, from port: %d, to port: %d, ALLOW\" already exists", t.Peer.Value, t.Protocol, t.FromPort, t.ToPort))
}

func errTagLimit() *awserr.Error {
	return ec2api.ErrTagLimitExceeded(fmt.Sprintf("The maximum number of Tags for a resource has been reached. (max: %d)", ec2tag.MaxPerResource))
}
