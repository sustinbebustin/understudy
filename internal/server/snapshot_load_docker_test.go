//go:build docker

package server_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/server"
)

// busyRuntime is a provided.al2023 runtime that logs "got <event>", waits
// for the S3 object gate/open to exist when the event holds "busy", and
// answers null.
const busyRuntime = `#!/bin/sh
set -eu
API="http://${AWS_LAMBDA_RUNTIME_API}/2018-06-01/runtime"
while true; do
  HEADERS=$(mktemp)
  EVENT=$(curl -sS -D "$HEADERS" "$API/invocation/next")
  ID=$(grep -i '^Lambda-Runtime-Aws-Request-Id:' "$HEADERS" | tr -d '\r' | cut -d' ' -f2)
  echo "got $EVENT"
  case "$EVENT" in *'"body":"busy"'*) until curl -sf -o /dev/null "$AWS_ENDPOINT_URL/gate/open"; do sleep 0.1; done ;; esac
  curl -sS -X POST "$API/invocation/$ID/response" -d 'null' >/dev/null
done
`

// A message an archive holds visible in a mapped queue reaches the function
// once the load has settled, on its first receive, both on a server that
// already polls the mapping and on one started from the archive
// (docs/guide/snapshots.md). Under --persist the load has files of the
// replaced state to remove, which gives a poller woken too early the time
// to be refused.
func TestSnapshotLoadInvokesForAVisibleMappedMessage(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "held.tar")
	cfg := func() server.Config {
		return server.Config{
			Docker: dockerConfig(t), DynamoDB: server.DynamoDBDisabled{}, Lambda: server.LambdaLimits{MaxEnvironments: 2},
			Persist: server.PersistDir{Path: t.TempDir()},
		}
	}
	client := func(t *testing.T, r *running) *admin.Client {
		t.Helper()
		c, err := admin.New(r.endpoint, admin.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// wantKept settles and checks that the function got "kept" once since
	// the archive was saved, whose log holds "busy" alone.
	wantKept := func(t *testing.T, r *running, c *admin.Client, after string) {
		t.Helper()
		if _, err := c.Settle(t.Context(), 2*time.Minute); err != nil {
			t.Fatal(err)
		}
		var kept []string
		for _, line := range functionLog(t, r.endpoint, "worker", "got ") {
			if strings.Contains(line, `"body":"kept"`) {
				kept = append(kept, line)
			}
		}
		if len(kept) != 1 || !strings.Contains(kept[0], `"ApproximateReceiveCount":"1"`) {
			t.Errorf("%s, once settled, the function had received \"kept\" as %q; want it once, with ApproximateReceiveCount 1", after, kept)
		}
		if got := queueDepth(t, r.endpoint, "jobs"); got != "0 1" {
			t.Errorf("%s, once settled, the queue holds %s messages visible and in flight; want 0 1, \"busy\" alone", after, got)
		}
	}

	// The archive both subtests load is saved while the function is held in
	// "busy", with "kept" behind it; the gate then lets the function go on.
	r := launch(t, cfg())
	r.stopOnCleanup(t)
	c := client(t, r)
	mapWorker(t, r.endpoint)
	jobs := r.endpoint + "/000000000000/jobs"
	mustSQS(t, r.endpoint, "SendMessage", `{"QueueUrl":"`+jobs+`","MessageBody":"busy"}`)
	waitFor(t, r, "poller that took \"busy\"", func() bool { return queueDepth(t, r.endpoint, "jobs") == "0 1" })
	mustSQS(t, r.endpoint, "SendMessage", `{"QueueUrl":"`+jobs+`","MessageBody":"kept"}`)
	var saved bytes.Buffer
	if _, err := c.SaveSnapshot(t.Context(), &saved, admin.SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := queueDepth(t, r.endpoint, "jobs"); got != "1 1" {
		t.Fatalf("the queue holds %s messages visible and in flight after the save; want 1 1, \"kept\" behind \"busy\"", got)
	}
	if err := os.WriteFile(archive, saved.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	mustS3(t, http.MethodPut, r.endpoint+"/gate", "", http.StatusOK)
	mustS3(t, http.MethodPut, r.endpoint+"/gate/open", "", http.StatusOK)
	if _, err := c.Settle(t.Context(), 2*time.Minute); err != nil {
		t.Fatal(err)
	}

	t.Run("into a running server", func(t *testing.T) {
		for round := range 3 {
			mustS3(t, http.MethodPut, r.endpoint+"/filler-bucket", "", http.StatusOK)
			for i := range 50 {
				mustS3(t, http.MethodPut, r.endpoint+"/filler-bucket/"+strconv.Itoa(i), "round "+strconv.Itoa(round)+" object "+strconv.Itoa(i), http.StatusOK)
			}
			if _, err := c.LoadSnapshot(t.Context(), bytes.NewReader(saved.Bytes())); err != nil {
				t.Fatal(err)
			}
			wantKept(t, r, c, "after load "+strconv.Itoa(round+1))
		}
	})
	t.Run("at start", func(t *testing.T) {
		started := cfg()
		started.LoadSnapshot = archive
		r := launch(t, started)
		r.stopOnCleanup(t)
		wantKept(t, r, client(t, r), "after a start with the archive")
	})
}

// queueDepth is how many messages the queue name holds visible and in
// flight, as "<visible> <in flight>".
func queueDepth(t *testing.T, endpoint, name string) string {
	t.Helper()
	var got struct {
		Attributes struct{ ApproximateNumberOfMessages, ApproximateNumberOfMessagesNotVisible string }
	}
	answer := mustSQS(t, endpoint, "GetQueueAttributes", `{"QueueUrl":"`+endpoint+`/000000000000/`+name+`","AttributeNames":["ApproximateNumberOfMessages","ApproximateNumberOfMessagesNotVisible"]}`)
	if err := json.Unmarshal([]byte(answer), &got); err != nil {
		t.Fatal(err)
	}
	return got.Attributes.ApproximateNumberOfMessages + " " + got.Attributes.ApproximateNumberOfMessagesNotVisible
}

// mapWorker creates the function worker, which runs busyRuntime, and the
// queue jobs, mapped to it one message at a time.
func mapWorker(t *testing.T, endpoint string) {
	t.Helper()
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"jobs","Attributes":{"VisibilityTimeout":"300"}}`)
	post := func(path, body string, want int) {
		t.Helper()
		req := newRequest(t, http.MethodPost, endpoint+path, body)
		req.Header.Set("Content-Type", "application/json")
		if w := signedCall(t, dummy, "lambda", req, body); w.status != want {
			t.Fatalf("POST %s = %d %s", path, w.status, w.body)
		}
	}
	post("/2015-03-31/functions", `{"FunctionName":"worker","Runtime":"provided.al2023","Handler":"bootstrap","Timeout":300,`+
		`"Role":"arn:aws:iam::000000000000:role/fn","Code":{"ZipFile":"`+base64.StdEncoding.EncodeToString(executableZip(t, busyRuntime))+`"}}`, http.StatusCreated)
	post("/2015-03-31/event-source-mappings", `{"FunctionName":"worker","EventSourceArn":"arn:aws:sqs:us-east-1:000000000000:jobs","BatchSize":1}`, http.StatusAccepted)
}
