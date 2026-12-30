package gosdk_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/ec2query"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// ec2Answer is what an EC2 call answered: its status, its x-amzn-requestid
// and its body.
type ec2Answer struct {
	status    int
	requestID string
	body      []byte
}

// callEC2 signs and sends an EC2 call. The SDK's EC2 client is not a
// dependency of this suite; its signer and its error parser, which are in
// the SDK's core module, are.
func callEC2(t *testing.T, body string) ec2Answer {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint.String()+"/", strings.NewReader(body))
	ok(t, err, "building the EC2 call")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	creds, err := awsCfg.Credentials.Retrieve(t.Context())
	ok(t, err, "retrieving credentials")
	sum := sha256.Sum256([]byte(body))
	ok(t, v4.NewSigner().SignHTTP(t.Context(), creds, req, hex.EncodeToString(sum[:]), "ec2", region(), time.Now()), "signing the EC2 call")
	resp, err := http.DefaultClient.Do(req)
	ok(t, err, "sending the EC2 call")
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("closing the EC2 body: %v", err)
		}
	}()
	read, err := io.ReadAll(resp.Body)
	ok(t, err, "reading the EC2 body")
	return ec2Answer{status: resp.StatusCode, requestID: resp.Header.Get("X-Amzn-Requestid"), body: read}
}

// TestEC2DefaultVPC finds the default VPC and its block (ec2.md 3.2) in
// ec2Query's response shape: members directly under <DescribeVpcsResponse>,
// lists of <item> (ADR 0021).
func TestEC2DefaultVPC(t *testing.T) {
	t.Parallel()
	got := callEC2(t, "Action=DescribeVpcs&Version=2016-11-15&Filter.1.Name=is-default&Filter.1.Value.1=true")
	if got.status != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", got.status, got.body)
	}
	var out struct {
		XMLName   xml.Name `xml:"http://ec2.amazonaws.com/doc/2016-11-15 DescribeVpcsResponse"`
		RequestID string   `xml:"requestId"`
		Blocks    []string `xml:"vpcSet>item>cidrBlock"`
	}
	ok(t, xml.Unmarshal(got.body, &out), "decoding DescribeVpcs")
	if len(out.Blocks) != 1 || out.Blocks[0] != "172.31.0.0/16" || out.RequestID == "" {
		t.Errorf("DescribeVpcs = %+v, want one VPC of 172.31.0.0/16 and a request id", out)
	}
}

// TestEC2UnimplementedOperation reads a 501 with
// ec2query.GetErrorResponseComponents, the parser of the SDK's EC2 client,
// which reports UnknownError for the awsQuery error shape.
func TestEC2UnimplementedOperation(t *testing.T) {
	t.Parallel()
	got := callEC2(t, "Action=CreateVpc&Version=2016-11-15&CidrBlock=10.0.0.0%2F16")
	if got.status != http.StatusNotImplemented {
		t.Errorf("status = %d, want 501", got.status)
	}
	parsed, err := ec2query.GetErrorResponseComponents(bytes.NewReader(got.body))
	ok(t, err, "parsing the CreateVpc error")
	if parsed.Code != "NotImplemented" {
		t.Errorf("code = %q, want NotImplemented", parsed.Code)
	}
	if want := "understudy does not implement ec2.CreateVpc"; !strings.Contains(parsed.Message, want) {
		t.Errorf("message = %q, want it to contain %q", parsed.Message, want)
	}
	if parsed.RequestID == "" || parsed.RequestID != got.requestID {
		t.Errorf("request id = %q, want the header's %q", parsed.RequestID, got.requestID)
	}
}
