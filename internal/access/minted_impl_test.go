package access_test

import (
	"testing"

	"github.com/sustinbebustin/understudy/internal/access"
)

// EC2 mints the ids of security groups and their rules, 8 or 17 hex digits
// long (ec2.md 3.1). A call that creates one is authorized on the * of a
// resource that has no id yet (ec2.md 4.4), which the same pattern covers. A
// VPC is there without being created, under the same id in every run.
func TestMintedPatternRendersSecurityGroups(t *testing.T) {
	const scope = "arn:aws:ec2:us-east-1:111111111111:"
	tests := []struct{ resource, pattern string }{
		{"security-group/sg-1234567890abcdef0", scope + "security-group/*"},
		{"security-group/*", scope + "security-group/*"},
		{"security-group-rule/sgr-0b15794cdb17bf29c", scope + "security-group-rule/*"},
		{"security-group/", ""},
		{"vpc/vpc-1a2b3c4d", ""},
	}
	for _, tc := range tests {
		pattern, minted := access.MintedPattern(access.Direct{}, arn(t, scope+tc.resource))
		if pattern != tc.pattern || minted != (tc.pattern != "") {
			t.Errorf("MintedPattern(%s) = %q, %t; want %q", tc.resource, pattern, minted, tc.pattern)
		}
	}
}

// The caller-named part of a minted pattern is escaped as an exact ARN is
// (policydoc.Literal) for every rule, not only the log group's; the
// wildcard the rule adds is not (ARCHITECTURE.md 17; formats from the
// Service Authorization Reference tables cited in minted_test.go).
func TestMintedPatternEscapesTheCallerNamedPart(t *testing.T) {
	tests := []struct {
		name, source, arn, pattern string
	}{
		{"secret name holding ?", sarSecrets, "arn:aws:secretsmanager:us-east-1:111111111111:secret:a?b-a1B2c3", "arn:aws:secretsmanager:us-east-1:111111111111:secret:a${?}b-??????"},
		{"secret name holding ${", sarSecrets, "arn:aws:secretsmanager:us-east-1:111111111111:secret:a${x}-a1B2c3", "arn:aws:secretsmanager:us-east-1:111111111111:secret:a${$}{x}-??????"},
		{"secret suffix of six hyphenated characters is the last six", sarSecrets, "arn:aws:secretsmanager:us-east-1:111111111111:secret:a-b-c-a1B2c3", "arn:aws:secretsmanager:us-east-1:111111111111:secret:a-b-c-??????"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pattern, minted := access.MintedPattern(access.Direct{}, arn(t, tc.arn))
			if !minted || pattern != tc.pattern {
				t.Errorf("MintedPattern(%s) = %q, %t; want %q, true (%s)", tc.arn, pattern, minted, tc.pattern, tc.source)
			}
		})
	}
}
