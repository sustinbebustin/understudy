package server_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/server"
)

// eventsMachine is the state machine the rule start sends to, and
// eventsDLQ the queue its target dead-letters to.
const (
	eventsMachine = "arn:aws:states:us-east-1:000000000000:stateMachine:flow"
	eventsDLQ     = "arn:aws:sqs:us-east-1:000000000000:dlq"
)

// putEventAtMachine targets a pattern rule at machine, a state machine's
// ARN, as the role starter, with the dead-letter queue dlq, which admits
// events.amazonaws.com for the rule's account, puts one matching event and
// settles. It returns the EventId.
func putEventAtMachine(t *testing.T, c *admin.Client, endpoint, machine string) string {
	t.Helper()
	events := func(target, body string) string {
		t.Helper()
		w := jsonCall(t, dummy, endpoint, "events", "1.1", "AWSEvents."+target, body)
		if w.status != http.StatusOK || strings.Contains(w.body, `"ErrorCode"`) {
			t.Fatalf("%s = %d %s", target, w.status, w.body)
		}
		return w.body
	}
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"dlq"}`)
	setQueuePolicy(t, endpoint, "dlq", accountPolicy("events.amazonaws.com", "dlq", "000000000000"))
	events("PutRule", `{"Name":"start","EventPattern":"{\"source\":[\"app\"]}"}`)
	events("PutTargets", `{"Rule":"start","Targets":[{"Id":"sfn","Arn":"`+machine+`","RoleArn":"arn:aws:iam::000000000000:role/starter","DeadLetterConfig":{"Arn":"`+eventsDLQ+`"}}]}`)
	var put struct {
		Entries []struct {
			EventID string `json:"EventId"`
		}
	}
	if err := json.Unmarshal([]byte(events("PutEvents", `{"Entries":[{"Source":"app","DetailType":"tick","Detail":"{}"}]}`)), &put); err != nil || len(put.Entries) != 1 {
		t.Fatalf("PutEvents = %+v, %v; want one entry", put, err)
	}
	if _, err := c.Settle(t.Context(), 10*time.Second); err != nil {
		t.Fatal(err)
	}
	return put.Entries[0].EventID
}

// executionsOf are the names of eventsMachine's executions, each
// succeeded.
func executionsOf(t *testing.T, endpoint string) []string {
	t.Helper()
	w := sfnCall(t, dummy, endpoint, "ListExecutions", `{"stateMachineArn":"`+eventsMachine+`"}`)
	var out struct {
		Executions []struct{ Name, Status string }
	}
	if err := json.Unmarshal([]byte(w.body), &out); err != nil || w.status != http.StatusOK {
		t.Fatalf("ListExecutions = %d %s: %v", w.status, w.body, err)
	}
	names := make([]string, 0, len(out.Executions))
	for _, e := range out.Executions {
		if e.Status != "SUCCEEDED" {
			t.Errorf("execution %s is %s, want SUCCEEDED", e.Name, e.Status)
		}
		names = append(names, e.Name)
	}
	return names
}

// A rule starts a state machine as a session of the target's RoleArn,
// which must trust events.amazonaws.com and allow states:StartExecution on
// the machine (iam-enforcement-surfaces.md 8.4; API_PutTargets: for "AWS
// Step Functions state machines ... EventBridge relies on IAM roles that
// you specify in the RoleARN argument"). A role EventBridge cannot assume
// sends the event to the dead-letter queue with ERROR_CODE
// FAILED_TO_ASSUME_ROLE, and a session Step Functions refuses with
// NO_PERMISSIONS, neither retried (eb-rule-dlq.html). The dead letter is
// sent as events.amazonaws.com, which the queue policy grants (8.1).
func TestEnforceStartsAStateMachineTargetAsItsRole(t *testing.T) {
	start := `{"Effect":"Allow","Action":"states:StartExecution","Resource":"` + eventsMachine + `"}`
	for _, c := range []struct {
		name, trust, policy string
		code                string // the dead letter's, "" when the execution starts
	}{
		{"a role that does not exist", "", "", "FAILED_TO_ASSUME_ROLE"},
		{"a role trusting lambda.amazonaws.com", trustOf("lambda.amazonaws.com"), start, "FAILED_TO_ASSUME_ROLE"},
		{"a trusted role without states:StartExecution", trustOf("events.amazonaws.com"), "", "NO_PERMISSIONS"},
		{"a trusted role allowed states:StartExecution", trustOf("events.amazonaws.com"), start, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			client, endpoint, _ := enforced(t, server.IAMEnforceEnforce)
			sfnRoleTrusting(t, endpoint, "states.amazonaws.com")
			if w := createMachine(t, dummy, endpoint, "flow", sfnDefinition, ""); w.status != http.StatusOK {
				t.Fatalf("CreateStateMachine = %d %s", w.status, w.body)
			}
			if c.trust != "" {
				iamAsRoot(t, endpoint, url.Values{"Action": {"CreateRole"}, "RoleName": {"starter"}, "AssumeRolePolicyDocument": {c.trust}})
			}
			if c.policy != "" {
				iamAsRoot(t, endpoint, url.Values{
					"Action": {"PutRolePolicy"}, "RoleName": {"starter"}, "PolicyName": {"p"},
					"PolicyDocument": {`{"Version":"2012-10-17","Statement":[` + c.policy + `]}`},
				})
			}
			id := putEventAtMachine(t, client, endpoint, eventsMachine)
			started, letters := executionsOf(t, endpoint), deadLetters(t, endpoint)
			switch {
			case c.code == "" && (len(started) != 1 || !strings.HasPrefix(started[0], id+"_") || len(letters) != 0):
				t.Errorf("executions %q and dead letters %q, want one execution named after event %s", started, letters, id)
			case c.code != "" && (len(started) != 0 || len(letters) != 1 || !strings.HasPrefix(letters[0], c.code+": ")):
				t.Errorf("executions %q and dead letters %q, want none started and one letter with ERROR_CODE %s", started, letters, c.code)
			}
			if got := outcomesTo(t, client, eventsMachine); len(got) != 1 {
				t.Errorf("delivery outcomes to the state machine = %q, want one attempt, not retried", got)
			}
		})
	}
}

// A state machine that does not exist when the rule fires is a target that
// no longer exists: the event goes straight to the dead-letter queue
// (eb-rule-dlq.html). ERROR_CODE NO_RESOURCE is inferred from the page's
// code list; no recording shows a state machine's dead letter.
func TestStateMachineTargetThatDoesNotExistIsDeadLettered(t *testing.T) {
	client, endpoint := adminServer(t, server.Config{})
	putEventAtMachine(t, client, endpoint, eventsMachine)
	want := "NO_RESOURCE: State Machine Does Not Exist: '" + eventsMachine + "'"
	if letters := deadLetters(t, endpoint); len(letters) != 1 || letters[0] != want {
		t.Errorf("dead letters = %q, want %q", letters, want)
	}
	if got := outcomesTo(t, client, eventsMachine); len(got) != 1 || got[0] != "dead-lettered" {
		t.Errorf("delivery outcomes = %q, want one dead-lettered attempt", got)
	}
}

// A retry names the execution the first attempt named, so an attempt whose
// StartExecution took effect before it failed never starts a second one.
// Step Functions answers the retry ExecutionAlreadyExists once that
// execution has ended (stepfunctions-api.md 6.1), a client-side error, so
// the event is dead-lettered although its execution ran. Both halves are
// inferred: SFN-09 recorded no retry (10.1).
func TestStateMachineTargetRetriedAfterItsExecutionRan(t *testing.T) {
	client, endpoint := adminServer(t, server.Config{})
	if w := createMachine(t, dummy, endpoint, "flow", sfnDefinition, ""); w.status != http.StatusOK {
		t.Fatalf("CreateStateMachine = %d %s", w.status, w.body)
	}
	if _, err := client.PutFault(t.Context(), admin.FaultRule{
		ID: "started-then-failed", Phase: admin.RequestPhase,
		Match:   admin.FaultMatch{Operations: []string{"sfn.StartExecution"}, Origin: admin.InternalOrigin},
		Action:  admin.AfterCommit{Shape: "InternalFailure"},
		Trigger: admin.NextN{N: 1},
	}); err != nil {
		t.Fatal(err)
	}
	id := putEventAtMachine(t, client, endpoint, eventsMachine)
	if _, err := client.ChangeClock(t.Context(), admin.Advance{By: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Settle(t.Context(), 10*time.Second); err != nil {
		t.Fatal(err)
	}
	started := executionsOf(t, endpoint)
	if len(started) != 1 || !strings.HasPrefix(started[0], id+"_") {
		t.Fatalf("executions = %q, want the one named after event %s", started, id)
	}
	want := "ERROR_FROM_TARGET: Execution Already Exists: 'arn:aws:states:us-east-1:000000000000:execution:flow:" + started[0] + "'"
	if letters := deadLetters(t, endpoint); len(letters) != 1 || letters[0] != want {
		t.Errorf("dead letters = %q, want %q", letters, want)
	}
	if got := outcomesTo(t, client, eventsMachine); !slices.Equal(got, []string{"retrying", "dead-lettered"}) {
		t.Errorf("delivery outcomes = %q, want a retry, then a dead letter", got)
	}
}

// PutTargets takes a version or alias ARN of a state machine, but no
// operation of understudy's makes a version or an alias
// (stepfunctions-api.md 5.7), so an event for one finds no state machine
// and is dead-lettered. It never starts the unqualified state machine.
func TestStateMachineTargetAliasIsDeadLettered(t *testing.T) {
	client, endpoint := adminServer(t, server.Config{})
	if w := createMachine(t, dummy, endpoint, "flow", sfnDefinition, ""); w.status != http.StatusOK {
		t.Fatalf("CreateStateMachine = %d %s", w.status, w.body)
	}
	putEventAtMachine(t, client, endpoint, eventsMachine+":live")
	want := "NO_RESOURCE: State Machine Does Not Exist: '" + eventsMachine + ":live'"
	if letters := deadLetters(t, endpoint); len(letters) != 1 || letters[0] != want {
		t.Errorf("dead letters = %q, want %q", letters, want)
	}
	if started := executionsOf(t, endpoint); len(started) != 0 {
		t.Errorf("executions = %q, want none", started)
	}
}
