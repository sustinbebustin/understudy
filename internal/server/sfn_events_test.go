package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/go-cmp/cmp"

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
