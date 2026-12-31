package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/server"
)

// startMachine creates the state machine name with definition and starts
// its execution x, which it returns the start of in epoch milliseconds.
func startMachine(t *testing.T, endpoint, name, definition string) (startDate float64) {
	t.Helper()
	if w := createMachine(t, dummy, endpoint, name, definition, ""); w.status != http.StatusOK {
		t.Fatalf("CreateStateMachine %s = %d %s", name, w.status, w.body)
	}
	w := sfnCall(t, dummy, endpoint, "StartExecution", `{"stateMachineArn":"arn:aws:states:us-east-1:000000000000:stateMachine:`+name+`","name":"x","input":"{\"n\":1}"}`)
	var out struct{ StartDate float64 }
	if err := json.Unmarshal([]byte(w.body), &out); w.status != http.StatusOK || err != nil {
		t.Fatalf("StartExecution of %s = %d %s", name, w.status, w.body)
	}
	return out.StartDate * 1000
}

// A rule on source aws.states and detail.status FAILED, the pattern of an
// alert on failed executions, sends the failed execution's event to its
// queue and none of a succeeded one's. The envelope and members are AWS's
// documented example of a failed execution (stepfunctions-api.md 6.7).
func TestSFNStatusChangeRuleOnFailedReceivesOnlyTheFailure(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	queueURL := ssmEventQueue(t, endpoint, "failed", `{"source":["aws.states"],"detail-type":["Step Functions Execution Status Change"],"detail":{"status":["FAILED"]}}`)
	startMachine(t, endpoint, "good", `{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}}`)
	started := startMachine(t, endpoint, "bad", `{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"Bad","Cause":"because"}}}`)

	got := receivedEvents(t, c, endpoint, queueURL)
	if len(got) != 1 {
		t.Fatalf("the queue received %d events %v, want the failed execution's one", len(got), got)
	}
	detail, ok := got[0]["detail"].(map[string]any)
	if !ok {
		t.Fatalf("event %v has no detail object", got[0])
	}
	if stop, ok := detail["stopDate"].(float64); !ok || stop < started {
		t.Errorf("stopDate = %v, want epoch milliseconds no earlier than the start %v", detail["stopDate"], started)
	}
	delete(detail, "stopDate")
	const execution = "arn:aws:states:us-east-1:000000000000:execution:bad:x"
	want := map[string]any{
		"version": "0", "id": "<id>", "time": "<time>",
		"source": "aws.states", "detail-type": "Step Functions Execution Status Change",
		"account": "000000000000", "region": "us-east-1",
		"resources": []any{execution},
		"detail": map[string]any{
			"executionArn": execution, "stateMachineArn": "arn:aws:states:us-east-1:000000000000:stateMachine:bad",
			"name": "x", "status": "FAILED", "startDate": started, "input": `{"n":1}`, "output": nil,
			"stateMachineVersionArn": nil, "stateMachineAliasArn": nil, "redriveCount": 0.0, "redriveDate": nil,
			"redriveStatus": "REDRIVABLE", "redriveStatusReason": "Execution is FAILED and is redrivable",
			"inputDetails": map[string]any{"included": true}, "outputDetails": nil,
			"error": "Bad", "cause": "because",
		},
	}
	if diff := cmp.Diff(want, got[0]); diff != "" {
		t.Errorf("event (-want +got):\n%s", diff)
	}
}

// The members without a value are explicit nulls (stepfunctions-api.md
// 6.7), which a pattern sees: [null] matches a null member and not an
// absent one, and exists true matches a null (matching-engines.md 4).
func TestSFNStatusChangeNullsMatchAPattern(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	queueURL := ssmEventQueue(t, endpoint, "clean", `{"source":["aws.states"],"detail":{"stopDate":[{"exists":true}],"error":[null],"status":[{"anything-but":"RUNNING"}]}}`)
	startMachine(t, endpoint, "good", `{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}}`)
	startMachine(t, endpoint, "bad", `{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"Bad"}}}`)
	got := receivedEvents(t, c, endpoint, queueURL)
	if len(got) != 1 {
		t.Fatalf("the queue received %d events %v, want the succeeded execution's end", len(got), got)
	}
	if detail, ok := got[0]["detail"].(map[string]any); !ok || detail["status"] != "SUCCEEDED" {
		t.Errorf("event = %v, want detail.status SUCCEEDED", got[0])
	}
}

// The journal redacts what StartExecution and StopExecution send as input,
// error and cause, so it does not hold them in the record of the status
// change event either (ADR 0007), in memory or in its file. The record still
// says which execution changed. A service event without sensitive data, here
// Parameter Store's, keeps its detail in the journal.
func TestJournalKeepsExecutionDataOutOfStatusChangeEvents(t *testing.T) {
	file := filepath.Join(t.TempDir(), "journal.ndjson")
	r := launch(t, server.Config{Journal: server.Journal{File: file}})
	c, err := admin.New(r.endpoint, admin.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const execution = "arn:aws:states:us-east-1:000000000000:execution:"
	call := func(action, body string) {
		t.Helper()
		if w := sfnCall(t, dummy, r.endpoint, action, body); w.status != http.StatusOK {
			t.Fatalf("%s = %d %s", action, w.status, w.body)
		}
	}
	for name, state := range map[string]string{"quick": `{"Type":"Pass","End":true}`, "wait": `{"Type":"Wait","Seconds":3600,"End":true}`} {
		if w := createMachine(t, dummy, r.endpoint, name, `{"StartAt":"S","States":{"S":`+state+`}}`, ""); w.status != http.StatusOK {
			t.Fatalf("CreateStateMachine %s = %d %s", name, w.status, w.body)
		}
		call("StartExecution", `{"stateMachineArn":"arn:aws:states:us-east-1:000000000000:stateMachine:`+name+`","name":"x","input":"{\"token\":\"CANARY-input\"}"}`)
	}
	call("StopExecution", `{"executionArn":"`+execution+`wait:x","error":"CANARY-error","cause":"CANARY-cause"}`)
	mustSSM(t, r.endpoint, "PutParameter", `{"Name":"/plain","Type":"String","Value":"v"}`)
	if _, err := c.Settle(t.Context(), waitTimeout); err != nil {
		t.Fatal(err)
	}
	events := r.srv.Journal().Query(journal.Filter{}).Events
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}

	puts := map[string]int{}
	for i := range events {
		var line bytes.Buffer
		if err := journal.EncodeNDJSON(&line, events[i]); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(line.Bytes(), []byte("CANARY")) {
			t.Errorf("the journal holds the execution's data: %s", line.Bytes())
		}
		put, ok := events[i].Detail.(journal.APICall)
		if !ok || put.Op != eventbridgeapi.OpPutServiceEventInternal.Descriptor().ID {
			continue
		}
		var in struct {
			Source, DetailType, Detail string
			Resources                  []string
		}
		if err := json.Unmarshal(put.Input.JSON(), &in); err != nil {
			t.Fatal(err)
		}
		puts[in.Source+" "+in.DetailType+" "+strings.Join(in.Resources, ",")]++
		if in.Source == "aws.ssm" && !strings.Contains(in.Detail, `"operation":"Create"`) {
			t.Errorf("the Parameter Store event is journaled as %s, want its Detail in clear", put.Input.JSON())
		}
	}
	const statusChange = "aws.states Step Functions Execution Status Change " + execution
	want := map[string]int{
		statusChange + "quick:x": 2, statusChange + "wait:x": 2,
		"aws.ssm Parameter Store Change arn:aws:ssm:us-east-1:000000000000:parameter/plain": 1,
	}
	if diff := cmp.Diff(want, puts); diff != "" {
		t.Errorf("journaled service events (-want +got):\n%s", diff)
	}

	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if lines := bytes.Count(data, []byte("\n")); lines < len(events) {
		t.Errorf("the journal file holds %d events, want the %d in memory", lines, len(events))
	}
	if n := bytes.Count(data, []byte("CANARY")); n != 0 {
		t.Errorf("the journal file holds the executions' data %d times", n)
	}
}
