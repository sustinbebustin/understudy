package server

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// certNow is the wall time the stored-certificate tests start at.
var certNow = time.Date(2026, time.November, 11, 12, 0, 0, 0, time.UTC)

// openTestDataDir is a locked data directory in a temporary directory,
// released when the test ends.
func openTestDataDir(t *testing.T) *dataDir {
	t.Helper()
	d, err := openDataDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.close(); err != nil {
			t.Error(err)
		}
	})
	return d
}

// logRecord is one JSON log line listenerIdentity writes.
type logRecord struct {
	Level  string `json:"level"`
	Msg    string `json:"msg"`
	Reason string `json:"reason"`
	Error  string `json:"error"`
}

// identityAt runs listenerIdentity on d at now and returns the identity
// with the log lines it wrote.
func identityAt(t *testing.T, d *dataDir, now time.Time) (tlsIdentity, []logRecord) {
	t.Helper()
	var out bytes.Buffer
	id, err := listenerIdentity(t.Context(), d, now, slog.New(slog.NewJSONHandler(&out, nil)))
	if err != nil {
		t.Fatal(err)
	}
	var records []logRecord
	for line := range strings.Lines(out.String()) {
		var r logRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		records = append(records, r)
	}
	return id, records
}

// sameIdentity reports whether a and b hold the same certificates.
func sameIdentity(a, b tlsIdentity) bool {
	return a.host.Equal(b.host) && a.names.Equal(b.names) && a.authority.Equal(b.authority)
}

func testKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// issuedLike issues what this build would at now, its templates changed by
// edit, and returns it with the authority's key, which issueTLS drops.
func issuedLike(t *testing.T, now time.Time, edit func(host, names, authority *x509.Certificate)) (tlsIdentity, *ecdsa.PrivateKey) {
	t.Helper()
	host, names, authority := tlsTemplates(now)
	edit(host, names, authority)
	key, authorityKey := testKey(t), testKey(t)
	sign := func(template, parent *x509.Certificate, pub *ecdsa.PublicKey) *x509.Certificate {
		cert, err := signCertificate(template, parent, pub, authorityKey)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	id := tlsIdentity{key: key, authority: sign(authority, authority, &authorityKey.PublicKey)}
	id.host, id.names = sign(host, id.authority, &key.PublicKey), sign(names, id.authority, &key.PublicKey)
	return id, authorityKey
}

// Under --persist the first start stores the identity it generates, the
// key readable by its owner only, and logs nothing; a later start reuses
// it.
func TestListenerCertificateIsStoredAndReused(t *testing.T) {
	d := openTestDataDir(t)
	first, logs := identityAt(t, d, certNow)
	if len(logs) != 0 {
		t.Errorf("the first start logged %+v, want nothing", logs)
	}
	info, err := os.Stat(filepath.Join(d.path, tlsKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("%s has mode %o, want 0600", tlsKeyFile, mode)
	}
	// A start late in the certificates' life, but more than a day before
	// their expiry, still reuses them.
	later := certNow.Add(certValidity - 2*certRenewBefore)
	again, logs := identityAt(t, d, later)
	if len(logs) != 0 {
		t.Errorf("the second start logged %+v, want nothing", logs)
	}
	if !sameIdentity(again, first) {
		t.Error("the second start presents new certificates, want the stored ones")
	}
}

// Without a data directory every start generates new certificates.
func TestListenerCertificateWithoutPersistenceIsNew(t *testing.T) {
	first, logs := identityAt(t, nil, certNow)
	second, more := identityAt(t, nil, certNow)
	if first.authority.Equal(second.authority) || first.host.Equal(second.host) || first.names.Equal(second.names) {
		t.Error("two starts without persistence presented the same certificate")
	}
	if len(logs)+len(more) != 0 {
		t.Errorf("starts without persistence logged %+v %+v", logs, more)
	}
}

// A stored identity that is unreadable, mismatched, issued for other names,
// usages or constraints, or not valid for at least another day is replaced:
// the start serves a new one, stores it, and logs at Warn why.
func TestListenerCertificateReplacesAStoredOneThatDoesNotFit(t *testing.T) {
	store := func(id tlsIdentity) func(*testing.T, *dataDir) {
		return func(t *testing.T, d *dataDir) {
			t.Helper()
			if err := d.storeIdentity(id); err != nil {
				t.Fatal(err)
			}
		}
	}
	write := func(name, content string) func(*testing.T, *dataDir) {
		return func(t *testing.T, d *dataDir) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(d.path, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	generated := func(t *testing.T, now time.Time) tlsIdentity {
		t.Helper()
		id, err := issueTLS(now)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	like := func(edit func(host, names, authority *x509.Certificate)) func(*testing.T, *dataDir) {
		id, _ := issuedLike(t, certNow, edit)
		return store(id)
	}
	a, b := generated(t, certNow), generated(t, certNow)
	for _, tc := range []struct {
		name   string
		stored func(*testing.T, *dataDir)
		reason string
	}{
		{"expired", store(generated(t, certNow.Add(-certValidity-time.Hour))), "expired at"},
		{"expiring within a day", store(generated(t, certNow.Add(-certValidity+12*time.Hour))), "within 24h0m0s"},
		{"not yet valid", store(generated(t, certNow.Add(48*time.Hour))), "not valid until"},
		{"unreadable certificate", func(t *testing.T, d *dataDir) {
			t.Helper()
			store(a)(t, d)
			write(tlsCertFile, "not a certificate")(t, d)
		}, "are not a certificate and its key"},
		{"key missing", func(t *testing.T, d *dataDir) {
			t.Helper()
			store(a)(t, d)
			if err := os.Remove(filepath.Join(d.path, tlsKeyFile)); err != nil {
				t.Fatal(err)
			}
		}, "reading " + tlsKeyFile},
		{"one certificate that is its own CA, as earlier builds stored", storeEarlierBuilds, "holds 1 certificate(s), not 3"},
		{"key of another certificate", store(tlsIdentity{key: b.key, host: a.host, names: a.names, authority: a.authority}), "private key does not match public key"},
		{"authority of another start", store(tlsIdentity{key: a.key, host: a.host, names: a.names, authority: b.authority}), "the localhost certificate is not signed by the authority"},
		{"*.localhost of another start", store(tlsIdentity{key: a.key, host: a.host, names: b.names, authority: a.authority}), "the *.localhost certificate is not signed by the authority"},
		{"other DNS names", like(func(host, _, _ *x509.Certificate) { host.DNSNames = []string{"localhost", "*.localhost"} }), "the localhost certificate: its DNS names"},
		{"other IP addresses", like(func(host, _, _ *x509.Certificate) { host.IPAddresses = host.IPAddresses[:1] }), "IP addresses"},
		{"a CA as the listener's own", like(func(_, names, _ *x509.Certificate) { names.IsCA = true }), "the *.localhost certificate: its CA flag"},
		{"name constraint not critical", like(func(_, _, authority *x509.Certificate) { authority.PermittedDNSDomainsCritical = false }), "critical name constraints"},
		{"no name constraint", like(func(_, _, authority *x509.Certificate) {
			authority.PermittedDNSDomains, authority.PermittedDNSDomainsCritical = nil, false
		}), "the authority: its permitted DNS domains"},
		{"an authority that may issue authorities", like(func(_, _, authority *x509.Certificate) { authority.MaxPathLenZero = false }), "zero path length"},
		{"an IP range constraint", like(func(_, _, authority *x509.Certificate) {
			authority.PermittedIPRanges = []*net.IPNet{{IP: net.IPv4(127, 0, 0, 0).To4(), Mask: net.CIDRMask(8, 32)}}
		}), "count of other name constraints"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := openTestDataDir(t)
			tc.stored(t, d)
			id, logs := identityAt(t, d, certNow)
			if len(logs) != 1 || logs[0].Level != "WARN" || !strings.Contains(logs[0].Reason, tc.reason) || !strings.Contains(logs[0].Msg, "env --tls") {
				t.Fatalf("logs = %+v, want one Warn line whose reason names %q", logs, tc.reason)
			}
			if !certNow.After(id.host.NotBefore) || id.host.NotAfter.Sub(certNow) != certValidity {
				t.Errorf("the replacement is valid %s to %s, want a new certificate from %s", id.host.NotBefore, id.host.NotAfter, certNow)
			}
			again, logs := identityAt(t, d, certNow)
			if len(logs) != 0 || !sameIdentity(again, id) {
				t.Errorf("the next start logged %+v and reused the replacement: %t, want it stored", logs, sameIdentity(again, id))
			}
		})
	}
}

// storeEarlierBuilds stores in d what understudy 0.3.0 and earlier stored:
// one self-signed certificate, both the authority a client trusts and the
// listener's own.
func storeEarlierBuilds(t *testing.T, d *dataDir) {
	t.Helper()
	key := testKey(t)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "understudy local endpoint", Organization: []string{"understudy"}},
		DNSNames:              []string{"localhost", "*.localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:             certNow.Add(-time.Hour),
		NotAfter:              certNow.Add(certValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		PermittedDNSDomains:   []string{"localhost"},
		PermittedIPRanges: []*net.IPNet{
			{IP: net.IPv4(127, 0, 0, 0).To4(), Mask: net.CIDRMask(8, 32)},
			{IP: net.IPv6loopback, Mask: net.CIDRMask(128, 128)},
		},
		PermittedDNSDomainsCritical: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for name, block := range map[string]*pem.Block{
		tlsKeyFile:  {Type: "PRIVATE KEY", Bytes: pkcs8},
		tlsCertFile: {Type: "CERTIFICATE", Bytes: der},
	} {
		if err := os.WriteFile(filepath.Join(d.path, name), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// An identity that cannot be stored is logged, saying an earlier CA bundle
// is stale, and is still served.
func TestListenerCertificateServesWhenItCannotBeStored(t *testing.T) {
	d := openTestDataDir(t)
	// A non-empty directory where the key goes can be neither read nor
	// replaced.
	if err := os.MkdirAll(filepath.Join(d.path, tlsKeyFile, "blocked"), 0o750); err != nil {
		t.Fatal(err)
	}
	id, logs := identityAt(t, d, certNow)
	if id.host == nil || id.host.NotAfter.Sub(certNow) != certValidity {
		t.Fatalf("certificate = %+v, want a new one", id.host)
	}
	var stored bool
	for _, r := range logs {
		if r.Level == "WARN" && strings.Contains(r.Msg, "could not be stored") && strings.Contains(r.Msg, "stale") && r.Error != "" {
			stored = true
		}
	}
	if !stored {
		t.Errorf("logs = %+v, want a Warn line that the certificate could not be stored and an earlier CA bundle is stale", logs)
	}
	if _, err := os.Stat(filepath.Join(d.path, tlsCertFile)); err == nil {
		t.Errorf("%s was written although its key could not be", tlsCertFile)
	}
}

// The key understudy keeps is not the authority's, which a client installs
// as a root, and signs for nobody: the certificates it belongs to are not
// CAs, so one it signs does not verify, for localhost included.
func TestKeptKeyCannotVouch(t *testing.T) {
	id, err := issueTLS(certNow)
	if err != nil {
		t.Fatal(err)
	}
	key, ok := id.key.(*ecdsa.PrivateKey)
	if !ok {
		t.Fatalf("the key is a %T, want ECDSA", id.key)
	}
	if key.PublicKey.Equal(id.authority.PublicKey) {
		t.Fatal("understudy keeps the authority's key, so its holder can vouch for other names")
	}
	for _, name := range []string{"example.com", "localhost"} {
		for _, issuer := range []*x509.Certificate{id.host, id.authority} {
			forged := serverCertificate(t, issuer, key, name)
			if err := verifyAt(certNow, id.authority, forged, name, id.host, id.names); err == nil {
				t.Errorf("a certificate for %s that the kept key signed as %s verifies", name, issuer.Subject)
			}
		}
	}
}

// Whoever held the authority's key could still not vouch for a DNS name
// outside localhost: its name constraint is critical, so a client that
// does not know the extension refuses the authority. It names no IP range
// (tlsTemplates), so for addresses only the dropped key protects.
func TestAuthorityIsConstrainedToLocalhost(t *testing.T) {
	id, authorityKey := issuedLike(t, certNow, func(_, _, _ *x509.Certificate) {})
	for name, want := range map[string]bool{
		"example.com": false, "localhost.example.com": false, "notlocalhost": false,
		"localhost": true, "bucket.localhost": true,
	} {
		err := verifyAt(certNow, id.authority, serverCertificate(t, id.authority, authorityKey, name), name)
		if want {
			if err != nil {
				t.Errorf("a certificate the authority signed for %s does not verify: %v", name, err)
			}
			continue
		}
		if invalid, ok := errors.AsType[x509.CertificateInvalidError](err); !ok || invalid.Reason != x509.CANotAuthorizedForThisName {
			t.Errorf("a certificate the authority signed for %s verifies with %v, want CANotAuthorizedForThisName", name, err)
		}
	}
}

// serverCertificate is a server certificate for the DNS name name, signed
// as issuer with key.
func serverCertificate(t *testing.T, issuer *x509.Certificate, key crypto.Signer, name string) *x509.Certificate {
	t.Helper()
	// CreateCertificate refuses a key that is not the parent's, which is
	// what a forger does not mind.
	parent := &x509.Certificate{RawSubject: issuer.RawSubject, SubjectKeyId: issuer.SubjectKeyId}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		DNSNames:     []string{name},
		NotBefore:    certNow.Add(-time.Hour),
		NotAfter:     certNow.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, parent, testKey(t).Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// verifyAt verifies cert for name at now as a client that trusts only root
// does, given the intermediates.
func verifyAt(now time.Time, root, cert *x509.Certificate, name string, intermediates ...*x509.Certificate) error {
	opts := x509.VerifyOptions{Roots: x509.NewCertPool(), Intermediates: x509.NewCertPool(), DNSName: name, CurrentTime: now}
	opts.Roots.AddCert(root)
	for _, c := range intermediates {
		opts.Intermediates.AddCert(c)
	}
	_, err := cert.Verify(opts)
	return err
}
