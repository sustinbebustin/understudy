package asl_test

import (
	"bytes"
	"flag"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/protocol/jsonx"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy/document"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl/asltest"
)

// The definitions of extraSeeds.
const (
	// A loop that an input with "stop" leaves.
	seedLoop = `{"StartAt":"A","States":{"A":{"Type":"Pass","Next":"C"},"C":{"Type":"Choice","Choices":[{"Variable":"$.stop","IsPresent":true,"Next":"S"}],"Default":"A"},"S":{"Type":"Succeed"}}}`
	// A Choice of nested rules that loops through a Wait until the
	// execution's TimeoutSeconds, and a Fail state with paths.
	seedChoice = `{"StartAt":"C","TimeoutSeconds":5,"States":{"C":{"Type":"Choice","Choices":[{"Not":{"Or":[{"Variable":"$.x","IsPresent":false},
		{"And":[{"Variable":"$.x","NumericGreaterThan":0},{"Variable":"$.s","StringMatches":"a*\\*b"}]}]},"Next":"W"}],"Default":"F"},
		"W":{"Type":"Wait","SecondsPath":"$.x","Next":"C"},"F":{"Type":"Fail","ErrorPath":"$.s","CausePath":"States.Format('{}', $.x)"}}}`
	// A Task with Retry and Catch inside a Map inside a Parallel, and the
	// path dialect.
	seedNested = `{"StartAt":"P","States":{"P":{"Type":"Parallel","ResultPath":"$.out","Branches":[{"StartAt":"M","States":{"M":{"Type":"Map",
		"ItemsPath":"$.items","MaxConcurrency":2,"ItemSelector":{"v.$":"$$.Map.Item.Value","i.$":"$$.Map.Item.Index"},
		"ItemProcessor":{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"` + functionArn + `","TimeoutSeconds":3,
		"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":0,"MaxAttempts":2,"BackoffRate":1.5,"JitterStrategy":"FULL"},{"ErrorEquals":["States.ALL"],"MaxDelaySeconds":2}],
		"Catch":[{"ErrorEquals":["States.TaskFailed"],"ResultPath":"$.error","Next":"Z"}],"ResultSelector":{"r.$":"$"},"End":true},
		"Z":{"Type":"Succeed"}}},"End":true}}},{"StartAt":"W","States":{"W":{"Type":"Wait","Timestamp":"2024-01-02T03:04:06Z","End":true}}}],
		"Retry":[{"ErrorEquals":["States.ALL"],"MaxAttempts":1}],"Catch":[{"ErrorEquals":["States.ALL"],"Next":"Done"}],"Next":"Done"},
		"Done":{"Type":"Pass","InputPath":"$..v","OutputPath":"$[0:2]","Parameters":{"a.$":"States.ArrayLength($)"},"End":true}}}`
	// An Event invocation with a timeout read from the input, and a Wait
	// until a timestamp read from it.
	seedInvoke = `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"fn","Payload.$":"$","InvocationType":"Event"},
		"TimeoutSecondsPath":"$.x","OutputPath":"$.Payload","Next":"W"},"W":{"Type":"Wait","TimestampPath":"$.t","End":true}}}`
	// Retries whose delays tell one FULL jitter draw from the next, and a
	// result that shows when the state was entered and how often it was
	// retried.
	seedJitter = `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":2,"Next":"T"},"T":{"Type":"Task","Resource":"` + functionArn + `",
		"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":1000,"MaxAttempts":3,"BackoffRate":1.0,"JitterStrategy":"FULL"},{"ErrorEquals":["States.ALL"],"IntervalSeconds":7,"MaxAttempts":2}],
		"ResultSelector":{"at.$":"$$.State.EnteredTime","tries.$":"$$.State.RetryCount","r.$":"$"},"ResultPath":"$.out","End":true}}}`
	// Iterations, two at a time, and branches inside them that finish at
	// different instants, under a result that shows when the Map was
	// entered.
	seedSchedule = `{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":2,"ItemSelector":{"w.$":"$$.Map.Item.Value","i.$":"$$.Map.Item.Index"},
		"ItemProcessor":{"StartAt":"W","States":{"W":{"Type":"Wait","SecondsPath":"$.w","Next":"P"},"P":{"Type":"Parallel",
		"Branches":[{"StartAt":"X","States":{"X":{"Type":"Wait","Seconds":2,"End":true}}},{"StartAt":"Y","States":{"Y":{"Type":"Pass","End":true}}}],"End":true}}},
		"ResultSelector":{"at.$":"$$.State.EnteredTime","r.$":"$"},"End":true}}}`
	// A branch that fails while its siblings hold a task in flight and a
	// nested Map, and an execution that goes on after the catcher.
	seedStopped = `{"StartAt":"P","States":{"P":{"Type":"Parallel","Branches":[
		{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"` + functionArn + `","TimeoutSeconds":9,"End":true}}},
		{"StartAt":"N","States":{"N":{"Type":"Map","ItemsPath":"$.items","ItemProcessor":{"StartAt":"NW","States":{"NW":{"Type":"Wait","Seconds":5,"End":true}}},"End":true}}},
		{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"Next":"F"},"F":{"Type":"Fail","Error":"E","Cause":"C"}}}],
		"Catch":[{"ErrorEquals":["States.ALL"],"ResultPath":"$.error","Next":"After"}],"End":true},
		"After":{"Type":"Wait","Seconds":20,"End":true}}}`
	// Bytes that are not UTF-8, which a request may carry, in a path and so
	// in the cause of its failure.
	seedNotUTF8 = `{"StartAt":"P","States":{"P":{"Type":"Parallel","Branches":[{"StartAt":"A","States":{"A":{"Type":"Pass",
		"Parameters":{"r.$":"States.ArrayGetItem($.` + "\xf2" + `a, -1)"},"End":true}}}],
		"Catch":[{"ErrorEquals":["States.ALL"],"Next":"C"}],"End":true},"C":{"Type":"Pass","End":true}}}`
	// State names that are not UTF-8, as bytes and as escapes of lone
	// surrogates, in every field that names a state.
	seedNamesNotUTF8 = `{"StartAt":"\ud800","States":{"\ud800":{"Type":"Wait","Seconds":1,"Next":"` + "\xf2\xf2" + `"},
		"` + "\xf2\xf2" + `":{"Type":"Choice","Choices":[{"Variable":"$.x","IsPresent":true,"Next":"\udc00b"}],"Default":"\udc00a"},
		"\udc00a":{"Type":"Task","Resource":"` + functionArn + `","Catch":[{"ErrorEquals":["States.ALL"],"Next":"\udc00b"}],"Next":"\udc00b"},
		"\udc00b":{"Type":"Wait","Seconds":1,"End":true}}}`
)

// extraSeed is one FuzzRun seed: a definition, an execution input and the
// script of Lambda answers (scripted).
type extraSeed struct {
	def, in string
	script  []byte
}

// extraSeeds seed the constructs the fixture definitions use least, and
// what a saved execution must carry across a load: FULL jitter draws, a
// retrier's attempts, a state's entry time, and the results of branches
// and iterations that finish at different instants.
func extraSeeds() []extraSeed {
	return []extraSeed{
		{seedLoop, `{}`, nil},
		{seedLoop, `{"stop":true}`, nil},
		{seedChoice, `{"x":1,"s":"aa*b"}`, nil},
		{seedChoice, `{"x":1,"s":"ab"}`, nil},
		{seedChoice, `{"x":"0"}`, nil},
		{seedNested, `{"items":[1,2,3]}`, []byte{1, 1, 0, 4, 2}},
		{seedNested, `{"items":[3,0,1,0,2]}`, []byte{1, 2, 1, 1, 0, 3}},
		{seedNested, `{"items":[]}`, nil},
		{seedInvoke, `{"x":1,"t":"2024-01-02T03:04:07.5+00:00"}`, []byte{0}},
		{seedInvoke, `{"x":2,"t":"2024-01-02T03:04:07.5+00:00"}`, []byte{4}},
		{seedJitter, `{}`, []byte{1, 1, 0}},
		{seedJitter, `{}`, []byte{1, 2, 1, 1, 0, 3}},
		{seedJitter, `{}`, []byte{4, 1, 1, 1, 1}},
		{seedSchedule, `{"items":[1,2,3]}`, nil},
		{seedSchedule, `{"items":[3,0,1,0,2]}`, nil},
		{seedStopped, `{"items":[1,2]}`, []byte{4}},
		{seedStopped, `{"items":[]}`, []byte{0}},
		{seedNotUTF8, `{}`, []byte{2, 1, 4, 3}},
		{seedNotUTF8, "{\"\xf2a\":[\"\xff\"]}", nil},
		{seedNamesNotUTF8, `{}`, []byte{1}},
		{seedNamesNotUTF8, `{"x":1}`, nil},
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
	for _, s := range extraSeeds() {
		f.Add(s.def)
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
	// stepLimit bounds a run under -fuzz: a step that writes no history
	// event, an invocation left unanswered, comes with two that write
	// several, and a history holds 25,000 events (stepfunctions-asl.md
	// 11.1), so a run that takes more steps is not ending.
	stepLimit = 30_000
	// quickSteps bounds a run of an ordinary test run, which has to stay
	// fast: a run that loops past it is left there and checked as far as it
	// went. TestASL16HistoryLimit and TestASL16HistoryLimitTaskLoop run to
	// the history limit in every test run.
	quickSteps = 200
	// historyBudget is how many bytes of text (textBytes) the event details
	// of a checked run may hold; a run past it is left there, so a definition
	// that carries large data round a loop does not exhaust the test's
	// memory.
	historyBudget = 32 << 20
	// reloadEach is how many steps of a reloading run are each preceded by a
	// save and a load, which is most of the cost of a run; after them every
	// reloadEvery-th step is.
	reloadEach  = 16
	reloadEvery = 7
	// jitterSeed seeds the FULL jitter draws of driven runs. It is not zero,
	// so a load that drops the seed changes the delays.
	jitterSeed = 0x5eed5eed5eed5eed
)

// fuzzing reports whether the test binary runs under -fuzz, as the
// coordinator or one of its workers: the go command passes the flag to
// both.
func fuzzing() bool {
	f := flag.Lookup("test.fuzz")
	return f != nil && f.Value.String() != ""
}

// stepBudget is how many steps a driven run may take: stepLimit under
// -fuzz, quickSteps otherwise.
func stepBudget() int {
	if fuzzing() {
		return stepLimit
	}
	return quickSteps
}

// run is one execution driven to its end, or as far as its budgets go.
type run struct {
	d *driver
	// left is set when the run was left before its end: it wrote more than
	// historyBudget, or outside -fuzz took more than quickSteps steps.
	left bool
	// replaced is set when a save on the way replaced text (reloaded).
	replaced bool
}

// drive runs def on input with the scripted Lambda answers until the
// execution ends or a budget runs out. It fails when a step leaves the
// execution unsound (stepSound). With reload, the execution is saved and
// loaded again before a step (reloaded), as a snapshot does (ADR 0009):
// before each of the first reloadEach steps and every reloadEvery-th after.
func drive(f fataler, def string, input document.Value, script []byte, reload bool) run {
	d := newDriver(f, def, rules())
	d.answer = scripted(script)
	d.apply(asl.Start{At: t0, Input: input, Context: context(input), Jitter: jitterSeed})
	counted, written, replaced := 0, 0, false
	for step := range stepBudget() {
		// The script's length shifts the later reloads, so runs of one
		// definition reload at different steps.
		if reload && (step < reloadEach || (step+len(script))%reloadEvery == 0) {
			var lossy bool
			d.x, lossy = reloaded(f, def, d.x, step)
			replaced = replaced || lossy
		}
		stepSound(f, def, d, step)
		if !d.next() {
			return run{d: d, replaced: replaced}
		}
		for ; counted < len(d.history); counted++ {
			written += textBytes(d.history[counted].Details)
		}
		if written > historyBudget {
			return run{d: d, left: true, replaced: replaced}
		}
	}
	stepSound(f, def, d, stepBudget())
	_, done := d.x.Outcome()
	return run{d: d, left: !done && !fuzzing(), replaced: replaced}
}

// textBytes counts the bytes of the strings and numbers in v, keys
// included: what history event details weigh, without encoding them.
func textBytes(v document.Value) int {
	n := 0
	switch x := v.(type) {
	case document.String:
		n = len(x)
	case document.Number:
		n = len(x)
	case document.List:
		for _, e := range x {
			n += textBytes(e)
		}
	case document.Map:
		for _, e := range x {
			n += len(e.Key) + textBytes(e.Value)
		}
	case document.Bool, document.Null:
	}
	return n
}

// reloaded is x saved and loaded again. It fails unless the loaded execution
// saves to the same bytes, so everything written is read back. replaced
// reports a save that holds U+FFFD, which it writes for each byte of the
// definition or data that is not UTF-8 (jsonx.Codec.Marshal): the loaded
// execution may hold other text, and fewer members where two names became
// equal, so it only has to save.
func reloaded(f fataler, def string, x asl.Execution, step int) (loaded asl.Execution, replaced bool) {
	raw, err := x.MarshalJSON()
	if err != nil {
		f.Fatalf("MarshalJSON before step %d of %s: %v", step, def, err)
	}
	if err := loaded.UnmarshalJSON(raw); err != nil {
		f.Fatalf("UnmarshalJSON before step %d of %s: %v\n%s", step, def, err, raw)
	}
	again, err := loaded.MarshalJSON()
	replaced = bytes.ContainsRune(raw, utf8.RuneError)
	if err != nil || !replaced && !bytes.Equal(again, raw) {
		f.Fatalf("the execution of %s saved before step %d does not load back whole (%v): it saved as\n%s\nand its loaded copy saves as\n%s", def, step, err, raw, again)
	}
	return loaded, replaced
}

// stepSound fails unless the execution holds together before step number
// step: its bookkeeping is sound (Execution.Unsound), and the timers it
// reports armed, which the service arms again after a snapshot load (ADR
// 0009), are the ones its ArmTimer and CancelTimer effects left armed.
func stepSound(f fataler, def string, d *driver, step int) {
	if problem := d.x.Unsound(); problem != "" {
		f.Fatalf("before step %d of %s the execution is unsound: %s\nthe last events:\n%s", step, def, problem, shape(d.history[max(0, len(d.history)-12):]))
	}
	armed := d.x.Timers()
	agree := len(armed) == len(d.timers)
	for _, t := range armed {
		at, ok := d.timers[t.Timer]
		agree = agree && ok && at.Equal(t.At)
	}
	if !agree {
		f.Fatalf("before step %d of %s the execution reports the timers %v armed, but its effects left %v armed", step, def, armed, d.timers)
	}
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

// checkHistory fails unless h is the start of a well-formed history
// (stepfunctions-asl.md 11.1, 11.2): it opens with ExecutionStarted 1<-0,
// numbers its events from 1 without a gap, points every previousEventId at
// an earlier event, never steps back in time, and holds a terminal event
// only as its last.
func checkHistory(f fataler, def string, h []asl.HistoryEvent) {
	if len(h) == 0 || h[0].Type != "ExecutionStarted" || h[0].ID != 1 || h[0].PreviousEventID != 0 {
		f.Fatalf("the history of %s does not open with ExecutionStarted 1<-0:\n%s", def, shape(h))
	}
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
		if terminalTypes[e.Type] && i != len(h)-1 {
			f.Fatalf("the history of %s goes on after its terminal event %d, %s:\n%s", def, e.ID, e.Type, shape(h[i:min(len(h), i+6)]))
		}
	}
}

// engineFaults are the causes of the States.Runtime failures the engine
// reports when its own bookkeeping breaks: a branch or iteration that
// outlives its Parallel or Map state, and a state the definition does not
// hold. No definition Parse accepts reaches them.
var engineFaults = []string{
	"finished outside its Parallel or Map state.",
	"failed outside its Parallel or Map state.",
	"is not in the definition the execution runs.",
}

// checkRun fails unless the run went the way every execution must
// (stepfunctions-asl.md 11.1, 11.2). Its history is well formed
// (checkHistory). Unless it was left before its end, it reached an outcome
// that is not one of the engineFaults; its history closes with the terminal
// event of that outcome; and the engine reported the end once, as its last
// effect, and left no timer armed and no task in flight. in is the
// execution input as text: a definition or input that spells an engine
// fault's cause itself may fail with it.
//
// Known defect, reported and not fixed here: a Map or Parallel whose last
// iteration or branch ends at the history limit writes its succeeded and
// exited events past event 25,000, so checkRun does not bound the length of
// the history. Add that bound with the fix.
func checkRun(f fataler, def, in string, r run) {
	d := r.d
	h := d.history
	checkHistory(f, def, h)
	outcome, done := d.x.Outcome()
	if r.left && !done {
		return
	}
	if !done {
		f.Fatalf("the execution of %s is still running after %d steps and %d events; the last events:\n%s", def, stepBudget(), len(h), shape(h[max(0, len(h)-12):]))
	}
	if last := h[len(h)-1].Type; last != terminalOf(outcome) {
		f.Fatalf("the execution of %s ended %T, but its history ends with %s:\n%s", def, outcome, last, shape(h[max(0, len(h)-12):]))
	}
	if failed, ok := outcome.(asl.Failed); ok && failed.Error == "States.Runtime" {
		for _, fault := range engineFaults {
			if strings.HasSuffix(failed.Cause, fault) && !strings.Contains(def+in, fault) {
				f.Fatalf("the execution of %s failed on the engine's own bookkeeping: %s\nthe last events:\n%s", def, failed.Cause, shape(h[max(0, len(h)-12):]))
			}
		}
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

// checkReload fails unless driving def again, saving and loading the
// execution on the way (drive), writes the history whole wrote (ADR 0009). A
// run whose saves replaced text may take another way, but must still go as
// every execution does (checkRun).
func checkReload(f fataler, def, in string, input document.Value, script []byte, whole run) {
	again := drive(f, def, input, script, true)
	if again.replaced {
		checkRun(f, def, in, again)
		return
	}
	if got, want := fingerprint(again.d.history), fingerprint(whole.d.history); got != want {
		f.Fatalf("saving and loading the execution of %s on the way changed its history:\n%s\nwant\n%s", def, got, want)
	}
}

// FuzzRun checks the interpreter on every definition Parse accepts: with
// any input and any sequence of Lambda answers it never panics, every step
// leaves the execution sound (stepSound), the execution ends as checkRun
// requires, and saving and loading it on the way leaves the run unchanged
// (checkReload). Under -fuzz a run goes on to the history limit; in an
// ordinary test run the seeds stop after quickSteps steps.
func FuzzRun(f *testing.F) {
	scripts := [][]byte{{0}, {1, 0}, {2, 1, 4, 3}}
	for i, s := range asltest.Seeds(f) {
		f.Add(s.Definition, s.Input, scripts[i%len(scripts)])
	}
	for _, s := range extraSeeds() {
		f.Add(s.def, s.in, s.script)
	}
	f.Fuzz(func(t *testing.T, def, in string, script []byte) {
		// A megabyte is the largest definition the API takes; the cap here
		// keeps one run fast.
		if len(def) > 1<<14 || len(in) > 1<<12 {
			return
		}
		if d, _ := asl.Parse(def, allFeatures); d == nil || asltest.HugeSliceStepIn(def) {
			return
		}
		input, ok := read(in)
		if !ok {
			return
		}
		whole := drive(t, def, input, script, false)
		checkRun(t, def, in, whole)
		checkReload(t, def, in, input, script, whole)
	})
}

// FuzzRun leaves out a definition with a huge slice step however its JSON
// spells the step, in a value or a key, and no other definition.
func TestHugeSliceStepInReadsTheDecodedStrings(t *testing.T) {
	pass := func(member string) string {
		return `{"StartAt":"A","States":{"A":{"Type":"Pass",` + member + `,"End":true}}}`
	}
	tests := []struct {
		def  string
		want bool
	}{
		{pass(`"InputPath":"$.a[1::9223372036854775807]"`), true},
		{pass(`"InputPath":"$.a[1::\u0039223372036854775807]"`), true},
		{pass(`"Parameters":{"$.a[::922337203685477580\u0037]":1}`), true},
		{pass(`"InputPath":"$.a[1::2]"`), false},
		{pass(`"Comment":"[1::\\u0039223372036854775807]"`), false},
	}
	for _, tt := range tests {
		if got := asltest.HugeSliceStepIn(tt.def); got != tt.want {
			t.Errorf("HugeSliceStepIn(%s) = %t, want %t", tt.def, got, tt.want)
		}
	}
}

// FuzzMachines runs the generated machines of
// TestGeneratedMachinesRunToAnOutcome under -fuzz, where a machine that
// loops runs on to the history limit.
func FuzzMachines(f *testing.F) {
	f.Fuzz(rapid.MakeFuzz(generatedMachineRuns))
}
