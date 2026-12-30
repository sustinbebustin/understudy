// archive/zip refuses insecure entry names itself: a second layer under the
// Lambda code store's own zip-slip checks (internal/service/lambda/codestore).
//
//go:debug zipinsecurepath=0

// Command understudy is a local AWS emulator for development machines and CI.
//
// The command tree lives in internal/cli; main hands it the process's
// streams, environment and files, and cancels it on SIGINT and SIGTERM; a
// second signal during the graceful shutdown ends the process at once,
// before serve has removed its containers and saved its state.
//
// A release stamps the version at link time, without the v
// (.goreleaser.yaml):
//
//	go build -ldflags "-X main.version=0.1.2" ./cmd/understudy
//
// Without the stamp, `go install ...@v0.1.2` and a build in a checkout still
// name a version: the module version the go command records in the binary.
package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/sustinbebustin/understudy/internal/cli"
)

var version = "dev"

// resolveVersion is the stamped version, else the main module's version from
// the build info, else "dev". A build in a checkout records one from git (a
// tag, or a pseudo-version, "+dirty" with local changes); a test binary, or a
// build without VCS information, records "(devel)".
func resolveVersion(stamped string, info *debug.BuildInfo, ok bool) string {
	if stamped != "dev" || !ok || info == nil {
		return stamped
	}
	if v := info.Main.Version; strings.HasPrefix(v, "v") {
		return strings.TrimPrefix(v, "v")
	}
	return stamped
}

func main() {
	ctx, cancel := context.WithCancelCause(context.Background())
	// Asked before Notify, which ends the ignoring.
	interruptIgnored := signal.Ignored(os.Interrupt)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	// The first signal starts a graceful shutdown; a second one must end a
	// slow or hung shutdown at once. Default handling is restored before
	// the cancel, so no part of the shutdown can begin while a second
	// signal would still be relayed to sigs and dropped. The cause is the
	// signal, by which serve knows to log what a second one skips.
	go func() {
		sig := <-sigs
		if interruptIgnored {
			exitOnInterrupt()
		}
		signal.Stop(sigs)
		cancel(signalError{sig})
	}()
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	cancel(nil)
	os.Exit(code)
}

// exitOnInterrupt has the next SIGINT end the process, with the status a
// shell reports for a death by SIGINT. It is for a process started with
// SIGINT ignored, as a non-interactive shell starts a command with &:
// there the default handling signal.Stop restores is to ignore it again,
// which would swallow a second SIGINT, and os/signal cannot have it kill
// the process. It is called before that Stop, so no SIGINT falls between
// the two.
func exitOnInterrupt() {
	again := make(chan os.Signal, 1)
	signal.Notify(again, os.Interrupt)
	go func() {
		<-again
		os.Exit(128 + int(syscall.SIGINT))
	}()
}

// signalError is the cause main ends the command's context with when a
// signal arrives. To errors.Is it is neither context.Canceled nor
// context.DeadlineExceeded, which is how the server tells a signal from
// any other end of its context (internal/server, logStopping). The cause
// signal.NotifyContext gives is context.Canceled to errors.Is, so the
// server would take it for a plain cancellation and log no warning.
type signalError struct{ sig os.Signal }

func (e signalError) Error() string { return e.sig.String() + " signal received" }

// run executes one command and returns its exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	info, ok := debug.ReadBuildInfo()
	return cli.Run(ctx, args, cli.Options{
		Stdout:   stdout,
		Stderr:   stderr,
		Env:      os.Environ(),
		ReadFile: os.ReadFile,
		Version:  resolveVersion(version, info, ok),
	})
}
