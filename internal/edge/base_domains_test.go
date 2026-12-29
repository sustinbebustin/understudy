package edge_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/basedomain"
	"github.com/sustinbebustin/understudy/internal/edge"
	"github.com/sustinbebustin/understudy/internal/ref"
)

// baseDomains are loopback, names that resolve to loopback by themselves,
// then network, names other machines reach understudy by.
func baseDomains(loopback, network []string) []basedomain.Domain {
	out := make([]basedomain.Domain, 0, len(loopback)+len(network))
	for _, name := range loopback {
		out = append(out, basedomain.Domain{Name: name, Loopback: true})
	}
	for _, name := range network {
		out = append(out, basedomain.Domain{Name: name})
	}
	return out
}

// networkFront is s3Front on an exposed listener, whose base domains are
// localhost, LocalStack's loopback name and network, names other machines
// reach understudy by.
func networkFront(t *testing.T, network ...string) *front {
	t.Helper()
	return newFrontWith(t, map[ref.ProtocolID]edge.Codec{ref.RESTXML: xmlCodec{}}, func(o *edge.Options) {
		o.Hosts = edge.NetworkHosts{}
		o.S3BaseDomains = baseDomains([]string{"localhost", "localhost.localstack.cloud"}, network)
	}, s3())
}

// A base domain other machines resolve routes virtual-hosted S3, but a
// browser never reaches the listener by it: a page can re-point such a name
// at a port published on loopback (DNS rebinding, ADR 0013). A base domain
// that resolves to loopback serves browsers too.
func TestNetworkBaseDomainsAreNotLocalNames(t *testing.T) {
	browsers := map[string]http.Header{
		"Origin":         {"Origin": {"http://localhost:3000"}},
		"Sec-Fetch-Site": {"Sec-Fetch-Site": {"none"}},
	}
	for _, c := range []struct {
		host    string
		refused bool
	}{
		{"understudy:4566", true},
		{"reports.understudy:4566", true},
		{"reports.s3.us-west-2.understudy:4566", true},
		{"abc123.execute-api.understudy:4566", true},
		{"reports.localhost:4566", false},
		{"reports.localhost.localstack.cloud:4566", false},
	} {
		for name, header := range browsers {
			f := networkFront(t, "understudy")
			r := request(t, http.MethodGet, "/", header, "", "")
			r.Host = c.host
			got := f.serve(t, r)
			if refused := strings.HasPrefix(got, "403\n") && strings.Contains(got, "DNS rebinding"); refused != c.refused {
				t.Errorf("Host %s with %s = %s; refused as DNS rebinding = %t, want %t", c.host, name, got, refused, c.refused)
			}
		}
	}
}

// LocalHosts, the policy of a loopback and of the container listener, does
// not take a network base domain for a local name either.
func TestLocalHostsRefusesANetworkBaseDomain(t *testing.T) {
	f := newFrontWith(t, map[ref.ProtocolID]edge.Codec{ref.RESTXML: xmlCodec{}}, func(o *edge.Options) {
		o.S3BaseDomains = baseDomains([]string{"localhost"}, []string{"understudy"})
	}, s3())
	r := request(t, http.MethodGet, "/", nil, "", "")
	r.Host = "reports.understudy:4566"
	if got := f.serve(t, r); !strings.HasPrefix(got, "403\n") {
		t.Errorf("Host %s under LocalHosts = %s, want 403", r.Host, got)
	}
}

// An execute-api host under a network base domain is API Gateway's data
// plane, as under localhost.
func TestExecuteAPIHostsUnderANetworkBaseDomain(t *testing.T) {
	for host, claimed := range map[string]bool{
		"abc123.execute-api.understudy:4566":           true,
		"abc123.execute-api.us-east-1.understudy:4566": true,
		"abc123.execute-api.elsewhere:4566":            false,
	} {
		f := networkFront(t, "understudy")
		r := request(t, http.MethodGet, "/prod/pets", nil, "", "")
		r.Host = host
		got := f.serve(t, r)
		if invoked := strings.Contains(got, "API Gateway invoke"); invoked != claimed {
			t.Errorf("Host %s = %s; claimed for API Gateway = %t, want %t", host, got, invoked, claimed)
		}
	}
}
