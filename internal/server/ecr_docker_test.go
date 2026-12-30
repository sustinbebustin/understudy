//go:build docker

package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/config/configtest"
	"github.com/sustinbebustin/understudy/internal/server"
)

// A function whose ImageUri is built from a repository's repositoryUri runs
// the image tagged under that URI in the local image store, although the
// repository lists no image (ecr.md 11.1).
func TestFunctionRunsImageNamedByItsRepository(t *testing.T) {
	r := launch(t, server.Config{Docker: dockerConfig(t)})
	r.stopOnCleanup(t)

	name := "understudy-test/" + strings.ToLower(strings.ReplaceAll(t.Name(), "_", "-"))
	created := mustECR(t, r.endpoint, "CreateRepository", `{"repositoryName":"`+name+`"}`)
	var repo struct {
		Repository struct {
			RepositoryURI string `json:"repositoryUri"`
		} `json:"repository"`
	}
	if err := json.Unmarshal([]byte(created), &repo); err != nil || repo.Repository.RepositoryURI == "" {
		t.Fatalf("CreateRepository = %s, want a repositoryUri", created)
	}
	image := repo.Repository.RepositoryURI + ":latest"
	architecture, _ := configtest.DaemonArchitecture(t)
	configtest.BuildFunctionImage(t, architecture, echoRuntime, image)

	body := `{"FunctionName":"from-repository","PackageType":"Image","Architectures":["` + string(architecture) + `"],"Timeout":30,` +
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
	if got := mustECR(t, r.endpoint, "DescribeImages", `{"repositoryName":"`+name+`"}`); strings.TrimSpace(got) != `{"imageDetails":[]}` {
		t.Errorf("DescribeImages = %s, want an empty list", got)
	}
}
