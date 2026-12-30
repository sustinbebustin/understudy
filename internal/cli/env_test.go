package cli_test

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/admin"
)

// env --tls trusts the TLS listener of serve --tls: the CA file it writes
// verifies the listener, and each SDK gets the variable it reads.
func TestEnvTLS(t *testing.T) {
	s := serve(t, "--tls")
	defer s.stop()
	if s.tlsEndpoint == "" {
		t.Fatalf("serve --tls wrote no tlsEndpoint:\n%s", s.stderr)
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	r := runCLI(t.Context(), s.endpoint, nil, "env", "--sdk", "go", "--format", "dotenv", "--tls-endpoint", s.tlsEndpoint, "--ca-file", ca)
	got := stripComments(r.stdout)
	if r.code != admin.ExitOK || !strings.Contains(got, "AWS_ENDPOINT_URL="+s.tlsEndpoint+"\n") || !strings.Contains(got, "AWS_CA_BUNDLE="+ca+"\n") {
		t.Fatalf("env --tls --sdk go = %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	pemData, err := os.ReadFile(ca)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemData) {
		t.Fatalf("%s holds no certificate: %q", ca, pemData)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.tlsEndpoint+admin.Prefix+"/health", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET health over TLS trusting only %s: %v", ca, err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	// The file holds the listener's authority, not the certificate it
	// presents as its own: rustls, the TLS client of the AWS SDK for Rust,
	// has no support for a certificate that is both (rustls-webpki
	// 0.103.17, anchor_from_trusted_cert).
	block, rest := pem.Decode(pemData)
	if block == nil || len(bytes.TrimSpace(rest)) > 0 {
		t.Fatalf("%s = %q, want one PEM certificate", ca, pemData)
	}
	authority, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if leaf := resp.TLS.PeerCertificates[0]; !authority.IsCA || leaf.IsCA || leaf.Equal(authority) {
		t.Errorf("%s holds a certificate with cA %t and the listener's own has cA %t, want a CA in the file and an end entity on the listener", ca, authority.IsCA, leaf.IsCA)
	}
	js := runCLI(t.Context(), s.endpoint, nil, "env", "--sdk", "js", "--format", "dotenv", "--tls-endpoint", s.tlsEndpoint, "--ca-file", ca)
	if !strings.Contains(js.stdout, "NODE_EXTRA_CA_CERTS="+ca+"\n") || strings.Contains(js.stdout, "AWS_CA_BUNDLE") {
		t.Errorf("env --tls --sdk js:\n%s", js.stdout)
	}
	// The S3 notes follow the endpoint env prints, the TLS listener's, not
	// the main endpoint's host form.
	const ipNote, hostNote = "at an IP-literal endpoint without o.UsePathStyle", "o.UsePathStyle = true"
	if !strings.Contains(r.stdout, ipNote) || strings.Contains(r.stdout, hostNote) {
		t.Errorf("env --sdk go --tls-endpoint %s prints no IP-literal note:\n%s", s.tlsEndpoint, r.stdout)
	}
	tlsURL, err := url.Parse(s.tlsEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	byName := "https://localhost:" + tlsURL.Port()
	named := runCLI(t.Context(), s.endpoint, nil, "env", "--sdk", "go", "--format", "dotenv", "--tls-endpoint", byName, "--ca-file", ca)
	if named.code != admin.ExitOK || !strings.Contains(named.stdout, "AWS_ENDPOINT_URL="+byName+"\n") ||
		!strings.Contains(named.stdout, hostNote) || strings.Contains(named.stdout, ipNote) {
		t.Errorf("env --sdk go --tls-endpoint %s at main endpoint %s = %d, want the host-name S3 note:\n%s%s", byName, s.endpoint, named.code, named.stdout, named.stderr)
	}
	// Host names compare without case.
	upper := "https://LOCALHOST:" + tlsURL.Port()
	if r := runCLI(t.Context(), s.endpoint, nil, "env", "--tls-endpoint", upper, "--ca-file", ca); r.code != admin.ExitOK {
		t.Errorf("env --tls-endpoint %s = %d, want 0:\n%s%s", upper, r.code, r.stdout, r.stderr)
	}
	plain := runCLI(t.Context(), s.endpoint, nil, "env", "--tls-endpoint", s.endpoint)
	if plain.code != admin.ExitUsage {
		t.Errorf("env --tls-endpoint http://... = %d, want 2", plain.code)
	}
}

// env prints AWS_ENDPOINT_URL as serve's banner announces it, so the two
// blocks a user copies from agree.
func TestEnvMatchesBanner(t *testing.T) {
	s := serve(t)
	r := runCLI(t.Context(), s.endpoint, nil, "env")
	if code := s.stop(); code != admin.ExitOK || r.code != admin.ExitOK {
		t.Fatalf("serve = %d, env = %d %s; stderr:\n%s", code, r.code, r.stderr, s.stderr)
	}
	var banner string
	for line := range strings.Lines(s.stderr.String()) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "export AWS_ENDPOINT_URL="); ok {
			banner = v
		}
	}
	if banner == "" {
		t.Fatalf("the banner exports no AWS_ENDPOINT_URL:\n%s", s.stderr)
	}
	if want := "export AWS_ENDPOINT_URL='" + banner + "'\n"; !strings.Contains(r.stdout, want) {
		t.Errorf("env prints\n%s\nwant the banner's endpoint %s", r.stdout, banner)
	}
}

// env prints the exact variables an SDK reads, in each format.
func TestEnvFormats(t *testing.T) {
	endpoint := closedEndpoint(t)
	sdk := endpoint
	cases := map[string]string{
		"sh":     "export AWS_ENDPOINT_URL='" + sdk + "'\nexport AWS_ACCESS_KEY_ID='test'\nexport AWS_SECRET_ACCESS_KEY='test'\nexport AWS_REGION='eu-west-1'\n",
		"fish":   "set -gx AWS_ENDPOINT_URL '" + sdk + "'\nset -gx AWS_ACCESS_KEY_ID 'test'\nset -gx AWS_SECRET_ACCESS_KEY 'test'\nset -gx AWS_REGION 'eu-west-1'\n",
		"dotenv": "AWS_ENDPOINT_URL=" + sdk + "\nAWS_ACCESS_KEY_ID=test\nAWS_SECRET_ACCESS_KEY=test\nAWS_REGION=eu-west-1\n",
		"github": "AWS_ENDPOINT_URL=" + sdk + "\nAWS_ACCESS_KEY_ID=test\nAWS_SECRET_ACCESS_KEY=test\nAWS_REGION=eu-west-1\n",
	}
	for format, want := range cases {
		r := runCLI(t.Context(), endpoint, nil, "env", "--sdk", "go", "--format", format, "--region", "eu-west-1")
		got := r.stdout
		if format != "github" {
			got = stripComments(got)
		}
		if r.code != admin.ExitOK || got != want {
			t.Errorf("env --format %s = %d\n%s\nwant\n%s", format, r.code, got, want)
		}
		// At an IP-literal endpoint the Go SDK's S3 endpoint rules choose
		// path style whatever UsePathStyle says.
		if !strings.Contains(r.stdout+r.stderr, "Go: the SDK addresses S3 path style at an IP-literal endpoint") {
			t.Errorf("env --sdk go --format %s does not say the IP-literal endpoint means path style:\n%s%s", format, r.stdout, r.stderr)
		}
	}
	r := runCLI(t.Context(), endpoint, nil, "env", "--sdk", "python", "--format", "dotenv")
	if !strings.Contains(r.stdout, "AWS_DEFAULT_REGION=us-east-1\n") {
		t.Errorf("env --sdk python lacks AWS_DEFAULT_REGION:\n%s", r.stdout)
	}
	// Terraform 6.x reads bucket tags through S3 Control at
	// <account>.<endpoint host>. At an IP-literal endpoint that host never
	// resolves, so the provider must have no account id whether or not
	// *.localhost resolves (s3.md finding 1). With credential validation on
	// it takes the account from sts:GetCallerIdentity and never consults
	// skip_requesting_account_id, so both skip settings are required
	// (tf-messaging.md 1.1).
	tf := runCLI(t.Context(), endpoint, nil, "env", "--sdk", "terraform")
	tfNote := noteLine(tf.stdout, "# Terraform: ")
	if tf.code != admin.ExitOK || !strings.Contains(tfNote, "skip_credentials_validation = true and skip_requesting_account_id = true are required") || strings.Contains(tfNote, "unless *.localhost resolves") {
		t.Errorf("env --sdk terraform at an IP-literal endpoint = %d, Terraform note %q; want both skip settings required unconditionally:\n%s", tf.code, tfNote, tf.stdout)
	}
	// At a host name all three settings are needed unless *.localhost
	// resolves.
	tfNamed := runCLI(t.Context(), "http://understudy:4566", nil, "env", "--sdk", "terraform")
	for _, setting := range []string{"skip_credentials_validation = true", "skip_requesting_account_id = true", "s3_use_path_style = true"} {
		if !strings.Contains(tfNamed.stdout, setting) {
			t.Errorf("env --sdk terraform at a host name does not name %s:\n%s", setting, tfNamed.stdout)
		}
	}
	// A hostname endpoint is kept as given, and at a host name the Go and
	// JS SDKs address S3 virtual-hosted unless told otherwise.
	named := runCLI(t.Context(), "http://understudy:4566", nil, "env", "--format", "dotenv")
	if !strings.Contains(named.stdout, "AWS_ENDPOINT_URL=http://understudy:4566\n") {
		t.Errorf("env with a hostname endpoint rewrote it:\n%s", named.stdout)
	}
	if !strings.Contains(named.stdout, "o.UsePathStyle = true") || !strings.Contains(named.stdout, "forcePathStyle: true") {
		t.Errorf("env with a hostname endpoint names neither UsePathStyle nor forcePathStyle:\n%s", named.stdout)
	}
}

// env refuses a --region no region could be, and notes one that is no AWS
// region, which serve accepts only when its configuration file's regions
// list names it. The note for aws-global makes one exception: serve takes a
// scope that names it from IAM and STS clients with no configuration, as a
// leniency of its own (sigv4-checksums-endpoints.md 1.4), and from clients
// of the other services only by the regions list.
func TestEnvRegion(t *testing.T) {
	bad := runCLI(t.Context(), closedEndpoint(t), nil, "env", "--region", "Mars_1")
	if bad.code != admin.ExitUsage || !strings.Contains(bad.stderr, "malformed") {
		t.Errorf("env --region Mars_1 = %d, stderr %q; want 2", bad.code, bad.stderr)
	}
	const note = `{"regions": ["mars"]}`
	mars := runCLI(t.Context(), closedEndpoint(t), nil, "env", "--region", "mars")
	if mars.code != admin.ExitOK || !strings.Contains(mars.stdout, "# region \"mars\" is not an AWS region name") || !strings.Contains(mars.stdout, note) {
		t.Errorf("env --region mars = %d:\n%s%s", mars.code, mars.stdout, mars.stderr)
	}
	global := runCLI(t.Context(), closedEndpoint(t), nil, "env", "--region", "aws-global")
	const served = `# region "aws-global" is not an AWS region name; understudy serves the requests IAM and STS clients sign for it in us-east-1, ` +
		`and those of any other service only when serve's configuration file lists it, as in {"regions": ["aws-global"]}`
	if global.code != admin.ExitOK || !strings.Contains(global.stdout, served+"\n") || strings.Contains(global.stdout, "accepts it only when") {
		t.Errorf("env --region aws-global = %d:\n%s%s\nwant the note %s", global.code, global.stdout, global.stderr, served)
	}
	known := runCLI(t.Context(), closedEndpoint(t), nil, "env", "--region", "eu-west-1")
	if strings.Contains(known.stdout, `"regions"`) {
		t.Errorf("env --region eu-west-1 notes the regions list:\n%s", known.stdout)
	}
}

// The access key id env prints selects the account: --account prints that
// account's 12-digit id, which a call then acts in, and without it env
// notes how to pick one. A value that is no account id is refused.
func TestEnvAccount(t *testing.T) {
	inst := start(t)
	r := runCLI(t.Context(), inst.Endpoint(), nil, "env", "--account", "111111111111", "--format", "dotenv")
	if r.code != admin.ExitOK || !strings.Contains(r.stdout, "AWS_ACCESS_KEY_ID=111111111111\n") || strings.Contains(r.stdout, "--account") {
		t.Errorf("env --account 111111111111 = %d:\n%s%s", r.code, r.stdout, r.stderr)
	}
	plain := runCLI(t.Context(), inst.Endpoint(), nil, "env")
	if !strings.Contains(plain.stdout, "AWS_ACCESS_KEY_ID='test'") || !strings.Contains(plain.stdout, "# the access key id selects the account") {
		t.Errorf("env without --account:\n%s", plain.stdout)
	}
	bad := runCLI(t.Context(), inst.Endpoint(), nil, "env", "--account", "acme")
	if bad.code != admin.ExitUsage || !strings.Contains(bad.stderr, `--account "acme" is not a 12-digit account id`) {
		t.Errorf("env --account acme = %d, stderr %q; want 2", bad.code, bad.stderr)
	}
}

// With DynamoDB Local down for want of Docker, env's note names DynamoDB
// once and Docker as the cause.
func TestEnvDynamoDBNote(t *testing.T) {
	inst := start(t)
	r := runCLI(t.Context(), inst.Endpoint(), nil, "env")
	if r.code != admin.ExitOK || !strings.Contains(r.stdout, "# DynamoDB: needs Docker, which is disabled") || strings.Contains(r.stdout, "DynamoDB: DynamoDB") {
		t.Errorf("env against a server without Docker = %d:\n%s", r.code, r.stdout)
	}
}

func stripComments(s string) string {
	var b strings.Builder
	for line := range strings.Lines(s) {
		if !strings.HasPrefix(line, "#") {
			b.WriteString(line)
		}
	}
	return b.String()
}

// noteLine is the first line of s that starts with prefix, or "" when none
// does.
func noteLine(s, prefix string) string {
	for line := range strings.Lines(s) {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}

// Without --tls-endpoint, env --tls takes the TLS listener's URL from
// health, so a listener on any port is found.
func TestEnvTLSFindsTheListenerFromHealth(t *testing.T) {
	s := serve(t, "--tls")
	defer s.stop()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	r := runCLI(t.Context(), s.endpoint, nil, "env", "--tls", "--sdk", "go", "--format", "dotenv", "--ca-file", ca)
	if got := stripComments(r.stdout); r.code != admin.ExitOK || !strings.Contains(got, "AWS_ENDPOINT_URL="+s.tlsEndpoint+"\n") || !strings.Contains(got, "AWS_CA_BUNDLE="+ca+"\n") {
		t.Fatalf("env --tls without --tls-endpoint = %d, want the endpoint %s and a CA bundle:\n%s%s", r.code, s.tlsEndpoint, r.stdout, r.stderr)
	}
	if _, err := os.Stat(ca); err != nil {
		t.Errorf("env --tls wrote no CA file: %v", err)
	}
}

// healthStub answers GET /health as a ready server whose body is body.
func healthStub(t *testing.T, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("writing the health stub's answer: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Health that names no TLS listener leaves env --tls at the endpoint's
// host and port 4567.
func TestEnvTLSFallsBackToThePortServeDefaultsTo(t *testing.T) {
	endpoint := healthStub(t, `{"ready":true}`)
	r := runCLI(t.Context(), endpoint, nil, "env", "--tls", "--ca-file", filepath.Join(t.TempDir(), "ca.pem"))
	if r.code == admin.ExitOK || !strings.Contains(r.stderr, "127.0.0.1:4567") {
		t.Errorf("env --tls against health naming no TLS listener = %d, want a failure about 127.0.0.1:4567:\n%s%s", r.code, r.stdout, r.stderr)
	}
}

// --tls-endpoint wins over what health names.
func TestEnvTLSEndpointFlagOverridesHealth(t *testing.T) {
	s := serve(t, "--tls")
	defer s.stop()
	endpoint := healthStub(t, `{"ready":true,"tlsEndpoint":"https://127.0.0.1:1"}`)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	r := runCLI(t.Context(), endpoint, nil, "env", "--tls-endpoint", s.tlsEndpoint, "--sdk", "go", "--format", "dotenv", "--ca-file", ca)
	if got := stripComments(r.stdout); r.code != admin.ExitOK || !strings.Contains(got, "AWS_ENDPOINT_URL="+s.tlsEndpoint+"\n") {
		t.Errorf("env --tls-endpoint %s against health naming another = %d:\n%s%s", s.tlsEndpoint, r.code, r.stdout, r.stderr)
	}
}
