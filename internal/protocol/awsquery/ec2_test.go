package awsquery_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/protocol/awsquery"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
)

const ec2Namespace = "http://ec2.amazonaws.com/doc/2016-11-15"

func ec2Service() *registry.Service {
	svc := newService("ec2", "2016-11-15", ec2Namespace, opSpec{name: "CreateVpc"}, opSpec{name: "DescribeVpcs"})
	svc.Protocols = []ref.ProtocolID{ref.EC2Query}
	return svc
}

// awsQuery and ec2Query requests look alike, so the Version alone tells
// their services apart: each codec claims only its own protocol's.
func TestQueryCodecsClaimByVersion(t *testing.T) {
	t.Parallel()
	reg := newRegistry(t, snsService(), ec2Service())
	get := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://localhost/?Action=DescribeVpcs&Version=2016-11-15", http.NoBody)
	describe := func(c awsquery.Claim) string {
		switch c := c.(type) {
		case awsquery.Claimed:
			return "Claimed " + string(c.Op.Service.ID) + "." + c.Op.ID.Name
		case awsquery.UnknownOperation:
			return "UnknownOperation " + string(c.Service.ID) + "." + c.Operation
		case awsquery.Declined:
			return "Declined"
		}
		return "no answer"
	}
	for _, c := range []struct {
		name       string
		request    func() *http.Request
		query, ec2 string
	}{
		{"an EC2 form", func() *http.Request { return formPost("http://localhost/", "Action=DescribeVpcs&Version=2016-11-15") }, "Declined", "Claimed ec2.DescribeVpcs"},
		{"an EC2 GET", func() *http.Request { return get }, "Declined", "Claimed ec2.DescribeVpcs"},
		{"an unknown EC2 action", func() *http.Request { return formPost("http://localhost/", "Action=FooBar&Version=2016-11-15") }, "Declined", "UnknownOperation ec2.FooBar"},
		{"an SNS form", func() *http.Request { return formPost("http://localhost/", "Action=Publish&Version=2010-03-31") }, "Claimed sns.Publish", "Declined"},
		{"no Version", func() *http.Request { return formPost("http://localhost/", "Action=DescribeVpcs") }, "Declined", "Declined"},
		{"no Action", func() *http.Request { return formPost("http://localhost/", "Version=2016-11-15") }, "Declined", "Declined"},
	} {
		if got := describe(awsquery.Codec{}.Claim(c.request(), reg, "")); got != c.query {
			t.Errorf("%s: the awsQuery codec's Claim = %s, want %s", c.name, got, c.query)
		}
		if got := describe(awsquery.EC2Codec{}.Claim(c.request(), reg, "")); got != c.ec2 {
			t.Errorf("%s: the ec2Query codec's Claim = %s, want %s", c.name, got, c.ec2)
		}
	}
}

// The EC2 error shape of the case Ec2InvalidGreetingError: the code and
// message under Errors, no Type, and the request id in RequestID.
func TestGoldenEC2Error(t *testing.T) {
	t.Parallel()
	e := &awserr.Error{ID: awserr.NotImplemented(), Message: "understudy does not implement ec2.CreateVpc.", Origin: awserr.Generic{}}
	for _, svc := range []*registry.Service{ec2Service(), nil} {
		checkResponse(t, awsquery.EC2Codec{}.EncodeError(svc, requestID, e), golden{
			status: 501,
			header: http.Header{"Content-Type": {"text/xml;charset=UTF-8"}},
			body: `<Response><Errors><Error><Code>NotImplemented</Code><Message>understudy does not implement ec2.CreateVpc.</Message></Error></Errors>` +
				`<RequestID>01234567-89ab-cdef-0123-456789abcdef</RequestID></Response>`,
		})
	}
}
