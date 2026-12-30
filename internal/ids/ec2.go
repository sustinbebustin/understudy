package ids

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// EC2 identifier types (ec2.md 3.1).
type (
	// SecurityGroupID is a security group id: sg- and 17 hex digits.
	SecurityGroupID string
	// SecurityGroupRuleID is a security group rule id: sgr- and 17 hex
	// digits.
	SecurityGroupRuleID string
)

// ec2IDBytes are the random bytes of an EC2 id. They give 16 of its 17 hex
// digits; the first is 0, as in the ids AWS's documentation shows (ec2.md
// 3.1).
const ec2IDBytes = 8

func ec2ID(prefix string, b []byte) string { return prefix + "-0" + hex.EncodeToString(b) }

// SecurityGroupID mints a security group id.
func (s *Source) SecurityGroupID() SecurityGroupID {
	return SecurityGroupID(ec2ID("sg", s.Draw(KindSecurityGroupID, ec2IDBytes)))
}

// SecurityGroupRuleID mints a security group rule id.
func (s *Source) SecurityGroupRuleID() SecurityGroupRuleID {
	return SecurityGroupRuleID(ec2ID("sgr", s.Draw(KindSecurityGroupRuleID, ec2IDBytes)))
}

// PredefinedEC2ID derives the id of an EC2 object that exists without being
// created, such as an account's default VPC: prefix (vpc, subnet, sg, sgr)
// and digits of the SHA-256 of the account, Region and name. It draws
// nothing from any stream, so the id is the same in every run, seeded or
// not (ADR 0018, amendment 2026-12-30).
func PredefinedEC2ID(prefix, account, region, name string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"understudy/ec2/predefined/v1", prefix, account, region, name}, "\x00")))
	return ec2ID(prefix, sum[:ec2IDBytes])
}
