package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
)

func TestVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(t.Context(), []string{"version"}, &out, &errOut); code != admin.ExitOK || out.String() != "understudy dev\n" {
		t.Errorf("version = %d %q %q", code, out.String(), errOut.String())
	}
}

func TestResolveVersion(t *testing.T) {
	module := func(v string) *debug.BuildInfo { return &debug.BuildInfo{Main: debug.Module{Version: v}} }
	for _, c := range []struct {
		name    string
		stamped string
		info    *debug.BuildInfo
		ok      bool
		want    string
	}{
		{"a release build's stamp wins", "0.1.2", module("v0.1.1"), true, "0.1.2"},
		{"go install at a tag", "dev", module("v0.1.2"), true, "0.1.2"},
		{"go install at a commit", "dev", module("v0.1.3-0.20261110120000-abcdef123456"), true, "0.1.3-0.20261110120000-abcdef123456"},
		{"a build from a checkout", "dev", module("(devel)"), true, "dev"},
		{"no build info", "dev", nil, false, "dev"},
	} {
		if got := resolveVersion(c.stamped, c.info, c.ok); got != c.want {
			t.Errorf("%s: resolveVersion = %q, want %q", c.name, got, c.want)
		}
	}
}

var errClosed = errors.New("stdout closed")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errClosed }

func TestVersionReportsAFailedWrite(t *testing.T) {
	var errOut bytes.Buffer
	if code := run(t.Context(), []string{"version"}, failingWriter{}, &errOut); code != admin.ExitFailed || !strings.Contains(errOut.String(), "stdout closed") {
		t.Errorf("version to a closed stdout = %d %q", code, errOut.String())
	}
}

func TestUsageErrorsExit2AndSayWhatToFix(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"bogus"},
		{"serve", "--listen", "localhost"},
		{"serve", "--clock", "slow"},
		{"serve", "--seed", "-1"},
		{"serve", "extra"},
	} {
		var out, errOut bytes.Buffer
		if code := run(t.Context(), args, &out, &errOut); code != admin.ExitUsage || errOut.Len() == 0 {
			t.Errorf("run(%q) = %d, stderr %q; want 2 and a message", args, code, errOut.String())
		}
	}
	var out bytes.Buffer
	if code := run(t.Context(), []string{"serve", "--help"}, &out, &out); code != admin.ExitOK || !strings.Contains(out.String(), "Examples:") {
		t.Errorf("serve --help = %d %q", code, out.String())
	}
}

// The binary sets zipinsecurepath=0, so archive/zip itself refuses a
// zip-slip name in a Lambda code upload.
func TestZipRefusesInsecurePaths(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if _, err := zw.Create("../escape.txt"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len())); !errors.Is(err, zip.ErrInsecurePath) {
		t.Errorf("zip.NewReader on ../escape.txt = %v, want zip.ErrInsecurePath", err)
	}
}

// TestServeBinary finds health ready within 250 ms of process start and
// stops the server with SIGINT.
func TestServeBinary(t *testing.T) {
	s := startServe(t)
	if elapsed := time.Since(s.started); elapsed > 250*time.Millisecond {
		t.Errorf("health was ready %s after the process started, over the 250 ms budget", elapsed)
	}
	if err := s.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := s.cmd.Wait(); err != nil {
		t.Fatalf("serve after SIGINT: %v\n%s", err, s.logs.String())
	}
	if _, err := os.Stat(s.ready); !os.IsNotExist(err) {
		t.Errorf("the ready file outlived the process: %v", err)
	}
	if !strings.Contains(s.logs.String(), s.endpoint) {
		t.Errorf("the banner does not name the endpoint %s:\n%s", s.endpoint, s.logs.String())
	}
}

// TestSecondSignalForcesExit holds the graceful shutdown open with a
// request whose body never finishes arriving, which drain waits
// shutdownGrace (5 s) for, and checks that the first SIGINT or SIGTERM
// logs what a second one skips and that the second ends the process at
// once instead of being swallowed: also a second SIGINT to a serve started
// with SIGINT ignored, as a non-interactive shell starts a command with &,
// which the default handling would ignore again.
func TestSecondSignalForcesExit(t *testing.T) {
	bin := buildBinary(t)
	// A file where the Docker socket should be has serve count on
	// containers, so the line names them; nothing answers there, so none
	// starts.
	socket := filepath.Join(t.TempDir(), "docker.sock")
	if err := os.WriteFile(socket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		serve func(*testing.T, string, ...string) served
		sig   syscall.Signal
		cause string
		// exit is the status the second signal ends serve with; 0 is death
		// by the signal itself.
		exit int
	}{
		{"SIGINT", serve, syscall.SIGINT, "interrupt signal received", 0},
		{"SIGTERM", serve, syscall.SIGTERM, "terminated signal received", 0},
		{"SIGINT, ignored at the start", serveIgnoringInterrupt, syscall.SIGINT, "interrupt signal received", 128 + int(syscall.SIGINT)},
		{"SIGTERM, SIGINT ignored at the start", serveIgnoringInterrupt, syscall.SIGTERM, "terminated signal received", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			s := c.serve(t, bin, "--docker", "unix://"+socket, "--persist", dir)
			var dialer net.Dialer
			conn, err := dialer.DialContext(t.Context(), "tcp", strings.TrimPrefix(s.endpoint, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			stalled := "POST / HTTP/1.1\r\nHost: localhost\r\n" +
				"Content-Type: application/x-amz-json-1.0\r\nX-Amz-Target: AmazonSQS.SendMessage\r\n" +
				"Authorization: AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20260101/us-east-1/sqs/aws4_request, SignedHeaders=host, Signature=0\r\n" +
				"Content-Length: 1000\r\n\r\n{\"QueueUrl\":"
			if _, err := io.WriteString(conn, stalled); err != nil {
				t.Fatal(err)
			}
			if _, ok := healthy(t, &http.Client{Timeout: time.Second}, s.ready); !ok {
				t.Fatal("health is not ready while the stalled request is in flight")
			}
			exited := make(chan error, 1)
			go func() { exited <- s.cmd.Wait() }()
			if err := s.cmd.Process.Signal(c.sig); err != nil {
				t.Fatal(err)
			}
			waitListenerClosed(t, s.endpoint, exited)
			if err := s.cmd.Process.Signal(c.sig); err != nil {
				t.Fatalf("second %s: %v (the process exited before it; did the stalled request hold shutdown open?)\n%s", c.sig, err, s.logs.String())
			}
			// The wait is generous so that a loaded machine does not fail
			// it. It outlasts the server's 5 s shutdown grace, which is
			// safe: if the second signal were swallowed, the process would
			// exit on its own once the grace ran out, with another status,
			// and the check below would fail.
			select {
			case err := <-exited:
				exit, ok := errors.AsType[*exec.ExitError](err)
				if !ok {
					t.Fatalf("serve after a second %s = %v, want %s\n%s", c.sig, err, forcedExit(c.sig, c.exit), s.logs.String())
				}
				ws, ok := exit.Sys().(syscall.WaitStatus)
				killed := ok && ws.Signaled() && ws.Signal() == c.sig
				status := ok && ws.Exited() && ws.ExitStatus() == c.exit
				if (c.exit == 0 && !killed) || (c.exit != 0 && !status) {
					t.Errorf("serve after a second %s = %v, want %s\n%s", c.sig, err, forcedExit(c.sig, c.exit), s.logs.String())
				}
			case <-time.After(readyTimeout):
				t.Fatalf("serve was still running %s after a second %s, so the signal was swallowed\n%s", readyTimeout, c.sig, s.logs.String())
			}
			// The second signal leaves the containers and writes no last
			// checkpoint, and nothing runs after it to say so: the line the
			// first one logs is the only warning, so it names the signal,
			// both losses and a command that removes this run's containers
			// (docs/guide/getting-started.md, Start it). `understudy
			// cleanup` with no flag would refuse this run, whose directory
			// no configuration names.
			stopping := logLine(s.logs.String(), "understudy shutting down")
			for _, want := range []string{
				`cause="` + c.cause + `"`,
				` force="a second signal exits at once, before the containers are removed and the last checkpoint is written; `,
				"the next understudy serve --persist " + dir + " removes containers left that way",
				"understudy cleanup --persist " + dir + `"`,
			} {
				if !strings.Contains(stopping, want) {
					t.Errorf("the line the first %s logged lacks %q: %q", c.sig, want, stopping)
				}
			}
		})
	}
}

// forcedExit names how a second sig ends serve: with the exit status, or
// killed by sig when status is 0.
func forcedExit(sig syscall.Signal, status int) string {
	if status == 0 {
		return "death by " + sig.String()
	}
	return fmt.Sprint("exit status ", status)
}

// logLine returns the first line of logs that contains msg, or "".
func logLine(logs, msg string) string {
	for line := range strings.Lines(logs) {
		if strings.Contains(line, msg) {
			return line
		}
	}
	return ""
}

// A serve killed between a put and the next checkpoint loses that put and
// nothing else: the restart serves the state of the last checkpoint, here the
// one at a graceful shutdown (ADR 0009), and keeps no blob of what was lost.
func TestKilledBetweenAPutAndTheCheckpoint(t *testing.T) {
	bin, dir := buildBinary(t), t.TempDir()
	flags := []string{"--docker", "disabled", "--persist", dir, "--persist-every", "1h"}
	blobs := func() int {
		t.Helper()
		files, err := os.ReadDir(filepath.Join(dir, "blobs", "sha256"))
		if err != nil {
			t.Fatal(err)
		}
		return len(files)
	}

	saved := serve(t, bin, flags...)
	s3Request(t, saved.endpoint, http.MethodPut, "/crash", "", http.StatusOK)
	s3Request(t, saved.endpoint, http.MethodPut, "/crash/k", "saved", http.StatusOK)
	if err := saved.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := saved.cmd.Wait(); err != nil {
		t.Fatalf("serve after SIGINT: %v\n%s", err, saved.logs)
	}

	killed := serve(t, bin, flags...)
	s3Request(t, killed.endpoint, http.MethodPut, "/crash/k", "newer", http.StatusOK)
	for i := range 20 {
		s3Request(t, killed.endpoint, http.MethodPut, fmt.Sprint("/crash/lost-", i), fmt.Sprint("lost ", i), http.StatusOK)
	}
	if err := killed.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := killed.cmd.Wait(); err == nil {
		t.Fatal("serve exited cleanly although it was killed")
	}
	if n := blobs(); n != 22 {
		t.Fatalf("%d blobs are stored after the kill, want the saved one and the 21 put after it", n)
	}

	restarted := serve(t, bin, flags...)
	if body := s3Request(t, restarted.endpoint, http.MethodGet, "/crash/k", "", http.StatusOK); body != "saved" {
		t.Errorf("GetObject after the restart = %q, want the body of the last checkpoint", body)
	}
	s3Request(t, restarted.endpoint, http.MethodGet, "/crash/lost-0", "", http.StatusNotFound)
	if n := blobs(); n != 1 {
		t.Errorf("%d blobs are stored after the restart, want only the one the saved state names", n)
	}
	if err := restarted.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := restarted.cmd.Wait(); err != nil {
		t.Errorf("serve after SIGINT: %v\n%s", err, restarted.logs)
	}
}

// s3Request sends a path-style S3 request and returns the response body,
// failing unless the status is want. The signature is a placeholder, which
// serve does not verify by default.
func s3Request(t *testing.T, endpoint, method, path, body string, want int) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, endpoint+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	req.Header.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/"+now.Format("20060102")+"/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature="+strings.Repeat("0", 64))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != want {
		t.Fatalf("%s %s = %d %s, want %d", method, path, resp.StatusCode, got, want)
	}
	return string(got)
}

// waitListenerClosed waits until the main listener refuses connections,
// which means the graceful shutdown has begun. It fails the test when the
// process exits first, since the stalled request should hold it open.
func waitListenerClosed(t *testing.T, endpoint string, exited <-chan error) {
	t.Helper()
	deadline := time.After(readyTimeout)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	var dialer net.Dialer
	for {
		conn, err := dialer.DialContext(t.Context(), "tcp", strings.TrimPrefix(endpoint, "http://"))
		if err != nil {
			return
		}
		_ = conn.Close()
		select {
		case err := <-exited:
			t.Fatalf("serve exited %v after the first SIGINT although a request was in flight", err)
		case <-deadline:
			t.Fatalf("the listener at %s still accepted connections %s after SIGINT", endpoint, readyTimeout)
		case <-tick.C:
		}
	}
}

// served is a serve process that reported ready.
type served struct {
	cmd      *exec.Cmd
	ready    string
	endpoint string
	logs     *syncBuffer
	started  time.Time
}

// syncBuffer is serve's stderr, which a test may read while exec's copier
// still writes it, as when a second signal does not end the process.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startServe builds the binary and serves it.
func startServe(t *testing.T) served {
	t.Helper()
	return serve(t, buildBinary(t))
}

// buildBinary builds the understudy binary and returns its path.
func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "understudy")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	// macOS checks a new executable on its first launch, which took 0.6 to
	// 2.3 s on an Apple Silicon Mac; one run first keeps that out of the
	// startup budget.
	if out, err := exec.CommandContext(t.Context(), bin, "version").CombinedOutput(); err != nil {
		t.Fatalf("%s version: %v\n%s", bin, err, out)
	}
	return bin
}

// serve starts bin serve with flags on an ephemeral port with a ready file,
// and waits until health is ready.
func serve(t *testing.T, bin string, flags ...string) served {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready.json")
	args := serveArgs(ready, flags)
	return waitServed(t, exec.CommandContext(t.Context(), bin, args...), ready)
}

// serveIgnoringInterrupt is serve for a process that starts with SIGINT
// ignored, as a non-interactive shell starts a command with &: a shell
// ignores it and replaces itself with bin, which inherits that.
func serveIgnoringInterrupt(t *testing.T, bin string, flags ...string) served {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready.json")
	args := slices.Concat([]string{"-c", `trap "" INT; exec "$@"`, "sh", bin}, serveArgs(ready, flags))
	return waitServed(t, exec.CommandContext(t.Context(), "sh", args...), ready)
}

// serveArgs are the arguments of a serve on an ephemeral port that writes
// the ready file, followed by flags.
func serveArgs(ready string, flags []string) []string {
	return slices.Concat([]string{"serve", "--listen", "127.0.0.1:0", "--ready-file", ready}, flags)
}

// waitServed starts cmd, a serve that writes the ready file, and waits
// until health is ready.
func waitServed(t *testing.T, cmd *exec.Cmd, ready string) served {
	t.Helper()
	logs := new(syncBuffer)
	cmd.Stderr = logs
	started := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	endpoint := waitReady(t, cmd, ready, logs)
	return served{cmd: cmd, ready: ready, endpoint: endpoint, logs: logs, started: started}
}

// readyTimeout bounds the wait for serve to become ready.
const readyTimeout = 10 * time.Second

// waitReady polls the ready file, then health, and returns the endpoint.
// When readyTimeout passes it kills cmd and fails the test with its stderr,
// read once Wait has finished copying it.
func waitReady(t *testing.T, cmd *exec.Cmd, ready string, stderr *syncBuffer) string {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	deadline := time.After(readyTimeout)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		if endpoint, ok := healthy(t, client, ready); ok {
			return endpoint
		}
		select {
		case <-deadline:
			kill := cmd.Process.Kill()
			t.Fatalf("serve was not ready after %s (kill: %v, exit: %v); stderr:\n%s", readyTimeout, kill, cmd.Wait(), stderr)
		case <-tick.C:
		}
	}
}

// healthy reports the endpoint the ready file names once the file exists
// and health there answers 200.
func healthy(t *testing.T, client *http.Client, ready string) (endpoint string, ok bool) {
	t.Helper()
	data, err := os.ReadFile(ready)
	if err != nil {
		return "", false
	}
	var doc struct {
		Endpoint string `json:"endpoint"`
		PID      int    `json:"pid"`
	}
	if err := json.Unmarshal(data, &doc); err != nil || doc.PID == 0 {
		t.Fatalf("ready file %q: %v", data, err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, doc.Endpoint+"/_understudy/v1/health", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	return doc.Endpoint, resp.StatusCode == http.StatusOK
}
