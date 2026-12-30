package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The line a signal logs says what a second one skips in this serve and
// names a way to remove the containers it leaves that works for it: the
// directory's own sweep under --persist, since `understudy cleanup` with no
// flag refuses a run whose directory no configuration names
// (internal/cli, cleanup), and without --persist a later serve only where
// one can judge this process gone (runs.go). A serve that starts no
// container, or saves no state, is not told it would lose either.
func TestStoppingLineSaysWhatASecondSignalSkips(t *testing.T) {
	// A file where the socket should be is enough for containers to count
	// as possible; nothing dials it before Serve.
	socket := filepath.Join(t.TempDir(), "docker.sock")
	if err := os.WriteFile(socket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	here := &runs{self: process{boot: "0123456789abcdef0123456789abcdef", pidNS: 4026531836, pid: 4242, start: 1}}
	init := &runs{self: process{boot: here.self.boot, pidNS: 4026532964, pid: 1, start: 1}}
	const exits = "a second signal exits at once"
	for _, tc := range []struct {
		name string
		cfg  Config
		runs *runs
		want string
	}{
		{
			"containers and --persist",
			Config{Docker: DockerSocket{Path: socket}, Persist: PersistDir{Path: dir}},
			here,
			exits + ", before the containers are removed and the last checkpoint is written; the next understudy serve --persist " + dir +
				" removes containers left that way, and so does understudy cleanup --persist " + dir,
		},
		{
			"containers, no --persist",
			Config{Docker: DockerSocket{Path: socket}},
			here,
			exits + ", before the containers are removed; a later understudy serve in this PID namespace, before a reboot, removes containers left that way, " +
				"and so does understudy cleanup --all, with those of every other understudy on the Docker daemon",
		},
		{
			"containers, no --persist, as PID 1 of a container",
			Config{Docker: DockerSocket{Path: socket}},
			init,
			exits + ", before the containers are removed; no later understudy serve removes containers left that way, " +
				"only understudy cleanup --all, with those of every other understudy on the Docker daemon",
		},
		{
			"containers, no --persist, no procfs",
			Config{Docker: DockerSocket{Path: socket}},
			nil,
			exits + ", before the containers are removed; no later understudy serve removes containers left that way, " +
				"only understudy cleanup --all, with those of every other understudy on the Docker daemon",
		},
		{
			"--persist without Docker",
			Config{Docker: DockerDisabled{}, Persist: PersistDir{Path: dir}},
			here,
			exits + ", before the last checkpoint is written, so the changes since the one before it are lost",
		},
		{"neither", Config{Docker: DockerDisabled{}}, here, exits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			tc.cfg.LogFormat, tc.cfg.LogOutput = LogJSON, &out
			srv, err := New(tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := srv.Close(); err != nil {
					t.Errorf("Close = %v", err)
				}
			})
			srv.wired.runs = tc.runs
			signalled, cancel := context.WithCancelCause(t.Context())
			cancel(errors.New("interrupt signal received"))
			out.Reset()
			srv.logStopping(signalled)
			if got := stoppingLine(t, out.Bytes()); got.Cause != "interrupt signal received" || got.Force == nil || *got.Force != tc.want {
				t.Errorf("after a signal: cause %q, force %s\nwant force %q", got.Cause, quoted(got.Force), tc.want)
			}

			// Any other end of the context, such as understudytest's plain
			// cancel, leaves the default signal handling to its caller, so
			// the line promises nothing of a second signal.
			plain, cancel := context.WithCancelCause(t.Context())
			cancel(nil)
			out.Reset()
			srv.logStopping(plain)
			if got := stoppingLine(t, out.Bytes()); got.Cause != "context canceled" || got.Force != nil {
				t.Errorf("after a plain cancel: cause %q, force %s; want no force attribute", got.Cause, quoted(got.Force))
			}
		})
	}
}

// stopping is the line logStopping writes.
type stopping struct {
	Level string  `json:"level"`
	Msg   string  `json:"msg"`
	Cause string  `json:"cause"`
	Force *string `json:"force"`
}

// stoppingLine parses the one JSON line logStopping wrote to raw.
func stoppingLine(t *testing.T, raw []byte) stopping {
	t.Helper()
	var line stopping
	if err := json.Unmarshal(raw, &line); err != nil {
		t.Fatalf("the stopping line %q: %v", raw, err)
	}
	if line.Level != "INFO" || line.Msg != "understudy shutting down" {
		t.Fatalf("the stopping line = %q, want understudy shutting down at INFO", raw)
	}
	return line
}

// quoted shows a force attribute, or that there is none.
func quoted(force *string) string {
	if force == nil {
		return "absent"
	}
	return `"` + *force + `"`
}
