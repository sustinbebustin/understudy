package gosdk_test

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// Research: docs/research/ec2.md. The client speaks ec2Query, which no other
// service does (ADR 0021).

// TestEC2DefaultVPC finds the default VPC and its block (ec2.md 3.2).
func TestEC2DefaultVPC(t *testing.T) {
	t.Parallel()
	out, err := ec2.NewFromConfig(awsCfg).DescribeVpcs(t.Context(), &ec2.DescribeVpcsInput{
		Filters: []types.Filter{{Name: aws.String("is-default"), Values: []string{"true"}}},
	})
	ok(t, err, "DescribeVpcs")
	if len(out.Vpcs) != 1 {
		t.Fatalf("DescribeVpcs = %d default VPCs, want 1", len(out.Vpcs))
	}
	if vpc := out.Vpcs[0]; aws.ToString(vpc.CidrBlock) != "172.31.0.0/16" || !aws.ToBool(vpc.IsDefault) || vpc.State != types.VpcStateAvailable {
		t.Errorf("default VPC = block %q, IsDefault %t, state %q, want 172.31.0.0/16, true, available", aws.ToString(vpc.CidrBlock), aws.ToBool(vpc.IsDefault), vpc.State)
	}
	if id, has := awsmiddleware.GetRequestIDMetadata(out.ResultMetadata); !has || id == "" {
		t.Error("DescribeVpcs carries no request id")
	}
}

// TestEC2UnimplementedOperation reads understudy's own 501, whose code and
// message the client finds only in EC2's error shape: it reports
// UnknownError for the awsQuery one.
func TestEC2UnimplementedOperation(t *testing.T) {
	t.Parallel()
	_, err := ec2.NewFromConfig(awsCfg).CreateVpc(t.Context(), &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")})
	apiErr(t, err, "CreateVpc", "NotImplemented")
	wantStatus(t, err, "CreateVpc", 501)
	wantMessageContains(t, err, "CreateVpc", "understudy does not implement ec2.CreateVpc")
	var re *awshttp.ResponseError
	if !errors.As(err, &re) || re.ServiceRequestID() == "" {
		t.Errorf("CreateVpc: the error carries no request id: %v", err)
	}
}
