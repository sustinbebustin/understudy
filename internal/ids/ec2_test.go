package ids_test

import (
	"regexp"
	"testing"

	"github.com/sustinbebustin/understudy/internal/ids"
)

// Security group and rule ids are a prefix and 17 lower-case hex digits
// (ec2.md 3.1), each kind from its own stream (ADR 0018).
func TestSecurityGroupIDs(t *testing.T) {
	group, rule := regexp.MustCompile(`^sg-0[0-9a-f]{16}$`), regexp.MustCompile(`^sgr-0[0-9a-f]{16}$`)
	src, again := ids.NewSeeded(7), ids.NewSeeded(7)
	first := src.SecurityGroupID()
	if !group.MatchString(string(first)) {
		t.Errorf("security group id %q does not match %s", first, group)
	}
	if second := src.SecurityGroupID(); second == first {
		t.Errorf("two security groups got the id %s", first)
	}
	// A rule drawn first does not shift the group stream.
	if id := again.SecurityGroupRuleID(); !rule.MatchString(string(id)) {
		t.Errorf("security group rule id %q does not match %s", id, rule)
	}
	if got := again.SecurityGroupID(); got != first {
		t.Errorf("the first group id after a rule draw = %s, want %s", got, first)
	}
}

// A predefined object's id depends on its account, its Region and its name
// alone, so it is the same in every run (ADR 0018, amendment 2026-12-30).
// The literal pins the derivation: a change to it would move every default
// VPC id a configuration or snapshot holds.
func TestPredefinedEC2IDsAreDerived(t *testing.T) {
	got := ids.PredefinedEC2ID("vpc", "000000000000", "us-east-1", "default")
	if want := "vpc-04bc3a6bcc0c91ad1"; got != want {
		t.Errorf("default VPC of 000000000000 in us-east-1 = %s, want %s", got, want)
	}
	seen := map[string]string{got: "vpc 000000000000 us-east-1 default"}
	for _, o := range [][4]string{
		{"vpc", "111111111111", "us-east-1", "default"},
		{"vpc", "000000000000", "us-east-2", "default"},
		{"vpc", "000000000000", "us-east-1", "other"},
		// The parts are told apart, not run together.
		{"vpc", "000000000000", "us-east-1d", "efault"},
	} {
		id := ids.PredefinedEC2ID(o[0], o[1], o[2], o[3])
		if held, ok := seen[id]; ok {
			t.Errorf("%v and %s share the id %s", o, held, id)
		}
		seen[id] = o[1] + " " + o[2] + " " + o[3]
	}
}
