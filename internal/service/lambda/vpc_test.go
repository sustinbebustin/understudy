package lambda_test

import (
	"slices"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/service/lambda"
)

// subnetVPCs is EC2's side of lambda.Subnets: the VPC of each subnet id.
type subnetVPCs map[string]string

func (s subnetVPCs) SubnetVPC(_ aws.Scope, id string) (string, bool) {
	vpc, ok := s[id]
	return vpc, ok
}

// A function's configuration names the VPC of its subnets, as AWS's does
// (VpcConfigResponse$VpcId). Subnets understudy does not know, or that no
// one VPC holds, are accepted and give none (ec2.md 7).
func TestVpcID(t *testing.T) {
	known := subnetVPCs{"subnet-a": "vpc-1", "subnet-b": "vpc-1", "subnet-c": "vpc-2"}
	for _, c := range []struct {
		name    string
		subnets []string
		known   lambda.Subnets
		want    *string
	}{
		{"subnets of one VPC", []string{"subnet-a", "subnet-b"}, known, new("vpc-1")},
		{"subnets of two VPCs", []string{"subnet-a", "subnet-c"}, known, nil},
		{"an unknown subnet", []string{"subnet-a", "subnet-madeup"}, known, nil},
		{"security groups alone", nil, known, nil},
		{"no EC2", []string{"subnet-a"}, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			run(t, lambda.Options{Subnets: c.known}, func(h *harness) {
				in := zipFunction(h, "fn")
				in.VpcConfig = &lambdaapi.VpcConfig{SubnetIds: c.subnets, SecurityGroupIds: []string{"sg-1"}}
				in.Publish = true
				created := call(h, lambdaapi.OpCreateFunction, in)
				got := call(h, lambdaapi.OpGetFunction, &lambdaapi.GetFunctionInput{FunctionName: "fn"}).Configuration
				versions := call(h, lambdaapi.OpListVersionsByFunction, &lambdaapi.ListVersionsByFunctionInput{FunctionName: "fn"}).Versions
				if len(versions) != 2 {
					h.Fatalf("%d versions, want 2", len(versions))
				}
				for i, v := range []*lambdaapi.VpcConfigResponse{created.VpcConfig, got.VpcConfig, versions[0].VpcConfig, versions[1].VpcConfig} {
					if v == nil || !slices.Equal(v.SubnetIds, c.subnets) || !slices.Equal(v.SecurityGroupIds, []string{"sg-1"}) {
						h.Fatalf("answer %d: VpcConfig = %+v", i, v)
					}
					if (v.VpcId == nil) != (c.want == nil) || (c.want != nil && *v.VpcId != *c.want) {
						h.Errorf("answer %d: VpcId = %v, want %v", i, v.VpcId, c.want)
					}
				}
			})
		})
	}
}
