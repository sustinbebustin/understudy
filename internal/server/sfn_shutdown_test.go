package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/docker"
	"github.com/sustinbebustin/understudy/internal/docker/dockertest"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/server"
)

// Stopping the emulator is not an AWS event, so these tests assert
// understudy's own contract, the StartExecution coverage note: a Lambda
// task in flight when the server stops is invoked again after a restart on
// the same --persist directory.

// functionTask is the ARN a Task names the function name by.
const functionTask = "arn:aws:lambda:us-east-1:000000000000:function:"

// functionImage is the image of the functions persistedRun can run.
const functionImage = "local/fn:latest"

// persistedRun serves dir with function containers on a fake Docker
// daemon: a container runs nothing, and the test speaks its Runtime API
// (functionRuntime). The caller stops the server.
func persistedRun(t *testing.T, dir string) (*running, *dockertest.Daemon) {
	t.Helper()
	// A bridge whose gateway is loopback stands in for docker0, so
	// functions share the main listener and no container listener opens.
	daemon := dockertest.New(t, dockertest.Options{BridgeSubnet: netip.MustParsePrefix("127.0.0.0/8")})
	daemon.AddImage(functionImage, docker.Image{Architecture: "amd64", OS: "linux"})
	r := launch(t, server.Config{
		ClockStart:    server.ClockFrozen{At: frozenAt},
		Persist:       server.PersistDir{Path: dir},
		Docker:        server.DockerSocket{Path: daemon.Socket()},
		LambdaNetwork: server.NetworkBridge{Gateway: netip.MustParseAddr("127.0.0.1")},
		DynamoDB:      server.DynamoDBDisabled{},
	})
	return r, daemon
}

// createImageFunction creates the function name and waits until it can be
// invoked.
func createImageFunction(t *testing.T, r *running, name string) {
	t.Helper()
	body := `{"FunctionName":"` + name + `","PackageType":"Image","Timeout":60,"Role":"arn:aws:iam::000000000000:role/fn","Code":{"ImageUri":"` + functionImage + `"}}`
	req := newRequest(t, http.MethodPost, r.endpoint+"/2015-03-31/functions", body)
	req.Header.Set("Content-Type", "application/json")
	if w := signedCall(t, dummy, "lambda", req, body); w.status != http.StatusCreated {
		t.Fatalf("CreateFunction = %d %s", w.status, w.body)
	}
	waitFor(t, r, "Active function "+name, func() bool {
		return strings.Contains(restGet(t, dummy, "lambda", r.endpoint+"/2015-03-31/functions/"+name+"/configuration").body, `"State":"Active"`)
	})
}

// functionRuntime is the runtime inside one function container, as the
// test plays it.
type functionRuntime struct{ api string }

// runtimeOf is the runtime of the nth container daemon created, which it
// waits for.
func runtimeOf(t *testing.T, daemon *dockertest.Daemon, n int) functionRuntime {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if !daemon.WaitCreated(ctx, n) {
		t.Fatalf("the daemon created %d containers within a minute, want %d", len(daemon.Created()), n)
	}
	for _, env := range daemon.Created()[n-1].Config.Env {
		if api, ok := strings.CutPrefix(env, "AWS_LAMBDA_RUNTIME_API="); ok {
			return functionRuntime{api: "http://" + api + "/2018-06-01/runtime/invocation/"}
		}
	}
	t.Fatalf("container %d has no AWS_LAMBDA_RUNTIME_API", n)
	return functionRuntime{}
}

// next takes the function's next invocation, which then runs until respond
// or fail answers it, and returns its request id.
func (f functionRuntime) next(t *testing.T) string {
	t.Helper()
	id, _ := f.nextEvent(t)
	return id
}

// nextEvent is next that also returns the invocation's event.
func (f functionRuntime) nextEvent(t *testing.T) (id string, event []byte) {
	t.Helper()
	resp, err := http.DefaultClient.Do(newRequest(t, http.MethodGet, f.api+"next", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	id = resp.Header.Get("Lambda-Runtime-Aws-Request-Id")
	event, err = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || id == "" || err != nil {
		t.Fatalf("GET next = %d with request id %q, %v; want an invocation", resp.StatusCode, id, err)
	}
	return id, event
}

// respond ends the invocation id with payload.
func (f functionRuntime) respond(t *testing.T, id, payload string) {
	t.Helper()
	f.answer(t, id+"/response", payload)
}

// fail ends the invocation id with the error of a function whose call to
// understudy was refused.
func (f functionRuntime) fail(t *testing.T, id string) {
	t.Helper()
	f.answer(t, id+"/error", `{"errorType":"ConnectionError","errorMessage":"connection refused"}`)
}

// answer posts body to path of the Runtime API's invocations.
func (f functionRuntime) answer(t *testing.T, path, body string) {
	t.Helper()
	resp, err := http.DefaultClient.Do(newRequest(t, http.MethodPost, f.api+path, body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got, err := io.ReadAll(resp.Body); resp.StatusCode != http.StatusAccepted || err != nil {
		t.Fatalf("POST %s = %d %s, %v; want 202", path, resp.StatusCode, got, err)
	}
}

// idleEnvironment leaves the function idle, which it creates, with one
// environment that runs nothing, the first container daemon created.
func idleEnvironment(t *testing.T, r *running, daemon *dockertest.Daemon) {
	t.Helper()
	createImageFunction(t, r, "idle")
	startMachine(t, r.endpoint, "warm", `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"`+functionTask+`idle","End":true}}}`)
	idle := runtimeOf(t, daemon, 1)
	idle.respond(t, idle.next(t), `"warm"`)
	waitFor(t, r, "end of the execution of warm", func() bool {
		status, _ := execution(t, r.endpoint, "warm")
		return status == "SUCCEEDED"
	})
}

// holdStop begins r's stop and returns once it is held after Lambda has
// begun to refuse invocations and before it ends the running ones, by
// holding the kill of idleEnvironment's environment. finish lets the stop
// go on and waits for its end.
func holdStop(t *testing.T, r *running, daemon *dockertest.Daemon) (finish func()) {
	t.Helper()
	held, release := daemon.HoldNext("POST /containers/{id}/kill")
	stopped := make(chan error, 1)
	go func() { stopped <- r.stop() }()
	select {
	case <-held:
	case <-time.After(time.Minute):
		t.Fatal("the stop killed no idle environment within a minute")
	}
	return func() {
		t.Helper()
		release()
		if err := <-stopped; err != nil {
			t.Fatalf("Serve = %v, want a clean shutdown", err)
		}
	}
}

// execution is DescribeExecution's status and output of the execution x of
// machine.
func execution(t *testing.T, endpoint, machine string) (status, output string) {
	t.Helper()
	w := sfnCall(t, dummy, endpoint, "DescribeExecution", `{"executionArn":"arn:aws:states:us-east-1:000000000000:execution:`+machine+`:x"}`)
	var d struct{ Status, Output string }
	if err := json.Unmarshal([]byte(w.body), &d); w.status != http.StatusOK || err != nil {
		t.Fatalf("DescribeExecution of %s = %d %s", machine, w.status, w.body)
	}
	return d.Status, d.Output
}

// historyTypes is the types of the history events of machine's execution x.
func historyTypes(t *testing.T, endpoint, machine string) []string {
	t.Helper()
	w := sfnCall(t, dummy, endpoint, "GetExecutionHistory", `{"executionArn":"arn:aws:states:us-east-1:000000000000:execution:`+machine+`:x"}`)
	var h struct{ Events []struct{ Type string } }
	if err := json.Unmarshal([]byte(w.body), &h); w.status != http.StatusOK || err != nil {
		t.Fatalf("GetExecutionHistory of %s = %d %s", machine, w.status, w.body)
	}
	types := make([]string, len(h.Events))
	for i, e := range h.Events {
		types[i] = e.Type
	}
	return types
}

// A stop that cuts a Task's function short is not the function's failure:
// after the restart the execution is RUNNING with its history as it was, no
// Catch has run, no Retry attempt is spent and no FAILED status change
// event was sent. The function is invoked again and its answer ends the
// execution.
func TestStopLeavesALambdaTaskInFlight(t *testing.T) {
	machines := map[string]string{
		"plain": `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"` + functionTask + `f","End":true}}}`,
		"catch": `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"` + functionTask + `f","End":true,` +
			`"Catch":[{"ErrorEquals":["States.ALL"],"Next":"C"}]},"C":{"Type":"Pass","Result":"compensated","End":true}}}`,
		"retry": `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"` + functionTask + `f","End":true,` +
			`"Retry":[{"ErrorEquals":["Lambda.ServiceException"],"IntervalSeconds":60,"MaxAttempts":1}]}}}`,
	}
	names := []string{"catch", "plain", "retry"}
	dir := t.TempDir()

	r, daemon := persistedRun(t, dir)
	createImageFunction(t, r, "f")
	ssmEventQueue(t, r.endpoint, "ends", `{"source":["aws.states"],"detail":{"status":[{"anything-but":"RUNNING"}]}}`)
	before := map[string][]string{}
	for i, name := range names {
		startMachine(t, r.endpoint, name, machines[name])
		runtimeOf(t, daemon, i+1).next(t)
		before[name] = historyTypes(t, r.endpoint, name)
	}
	if err := r.stop(); err != nil {
		t.Fatalf("Serve = %v, want a clean shutdown", err)
	}

	r, daemon = persistedRun(t, dir)
	r.stopOnCleanup(t)
	for _, name := range names {
		if status, output := execution(t, r.endpoint, name); status != "RUNNING" {
			t.Errorf("execution of %s after the restart = %s with output %s, want RUNNING", name, status, output)
		}
		if diff := cmp.Diff(before[name], historyTypes(t, r.endpoint, name)); diff != "" {
			t.Errorf("history of %s across the restart (-before +after):\n%s", name, diff)
		}
	}
	if t.Failed() {
		return
	}
	for i := range names {
		again := runtimeOf(t, daemon, i+1)
		again.respond(t, again.next(t), `"done"`)
	}
	for _, name := range names {
		waitFor(t, r, "end of the execution of "+name, func() bool {
			status, _ := execution(t, r.endpoint, name)
			return status != "RUNNING"
		})
		if status, output := execution(t, r.endpoint, name); status != "SUCCEEDED" || output != `"done"` {
			t.Errorf("execution of %s = %s with output %s, want SUCCEEDED with the function's own", name, status, output)
		}
	}

	c, err := admin.New(r.endpoint, admin.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var ends []any
	for _, ev := range receivedEvents(t, c, r.endpoint, r.endpoint+"/000000000000/ends") {
		if detail, ok := ev["detail"].(map[string]any); ok {
			ends = append(ends, detail["status"])
		}
	}
	if want := []any{"SUCCEEDED", "SUCCEEDED", "SUCCEEDED"}; !slices.Equal(ends, want) {
		t.Errorf("status change events of the ended executions = %v, want %v", ends, want)
	}
}

// A function that finishes while the server stops keeps its result, so it
// is not invoked again, and the task after it waits for the restart rather
// than be refused by a Lambda that is stopping.
func TestStopKeepsAFinishedFunctionsResult(t *testing.T) {
	dir := t.TempDir()
	r, daemon := persistedRun(t, dir)
	idleEnvironment(t, r, daemon)
	createImageFunction(t, r, "f")
	startMachine(t, r.endpoint, "chain", `{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"`+functionTask+`f","Next":"B"},`+
		`"B":{"Type":"Task","Resource":"`+functionTask+`f","End":true}}}`)
	first := runtimeOf(t, daemon, 2)
	id := first.next(t)

	finish := holdStop(t, r, daemon)
	first.respond(t, id, `"A's result"`)
	waitFor(t, r, "invoke timer of the second task", func() bool { return timersFired(r.srv.Journal(), "sfn.invoke", ":chain:x/") == 2 })
	finish()
	if n := len(daemon.Created()); n != 2 {
		t.Errorf("the run created %d containers, want 2: none for the second task, whose invocation the stop holds back", n)
	}

	r, daemon = persistedRun(t, dir)
	r.stopOnCleanup(t)
	want := []string{
		"ExecutionStarted", "TaskStateEntered", "LambdaFunctionScheduled", "LambdaFunctionStarted", "LambdaFunctionSucceeded", "TaskStateExited",
		"TaskStateEntered", "LambdaFunctionScheduled", "LambdaFunctionStarted",
	}
	if diff := cmp.Diff(want, historyTypes(t, r.endpoint, "chain")); diff != "" {
		t.Fatalf("history after the restart (-want +got):\n%s", diff)
	}
	second := runtimeOf(t, daemon, 1)
	second.respond(t, second.next(t), `"B's result"`)
	waitFor(t, r, "end of the execution of chain", func() bool {
		status, _ := execution(t, r.endpoint, "chain")
		return status != "RUNNING"
	})
	if status, output := execution(t, r.endpoint, "chain"); status != "SUCCEEDED" || output != `"B's result"` {
		t.Errorf("execution = %s with output %s, want SUCCEEDED with the second function's result", status, output)
	}
	if n := len(daemon.Created()); n != 1 {
		t.Errorf("the restart created %d containers, want 1, for the second task only", n)
	}
}

// timersFired counts the timers of kind whose id contains id that j saw
// fire.
func timersFired(j *journal.Journal, kind clock.TimerKind, id string) int {
	n := 0
	page := j.Query(journal.Filter{Kind: journal.KindTimerFired, Limit: 1000})
	for i := range page.Events {
		if fired, ok := page.Events[i].Detail.(journal.TimerFired); ok && fired.Key.Kind == kind && strings.Contains(fired.Key.ID, id) {
			n++
		}
	}
	return n
}
