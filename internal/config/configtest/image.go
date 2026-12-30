package configtest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/docker"
	"github.com/sustinbebustin/understudy/internal/service/lambda/launcher"
)

// DaemonArchitecture is the architecture the Docker daemon runs on, and the
// other one Lambda has. The test is skipped on a daemon of neither.
func DaemonArchitecture(t *testing.T) (host, other launcher.Architecture) {
	t.Helper()
	info, err := EngineClient(t).Info(t.Context())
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

// BuildFunctionImage builds the image of a container image function for
// arch: the runtime script bootstrap on the pinned provided.al2023 base
// image. Every ref names it in the local image store until the test ends.
func BuildFunctionImage(t *testing.T, arch launcher.Architecture, bootstrap string, refs ...string) {
	t.Helper()
	base, ok := launcher.ImageForRuntime("provided.al2023")
	if !ok {
		t.Fatal("provided.al2023 has no pinned base image")
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"Dockerfile": "FROM " + base.Ref() + "\nCOPY --chmod=755 bootstrap /var/runtime/bootstrap\nCMD [\"handler\"]\n",
		"bootstrap":  bootstrap,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tags := make([]string, len(refs))
	for i, ref := range refs {
		tags[i] = "--tag=" + ref
	}
	dockerCLI(t.Context(), t, slices.Concat(
		[]string{"build", "--platform", arch.Platform().String(), "--provenance=false", "--label", docker.LabelTest + "=1"}, tags, []string{dir},
	)...)
	t.Cleanup(func() {
		dockerCLI(context.WithoutCancel(t.Context()), t, append([]string{"rmi", "--force"}, refs...)...)
	})
}

// dockerCLI runs the docker command line, which builds and untags images:
// the Engine client understudy ships does neither.
func dockerCLI(ctx context.Context, t *testing.T, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("docker %v: %v\n%s", args, err, out)
	}
}
