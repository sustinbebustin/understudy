//go:build docker

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/docker"
	"github.com/sustinbebustin/understudy/internal/server"
	"github.com/sustinbebustin/understudy/internal/service/lambda/launcher"
)

// A function whose ImageUri is built from a repository's repositoryUri runs
// the image tagged under that URI in the local image store, although the
// repository lists no image (ecr.md 11.1).
func TestFunctionRunsImageNamedByItsRepository(t *testing.T) {
	r := launch(t, server.Config{Docker: dockerConfig(t)})
	r.stopOnCleanup(t)

	name := "understudy-test/" + strings.ToLower(strings.ReplaceAll(t.Name(), "_", "-"))
	created := jsonCall(t, dummy, r.endpoint, "ecr", "1.1", ecrTarget+"CreateRepository", `{"repositoryName":"`+name+`"}`)
	var repo struct {
		Repository struct {
			RepositoryURI string `json:"repositoryUri"`
		} `json:"repository"`
	}
	if err := json.Unmarshal([]byte(created.body), &repo); err != nil || created.status != http.StatusOK || repo.Repository.RepositoryURI == "" {
		t.Fatalf("CreateRepository = %d %s", created.status, created.body)
	}
	image := repo.Repository.RepositoryURI + ":latest"
	buildEchoImage(t, image)

	architecture := map[string]string{"amd64": "x86_64", "arm64": "arm64"}[runDocker(t.Context(), t, "version", "--format", "{{.Server.Arch}}")]
	if architecture == "" {
		t.Skip("the Docker daemon runs on an architecture Lambda does not have")
	}
	body := `{"FunctionName":"from-repository","PackageType":"Image","Architectures":["` + architecture + `"],"Timeout":30,` +
		`"Role":"arn:aws:iam::000000000000:role/fn","Code":{"ImageUri":"` + image + `"}}`
	req := newRequest(t, http.MethodPost, r.endpoint+"/2015-03-31/functions", body)
	req.Header.Set("Content-Type", "application/json")
	if w := signedCall(t, dummy, "lambda", req, body); w.status != http.StatusCreated {
		t.Fatalf("CreateFunction = %d %s", w.status, w.body)
	}
	waitForRun(t, "active function", func() bool {
		w := signedCall(t, dummy, "lambda", newRequest(t, http.MethodGet, r.endpoint+"/2015-03-31/functions/from-repository/configuration", ""), "")
		var got struct{ State, StateReason string }
		if err := json.Unmarshal([]byte(w.body), &got); err != nil || got.State == "Failed" {
			t.Fatalf("GetFunctionConfiguration = %d %s", w.status, w.body)
		}
		return got.State == "Active"
	})

	const event = `{"image":"from its repository"}`
	w := signedCall(t, dummy, "lambda", newRequest(t, http.MethodPost, r.endpoint+"/2015-03-31/functions/from-repository/invocations", event), event)
	if w.status != http.StatusOK || strings.TrimSpace(w.body) != `{"echo":`+event+`}` {
		t.Errorf("Invoke = %d %s, want the event echoed", w.status, w.body)
	}
	if got := jsonCall(t, dummy, r.endpoint, "ecr", "1.1", ecrTarget+"DescribeImages", `{"repositoryName":"`+name+`"}`); strings.TrimSpace(got.body) != `{"imageDetails":[]}` {
		t.Errorf("DescribeImages = %d %s, want an empty list", got.status, got.body)
	}
}

// buildEchoImage builds echoRuntime on the pinned provided.al2023 base image
// and tags it ref until the test ends.
func buildEchoImage(t *testing.T, ref string) {
	t.Helper()
	base, ok := launcher.ImageForRuntime("provided.al2023")
	if !ok {
		t.Fatal("provided.al2023 has no pinned base image")
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"Dockerfile": "FROM " + base.Ref() + "\nCOPY --chmod=755 bootstrap /var/runtime/bootstrap\nCMD [\"handler\"]\n",
		"bootstrap":  echoRuntime,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runDocker(t.Context(), t, "build", "--provenance=false", "--label", docker.LabelTest+"=1", "--tag", ref, dir)
	t.Cleanup(func() { runDocker(context.WithoutCancel(t.Context()), t, "rmi", "--force", ref) })
}

// runDocker runs the docker command line, which builds and untags images,
// and returns its trimmed output: the Engine client understudy ships does
// neither.
func runDocker(ctx context.Context, t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
