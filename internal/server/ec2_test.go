package server_test

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/server"
)

// signedAs sends a request as an SDK signs it for service in us-east-1.
func signedAs(t *testing.T, srv *server.Server, service, method, path, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, "http://localhost:4566"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-Amz-Date", "20260101T000000Z")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20260101/us-east-1/"+service+"/aws4_request, SignedHeaders=host;x-amz-date, Signature=0")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// ec2Call sends an EC2 action with its parameters in key, value pairs.
func ec2Call(t *testing.T, srv *server.Server, action string, params ...string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"Action": {action}, "Version": {"2016-11-15"}}
	for i := 0; i+1 < len(params); i += 2 {
		form.Set(params[i], params[i+1])
	}
	return signedAs(t, srv, "ec2", http.MethodPost, "/", "application/x-www-form-urlencoded", form.Encode())
}

func prodVPC() server.EC2VPC {
	return server.EC2VPC{
		ID: "vpc-0a1b2c3d4e5f60718", CIDR: netip.MustParsePrefix("10.0.0.0/16"), Tags: map[string]string{"Name": "prod"},
		Subnets: []server.EC2Subnet{{ID: "subnet-0a1b2c3d4e5f60718", CIDR: netip.MustParsePrefix("10.0.1.0/24"), Zone: "us-east-1a"}},
	}
}

// The wired emulator serves the VPCs of ec2.vpcs, by id and by tag, and
// what it does not bind answers 501 in EC2's error shape.
func TestEC2IsServed(t *testing.T) {
	srv, _ := build(t, server.Config{DynamoDB: server.DynamoDBDisabled{}, EC2VPCs: []server.EC2VPC{prodVPC()}})
	for name, params := range map[string][]string{
		"by id":  {"VpcId.1", "vpc-0a1b2c3d4e5f60718"},
		"by tag": {"Filter.1.Name", "tag:Name", "Filter.1.Value.1", "prod"},
	} {
		rec := ec2Call(t, srv, "DescribeVpcs", params...)
		if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "<cidrBlock>10.0.0.0/16</cidrBlock>") || strings.Contains(body, "172.31.0.0/16") {
			t.Errorf("DescribeVpcs %s = %d %s, want the declared VPC alone", name, rec.Code, body)
		}
	}
	for _, action := range []string{"CreateVpc", "CreateSubnet", "RunInstances"} {
		rec := ec2Call(t, srv, action, "CidrBlock", "10.1.0.0/16")
		body := rec.Body.String()
		if rec.Code != http.StatusNotImplemented || !strings.Contains(body, "<Response><Errors><Error><Code>NotImplemented</Code><Message>understudy does not implement ec2."+action) {
			t.Errorf("%s = %d %s, want 501 in EC2's error shape", action, rec.Code, body)
		}
	}
}

// The default VPC's id follows from the account and the Region, so it is
// the same in every fresh start, with a seed or without.
func TestDefaultVPCIDIsTheSameInEveryStart(t *testing.T) {
	id := func(cfg server.Config) string {
		cfg.DynamoDB = server.DynamoDBDisabled{}
		srv, _ := build(t, cfg)
		rec := ec2Call(t, srv, "DescribeVpcs", "Filter.1.Name", "is-default", "Filter.1.Value.1", "true")
		return regexp.MustCompile(`<vpcId>[^<]*</vpcId>`).FindString(rec.Body.String())
	}
	first, second, seeded := id(server.Config{}), id(server.Config{}), id(server.Config{Seed: new(uint64(7))})
	if first == "" || second != first || seeded != first {
		t.Errorf("the default VPC is %q, then %q, then %q with a seed; want one id", first, second, seeded)
	}
}

// GetFunction names the VPC that EC2 holds the function's subnets in; a
// function with subnets EC2 does not know is accepted and names none.
func TestAFunctionsVpcIDIsItsSubnetsVPC(t *testing.T) {
	srv, _ := build(t, server.Config{DynamoDB: server.DynamoDBDisabled{}, EC2VPCs: []server.EC2VPC{prodVPC()}})
	code := base64.StdEncoding.EncodeToString(zipped(t, "x"))
	for _, c := range []struct{ name, subnet, vpc string }{
		{"declared", "subnet-0a1b2c3d4e5f60718", `"VpcId":"vpc-0a1b2c3d4e5f60718"`},
		{"unknown", "subnet-12345678", ""},
	} {
		body := `{"FunctionName":"` + c.name + `","Runtime":"provided.al2023","Handler":"bootstrap","Role":"arn:aws:iam::000000000000:role/r","Code":{"ZipFile":"` + code + `"},` +
			`"VpcConfig":{"SubnetIds":["` + c.subnet + `"],"SecurityGroupIds":["sg-12345678"]}}`
		if rec := signedAs(t, srv, "lambda", http.MethodPost, "/2015-03-31/functions", "application/json", body); rec.Code != http.StatusCreated {
			t.Fatalf("CreateFunction %s = %d %s", c.name, rec.Code, rec.Body)
		}
		got := signedAs(t, srv, "lambda", http.MethodGet, "/2015-03-31/functions/"+c.name, "", "").Body.String()
		if !strings.Contains(got, c.subnet) || (c.vpc != "" && !strings.Contains(got, c.vpc)) || (c.vpc == "" && strings.Contains(got, `"VpcId":"vpc-`)) {
			t.Errorf("GetFunction %s = %s, want its VpcId as %q", c.name, got, c.vpc)
		}
	}
}

// A declared VPC cannot take the id of the default VPC beside it, and its
// Region is one understudy knows.
func TestUnusableDeclaredVPCNamesTheEntry(t *testing.T) {
	isDefault, elsewhere := prodVPC(), prodVPC()
	isDefault.ID = "vpc-04bc3a6bcc0c91ad1"
	elsewhere.Region = "nowhere-1"
	for name, v := range map[string]server.EC2VPC{"the default VPC's id": isDefault, "an unknown Region": elsewhere} {
		_, err := server.New(server.Config{Docker: server.DockerDisabled{}, LogOutput: io.Discard, EC2VPCs: []server.EC2VPC{prodVPC(), v}})
		if refused, ok := errors.AsType[*server.SettingError](err); !ok || !strings.HasPrefix(refused.Setting, "ec2.vpcs[1]") {
			t.Errorf("New with %s = %v, want a SettingError for ec2.vpcs[1]", name, err)
		}
	}
}
