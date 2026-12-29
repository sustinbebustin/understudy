//go:build docker

package lambda_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/config/configtest"
	"github.com/sustinbebustin/understudy/internal/docker"
	"github.com/sustinbebustin/understudy/internal/service/lambda"
	"github.com/sustinbebustin/understudy/internal/service/lambda/launcher"
)

// dockerCLI runs the docker command line, which builds and untags images:
// the Engine client understudy ships does neither.
func dockerCLI(ctx context.Context, t *testing.T, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil { //nolint:gosec // fixed arguments of this test
		t.Fatalf("docker %v: %v\n%s", args, err, out)
	}
}

// daemonArchitecture is the architecture the Docker daemon runs on, and
// the other one Lambda has.
func daemonArchitecture(t *testing.T) (host, other launcher.Architecture) {
	t.Helper()
	info, err := configtest.EngineClient(t).Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	switch info.Architecture {
	case "x86_64", "amd64":
		return launcher.X86, launcher.ARM64
	case "aarch64", "arm64":
		return launcher.ARM64, launcher.X86
	}
	t.Skipf("the Docker daemon runs on %s, which Lambda does not", info.Architecture)
	return "", ""
}

// Under lambda.architecture: host an image built only for the daemon's
// architecture runs a function that declares the other one, warm from the
// second invocation on, whether an ECR URI or a plain local tag names it.
func TestDockerHostArchitectureRunsAnImageBuiltForTheDaemon(t *testing.T) {
	host, other := daemonArchitecture(t)
	base, ok := launcher.ImageForRuntime("provided.al2023")
	if !ok {
		t.Fatal("provided.al2023 has no pinned base image")
	}
	dir := t.TempDir()
	files := map[string]string{
		"Dockerfile": "FROM " + base.Ref() + "\nCOPY --chmod=755 bootstrap /var/runtime/bootstrap\nCMD [\"handler\"]\n",
		"bootstrap":  shellFiles(1)["bootstrap"],
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	name := "understudy-test-" + randomID(t)
	uris := []string{"000000000000.dkr.ecr.us-east-1.amazonaws.com/" + name + ":latest", name + ":dev"}
	dockerCLI(t.Context(), t, "build", "--platform", host.Platform().String(), "--provenance=false", "--label", docker.LabelTest+"=1", "--tag", uris[0], "--tag", uris[1], dir)
	t.Cleanup(func() { dockerCLI(context.Background(), t, "rmi", "--force", uris[0], uris[1]) })

	s := newDockerStackWith(t, lambda.Options{Architecture: lambda.ArchitectureHost})
	for i, uri := range uris {
		fn := []string{"ecr", "local"}[i]
		in := imageFunction(fn, uri)
		declared := []lambdaapi.Architecture{lambdaapi.Architecture(other)}
		in.Architectures, in.MemorySize, in.Timeout = declared, new(int32(128)), new(int32(10))
		mustDispatch(t, s, lambdaapi.OpCreateFunction, in)
		if _, err := s.k.Settle(t.Context(), time.Minute); err != nil {
			t.Fatal(err)
		}
		config := mustDispatch(t, s, lambdaapi.OpGetFunctionConfiguration, &lambdaapi.GetFunctionConfigurationInput{FunctionName: fn})
		if *config.State != lambdaapi.StateActive || !slices.Equal(config.Architectures, declared) {
			reason := ""
			if config.StateReason != nil {
				reason = *config.StateReason
			}
			t.Fatalf("%s = %s %v (%s), want Active and the declared %s", uri, *config.State, config.Architectures, reason, other)
		}
		for want := 1.0; want <= 2; want++ {
			if got := result(t, s.invoke(t, fn, `{}`)); got["count"] != want {
				t.Errorf("%s payload = %v, want count %v from one warm environment", uri, got, want)
			}
		}
	}
}
