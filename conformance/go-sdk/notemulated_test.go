package gosdk_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/ec2query"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// TestNotEmulatedEC2Error signs an EC2 call and reads the 501 with
// ec2query.GetErrorResponseComponents, the parser of the SDK's EC2 client,
// which reports UnknownError for the awsQuery error shape. The EC2 client
// itself is not a dependency of this suite.
func TestNotEmulatedEC2Error(t *testing.T) {
	t.Parallel()
	const body = "Action=DescribeVpcs&Version=2016-11-15"
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint.String()+"/", strings.NewReader(body))
	ok(t, err, "building DescribeVpcs")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	creds, err := awsCfg.Credentials.Retrieve(t.Context())
	ok(t, err, "retrieving credentials")
	sum := sha256.Sum256([]byte(body))
	ok(t, v4.NewSigner().SignHTTP(t.Context(), creds, req, hex.EncodeToString(sum[:]), "ec2", region(), time.Now()), "signing DescribeVpcs")
	resp, err := http.DefaultClient.Do(req)
	ok(t, err, "DescribeVpcs")
	t.Cleanup(func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("closing the DescribeVpcs body: %v", err)
		}
	})
	if resp.StatusCode != http.StatusNotImplemented {
		t.Errorf("status = %d, want 501", resp.StatusCode)
	}
	got, err := ec2query.GetErrorResponseComponents(resp.Body)
	ok(t, err, "parsing the DescribeVpcs error")
	if got.Code != "NotImplemented" {
		t.Errorf("code = %q, want NotImplemented", got.Code)
	}
	if want := "signed for the AWS service ec2, which understudy does not emulate"; !strings.Contains(got.Message, want) {
		t.Errorf("message = %q, want it to contain %q", got.Message, want)
	}
	if want := resp.Header.Get("X-Amzn-Requestid"); got.RequestID == "" || got.RequestID != want {
		t.Errorf("request id = %q, want the header's %q", got.RequestID, want)
	}
}
