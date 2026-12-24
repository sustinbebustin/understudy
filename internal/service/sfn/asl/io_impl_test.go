package asl_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/protocol/smithy/document"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl"
)

// passMachine is one Pass state S whose fields are state.
func passMachine(state string) string {
	return `{"StartAt":"S","States":{"S":{"Type":"Pass",` + state + `"End":true}}}`
}

// TestASL03DeepResultPathConflict: ASL-03 recorded a one-step ResultPath
// into a string and an array (TestASL03ResultPathConflict); for a deeper
// path understudy names the node the step stops at, the array's own text or
// the whole input for a scalar (stepfunctions-asl.md 4.4).
func TestASL03DeepResultPathConflict(t *testing.T) {
	// inferred, ASL-03
	for _, tt := range []struct{ input, cause string }{
		{`{"a":[1]}`, `Unable to apply step "b" to input [1]`},
		{`{"a":"s"}`, `Unable to apply ReferencePath $.a.b to input {"a":"s"}`},
	} {
		t.Run(tt.input, func(t *testing.T) {
			d := newDriver(t, passMachine(`"Result":1,"ResultPath":"$.a.b",`), rules())
			d.start(tt.input)
			failedWith(t, d.runToEnd(10), "States.ReferencePathConflict", func(c string) bool { return c == tt.cause })
			d.wantShape("ASL-03", "ExecutionStarted 1<-0", "PassStateEntered 2<-0", "ExecutionFailed 3<-2")
		})
	}
}

// TestASL04MissingPathQuotesCompactInput: the recorded "could not be found
// in the input '...'" causes hide the JSON they quote (stepfunctions-asl.md
// 4.6); understudy quotes the template's input, after InputPath, as compact
// JSON in member order.
func TestASL04MissingPathQuotesCompactInput(t *testing.T) {
	// inferred, ASL-04
	d := newDriver(t, passMachine(`"InputPath":"$.in","Parameters":{"v.$":"$.nope"},`), rules())
	d.start(`{"in": {"k": "v", "n": [1, 2]}, "other": true}`)
	o := d.runToEnd(10)
	want := runtimePrefix("S", 2) + `The JSONPath '$.nope' specified for the field 'v.$' could not be found in the input '{"k":"v","n":[1,2]}'`
	failedWith(t, o, "States.Runtime", func(c string) bool { return c == want })
}

// TestASL02TemplateKeyOrder: the order of a payload template's output keys
// is unrecorded (stepfunctions-asl.md 4.3); understudy keeps template order,
// nested objects included, in the history's JSON text. The template is
// recording case ASL-02's.
func TestASL02TemplateKeyOrder(t *testing.T) {
	// inferred, ASL-02
	d := newDriver(t, passMachine(`"Parameters":{"z.$":"$.a","static1":1,"m.$":"$.a","b":{"y.$":"$.a","x":2},"a.$":"$.a","static0":0},`), rules())
	d.start(`{"a":1}`)
	d.runToEnd(10)
	if got := detailString(d.event("PassStateExited"), "output"); got != `{"z":1,"static1":1,"m":1,"b":{"y":1,"x":2},"a":1,"static0":0}` {
		t.Fatalf("PassStateExited output = %s, want template order", got)
	}
}

// Recorded and documented input and output processing beyond the blind
// cases (stepfunctions-asl.md 4.1-4.7).
func TestInputOutputProcessingMore(t *testing.T) {
	tests := []struct {
		name, def, input, want, source string
	}{
		{
			"Succeed filters by InputPath then OutputPath",
			`{"StartAt":"S","States":{"S":{"Type":"Succeed","InputPath":"$.a","OutputPath":"$.b"}}}`,
			`{"a":{"b":{"c":1}},"x":0}`, `{"c":1}`, "spec#succeed-state",
		},
		{
			"Succeed OutputPath null",
			`{"StartAt":"S","States":{"S":{"Type":"Succeed","OutputPath":null}}}`,
			`{"a":1}`, `{}`, "stepfunctions-asl.md 4.2",
		},
		{
			"nested template objects are evaluated",
			passMachine(`"Parameters":{"o":{"x.$":"$.a","lit":"$.a"}},`),
			`{"a":1}`, `{"o":{"x":1,"lit":"$.a"}}`, "spec#payload-template",
		},
		{
			"missing wildcard in a template gives []",
			passMachine(`"Parameters":{"v.$":"$.items[*]"},`),
			`{}`, `{"v":[]}`, "localstack@8b9a79f v2/base/test_base.snapshot.json:L1432",
		},
		{
			"ResultPath into an array element",
			passMachine(`"Result":9,"ResultPath":"$.a[1]",`),
			`{"a":[1,2]}`, `{"a":[1,9]}`, "stepfunctions-asl.md 4.4",
		},
		{
			"$$ in InputPath",
			passMachine(`"InputPath":"$$.State.Name",`),
			`{}`, `"S"`, "aws-doc dg/input-output-contextobject",
		},
		{
			"$$ in Parameters reads the execution input",
			passMachine(`"Parameters":{"in.$":"$$.Execution.Input"},`),
			`{"a":1}`, `{"in":{"a":1}}`, "stepfunctions-asl.md 4.7",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newDriver(t, tt.def, rules())
			d.start(tt.input)
			o := d.runToEnd(10)
			if s, ok := o.(asl.Succeeded); !ok || !equal(s.Output, decode(t, tt.want)) {
				t.Fatalf("outcome = %#v, want output %s (%s)", o, tt.want, tt.source)
			}
		})
	}
}

// A ".$" field is evaluated however deeply it is nested, arrays included
// (stepfunctions-asl.md 4.3): an object that is an array element is a
// template object, an array in an array is read the same way, and a string
// element stays a literal, since only a field name can carry the suffix. No
// exchange is recorded. The sources are spec#payload-template ("however
// deeply nested") and AWS's guide, aws-doc dg/connect-ecs as archived on
// 2023-11-18: `"Command.$": "$.commands"` in the ContainerOverrides array
// "passes the commands from the state input to the container", and its
// task-token example has "Value.$": "$$.Task.Token" two arrays down.
func TestTemplateFieldsInArrays(t *testing.T) {
	t.Run("Pass Parameters", func(t *testing.T) {
		tests := []struct{ name, parameters, input, want string }{
			{
				"a path in an array element, with a control outside the array",
				`{"top.$":"$.foo","list":[{"Name":"FOO","Value.$":"$.foo"}]}`,
				`{"foo":"bar"}`, `{"top":"bar","list":[{"Name":"FOO","Value":"bar"}]}`,
			},
			{
				"the guide's shape: an array in an object in an array, a context path",
				`{"Overrides":{"ContainerOverrides":[{"Name":"container-name","Environment":[{"Name":"STATE","Value.$":"$$.State.Name"}]}]}}`,
				`{}`, `{"Overrides":{"ContainerOverrides":[{"Name":"container-name","Environment":[{"Name":"STATE","Value":"S"}]}]}}`,
			},
			{
				"an array directly in an array",
				`{"list":[[{"x.$":"$.foo"}],[[{"y.$":"$.foo"}]]]}`,
				`{"foo":"bar"}`, `{"list":[[{"x":"bar"}],[[{"y":"bar"}]]]}`,
			},
			{
				"an intrinsic call",
				`{"list":[{"upper.$":"States.Format('<{}>', $.foo)"}]}`,
				`{"foo":"bar"}`, `{"list":[{"upper":"<bar>"}]}`,
			},
			{
				// Only an object's field is evaluated: CDK refuses a path as
				// an array element, "they must be used in objects"
				// (aws-cdk-lib aws-stepfunctions json-path.ts resolveArray).
				"string elements and plain members stay literal",
				`{"list":["$.foo","$$.State.Name","States.UUID()",1,null,true,{"plain":"$.foo"},["$.foo",{"x.$":"$.foo"}],[],{}]}`,
				`{"foo":"bar"}`, `{"list":["$.foo","$$.State.Name","States.UUID()",1,null,true,{"plain":"$.foo"},["$.foo",{"x":"bar"}],[],{}]}`,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				d := newDriver(t, passMachine(`"Parameters":`+tt.parameters+`,`), rules())
				d.start(tt.input)
				o := d.runToEnd(10)
				if s, ok := o.(asl.Succeeded); !ok || !equal(s.Output, decode(t, tt.want)) {
					t.Fatalf("outcome = %#v, want output %s", o, tt.want)
				}
			})
		}
	})

	// The payload of aws-samples/step-functions-workflows-collection
	// parallel-agent-early-stopping, state "Generate Synthesis".
	t.Run("Task Parameters and ResultSelector", func(t *testing.T) {
		def := `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke",
			"Parameters":{"FunctionName":"` + functionArn + `","Payload":{"original_query.$":"$.query","agent_results":[{"result.$":"$.result","agent_id.$":"$.agent_id"}]}},
			"ResultSelector":{"answers":[{"first.$":"$.Payload.agent_results[0].result"}]},"End":true}}}`
		d := newDriver(t, def, rules())
		d.answer = func(inv asl.InvokeLambda, at time.Time) asl.Event {
			return asl.LambdaSucceeded{At: at, Task: inv.Task, Output: document.Map{{Key: "Payload", Value: inv.Payload}}}
		}
		d.start(`{"query":"q","result":"r1","agent_id":"a7"}`)
		o := d.runToEnd(10)
		payload := `{"original_query":"q","agent_results":[{"result":"r1","agent_id":"a7"}]}`
		if got := d.invoked[0].Payload; !equal(got, decode(t, payload)) {
			t.Errorf("the function received %s, want %s", encode(got), payload)
		}
		if got := detailJSON(t, d.event("TaskScheduled"), "parameters"); !equal(at(got, "Payload"), decode(t, payload)) {
			t.Errorf("TaskScheduled parameters = %s, want Payload %s", encode(got), payload)
		}
		if s, ok := o.(asl.Succeeded); !ok || !equal(s.Output, decode(t, `{"answers":[{"first":"r1"}]}`)) {
			t.Errorf("outcome = %#v, want the ResultSelector's array resolved", o)
		}
	})

	t.Run("Parallel ResultSelector", func(t *testing.T) {
		def := `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,
			"ResultSelector":{"in_list":[{"v.$":"$[0].r"}],"in_object":{"v.$":"$[0].r"}},
			"Branches":[{"StartAt":"B","States":{"B":{"Type":"Pass","End":true}}}]}}}`
		d := newDriver(t, def, rules())
		d.start(`{"r":1}`)
		o := d.runToEnd(50)
		if s, ok := o.(asl.Succeeded); !ok || !equal(s.Output, decode(t, `{"in_list":[{"v":1}],"in_object":{"v":1}}`)) {
			t.Fatalf("outcome = %#v, want both members resolved", o)
		}
	})

	t.Run("Map ItemSelector", func(t *testing.T) {
		def := `{"StartAt":"M","States":{"M":{"Type":"Map","End":true,
			"ItemSelector":{"wrap":[{"v.$":"$$.Map.Item.Value","i.$":"$$.Map.Item.Index"}]},
			"ItemProcessor":{"StartAt":"I","States":{"I":{"Type":"Pass","End":true}}}}}}`
		d := newDriver(t, def, rules())
		d.start(`["a","b"]`)
		want := `[{"wrap":[{"v":"a","i":0}]},{"wrap":[{"v":"b","i":1}]}]`
		o := d.runToEnd(100)
		if s, ok := o.(asl.Succeeded); !ok || !equal(s.Output, decode(t, want)) {
			t.Fatalf("outcome = %#v, want %s", o, want)
		}
	})
}

// TestASL21MissingPathInTemplateArray: a ".$" path in an array element that
// selects nothing fails as the same field outside an array does
// (stepfunctions-asl.md 4.6), naming the field as written. AWS's answer
// inside an array is unrecorded.
func TestASL21MissingPathInTemplateArray(t *testing.T) {
	// inferred, ASL-21
	d := newDriver(t, passMachine(`"Parameters":{"list":[{"v.$":"$.nope"}]},`), rules())
	d.start(`{"a":1}`)
	want := runtimePrefix("S", 2) + `The JSONPath '$.nope' specified for the field 'v.$' could not be found in the input '{"a":1}'`
	failedWith(t, d.runToEnd(10), "States.Runtime", func(c string) bool { return c == want })
	d.wantShape("ASL-21", "ExecutionStarted 1<-0", "PassStateEntered 2<-0", "ExecutionFailed 3<-2")
}

// Over generated templates that nest objects and arrays, the output is the
// template with every ".$" field, at any depth and through any array,
// renamed and holding the value its path selects, and everything else as
// written (stepfunctions-asl.md 4.3).
func TestTemplateArraysProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		tmpl, want := drawTemplateObject(t, 3)
		def := passMachine(`"Parameters":` + encode(tmpl) + `,`)
		d := newDriver(t, def, rules())
		d.start(`{"v":42}`)
		o := d.runToEnd(10)
		if s, ok := o.(asl.Succeeded); !ok || !equal(s.Output, want) {
			t.Fatalf("Parameters %s gave %#v, want output %s", encode(tmpl), o, encode(want))
		}
	})
}

// drawTemplateObject draws a template object at most depth containers deep
// and the value it renders to on the input {"v":42}.
func drawTemplateObject(t *rapid.T, depth int) (tmpl, want document.Map) {
	tmpl, want = document.Map{}, document.Map{}
	// A field name is used once, so no two are equal after renaming.
	for _, key := range rapid.SliceOfDistinct(rapid.SampledFrom([]string{"a", "b", "c"}), rapid.ID).Draw(t, "keys") {
		if rapid.Bool().Draw(t, "path") {
			tmpl = append(tmpl, document.Entry{Key: key + ".$", Value: document.String("$.v")})
			want = append(want, document.Entry{Key: key, Value: document.Number("42")})
			continue
		}
		v, w := drawTemplateValue(t, depth-1)
		tmpl = append(tmpl, document.Entry{Key: key, Value: v})
		want = append(want, document.Entry{Key: key, Value: w})
	}
	return tmpl, want
}

// drawTemplateValue draws the value of a member without the suffix, or an
// array element: a scalar, an object or an array.
func drawTemplateValue(t *rapid.T, depth int) (tmpl, want document.Value) {
	kinds := []string{"path-like string", "number", "null"}
	if depth > 0 {
		kinds = append(kinds, "object", "array", "array")
	}
	switch rapid.SampledFrom(kinds).Draw(t, "kind") {
	case "object":
		return drawTemplateObject(t, depth)
	case "array":
		n := rapid.IntRange(0, 3).Draw(t, "elements")
		list, rendered := make(document.List, 0, n), make(document.List, 0, n)
		for range n {
			v, w := drawTemplateValue(t, depth-1)
			list, rendered = append(list, v), append(rendered, w)
		}
		return list, rendered
	case "number":
		return document.Number("7"), document.Number("7")
	case "null":
		return document.Null{}, document.Null{}
	}
	return document.String("$.v"), document.String("$.v")
}

// An OutputPath through a missing member fails with the recorded "Missing
// property" text (stepfunctions-asl.md 4.6; aws-recorded localstack@8b9a79f
// v2/scenarios/test_base_scenarios.snapshot.json:L11164).
func TestOutputPathThroughMissingParent(t *testing.T) {
	d := newDriver(t, passMachine(`"OutputPath":"$.no.such.result.path",`), rules())
	d.start(`{"a":1}`)
	o := d.runToEnd(10)
	want := runtimePrefix("S", 2) + "Invalid path '$.no.such.result.path' : Missing property in path $['no']"
	failedWith(t, o, "States.Runtime", func(c string) bool { return c == want })
	d.wantShape("test_base_scenarios.snapshot.json:L11164", "ExecutionStarted 1<-0", "PassStateEntered 2<-0", "ExecutionFailed 3<-2")
}

// A Succeed state's InputPath failure is the recorded States.Runtime
// (stepfunctions-asl.md 4.6) after SucceedStateEntered.
func TestSucceedInputPathMissing(t *testing.T) {
	d := newDriver(t, `{"StartAt":"S","States":{"S":{"Type":"Succeed","InputPath":"$.x"}}}`, rules())
	d.start(`{}`)
	o := d.runToEnd(10)
	want := runtimePrefix("S", 2) + "Invalid path '$.x' : No results for path: $['x']"
	failedWith(t, o, "States.Runtime", func(c string) bool { return c == want })
	d.wantShape("stepfunctions-asl.md 4.6", "ExecutionStarted 1<-0", "SucceedStateEntered 2<-0", "ExecutionFailed 3<-2")
}

// Over generated Parameters templates, Parse refuses a template exactly
// when two keys are equal after their ".$" suffixes are removed, and
// otherwise the output has the renamed keys, a ".$" member holding the
// value its path selects and a plain member its literal
// (stepfunctions-asl.md 4.3).
func TestTemplateRenamingAndDuplicates(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 5).Draw(t, "members")
		members := make([]string, 0, n)
		renamed := make([]string, 0, n)
		for range n {
			// Keys are distinct as written, so only renaming can collide.
			key := rapid.SampledFrom([]string{"a", "b", "c", "d"}).Draw(t, "key")
			member := `"` + key + `":"lit"`
			if rapid.Bool().Draw(t, "path") {
				member = `"` + key + `.$":"$.v"`
			}
			if slices.Contains(members, member) {
				continue
			}
			members = append(members, member)
			renamed = append(renamed, key)
		}
		def := passMachine(`"Parameters":{` + strings.Join(members, ",") + `},`)
		duplicate := len(slices.Compact(slices.Sorted(slices.Values(renamed)))) != len(renamed)

		parsed, diags := asl.Parse(def, allFeatures)
		if duplicate != (parsed == nil) {
			t.Fatalf("Parse(%s) = %+v, want refused %v", def, diags, duplicate)
		}
		if duplicate {
			if !slices.ContainsFunc(diags, func(d asl.Diagnostic) bool {
				return d.Code == "SCHEMA_VALIDATION_FAILED" && d.Location == "/States/S/Parameters" && strings.Contains(d.Message, "appears more than once")
			}) {
				t.Fatalf("Parse(%s) = %+v, want a duplicate-field diagnostic at /States/S/Parameters", def, diags)
			}
			return
		}
		d := newDriver(t, def, rules())
		d.start(`{"v":42}`)
		s, ok := d.runToEnd(10).(asl.Succeeded)
		if !ok {
			t.Fatalf("execution of %s did not succeed", def)
		}
		if got := keys(s.Output); !slices.Equal(got, slices.Sorted(slices.Values(renamed))) {
			t.Fatalf("output keys = %v, want %v", got, renamed)
		}
		for _, m := range members {
			key := m[1:2]
			want := document.Value(document.String("lit"))
			if strings.Contains(m, ".$") {
				want = document.Number("42")
			}
			if !equal(at(s.Output, key), want) {
				t.Fatalf("output %s = %s, want %s for member %s", key, encode(at(s.Output, key)), encode(want), m)
			}
		}
	})
}
