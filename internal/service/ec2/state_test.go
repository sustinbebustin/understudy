package ec2_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/access"
	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
)

func (h *harness) resources() []string {
	h.Helper()
	listed := h.svc.Resources(h.Scope)
	out := make([]string, 0, len(listed))
	for _, r := range listed {
		out = append(out, r.ARN.Resource+": "+r.Summary)
	}
	return out
}

// Security groups live in snapshots and end with a reset; the default and
// the declared objects are there before, between and after.
func TestSnapshotAndReset(t *testing.T) {
	run(t, prod, func(h *harness) {
		declared := []string{
			"vpc/" + prodVPC + ": 10.0.0.0/16, declared in ec2.vpcs",
			"subnet/" + privateA + ": 10.0.1.0/24 in us-east-1a",
			"subnet/" + privateB + ": 10.0.2.0/24 in us-east-1f",
		}
		if got := h.resources(); !slices.Equal(got, declared) {
			h.Errorf("a fresh scope lists %v, want the declared objects and no default ones", got)
		}
		empty, err := h.svc.Export()
		if err != nil || len(empty) != 0 {
			h.Errorf("a scope nothing changed exports %d sections (%v)", len(empty), err)
		}

		id := h.create("app", "")
		def := must(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{GroupNames: []string{"default"}}).SecurityGroups[0]
		must(h, ec2api.OpCreateTags, &ec2api.CreateTagsInput{Resources: []string{id, *def.GroupId}, Tags: []ec2api.Tag{{Key: new("t"), Value: new("v")}}})
		must(h, ec2api.OpAuthorizeSecurityGroupIngress, ingress(id, with(ports("tcp", 80, 80), "10.0.0.0/8")))
		held := append(slices.Clone(declared), "security-group/"+id+": app, rules: 2", "security-group/"+*def.GroupId+": default, rules: 2")
		if got := h.resources(); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(held))) {
			h.Errorf("resources = %v, want %v", got, held)
		}

		sections, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		wantRefused(h, ec2api.OpDescribeSecurityGroups, &ec2api.DescribeSecurityGroupsInput{GroupIds: []string{id}}, "InvalidGroup.NotFound")
		if g := h.group(*def.GroupId); len(g.Tags) != 0 {
			h.Errorf("the default group after a reset = %+v", g)
		}
		if got := h.resources(); !slices.Equal(got, declared) {
			h.Errorf("after a reset the scope lists %v, want %v", got, declared)
		}
		if len(h.vpcs()) != 2 || len(h.subnets()) != 5 {
			h.Errorf("after a reset there are %d VPCs and %d subnets", len(h.vpcs()), len(h.subnets()))
		}

		if err := h.svc.Import(sections); err != nil {
			h.Fatal(err)
		}
		h.wantRules(id, allowAllOut, `ingress tcp 80-80 10.0.0.0/8 ""`)
		for _, group := range []string{id, *def.GroupId} {
			if g := h.group(group); !maps.Equal(tagMap(g.Tags), map[string]string{"t": "v"}) {
				h.Errorf("%s after the import = %+v", group, g)
			}
		}
	})
}

func TestEveryMultiActionOperationDeclaresItsActions(t *testing.T) {
	run(t, nil, func(h *harness) {
		if got := kerneltest.UndeclaredActions(h.Kernel, ec2api.Service()); len(got) != 0 {
			t.Errorf("operations without an actions decision: %v; declare them in declareAccess", got)
		}
	})
}

// What each call needs from IAM: the action on the security group, and
// ec2:CreateTags only for a call that tags what it creates (ec2.md 4.4).
func TestRecordedAccess(t *testing.T) {
	run(t, nil, func(h *harness) {
		used := func() []string {
			uses := h.Access.Usage(access.Filter{Principal: access.Root{Account: h.Scope.Account}, Service: "ec2"})
			out := make([]string, 0, len(uses))
			for i := range uses {
				// The ARN's prefix is the same in every line.
				text := uses[i].Action.String() + " " + strings.Trim(fmt.Sprint(uses[i].Resource), "{}")
				out = append(out, strings.ReplaceAll(text, "arn:aws:ec2:us-east-1:"+h.Scope.Account.String()+":", ""))
			}
			h.Access.Reset()
			slices.Sort(out)
			return out
		}
		want := func(what string, lines ...string) {
			h.Helper()
			if got := used(); !slices.Equal(got, lines) {
				h.Errorf("%s recorded %q, want %q", what, got, lines)
			}
		}
		vpc := h.defaultVPC()
		h.Access.Reset()
		id := h.create("app", "")
		want("CreateSecurityGroup", "ec2:CreateSecurityGroup security-group/*", "ec2:CreateSecurityGroup vpc/"+vpc)

		in := ingress(id, with(ports("tcp", 80, 80), "10.0.0.0/8"))
		in.TagSpecifications = []ec2api.TagSpecification{{ResourceType: new(ec2api.ResourceTypeSecurityGroupRule), Tags: []ec2api.Tag{{Key: new("t"), Value: new("v")}}}}
		must(h, ec2api.OpAuthorizeSecurityGroupIngress, in)
		want("a tagged AuthorizeSecurityGroupIngress", "ec2:AuthorizeSecurityGroupIngress security-group/"+id, "ec2:CreateTags security-group-rule/*")

		must(h, ec2api.OpCreateTags, &ec2api.CreateTagsInput{Resources: []string{id}, Tags: []ec2api.Tag{{Key: new("t"), Value: new("v")}}})
		want("CreateTags", "ec2:CreateTags security-group/"+id)

		// A group named by name is recorded by the id it has.
		must(h, ec2api.OpDeleteSecurityGroup, &ec2api.DeleteSecurityGroupInput{GroupName: new("app")})
		want("DeleteSecurityGroup", "ec2:DeleteSecurityGroup security-group/"+id)
	})
}
