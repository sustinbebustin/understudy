package sfn_test

import (
	"fmt"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/sfnapi"
)

// A ".$" field of an object inside an array of a payload template is
// evaluated, through the service: the execution's output and the payload a
// lambda:invoke Task sends carry the values, and a string element stays as
// written (stepfunctions-asl.md 4.3; spec#payload-template "however deeply
// nested"; aws-doc dg/connect-ecs as archived on 2023-11-18, where
// `"Command.$": "$.commands"` in the ContainerOverrides array "passes the
// commands from the state input to the container").
func TestTemplateFieldsInArrays(t *testing.T) {
	run(t, func(h *harness) {
		pass := h.create("pass", `{"StartAt":"A","States":{"A":{"Type":"Pass","Parameters":{"top.$":"$.foo","nested":{"inner.$":"$.foo"},`+
			`"list":[{"Name":"FOO","Value.$":"$.foo"},"$.foo",["$.foo",{"x.$":"$.foo"}]]},"End":true}}}`)
		out := h.describeExecution(h.start(pass, "run", new(`{"foo":"bar"}`)))
		const want = `{"top":"bar","nested":{"inner":"bar"},"list":[{"Name":"FOO","Value":"bar"},"$.foo",["$.foo",{"x":"bar"}]]}`
		if out.Status != sfnapi.ExecutionStatusSucceeded || !sameJSON(h, val(out.Output), want) {
			h.Errorf("execution: status %s, output %s\nwant SUCCEEDED with %s", out.Status, val(out.Output), want)
		}

		// The payload of aws-samples/step-functions-workflows-collection
		// parallel-agent-early-stopping, state "Generate Synthesis".
		fn := h.functionArn("synthesis")
		task := h.create("task", fmt.Sprintf(`{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke",`+
			`"Parameters":{"FunctionName":%q,"Payload":{"original_query.$":"$.query","agent_results":[{"result.$":"$.result","confidence_score.$":"$.confidence_score","agent_id.$":"$.agent_id"}]}},`+
			`"OutputPath":"$.Payload","End":true}}}`, fn))
		done := h.describeExecution(h.start(task, "run", new(`{"query":"q","result":"r1","confidence_score":0.9,"agent_id":"a7"}`)))
		const payload = `{"original_query":"q","agent_results":[{"result":"r1","confidence_score":0.9,"agent_id":"a7"}]}`
		calls := h.invoked()
		if len(calls) != 1 {
			h.Fatalf("Invoke calls = %d, want 1", len(calls))
		}
		if got := string(calls[0].in.Payload); !sameJSON(h, got, payload) {
			h.Errorf("the function received %s\nwant %s", got, payload)
		}
		if done.Status != sfnapi.ExecutionStatusSucceeded || !sameJSON(h, val(done.Output), payload) {
			h.Errorf("task execution: status %s, output %s\nwant SUCCEEDED with the function's echo %s", done.Status, val(done.Output), payload)
		}
	})
}

// TestASL21TemplateArrayFieldRefusedAtCreate: a ".$" field in an array
// element whose value is no path or intrinsic call is refused by
// ValidateStateMachineDefinition and CreateStateMachine, with the
// diagnostic recorded for the same field outside an array
// (stepfunctions-asl.md 3.5) at the template's location. AWS's diagnostic
// for the field inside an array is unrecorded.
func TestASL21TemplateArrayFieldRefusedAtCreate(t *testing.T) {
	// inferred, ASL-21
	run(t, func(h *harness) {
		const (
			def     = `{"StartAt":"A","States":{"A":{"Type":"Pass","Parameters":{"list":[{"Value.$":"not a path"}]},"End":true}}}`
			message = "The value for the field 'Value.$' must be a valid JSONPath or a valid intrinsic function call"
		)
		out := must(h, sfnapi.OpValidateStateMachineDefinition, &sfnapi.ValidateStateMachineDefinitionInput{Definition: def})
		if out.Result != sfnapi.ValidateStateMachineDefinitionResultCodeFail || len(out.Diagnostics) != 1 {
			h.Fatalf("Validate = %+v, want FAIL with one diagnostic", out)
		}
		if d := out.Diagnostics[0]; d.Severity != "ERROR" || d.Code != "SCHEMA_VALIDATION_FAILED" || d.Message != message || val(d.Location) != "/States/A/Parameters" {
			h.Errorf("diagnostic = %+v at %s, want ERROR SCHEMA_VALIDATION_FAILED %q at /States/A/Parameters", d, val(d.Location), message)
		}
		_, err := call(h, sfnapi.OpCreateStateMachine, &sfnapi.CreateStateMachineInput{Name: "bad", Definition: def, RoleArn: h.roleArn()})
		wantError(h, err, "InvalidDefinition", 400, "Invalid State Machine Definition: 'SCHEMA_VALIDATION_FAILED: "+message+" at /States/A/Parameters'")
	})
}
