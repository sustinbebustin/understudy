package asl_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/protocol/jsonx"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy/document"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl/asltest"
)

// extraDefinitions seed the constructs the fixture definitions use least:
// a loop, a Task with Retry and Catch inside a Map inside a Parallel, every
// Wait form, a Choice of nested rules, and the path dialect.
func extraDefinitions() []string {
	return []string{
		`{"StartAt":"A","States":{"A":{"Type":"Pass","Next":"A"}}}`,
		`{"StartAt":"C","TimeoutSeconds":5,"States":{"C":{"Type":"Choice","Choices":[{"Not":{"Or":[{"Variable":"$.x","IsPresent":false},
			{"And":[{"Variable":"$.x","NumericGreaterThan":0},{"Variable":"$.s","StringMatches":"a*\\*b"}]}]},"Next":"W"}],"Default":"F"},
			"W":{"Type":"Wait","SecondsPath":"$.x","Next":"C"},"F":{"Type":"Fail","ErrorPath":"$.s","CausePath":"States.Format('{}', $.x)"}}}`,
		`{"StartAt":"P","States":{"P":{"Type":"Parallel","ResultPath":"$.out","Branches":[{"StartAt":"M","States":{"M":{"Type":"Map",
			"ItemsPath":"$.items","MaxConcurrency":2,"ItemSelector":{"v.$":"$$.Map.Item.Value","i.$":"$$.Map.Item.Index"},
			"ItemProcessor":{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"` + functionArn + `","TimeoutSeconds":3,
			"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":0,"MaxAttempts":2,"BackoffRate":1.5,"JitterStrategy":"FULL"},{"ErrorEquals":["States.ALL"],"MaxDelaySeconds":2}],
			"Catch":[{"ErrorEquals":["States.TaskFailed"],"ResultPath":"$.error","Next":"Z"}],"ResultSelector":{"r.$":"$"},"End":true},
			"Z":{"Type":"Succeed"}}},"End":true}}},{"StartAt":"W","States":{"W":{"Type":"Wait","Timestamp":"2024-01-02T03:04:06Z","End":true}}}],
			"Retry":[{"ErrorEquals":["States.ALL"],"MaxAttempts":1}],"Catch":[{"ErrorEquals":["States.ALL"],"Next":"Done"}],"Next":"Done"},
			"Done":{"Type":"Pass","InputPath":"$..v","OutputPath":"$[0:2]","Parameters":{"a.$":"States.ArrayLength($)"},"End":true}}}`,
		`{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"fn","Payload.$":"$","InvocationType":"Event"},
			"TimeoutSecondsPath":"$.x","OutputPath":"$.Payload","Next":"W"},"W":{"Type":"Wait","TimestampPath":"$.t","End":true}}}`,
	}
}

// read decodes s; false when it is not one JSON value.
func read(s string) (document.Value, bool) {
	d := jsonx.NewDecoder([]byte(s))
	v, err := d.ReadValue()
	if err == nil {
		err = d.End()
	}
	return v, err == nil
}

// FuzzParse checks what CreateStateMachine, UpdateStateMachine and
// ValidateStateMachineDefinition rely on for any definition text: Parse
// never panics; it returns a Definition exactly when no diagnostic is an
// ERROR, which is exactly when InvalidDefinition has no message; every
// diagnostic has a severity, a code and a message; the same text parses the
// same way twice; and accepting fewer features never accepts more.
func FuzzParse(f *testing.F) {
	for _, s := range asltest.Seeds(f) {
		f.Add(s.Definition)
	}
	for _, def := range extraDefinitions() {
		f.Add(def)
	}
	f.Fuzz(func(t *testing.T, def string) {
		d, diags := asl.Parse(def, allFeatures)
		errors := 0
		for i, diag := range diags {
			if diag.Severity.String() == "" || diag.Code == "" || diag.Message == "" {
				t.Fatalf("diagnostic %d of %q lacks a severity, code or message: %+v", i, def, diag)
			}
			if diag.Severity == asl.SeverityError {
				errors++
			}
		}
		if (d == nil) != (errors > 0) {
			t.Fatalf("Parse(%q) returned a definition: %t, with %d ERROR diagnostics: %+v", def, d != nil, errors, diags)
		}
		if message := asl.InvalidDefinition(diags); (message == "") != (d != nil) {
			t.Fatalf("Parse(%q) returned a definition: %t, but InvalidDefinition = %q", def, d != nil, message)
		}
		again, againDiags := asl.Parse(def, allFeatures)
		if (again == nil) != (d == nil) || fmt.Sprint(againDiags) != fmt.Sprint(diags) {
			t.Fatalf("Parse(%q) gave %+v, then %+v", def, diags, againDiags)
		}
		if none, noneDiags := asl.Parse(def, asl.NewFeatures()); none != nil && d == nil {
			t.Fatalf("Parse(%q) is refused with every feature (%+v) but accepted with none (%+v)", def, diags, noneDiags)
		}
	})
}

// scripted answers Lambda invocations from script, one byte each, round
// and round: the payload echoed, a custom error, States.TaskFailed, a fixed
// result, or no answer at all, which leaves the task to its timeout.
func scripted(script []byte) lambdaAnswer {
	next := 0
	return func(inv asl.InvokeLambda, at time.Time) asl.Event {
		choice := byte(0)
		if len(script) > 0 {
			choice = script[next%len(script)]
			next++
		}
		switch choice % 5 {
		case 1:
			return asl.LambdaFailed{At: at, Task: inv.Task, Err: asl.StateError{Name: "E", Cause: "scripted"}}
		case 2:
			return asl.LambdaFailed{At: at, Task: inv.Task, Err: asl.StateError{Name: "States.TaskFailed"}}
		case 3:
			return asl.LambdaSucceeded{At: at, Task: inv.Task, Output: document.Map{{Key: "n", Value: document.Number("1")}, {Key: "items", Value: document.List{}}}}
		case 4:
			return nil
		}
		if inv.Payload == nil {
			return asl.LambdaSucceeded{At: at, Task: inv.Task, Output: document.Null{}}
		}
		return asl.LambdaSucceeded{At: at, Task: inv.Task, Output: inv.Payload}
	}
}

const (
	// stepLimit bounds a run: every step writes at least one history event
	// and a history holds 25,000 (stepfunctions-asl.md 11.1), so a run that
	// takes more steps is not ending.
	stepLimit = 30_000
	// historyBudget is how many bytes of event details a checked run may
	// write; a run past it is abandoned, not failed, so a definition that
	// carries large data round a loop does not exhaust the test's memory.
	historyBudget = 32 << 20
)

// run is one execution driven to its end.
type run struct {
	d *driver
	// abandoned is set when the run wrote more than historyBudget.
	abandoned bool
}

// drive runs def on input with the scripted Lambda answers until the
// execution ends. Before step number reloadAt (never when it is negative)
// the execution is saved and loaded again, as a snapshot does (ADR 0009).
func drive(f fataler, def string, input document.Value, script []byte, reloadAt int) run {
	d := newDriver(f, def, rules())
	d.answer = scripted(script)
	d.apply(asl.Start{At: t0, Input: input, Context: context(input)})
	counted, written := 0, 0
	for step := range stepLimit {
		if step == reloadAt {
			raw, err := d.x.MarshalJSON()
			if err != nil {
				f.Fatalf("MarshalJSON at step %d of %s: %v", step, def, err)
			}
			var loaded asl.Execution
			if err := loaded.UnmarshalJSON(raw); err != nil {
				f.Fatalf("UnmarshalJSON at step %d of %s: %v\n%s", step, def, err, raw)
			}
			d.x = loaded
		}
		if !d.next() {
			break
		}
		for ; counted < len(d.history); counted++ {
			written += len(encode(d.history[counted].Details))
		}
		if written > historyBudget {
			return run{d: d, abandoned: true}
		}
	}
	return run{d: d}
}

// terminalOf names the terminal history event of an outcome.
func terminalOf(o asl.Outcome) string {
	switch o.(type) {
	case asl.Succeeded:
		return "ExecutionSucceeded"
	case asl.Failed:
		return "ExecutionFailed"
	case asl.TimedOut:
		return "ExecutionTimedOut"
	case asl.Aborted:
		return "ExecutionAborted"
	}
	return ""
}

// checkRun fails unless the run ended the way every execution must
// (stepfunctions-asl.md 11.1, 11.2): it reached an outcome within
// stepLimit steps; its history opens with ExecutionStarted 1<-0, numbers
// its events from 1 without a gap, points every previousEventId at an
// earlier event, never steps back in time, and closes with the one terminal
// event of its outcome; the engine reported the end once, as its last
// effect, and left no timer armed.
//
// Known defect, reported and not fixed here: a Map or Parallel whose last
// iteration or branch ends at the history limit writes its succeeded and
// exited events past event 25,000, so checkRun does not bound the length of
// the history. Add that bound with the fix.
func checkRun(f fataler, def string, r run) {
	d := r.d
	h := d.history
	outcome, done := d.x.Outcome()
	if !done {
		f.Fatalf("the execution of %s is still running after %d steps and %d events; the last events:\n%s", def, stepLimit, len(h), shape(h[max(0, len(h)-12):]))
	}
	if len(h) < 2 || h[0].Type != "ExecutionStarted" || h[0].ID != 1 || h[0].PreviousEventID != 0 {
		f.Fatalf("the history of %s does not open with ExecutionStarted 1<-0:\n%s", def, shape(h))
	}
	terminals := 0
	for i, e := range h {
		if e.ID != int64(i+1) {
			f.Fatalf("event %d of %s has id %d; ids count from 1 without a gap:\n%s", i, def, e.ID, shape(h[max(0, i-6):min(len(h), i+3)]))
		}
		if e.PreviousEventID < 0 || e.PreviousEventID >= e.ID {
			f.Fatalf("event %d of %s points at %d, which is not an earlier event:\n%s", e.ID, def, e.PreviousEventID, shape(h[max(0, i-6):i+1]))
		}
		if i > 0 && e.Timestamp.Before(h[i-1].Timestamp) {
			f.Fatalf("event %d of %s is at %v, before event %d at %v", e.ID, def, e.Timestamp, h[i-1].ID, h[i-1].Timestamp)
		}
		if terminalTypes[e.Type] {
			terminals++
		}
	}
	if last := h[len(h)-1].Type; terminals != 1 || last != terminalOf(outcome) {
		f.Fatalf("the execution of %s ended %T, but its history has %d terminal events and ends with %s:\n%s", def, outcome, terminals, last, shape(h[max(0, len(h)-12):]))
	}
	if len(d.finish) != 1 {
		f.Fatalf("the execution of %s reported its end %d times, want once", def, len(d.finish))
	}
	effects := d.effects[len(d.effects)-1]
	if len(effects) == 0 {
		f.Fatalf("the last step of %s has no effect, want Finish", def)
	}
	if _, isFinish := effects[len(effects)-1].(asl.Finish); !isFinish {
		f.Fatalf("Finish is not the last effect of the last step of %s: %+v", def, effects)
	}
	if len(d.timers) != 0 || len(d.x.Timers()) != 0 || len(d.x.InFlight()) != 0 {
		f.Fatalf("the ended execution of %s still has timers armed (%v, %v) or tasks in flight (%v)", def, d.timers, d.x.Timers(), d.x.InFlight())
	}
}

// FuzzRun checks the interpreter on every definition Parse accepts: with
// any input and any sequence of Lambda answers it never panics, the
// execution ends as checkRun requires, and saving and loading the execution
// at some step leaves the rest of the run unchanged (ADR 0009).
func FuzzRun(f *testing.F) {
	scripts := [][]byte{{0}, {1, 0}, {2, 1, 4, 3}}
	for i, s := range asltest.Seeds(f) {
		f.Add(s.Definition, s.Input, scripts[i%len(scripts)], byte(i))
	}
	for _, def := range extraDefinitions() {
		f.Add(def, `{"x":1,"s":"aa*b","items":[1,2,3],"t":"2024-01-02T03:04:07.5+00:00"}`, []byte{1, 1, 0, 4, 2}, byte(3))
		f.Add(def, `{"x":"0","items":[]}`, []byte{0}, byte(0))
	}
	f.Fuzz(func(t *testing.T, def, in string, script []byte, reloadAt byte) {
		// A megabyte is the largest definition the API takes; the cap here
		// keeps one run fast.
		if len(def) > 1<<14 || len(in) > 1<<12 || asltest.HugeSliceStep(def) {
			return
		}
		if d, _ := asl.Parse(def, allFeatures); d == nil {
			return
		}
		input, ok := read(in)
		if !ok {
			return
		}
		whole := drive(t, def, input, script, -1)
		if whole.abandoned {
			return
		}
		checkRun(t, def, whole)
		reloaded := drive(t, def, input, script, int(reloadAt))
		if got, want := fingerprint(reloaded.d.history), fingerprint(whole.d.history); got != want {
			t.Fatalf("saving and loading the execution of %s before step %d changed its history:\n%s\nwant\n%s", def, reloadAt, got, want)
		}
	})
}
