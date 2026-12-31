package gosdk_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
)

// statusChange is the detail of a Step Functions Execution Status Change
// event as far as this suite reads it (docs/research/stepfunctions-api.md
// 6.7).
type statusChange struct {
	ExecutionArn    string  `json:"executionArn"`
	StateMachineArn string  `json:"stateMachineArn"`
	Name            string  `json:"name"`
	Status          string  `json:"status"`
	StartDate       int64   `json:"startDate"`
	StopDate        *int64  `json:"stopDate"`
	Input           *string `json:"input"`
	Output          *string `json:"output"`
	Error           *string `json:"error"`
	Cause           *string `json:"cause"`
}

// TestSFNStatusChangeEvent: a rule on failed executions, AWS's documented
// way to be told of one, sends the failed execution's event to an SQS queue
// and nothing of the execution that succeeds
// (docs/research/stepfunctions-api.md 6.7). It asserts the members AWS
// documents and neither the null members nor the redrive ones, which no
// recording of a failed execution shows.
func TestSFNStatusChangeEvent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := sfn.NewFromConfig(awsCfg)
	machine := createMachine(t, client, name(t, "alerted"), `{"StartAt":"Check","States":{
		"Check":{"Type":"Choice","Choices":[{"Variable":"$.fail","BooleanEquals":true,"Next":"Broken"}],"Default":"Done"},
		"Broken":{"Type":"Fail","Error":"OrderRejected","Cause":"out of stock"},
		"Done":{"Type":"Succeed"}}}`, statesRole(t))
	queueURL := createQueue(t, name(t, "sfn-failed"), nil)
	ruleName := name(t, "sfn-failed")
	ruleArn := putRule(t, &eventbridge.PutRuleInput{
		Name: aws.String(ruleName),
		EventPattern: aws.String(`{"source":["aws.states"],"detail-type":["Step Functions Execution Status Change"],
			"detail":{"status":["FAILED"],"stateMachineArn":["` + machine + `"]}}`),
	})
	allowQueueDelivery(t, queueURL, "events.amazonaws.com", ruleArn)
	putTargets(t, ruleName, ebtypes.Target{Id: aws.String("q"), Arn: aws.String(queueArn(t, queueURL))})

	start := func(input string) *sfn.StartExecutionOutput {
		t.Helper()
		out, err := client.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Input: aws.String(input)})
		ok(t, err, "StartExecution "+input)
		return out
	}
	start(`{"fail":false}`)
	failed := start(`{"fail":true}`)

	// A second event would be the succeeded execution's, so the wait asks
	// for two and must come back with one.
	msgs := receive(t, queueURL, 2, 10*time.Second)
	if len(msgs) != 1 {
		t.Fatalf("received %d events after one failed and one succeeded execution, want 1", len(msgs))
	}
	var ev ebEvent
	ok(t, json.Unmarshal([]byte(aws.ToString(msgs[0].Body)), &ev), "decoding the event")
	if ev.Version != "0" || ev.Source != "aws.states" || ev.DetailType != "Step Functions Execution Status Change" ||
		ev.Account != account(t) || ev.Region != region() || len(ev.Resources) != 1 || ev.Resources[0] != aws.ToString(failed.ExecutionArn) {
		t.Errorf("event = %+v; want version 0 from aws.states in this account and Region, naming the failed execution's ARN", ev)
	}
	var detail statusChange
	ok(t, json.Unmarshal(ev.Detail, &detail), "decoding the detail")
	if detail.ExecutionArn != aws.ToString(failed.ExecutionArn) || detail.StateMachineArn != machine || detail.Name == "" ||
		detail.Status != "FAILED" || detail.StartDate != failed.StartDate.UnixMilli() || aws.ToInt64(detail.StopDate) < detail.StartDate {
		t.Errorf("detail = %+v; want the failed execution, its start in epoch milliseconds and a stop after it", detail)
	}
	if aws.ToString(detail.Input) != `{"fail":true}` || detail.Output != nil ||
		aws.ToString(detail.Error) != "OrderRejected" || aws.ToString(detail.Cause) != "out of stock" {
		t.Errorf("detail = %s; want the execution's input, no output, and the Fail state's error and cause", ev.Detail)
	}
}
