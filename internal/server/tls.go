package server

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"os"
	"slices"
	"time"
)

// certValidity is how long the TLS listener's certificates are valid.
// Without persistence new ones are generated at every start; under
// --persist the stored ones are reused until they are within
// certRenewBefore of expiring.
const certValidity = 365 * 24 * time.Hour

// certRenewBefore is how long before their expiry stored certificates are
// replaced at start, so a serve started just before they expire does not
// stop being trusted while it runs.
const certRenewBefore = 24 * time.Hour

// Files under the data directory holding the TLS listener's key and
// certificates in PEM.
const (
	tlsKeyFile  = "tls.key"
	tlsCertFile = "tls.crt"
)

// errNoStoredCertificate is a data directory holding neither TLS file, as
// at the first start under --persist.
var errNoStoredCertificate = errors.New("no TLS certificate is stored")

// tlsIdentity is what the TLS listener proves itself with: an authority a
// client trusts, and two certificates it issued for one key. issueTLS
// drops the authority's own key, so nothing signs as it again.
type tlsIdentity struct {
	// key is the key of host and names, never the authority's.
	key crypto.PrivateKey
	// host is for localhost, 127.0.0.1 and ::1, names for *.localhost.
	host, names *x509.Certificate
	authority   *x509.Certificate
}

// certificates are the identity's in the order tls.Config wants them:
// crypto/tls presents the first one that covers the name a client asks
// for, and the first of all to a client that asks for none, as one that
// dials an address does.
func (id tlsIdentity) certificates() []tls.Certificate {
	chain := func(leaf *x509.Certificate) tls.Certificate {
		return tls.Certificate{Certificate: [][]byte{leaf.Raw, id.authority.Raw}, PrivateKey: id.key, Leaf: leaf}
	}
	return []tls.Certificate{chain(id.host), chain(id.names)}
}

// listenerIdentity returns the TLS listener's identity. Without a data
// directory (d nil) it is a new one, and nothing is written. With one, the
// stored identity is reused when it still fits this build and now
// (storedIdentity); otherwise a new one is generated and stored, and the
// replacement of a stored one is logged at Warn with its reason. A failure
// to store the new one is logged and it is still served. now is wall time.
func listenerIdentity(ctx context.Context, d *dataDir, now time.Time, log *slog.Logger) (tlsIdentity, error) {
	if d == nil {
		return issueTLS(now)
	}
	stored, err := d.storedIdentity(now)
	if err == nil {
		return stored, nil
	}
	id, ierr := issueTLS(now)
	if ierr != nil {
		return tlsIdentity{}, ierr
	}
	if !errors.Is(err, errNoStoredCertificate) {
		log.LogAttrs(ctx, slog.LevelWarn, "replaced the stored TLS certificate with a new one; a CA bundle written before this start is stale, so run understudy env --tls again",
			slog.String("reason", err.Error()), slog.String("dir", d.path))
	}
	if err := d.storeIdentity(id); err != nil {
		log.LogAttrs(ctx, slog.LevelWarn, "serving with a new TLS certificate that could not be stored, so the next start makes another; a CA bundle written before this start is stale, so run understudy env --tls again",
			slog.String("error", err.Error()), slog.String("dir", d.path))
	}
	return id, nil
}

// storedIdentity reads the key and certificates stored under d. It is
// errNoStoredCertificate when neither file exists, and otherwise an error
// naming why they are not reused: a file is unreadable, they do not hold
// certificates and their key, the certificates are not what this build
// issues (fitsThisBuild), or one is not valid from now until
// certRenewBefore later.
func (d *dataDir) storedIdentity(now time.Time) (tlsIdentity, error) {
	certPEM, cerr := d.root.ReadFile(tlsCertFile)
	keyPEM, kerr := d.root.ReadFile(tlsKeyFile)
	switch {
	case errors.Is(cerr, fs.ErrNotExist) && errors.Is(kerr, fs.ErrNotExist):
		return tlsIdentity{}, errNoStoredCertificate
	case cerr != nil:
		return tlsIdentity{}, fmt.Errorf("reading %s: %w", tlsCertFile, cerr)
	case kerr != nil:
		return tlsIdentity{}, fmt.Errorf("reading %s: %w", tlsKeyFile, kerr)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tlsIdentity{}, fmt.Errorf("%s and %s are not a certificate and its key: %w", tlsCertFile, tlsKeyFile, err)
	}
	// Earlier builds stored one certificate that was both the authority and
	// the listener's own.
	const issued = 3
	if n := len(pair.Certificate); n != issued {
		return tlsIdentity{}, fmt.Errorf("%s is not what this build issues: it holds %d certificate(s), not %d", tlsCertFile, n, issued)
	}
	certs := make([]*x509.Certificate, issued)
	for i, der := range pair.Certificate {
		if certs[i], err = x509.ParseCertificate(der); err != nil {
			return tlsIdentity{}, fmt.Errorf("certificate %d of %s does not parse: %w", i+1, tlsCertFile, err)
		}
	}
	id := tlsIdentity{key: pair.PrivateKey, host: certs[0], names: certs[1], authority: certs[2]}
	if err := id.fitsThisBuild(); err != nil {
		return tlsIdentity{}, fmt.Errorf("%s is not what this build issues: %w", tlsCertFile, err)
	}
	for _, c := range certs {
		switch {
		case now.Before(c.NotBefore):
			return tlsIdentity{}, fmt.Errorf("%s is not valid until %s", tlsCertFile, c.NotBefore.UTC().Format(time.RFC3339))
		case !now.Before(c.NotAfter):
			return tlsIdentity{}, fmt.Errorf("%s expired at %s", tlsCertFile, c.NotAfter.UTC().Format(time.RFC3339))
		case c.NotAfter.Sub(now) < certRenewBefore:
			return tlsIdentity{}, fmt.Errorf("%s expires at %s, within %s", tlsCertFile, c.NotAfter.UTC().Format(time.RFC3339), certRenewBefore)
		}
	}
	return id, nil
}

// storeIdentity writes id's key (mode 0600) and its certificates, host,
// names, then authority, under d, each file through a temporary one renamed
// into place. A crash between the two renames leaves a key and certificates
// that do not match, which the next start replaces.
func (d *dataDir) storeIdentity(id tlsIdentity) error {
	key, err := x509.MarshalPKCS8PrivateKey(id.key)
	if err != nil {
		return fmt.Errorf("server: encoding the TLS key: %w", err)
	}
	if err := writeFileAtomic(d.root, tlsKeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600); err != nil {
		return err
	}
	var certs []byte
	for _, c := range []*x509.Certificate{id.host, id.names, id.authority} {
		certs = append(certs, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	if err := writeFileAtomic(d.root, tlsCertFile, certs, 0o644); err != nil {
		return err
	}
	if err := syncDir(d.root); err != nil {
		return fmt.Errorf("server: syncing the data directory after storing the TLS certificate: %w", err)
	}
	return nil
}

// writeFileAtomic writes data to name under root with mode perm, through a
// synced temporary file renamed into place, so name is either its old
// content or data. The temporary file is removed when the write fails.
func writeFileAtomic(root *os.Root, name string, data []byte, perm os.FileMode) error {
	tmp := name + "." + rand.Text() + ".tmp"
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return fmt.Errorf("server: creating %s: %w", tmp, err)
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Sync()
	}
	if err := errors.Join(werr, f.Close()); err != nil {
		return fmt.Errorf("server: writing %s; %s is unchanged: %w", tmp, name, errors.Join(err, root.Remove(tmp)))
	}
	if err := root.Rename(tmp, name); err != nil {
		return fmt.Errorf("server: moving %s into place as %s; %s is unchanged: %w", tmp, name, name, errors.Join(err, root.Remove(tmp)))
	}
	return nil
}

// tlsTemplates are the certificates this build issues, unsigned and
// without serial numbers, valid from an hour before now, so a client clock
// slightly behind still accepts them, until certValidity after it.
// issueTLS signs them and fitsThisBuild compares stored ones with them.
//
// The shape is the one every client family measured accepts (ADR 0013,
// amendment 2026-12-30):
//
//   - The listener's own certificate is not a CA certificate: rustls
//     refuses a CA as an end entity, whatever is trusted.
//   - *.localhost, which some clients need for virtual-hosted S3
//     (<bucket>.localhost), is a certificate of its own: under a DNS name
//     constraint rustls refuses every name of a certificate that holds a
//     wildcard with one label after it.
//   - The constraints name no IP ranges: BoringSSL (bun) refuses every
//     certificate that holds an IP address under an authority that has any.
func tlsTemplates(now time.Time) (host, names, authority *x509.Certificate) {
	from, until := now.Add(-time.Hour), now.Add(certValidity)
	leaf := func(dns []string, ips []net.IP) *x509.Certificate {
		return &x509.Certificate{
			Subject:               pkix.Name{CommonName: "understudy local endpoint", Organization: []string{"understudy"}},
			DNSNames:              dns,
			IPAddresses:           ips,
			NotBefore:             from,
			NotAfter:              until,
			KeyUsage:              x509.KeyUsageDigitalSignature,
			ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			BasicConstraintsValid: true,
		}
	}
	authority = &x509.Certificate{
		Subject:               pkix.Name{CommonName: "understudy local CA", Organization: []string{"understudy"}},
		NotBefore:             from,
		NotAfter:              until,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
		// "localhost" permits localhost and every name under it.
		PermittedDNSDomains:         []string{"localhost"},
		PermittedDNSDomainsCritical: true,
	}
	return leaf([]string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}), leaf([]string{"*.localhost"}, nil), authority
}

// issueTLS generates the TLS listener's identity: an authority, which a
// client trusts by adding it as a root (AWS_CA_BUNDLE), and the
// certificates it signs for the listener. Every key is ECDSA P-256. now is
// wall time.
//
// A user installs the authority as a root, so what it can vouch for
// matters. Its key exists only while this function runs: it is not
// returned, stored or logged, so nobody can sign with it afterwards. The
// key understudy keeps, in memory and under --persist on disk, belongs to
// certificates that are not CAs, and every client measured refuses what it
// signs. That is why the listener does not present one self-signed
// certificate with cA false for clients to trust directly: rustls makes a
// trust anchor of any certificate without looking at cA, so that
// certificate's key could sign for every site. The authority's critical
// name constraint, no DNS name outside localhost, is the part of this a
// client can see, and understudy env checks it.
func issueTLS(now time.Time) (tlsIdentity, error) {
	authorityKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tlsIdentity{}, fmt.Errorf("server: generating the TLS authority's key: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tlsIdentity{}, fmt.Errorf("server: generating the TLS key: %w", err)
	}
	host, names, authority := tlsTemplates(now)
	id := tlsIdentity{key: key}
	if id.authority, err = signCertificate(authority, authority, &authorityKey.PublicKey, authorityKey); err != nil {
		return tlsIdentity{}, err
	}
	if id.host, err = signCertificate(host, id.authority, &key.PublicKey, authorityKey); err != nil {
		return tlsIdentity{}, err
	}
	if id.names, err = signCertificate(names, id.authority, &key.PublicKey, authorityKey); err != nil {
		return tlsIdentity{}, err
	}
	return id, nil
}

// signCertificate issues template for the public key pub, with a random
// serial number, signed by parent's key.
func signCertificate(template, parent *x509.Certificate, pub *ecdsa.PublicKey, parentKey *ecdsa.PrivateKey) (*x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("server: drawing a certificate serial number: %w", err)
	}
	template.SerialNumber = serial
	der, err := x509.CreateCertificate(rand.Reader, template, parent, pub, parentKey)
	if err != nil {
		return nil, fmt.Errorf("server: creating the certificate of %s: %w", template.Subject, err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("server: reading back the certificate of %s: %w", template.Subject, err)
	}
	return cert, nil
}

// fitsThisBuild reports how id differs from what issueTLS issues, so
// stored certificates from a build that issued other ones are replaced
// (nil when it fits). That id.key is host's is the caller's to check.
func (id tlsIdentity) fitsThisBuild() error {
	host, names, authority := tlsTemplates(time.Time{})
	for _, c := range []struct {
		what      string
		got, want *x509.Certificate
	}{
		{"the localhost certificate", id.host, host},
		{"the *.localhost certificate", id.names, names},
		{"the authority", id.authority, authority},
	} {
		if err := fitsTemplate(c.got, c.want); err != nil {
			return fmt.Errorf("%s: %w", c.what, err)
		}
		if err := c.got.CheckSignatureFrom(id.authority); err != nil {
			return fmt.Errorf("%s is not signed by the authority stored with it: %w", c.what, err)
		}
	}
	if key, ok := id.host.PublicKey.(*ecdsa.PublicKey); !ok || !key.Equal(id.names.PublicKey) {
		return errors.New("the localhost and *.localhost certificates have different keys")
	}
	return nil
}

// fitsTemplate reports how c differs from want in key, names, usages and
// constraints (nil when it does not).
func fitsTemplate(c, want *x509.Certificate) error {
	if key, ok := c.PublicKey.(*ecdsa.PublicKey); !ok || key.Curve != elliptic.P256() {
		return fmt.Errorf("its key is %s, not ECDSA P-256", c.PublicKeyAlgorithm)
	}
	ipEqual := func(a, b net.IP) bool { return a.Equal(b) }
	otherNames := len(c.EmailAddresses) + len(c.URIs)
	otherConstraints := len(c.ExcludedDNSDomains) + len(c.PermittedIPRanges) + len(c.ExcludedIPRanges) +
		len(c.PermittedEmailAddresses) + len(c.ExcludedEmailAddresses) + len(c.PermittedURIDomains) + len(c.ExcludedURIDomains)
	for _, check := range []struct {
		what      string
		fits      bool
		got, want any
	}{
		{"subject", c.Subject.String() == want.Subject.String(), c.Subject, want.Subject},
		{"DNS names", slices.Equal(c.DNSNames, want.DNSNames), c.DNSNames, want.DNSNames},
		{"IP addresses", slices.EqualFunc(c.IPAddresses, want.IPAddresses, ipEqual), c.IPAddresses, want.IPAddresses},
		{"count of email addresses and URIs", otherNames == 0, otherNames, 0},
		{"CA flag", c.BasicConstraintsValid && c.IsCA == want.IsCA, c.IsCA, want.IsCA},
		{"zero path length", c.MaxPathLenZero == want.MaxPathLenZero && c.MaxPathLen <= 0, c.MaxPathLenZero, want.MaxPathLenZero},
		{"key usage", c.KeyUsage == want.KeyUsage, c.KeyUsage, want.KeyUsage},
		{"extended key usage", slices.Equal(c.ExtKeyUsage, want.ExtKeyUsage) && len(c.UnknownExtKeyUsage) == 0, c.ExtKeyUsage, want.ExtKeyUsage},
		{"permitted DNS domains", slices.Equal(c.PermittedDNSDomains, want.PermittedDNSDomains), c.PermittedDNSDomains, want.PermittedDNSDomains},
		{"critical name constraints", c.PermittedDNSDomainsCritical == want.PermittedDNSDomainsCritical, c.PermittedDNSDomainsCritical, want.PermittedDNSDomainsCritical},
		{"count of other name constraints", otherConstraints == 0, otherConstraints, 0},
	} {
		if !check.fits {
			return fmt.Errorf("its %s: %v, not %v", check.what, check.got, check.want)
		}
	}
	return nil
}
