package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

// signedCertificate signs template as parent with parentKey, for a new key
// that it returns; a nil parent makes it self-signed.
func signedCertificate(t *testing.T, template, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if parent == nil {
		parent, parentKey = template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

// env --tls installs only a root of the shape serve --tls issues: a
// self-signed authority whose critical name constraint keeps it to
// localhost, that issues no further authorities, and that issued the
// listener's own certificate, which is no CA, for the host dialed. Anything
// looser is refused.
func TestUnderstudyAuthority(t *testing.T) {
	type certificates struct{ leaf, authority *x509.Certificate }
	understudys := func() certificates {
		from, until := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
		return certificates{
			leaf: &x509.Certificate{
				SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "endpoint"}, NotBefore: from, NotAfter: until,
				DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
				KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true,
			},
			authority: &x509.Certificate{
				SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "authority"}, NotBefore: from, NotAfter: until,
				KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
				PermittedDNSDomains: []string{"localhost"}, PermittedDNSDomainsCritical: true,
			},
		}
	}
	chain := func(t *testing.T, edit func(*certificates)) []*x509.Certificate {
		t.Helper()
		c := understudys()
		edit(&c)
		authority, key := signedCertificate(t, c.authority, nil, nil)
		leaf, _ := signedCertificate(t, c.leaf, authority, key)
		return []*x509.Certificate{leaf, authority}
	}
	asIs := func(*certificates) {}
	for _, host := range []string{"localhost", "LOCALHOST", "localhost.", "127.0.0.1", "::1"} {
		presented := chain(t, asIs)
		if got, err := understudyAuthority(presented, host); err != nil || !got.Equal(presented[1]) {
			t.Errorf("understudy's own chain for %s = %v, %v, want its authority", host, got, err)
		}
	}

	const constraints = "without understudy's constraints"
	for name, tc := range map[string]struct {
		edit func(*certificates)
		want string
	}{
		"no constraints": {func(c *certificates) {
			c.authority.PermittedDNSDomains, c.authority.PermittedDNSDomainsCritical = nil, false
		}, constraints},
		"not critical":           {func(c *certificates) { c.authority.PermittedDNSDomainsCritical = false }, constraints},
		"another domain":         {func(c *certificates) { c.authority.PermittedDNSDomains = []string{"localhost", "example.com"} }, constraints},
		"an excluded domain":     {func(c *certificates) { c.authority.ExcludedDNSDomains = []string{"example.com"} }, constraints},
		"a permitted email":      {func(c *certificates) { c.authority.PermittedEmailAddresses = []string{"example.com"} }, constraints},
		"may issue authorities":  {func(c *certificates) { c.authority.MaxPathLenZero = false }, constraints},
		"signs more than issues": {func(c *certificates) { c.authority.KeyUsage |= x509.KeyUsageDigitalSignature }, constraints},
		"the root is no CA":      {func(c *certificates) { c.authority.IsCA, c.authority.MaxPathLenZero = false, false }, "no self-signed authority"},
		"the listener's is a CA": {func(c *certificates) { c.leaf.IsCA = true }, "a CA certificate as its own"},
		"another host":           {func(c *certificates) { c.leaf.DNSNames = []string{"bucket.localhost"} }, "does not verify for localhost"},
		"expired":                {func(c *certificates) { c.leaf.NotAfter = time.Now().Add(-time.Minute) }, "does not verify for localhost"},
		"a name outside as well": {func(c *certificates) { c.leaf.DNSNames = []string{"localhost", "example.com"} }, "does not verify for localhost"},
		"not a server's":         {func(c *certificates) { c.leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} }, "does not verify for localhost"},
		"an address range, as no understudy names": {func(c *certificates) {
			c.authority.PermittedIPRanges = []*net.IPNet{{IP: net.IPv4(127, 0, 0, 0).To4(), Mask: net.CIDRMask(8, 32)}}
		}, constraints},
	} {
		if _, err := understudyAuthority(chain(t, tc.edit), "localhost"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want a refusal saying %q", name, err, tc.want)
		}
	}

	ours, others := chain(t, asIs), chain(t, asIs)
	for name, presented := range map[string][]*x509.Certificate{
		"none":                               nil,
		"no authority":                       ours[:1],
		"an authority that is not last":      {ours[1], ours[0]},
		"an authority that did not issue it": {ours[0], others[1]},
	} {
		if _, err := understudyAuthority(presented, "localhost"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The authority's constraint leaves IP addresses open, so env connects only
// to this machine's loopback for one. The address a host resolves to
// decides, not its name: a resolver may send a name under localhost to
// another machine.
func TestLoopbackOnly(t *testing.T) {
	for address, loopback := range map[string]bool{
		"127.0.0.1:4567": true, "127.0.0.2:4567": true, "[::1]:4567": true,
		"10.0.0.1:4567": false, "0.0.0.0:4567": false, "[2001:db8::1]:4567": false, "[fe80::1%eth0]:4567": false,
	} {
		if err := loopbackOnly("tcp", address, nil); (err == nil) != loopback {
			t.Errorf("loopbackOnly(%s) = %v, want it allowed: %t", address, err, loopback)
		}
	}
}

// peerAuthority says why it did not connect to an address of another
// machine, rather than that nothing listens there.
func TestPeerAuthorityAsksOnlyLoopback(t *testing.T) {
	for _, host := range []string{"10.0.0.1", "2001:db8::1"} {
		if _, err := peerAuthority(t.Context(), host, "4567"); err == nil || !strings.Contains(err.Error(), "is at "+host+", not on this machine's loopback") {
			t.Errorf("peerAuthority(%s) = %v, want a refusal to connect", host, err)
		}
	}
}
