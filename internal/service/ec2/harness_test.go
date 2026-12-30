package ec2_test

import (
	"net/netip"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/ec2"
)

// harness is a kernel with EC2 alone.
type harness struct {
	*kerneltest.K
	svc *ec2.Service
}

// run runs fn against an EC2 with the VPCs declared by vpcs, which is given
// the harness's own scope to declare them in.
func run(t *testing.T, vpcs func(h *harness) []ec2.VPC, fn func(h *harness), opts ...kerneltest.Option) {
	t.Helper()
	kerneltest.Run(t, func(k *kerneltest.K) {
		h := &harness{K: k}
		var o ec2.Options
		if vpcs != nil {
			o.VPCs = vpcs(h)
		}
		h.svc = ec2.New(k.Deps(ec2api.Service()), o)
		fn(h)
	}, append([]kerneltest.Option{kerneltest.Services(ec2api.Service())}, opts...)...)
}

// The ids a configuration under test holds as literals.
const (
	prodVPC  = "vpc-0a1b2c3d4e5f60718"
	privateA = "subnet-0a1b2c3d4e5f60718"
	privateB = "subnet-1a2b3c4d"
)

// prod declares one VPC with two tagged subnets.
func prod(h *harness) []ec2.VPC {
	return []ec2.VPC{{
		Scope: h.Scope, ID: prodVPC, CIDR: netip.MustParsePrefix("10.0.0.0/16"), Tags: map[string]string{"Name": "prod"},
		Subnets: []ec2.Subnet{
			{ID: privateA, CIDR: netip.MustParsePrefix("10.0.1.0/24"), Zone: "us-east-1a", Tags: map[string]string{"Tier": "private", "Name": "a"}},
			{ID: privateB, CIDR: netip.MustParsePrefix("10.0.2.0/24"), Zone: "us-east-1f", Tags: map[string]string{"Tier": "private"}},
		},
	}}
}

func call[In, Out any](h *harness, op kernel.Op[In, Out], in *In) (*Out, *awserr.Error) {
	return h.Invoke(h.Context(), op, in)
}

func must[In, Out any](h *harness, op kernel.Op[In, Out], in *In) *Out {
	h.Helper()
	out, err := call(h, op, in)
	if err != nil {
		h.Fatalf("%s = %s (%d): %s", op.Descriptor().ID.Name, err.ID.QueryCode, err.ID.Status, err.Message)
	}
	return out
}

// refused runs op and returns the code and message it is refused with.
func refused[In, Out any](h *harness, op kernel.Op[In, Out], in *In) (code, message string) {
	h.Helper()
	_, err := call(h, op, in)
	if err == nil {
		h.Fatalf("%s succeeded, want an error", op.Descriptor().ID.Name)
	}
	return err.ID.QueryCode, err.Message
}

// wantRefused fails unless op is refused with code.
func wantRefused[In, Out any](h *harness, op kernel.Op[In, Out], in *In, code string) {
	h.Helper()
	if got, message := refused(h, op, in); got != code {
		h.Errorf("%s = %s: %s, want %s", op.Descriptor().ID.Name, got, message, code)
	}
}

func filter(name string, values ...string) ec2api.Filter {
	return ec2api.Filter{Name: &name, Values: values}
}

func val[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func tagMap(tags []ec2api.Tag) map[string]string {
	out := map[string]string{}
	for _, t := range tags {
		out[val(t.Key)] = val(t.Value)
	}
	return out
}
