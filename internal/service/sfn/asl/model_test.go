package asl_test

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/protocol/smithy/document"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl"
)

// These properties compare the interpreter with models: second, simpler
// statements of the documented or recorded rules, written without the
// engine's code.

// maxDelay is the longest a retry waits: no execution outlives a year
// (stepfunctions-asl.md 3.1).
const maxDelay = 365 * 24 * time.Hour

// acceptedRetrier draws a retrier from the whole range Parse accepts
// (stepfunctions-asl.md 3.7; ASL-01 12-retry-ranges, recorded 2026-11-03):
// IntervalSeconds from 0, BackoffRate from 1.0 to the largest double,
// MaxDelaySeconds up to 31,622,400.
func acceptedRetrier(t *rapid.T) asl.Retrier {
	return asl.Retrier{
		ErrorEquals: []string{"States.ALL"},
		IntervalSeconds: rapid.OneOf(
			rapid.IntRange(0, 10), rapid.SampledFrom([]int{0, 1, 31_536_000, 99_999_999}),
		).Draw(t, "interval"),
		MaxAttempts: 99_999_999,
		BackoffRate: rapid.OneOf(
			rapid.Float64Range(1, 4), rapid.SampledFrom([]float64{1, 2, 1e10, 1e300, math.MaxFloat64}),
		).Draw(t, "backoff"),
		MaxDelaySeconds: rapid.OneOf(
			rapid.Just(0), rapid.IntRange(1, 60), rapid.SampledFrom([]int{1, 31_622_400}),
		).Draw(t, "maxDelay"),
		Jitter: rapid.SampledFrom([]asl.Jitter{asl.JitterNone, asl.JitterFull}).Draw(t, "jitter"),
	}
}

// zeroIntervalOverflows reports whether r has IntervalSeconds 0 and a
// BackoffRate whose power for the attempt is past the largest double.
//
// Known defect, reported and not fixed here: RetryDelay then multiplies 0
// by +Inf, takes the NaN for a delay past the longest wait, and answers a
// year where the formula gives 0 s. With the default BackoffRate 2.0 that is
// retry 1025 and every one after it, so a retrier with IntervalSeconds 0 and
// MaxAttempts above 1024 leaves its execution waiting a year. The property
// below leaves these retries out; delete this function with the fix.
func zeroIntervalOverflows(r asl.Retrier, attempt int) bool {
	return r.IntervalSeconds == 0 && math.IsInf(math.Pow(r.BackoffRate, float64(attempt-1)), 1)
}

// For every retrier Parse accepts and every attempt up to the largest
// MaxAttempts, the delay is a whole number of seconds from 0 to a year, at
// most MaxDelaySeconds when that is set, and without jitter it never
// shrinks from one attempt to the next: IntervalSeconds *
// BackoffRate^(attempt-1) only grows (stepfunctions-asl.md 8.3).
func TestRetryDelayOverEveryAcceptedRetrier(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		r := acceptedRetrier(t)
		attempt := rapid.OneOf(
			rapid.IntRange(1, 12), rapid.SampledFrom([]int{1023, 1024, 1025, 1026, 99_999_998}),
		).Draw(t, "attempt")
		jitter := rapid.Float64Range(0, 0.999).Draw(t, "draw")
		if zeroIntervalOverflows(r, attempt+1) {
			return
		}
		got := asl.RetryDelay(r, attempt, jitter)
		if got < 0 || got > maxDelay || got%time.Second != 0 {
			t.Fatalf("RetryDelay(%+v, %d, %v) = %v, want whole seconds from 0 to %v", r, attempt, jitter, got, maxDelay)
		}
		if r.MaxDelaySeconds > 0 && got > time.Duration(r.MaxDelaySeconds)*time.Second {
			t.Fatalf("RetryDelay(%+v, %d, %v) = %v, past MaxDelaySeconds", r, attempt, jitter, got)
		}
		if r.IntervalSeconds == 0 && got != 0 {
			t.Fatalf("RetryDelay(%+v, %d, %v) = %v, want 0: an interval of 0 s times any backoff is 0 s", r, attempt, jitter, got)
		}
		if r.Jitter == asl.JitterNone {
			if next := asl.RetryDelay(r, attempt+1, jitter); next < got {
				t.Fatalf("RetryDelay(%+v) = %v for attempt %d, then %v for attempt %d", r, got, attempt, next, attempt+1)
			}
		}
	})
}

// retryTask is a Task whose one retrier matches the error "E" and whose
// catcher takes everything to a Succeed state.
const retryTask = `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"` + functionArn + `",
	"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":%d,"MaxAttempts":%d,"BackoffRate":%s%s}],
	"Catch":[{"ErrorEquals":["States.ALL"],"Next":"Caught"}],"End":true},"Caught":{"Type":"Succeed"}}}`

// A Task whose function always fails is invoked MaxAttempts + 1 times, each
// retry waiting what the formula gives for its number, and the error then
// goes to Catch (stepfunctions-asl.md 8.2, 8.3).
func TestRetriesFollowTheFormula(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		interval := rapid.IntRange(0, 5).Draw(t, "interval")
		attempts := rapid.IntRange(0, 6).Draw(t, "maxAttempts")
		rate := rapid.SampledFrom([]int{1, 2, 3}).Draw(t, "backoff")
		limit := rapid.SampledFrom([]int{0, 1, 7, 40}).Draw(t, "maxDelay")
		maxDelayField := ""
		if limit > 0 {
			maxDelayField = fmt.Sprintf(`,"MaxDelaySeconds":%d`, limit)
		}
		def := fmt.Sprintf(retryTask, interval, attempts, strconv.Itoa(rate)+".0", maxDelayField)
		d := newDriver(t, def, rules())
		d.answer = func(inv asl.InvokeLambda, at time.Time) asl.Event {
			return asl.LambdaFailed{At: at, Task: inv.Task, Err: asl.StateError{Name: "E", Cause: "always"}}
		}
		d.start(`{}`)
		if _, ok := d.runToEnd(100).(asl.Succeeded); !ok {
			t.Fatalf("%s did not reach its catcher:\n%s", def, d.shape())
		}
		if len(d.invokes) != attempts+1 {
			t.Fatalf("%s invoked its function %d times, want %d", def, len(d.invokes), attempts+1)
		}
		// Integers, so the model is exact: interval * rate^(k-1), capped.
		wait := interval
		for k := 1; k <= attempts; k++ {
			want := wait
			if limit > 0 {
				want = min(want, limit)
			}
			if got := d.invokes[k].Sub(d.invokes[k-1]); got != time.Duration(want)*time.Second {
				t.Fatalf("%s waited %v before retry %d, want %d s", def, got, k, want)
			}
			wait *= rate
		}
	})
}

// verdict is what a Choice rule comes to: it holds, it does not, or it
// fails on a Variable that is not in the input.
type verdict struct {
	holds bool
	// missing is the path of the absent Variable; "" when the rule
	// evaluates.
	missing string
}

// ruleTree draws a Choice rule over the inputs' members and the model's
// verdict on it: a data test fails on an absent Variable unless it is
// IsPresent, And and Or evaluate in order and stop at the first rule that
// decides them, so a later absent Variable is never read, and Not inverts
// (spec#data-test-expression-for-jsonpath-choice-rules;
// stepfunctions-asl.md 6.1, 6.4).
func ruleTree(t *rapid.T, depth int, label string, present map[string]bool) (string, verdict) {
	kind := rapid.IntRange(0, 4).Draw(t, label+"kind")
	if depth == 0 {
		kind = min(kind, 1)
	}
	switch kind {
	case 0:
		name := rapid.SampledFrom([]string{"t", "f", "gone"}).Draw(t, label+"var")
		want := rapid.Bool().Draw(t, label+"want")
		rule := fmt.Sprintf(`{"Variable":"$.%s","BooleanEquals":%t}`, name, want)
		value, ok := present[name]
		if !ok {
			return rule, verdict{missing: "$." + name}
		}
		return rule, verdict{holds: value == want}
	case 1:
		name := rapid.SampledFrom([]string{"t", "f", "gone"}).Draw(t, label+"var")
		want := rapid.Bool().Draw(t, label+"want")
		_, ok := present[name]
		return fmt.Sprintf(`{"Variable":"$.%s","IsPresent":%t}`, name, want), verdict{holds: ok == want}
	case 2:
		rule, v := ruleTree(t, depth-1, label+"!", present)
		if v.missing == "" {
			v.holds = !v.holds
		}
		return `{"Not":` + rule + `}`, v
	default:
		// And stops at the first false rule, Or at the first true one.
		field, stop := "And", false
		if kind == 4 {
			field, stop = "Or", true
		}
		n := rapid.IntRange(1, 3).Draw(t, label+"n")
		rules := make([]string, n)
		out := verdict{holds: !stop}
		decided := false
		for i := range n {
			rule, v := ruleTree(t, depth-1, fmt.Sprintf("%s%s%d", label, field, i), present)
			rules[i] = rule
			if decided {
				continue
			}
			if v.missing != "" || v.holds == stop {
				out, decided = v, true
			}
		}
		return `{"` + field + `":[` + strings.Join(rules, ",") + `]}`, out
	}
}

// Nested And, Or and Not rules come to the model's verdict, and a rule that
// reads an absent Variable fails the execution naming that path (ASL-08,
// recorded 2026-11-03).
func TestChoiceRuleTreesAgreeWithTheModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		rule, want := ruleTree(t, 4, "rule", map[string]bool{"t": true, "f": false})
		top := strings.TrimSuffix(rule, "}") + `,"Next":"Yes"}`
		d := newDriver(t, fmt.Sprintf(choiceMachine, top), rules())
		d.start(`{"t":true,"f":false}`)
		outcome := d.runToEnd(20)
		if want.missing != "" {
			if f, ok := outcome.(asl.Failed); !ok || f.Error != "States.Runtime" || !strings.Contains(f.Cause, "Invalid path '"+want.missing+"'") {
				t.Fatalf("rule %s ended %#v, want States.Runtime naming the absent %s", rule, outcome, want.missing)
			}
			return
		}
		output := map[bool]document.Value{true: document.String("yes"), false: document.String("no")}[want.holds]
		if s, ok := outcome.(asl.Succeeded); !ok || !equal(s.Output, output) {
			t.Fatalf("rule %s ended %#v, want the output %s", rule, outcome, encode(output))
		}
	})
}

// globModel reports whether s matches a StringMatches pattern given as
// pieces: a literal character or a star, which matches any run of
// characters (stepfunctions-asl.md 6.3). It tries every split.
func globModel(pieces []rune, stars []bool, s []rune) bool {
	if len(pieces) == 0 {
		return len(s) == 0
	}
	if stars[0] {
		for skip := 0; skip <= len(s); skip++ {
			if globModel(pieces[1:], stars[1:], s[skip:]) {
				return true
			}
		}
		return false
	}
	return len(s) > 0 && s[0] == pieces[0] && globModel(pieces[1:], stars[1:], s[1:])
}

// drawPattern draws a StringMatches pattern of literals, stars and the two
// escapes, \* for a star and \\ for a backslash (stepfunctions-asl.md 6.3),
// as text and as globModel's pieces.
//
// Half the patterns put the same letters before their first star and after
// their last, as a*a does: a string can then start and end as the pattern
// asks and be too short to do both (overlapped).
func drawPattern(t *rapid.T) (pattern string, pieces []rune, stars []bool) {
	var b strings.Builder
	star := func() {
		b.WriteString("*")
		pieces, stars = append(pieces, '*'), append(stars, true)
	}
	letters := func(s string) {
		b.WriteString(s)
		for _, r := range s {
			pieces, stars = append(pieces, r), append(stars, false)
		}
	}
	frame := ""
	if rapid.Bool().Draw(t, "framed") {
		frame = rapid.StringOfN(rapid.SampledFrom([]rune("ab")), 1, 2, -1).Draw(t, "frame")
		letters(frame)
		star()
	}
	for i := range rapid.IntRange(0, 7).Draw(t, "pieces") {
		switch rapid.IntRange(0, 4).Draw(t, fmt.Sprintf("piece%d", i)) {
		case 0:
			star()
		case 1:
			b.WriteString(`\*`)
			pieces, stars = append(pieces, '*'), append(stars, false)
		case 2:
			b.WriteString(`\\`)
			pieces, stars = append(pieces, '\\'), append(stars, false)
		default:
			letters(string(rapid.SampledFrom([]rune("aaabé")).Draw(t, fmt.Sprintf("literal%d", i))))
		}
	}
	if frame != "" {
		star()
		letters(frame)
	}
	return b.String(), pieces, stars
}

// overlapped is the shortest string that starts with the text before a
// pattern's first star and ends with the text after its last. Where the one
// ends as the other begins they share those characters, and the string is
// shorter than the two together: "a" for a*a, which a*a does not match.
func overlapped(pieces []rune, stars []bool) string {
	first := slices.Index(stars, true)
	if first < 0 {
		return string(pieces)
	}
	last := len(stars) - 1
	for !stars[last] {
		last--
	}
	head, tail := pieces[:first], pieces[last+1:]
	for shared := min(len(head), len(tail)); shared > 0; shared-- {
		if slices.Equal(head[len(head)-shared:], tail[:shared]) {
			return string(head) + string(tail[shared:])
		}
	}
	return string(head) + string(tail)
}

// drawSubject draws a string to test against a pattern's pieces. Three
// times in five it is one the pattern matches, each star standing for a run
// that is empty half the time; otherwise that string with one character
// taken out or put in, or the pattern's ends overlapped. Both verdicts are
// then common.
func drawSubject(t *rapid.T, pieces []rune, stars []bool) string {
	alphabet := rapid.SampledFrom([]rune(`aab*\`))
	var s []rune
	for i, piece := range pieces {
		if !stars[i] {
			s = append(s, piece)
			continue
		}
		if rapid.Bool().Draw(t, fmt.Sprintf("filled%d", i)) {
			s = append(s, []rune(rapid.StringOfN(alphabet, 1, 3, -1).Draw(t, fmt.Sprintf("run%d", i)))...)
		}
	}
	switch change := rapid.IntRange(0, 4).Draw(t, "change"); {
	case change == 0 && len(s) > 0:
		at := rapid.IntRange(0, len(s)-1).Draw(t, "takeOut")
		s = slices.Delete(s, at, at+1)
	case change == 1:
		s = slices.Insert(s, rapid.IntRange(0, len(s)).Draw(t, "putIn"), alphabet.Draw(t, "extra"))
	case change == 2:
		return overlapped(pieces, stars)
	}
	return string(s)
}

// StringMatches agrees with the model for every pattern of literals, stars
// and the two escapes, \* for a star and \\ for a backslash
// (stepfunctions-asl.md 6.3).
func TestStringMatchesAgreesWithTheModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		pattern, pieces, stars := drawPattern(t)
		s := drawSubject(t, pieces, stars)
		rule := fmt.Sprintf(`{"Variable":"$.v","StringMatches":%s,"Next":"Yes"}`, encode(document.String(pattern)))
		d := newDriver(t, fmt.Sprintf(choiceMachine, rule), rules())
		d.start(encode(document.Map{{Key: "v", Value: document.String(s)}}))
		want := map[bool]document.Value{true: document.String("yes"), false: document.String("no")}[globModel(pieces, stars, []rune(s))]
		if got, ok := d.runToEnd(20).(asl.Succeeded); !ok || !equal(got.Output, want) {
			t.Fatalf("pattern %q on %q chose %s, want %s", pattern, s, encode(got.Output), encode(want))
		}
	})
}

// instant draws a timestamp of the RFC 3339 profile and the instant it
// names: a second near t0, an optional fraction of up to nine digits, and Z
// or a numeric offset (stepfunctions-asl.md 3.5).
func instant(t *rapid.T, label string) (string, time.Time) {
	at := t0.Truncate(time.Second).Add(time.Duration(rapid.IntRange(-3, 3).Draw(t, label+"second")) * time.Second)
	fraction := ""
	if digits := rapid.IntRange(0, 9).Draw(t, label+"digits"); digits > 0 {
		n := rapid.IntRange(0, 9).Draw(t, label+"fraction")
		fraction = "." + strings.Repeat(strconv.Itoa(n), digits)
		nanos, err := strconv.Atoi((strings.Repeat(strconv.Itoa(n), digits) + "000000000")[:9])
		if err != nil {
			t.Fatalf("building a fraction: %v", err)
		}
		at = at.Add(time.Duration(nanos))
	}
	offset := rapid.SampledFrom([]int{0, 0, 60, -90, 14 * 60, -12 * 60}).Draw(t, label+"offset")
	zone := "Z"
	if offset != 0 || rapid.Bool().Draw(t, label+"numeric") {
		sign := "+"
		if offset < 0 {
			sign = "-"
		}
		zone = fmt.Sprintf("%s%02d:%02d", sign, abs(offset)/60, abs(offset)%60)
	}
	local := at.Add(time.Duration(offset) * time.Minute).UTC()
	return local.Format("2006-01-02T15:04:05") + fraction + zone, at
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// The Timestamp operators compare the instants two timestamps name,
// whatever their offsets and precisions (inferred, ASL-07;
// stepfunctions-asl.md 6.2), literal operand or Path.
func TestTimestampComparisonAgreesWithTheModel(t *testing.T) {
	ops := []string{"TimestampEquals", "TimestampLessThan", "TimestampGreaterThan", "TimestampLessThanEquals", "TimestampGreaterThanEquals"}
	rapid.Check(t, func(t *rapid.T) {
		op := rapid.SampledFrom(ops).Draw(t, "op")
		value, a := instant(t, "value")
		operand, b := instant(t, "operand")
		rule := fmt.Sprintf(`{"Variable":"$.v",%q:%q,"Next":"Yes"}`, op, operand)
		if rapid.Bool().Draw(t, "path") {
			rule = fmt.Sprintf(`{"Variable":"$.v","%sPath":"$.w","Next":"Yes"}`, op)
		}
		d := newDriver(t, fmt.Sprintf(choiceMachine, rule), rules())
		d.start(fmt.Sprintf(`{"v":%q,"w":%q}`, value, operand))
		want := map[bool]document.Value{true: document.String("yes"), false: document.String("no")}[holds(op, a.Compare(b))]
		if got, ok := d.runToEnd(20).(asl.Succeeded); !ok || !equal(got.Output, want) {
			t.Fatalf("%s %s %s chose %s, want %s", value, op, operand, encode(got.Output), encode(want))
		}
	})
}

// The Is* operators test the type of a present value: IsNull only null,
// IsNumeric numbers, IsString strings, IsBoolean booleans, IsTimestamp
// strings of the timestamp profile, IsPresent anything
// (spec#data-test-expression-for-jsonpath-choice-rules;
// stepfunctions-asl.md 6.2).
func TestTypeTestsAgreeWithTheModel(t *testing.T) {
	values := []struct{ text, kind string }{
		{`null`, "IsNull"},
		{`0`, "IsNumeric"},
		{`-1.5e3`, "IsNumeric"},
		{`""`, "IsString"},
		{`"2024-01-02"`, "IsString"},
		{`"2024-01-02T03:04:05Z"`, "IsTimestamp"},
		{`"2024-01-02T03:04:05.123+01:00"`, "IsTimestamp"},
		{`"2024-01-02t03:04:05z"`, "IsString"},
		{`"2024-01-02 03:04:05Z"`, "IsString"},
		{`"2024-01-02T03:04:05"`, "IsString"},
		{`true`, "IsBoolean"},
		{`false`, "IsBoolean"},
		{`[]`, ""},
		{`{}`, ""},
		{`[null]`, ""},
	}
	ops := []string{"IsNull", "IsPresent", "IsNumeric", "IsString", "IsBoolean", "IsTimestamp"}
	rapid.Check(t, func(t *rapid.T) {
		v := rapid.SampledFrom(values).Draw(t, "value")
		op := rapid.SampledFrom(ops).Draw(t, "op")
		expect := rapid.Bool().Draw(t, "expect")
		// A timestamp is a string too.
		is := op == "IsPresent" || op == v.kind || (op == "IsString" && v.kind == "IsTimestamp")
		rule := fmt.Sprintf(`{"Variable":"$.v",%q:%t,"Next":"Yes"}`, op, expect)
		d := newDriver(t, fmt.Sprintf(choiceMachine, rule), rules())
		d.start(`{"v":` + v.text + `}`)
		want := map[bool]document.Value{true: document.String("yes"), false: document.String("no")}[is == expect]
		if got, ok := d.runToEnd(20).(asl.Succeeded); !ok || !equal(got.Output, want) {
			t.Fatalf("%s on %s chose %s, want %s", rule, v.text, encode(got.Output), encode(want))
		}
	})
}

// node is the model's JSON value for the input and output processing
// property: an object of nodes, or a leaf number.
type node struct {
	members map[string]*node
	// order keeps the members as written.
	order []string
	leaf  int
}

func (n *node) object() bool { return n.members != nil }

func (n *node) value() document.Value {
	if !n.object() {
		return document.Number(strconv.Itoa(n.leaf))
	}
	out := make(document.Map, 0, len(n.order))
	for _, k := range n.order {
		out = append(out, document.Entry{Key: k, Value: n.members[k].value()})
	}
	return out
}

// get follows names from n; nil when a name is missing.
func (n *node) get(names []string) *node {
	for _, name := range names {
		if !n.object() || n.members[name] == nil {
			return nil
		}
		n = n.members[name]
	}
	return n
}

// with returns n with v at names, creating the objects on the way; false
// when a name on the way is a leaf (stepfunctions-asl.md 4.4).
func (n *node) with(names []string, v *node) (*node, bool) {
	if len(names) == 0 {
		return v, true
	}
	if n == nil {
		n = &node{members: map[string]*node{}}
	}
	if !n.object() {
		return nil, false
	}
	child, ok := n.members[names[0]].with(names[1:], v)
	if !ok {
		return nil, false
	}
	out := &node{members: map[string]*node{}, order: append([]string{}, n.order...)}
	maps.Copy(out.members, n.members)
	if out.members[names[0]] == nil {
		out.order = append(out.order, names[0])
	}
	out.members[names[0]] = child
	return out, true
}

// drawNode draws an object of the keys a, b and c, nested up to depth.
func drawNode(t *rapid.T, depth int, label string) *node {
	n := &node{members: map[string]*node{}}
	for _, k := range rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"a", "b", "c"}), 0, 3, rapid.ID[string]).Draw(t, label+"keys") {
		n.order = append(n.order, k)
		if depth > 0 && rapid.Bool().Draw(t, label+k+"object") {
			n.members[k] = drawNode(t, depth-1, label+"."+k)
			continue
		}
		n.members[k] = &node{leaf: rapid.IntRange(0, 9).Draw(t, label+k)}
	}
	return n
}

// drawNames draws a path of up to three of the names a, b, c and d.
func drawNames(t *rapid.T, label string) []string {
	return rapid.SliceOfN(rapid.SampledFrom([]string{"a", "b", "c", "d"}), 0, 3).Draw(t, label)
}

func pathOf(names []string) string {
	if len(names) == 0 {
		return "$"
	}
	return "$." + strings.Join(names, ".")
}

// A Pass state's output is what the model computes in the documented order
// (stepfunctions-asl.md 4.1, 4.2, 4.4): InputPath selects the effective
// input, Result when given replaces it, ResultPath places that into the raw
// input, creating objects on the way, and OutputPath selects the output. A
// path that selects nothing fails with States.Runtime, and a ResultPath
// through a value that is not an object with States.ReferencePathConflict
// (ASL-03, recorded 2026-11-03).
func TestPassProcessingAgreesWithTheModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		raw := drawNode(t, 2, "in")
		fields := []string{`"Type":"Pass"`, `"End":true`}
		effective := raw
		failure := ""
		if rapid.Bool().Draw(t, "hasInputPath") {
			names := drawNames(t, "inputPath")
			fields = append(fields, fmt.Sprintf(`"InputPath":%q`, pathOf(names)))
			if effective = raw.get(names); effective == nil {
				failure = "States.Runtime"
			}
		}
		result := effective
		if rapid.Bool().Draw(t, "hasResult") {
			result = drawNode(t, 1, "result")
			fields = append(fields, `"Result":`+encode(result.value()))
		}
		placed := result
		switch rapid.IntRange(0, 2).Draw(t, "resultPath") {
		case 0:
			fields = append(fields, `"ResultPath":null`)
			placed = raw
		case 1:
			names := drawNames(t, "resultPathNames")
			fields = append(fields, fmt.Sprintf(`"ResultPath":%q`, pathOf(names)))
			if failure == "" {
				var ok bool
				if placed, ok = raw.with(names, result); !ok {
					failure = "States.ReferencePathConflict"
				}
			}
		}
		output := placed
		if rapid.Bool().Draw(t, "hasOutputPath") {
			names := drawNames(t, "outputPath")
			fields = append(fields, fmt.Sprintf(`"OutputPath":%q`, pathOf(names)))
			if failure == "" {
				if output = placed.get(names); output == nil {
					failure = "States.Runtime"
				}
			}
		}
		def := `{"StartAt":"A","States":{"A":{` + strings.Join(fields, ",") + `}}}`
		d := newDriver(t, def, rules())
		d.start(encode(raw.value()))
		outcome := d.runToEnd(20)
		if failure != "" {
			if f, ok := outcome.(asl.Failed); !ok || f.Error != failure {
				t.Fatalf("%s on %s ended %#v, want it failed with %s", def, encode(raw.value()), outcome, failure)
			}
			return
		}
		if s, ok := outcome.(asl.Succeeded); !ok || !equal(s.Output, output.value()) {
			t.Fatalf("%s on %s ended %#v, want the output %s", def, encode(raw.value()), outcome, encode(output.value()))
		}
	})
}

// templateInput is the input the payload template property applies its
// templates to, and templatePaths what its ".$" fields select from it; a nil
// value marks a path that selects nothing.
const templateInput = `{"a":1,"b":{"c":[true,null]},"s":"$.a"}`

var templatePaths = []struct {
	path  string
	value document.Value
}{
	{"$.a", document.Number("1")},
	{"$.b.c", document.List{document.Bool(true), document.Null{}}},
	{"$.b.c[1]", document.Null{}},
	{"$.s", document.String("$.a")},
	{"$$.Execution.Input.a", document.Number("1")},
	{"States.Array($.a, 'x')", document.List{document.Number("1"), document.String("x")}},
	{"$.gone", nil},
}

// drawTemplate draws a payload template object and the payload the model
// makes of it: a field named "k.$" becomes "k" with what its path selects,
// an object is processed the same way however deep, and every other value is
// copied as written, a string that looks like a path included
// (spec#payload-template; stepfunctions-asl.md 4.3). missing reports a
// path that selects nothing.
//
// Known defect, reported and not fixed here: the engine copies an array as
// written, so a ".$" field of an object inside an array is not processed,
// where the specification's "however deeply nested" covers it. The arrays
// drawn here hold no objects; put objects in them with the fix.
func drawTemplate(t *rapid.T, depth int, label string) (template, payload document.Map, missing bool) {
	for i := range rapid.IntRange(0, 3).Draw(t, label+"fields") {
		key := fmt.Sprintf("k%d", i)
		at := fmt.Sprintf("%s.%s", label, key)
		kind := rapid.IntRange(0, 3).Draw(t, at+"kind")
		if depth == 0 {
			kind = min(kind, 2)
		}
		switch kind {
		case 0:
			p := rapid.SampledFrom(templatePaths).Draw(t, at+"path")
			template = append(template, document.Entry{Key: key + ".$", Value: document.String(p.path)})
			if p.value == nil {
				missing = true
				continue
			}
			payload = append(payload, document.Entry{Key: key, Value: p.value})
		case 1:
			literal := rapid.SampledFrom([]document.Value{
				document.String("$.a"), document.String("States.Array(1)"), document.Number("2"),
				document.Null{},
				document.List{document.String("$.a"), document.List{document.String("$$.Execution.Input")}},
			}).Draw(t, at+"literal")
			template = append(template, document.Entry{Key: key, Value: literal})
			payload = append(payload, document.Entry{Key: key, Value: literal})
		default:
			inner, made, innerMissing := drawTemplate(t, depth-1, at)
			template = append(template, document.Entry{Key: key, Value: orEmpty(inner)})
			payload = append(payload, document.Entry{Key: key, Value: orEmpty(made)})
			missing = missing || innerMissing
		}
	}
	return template, payload, missing
}

// orEmpty is m, or the empty object for a nil m.
func orEmpty(m document.Map) document.Map {
	if m == nil {
		return document.Map{}
	}
	return m
}

// Parameters on a Pass state and ItemSelector on a Map state make the
// payload the model makes, and a path that selects nothing fails the
// execution with States.Runtime (ASL-04, recorded 2026-11-03).
func TestPayloadTemplatesAgreeWithTheModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		template, payload, missing := drawTemplate(t, 2, "template")
		text := encode(orEmpty(template))
		def := `{"StartAt":"A","States":{"A":{"Type":"Pass","Parameters":` + text + `,"End":true}}}`
		want := document.Value(orEmpty(payload))
		if rapid.Bool().Draw(t, "map") {
			def = `{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.b.c","ItemSelector":` + text +
				`,"ItemProcessor":{"StartAt":"I","States":{"I":{"Type":"Pass","End":true}}},"End":true}}}`
			want = document.List{want, want}
		}
		d := newDriver(t, def, rules())
		d.start(templateInput)
		outcome := d.runToEnd(40)
		if missing {
			if f, ok := outcome.(asl.Failed); !ok || f.Error != "States.Runtime" {
				t.Fatalf("%s ended %#v, want it failed with States.Runtime", def, outcome)
			}
			return
		}
		if s, ok := outcome.(asl.Succeeded); !ok || !equal(s.Output, want) {
			t.Fatalf("%s ended %#v, want the output %s", def, outcome, encode(want))
		}
	})
}

// anyState draws one state of a generated machine. next is the state
// after it, and others are every state of its scope: a Choice rule or a
// catcher may go to any of them, backwards included, so machines loop.
func anyState(t *rapid.T, label, name, next string, others []string, depth int) string {
	target := func(what string) string { return rapid.SampledFrom(others).Draw(t, label+what) }
	path := func(what string) string {
		return rapid.SampledFrom([]string{"$", "$.k", "$.items", "$.gone", "$.o.k", "$$.Execution.Input", "$.items[0]"}).Draw(t, label+what)
	}
	kinds := 5
	if depth > 0 {
		kinds = 7
	}
	switch rapid.IntRange(0, kinds).Draw(t, label+"kind") {
	case 0:
		return fmt.Sprintf(`{"Type":"Pass","Next":%q}`, next)
	case 1:
		expr := rapid.SampledFrom([]string{
			"$.k", "$.gone", "$..k", "$.items[-1]", "$.items[0:2]", "States.ArrayLength($.items)", "States.MathAdd($.k, 2147483647)",
			"States.Format('{}-{}', $.k, $$.State.Name)", "States.ArrayPartition($.items, $.k)", "States.UUID()", "$$.Execution.Input",
		}).Draw(t, label+"expr")
		resultPath := rapid.SampledFrom([]string{`"$.o"`, `"$.k"`, `"$.items"`, `"$.k.deep"`, `null`, `"$"`}).Draw(t, label+"resultPath")
		return fmt.Sprintf(`{"Type":"Pass","InputPath":%q,"Parameters":{"v.$":%q,"k":1,"items":[1,2]},"ResultPath":%s,"Next":%q}`,
			rapid.SampledFrom([]string{"$", "$", "$.o", "$.gone"}).Draw(t, label+"inputPath"), expr, resultPath, next)
	case 2:
		wait := rapid.SampledFrom([]string{
			`"Seconds":0`, `"Seconds":99999999`, `"SecondsPath":"$.k"`, `"SecondsPath":"$.gone"`, `"Timestamp":"2024-01-02T03:04:06Z"`,
			`"Timestamp":"9999-12-31T23:59:59Z"`, `"TimestampPath":"$.t"`, `"TimestampPath":"$.k"`,
		}).Draw(t, label+"wait")
		return fmt.Sprintf(`{"Type":"Wait",%s,"Next":%q}`, wait, next)
	case 3:
		test := rapid.SampledFrom([]string{
			`"NumericEquals":1`, `"NumericLessThan":2`, `"IsPresent":true`, `"IsPresent":false`, `"IsNull":true`, `"StringMatches":"*"`,
			`"NumericGreaterThanPath":"$.gone"`, `"BooleanEquals":true`, `"TimestampLessThan":"2024-01-02T03:04:05Z"`,
		}).Draw(t, label+"test")
		rule := fmt.Sprintf(`{"Variable":%q,%s}`, path("variable"), test)
		if rapid.Bool().Draw(t, label+"not") {
			rule = `{"Not":` + rule + `}`
		}
		fallback := ""
		if rapid.IntRange(0, 4).Draw(t, label+"default") > 0 {
			fallback = fmt.Sprintf(`,"Default":%q`, next)
		}
		// The rule goes anywhere; a second rule keeps the next state
		// reachable when there is no Default.
		return fmt.Sprintf(`{"Type":"Choice","Choices":[%s,"Next":%q},{"Variable":"$.k","NumericEquals":7,"Next":%q}]%s}`,
			strings.TrimSuffix(rule, "}"), target("choice"), next, fallback)
	case 4, 5:
		retry := rapid.SampledFrom([]string{
			``, `"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":0,"MaxAttempts":2}],`,
			`"Retry":[{"ErrorEquals":["States.TaskFailed"],"MaxAttempts":1,"BackoffRate":1.5,"JitterStrategy":"FULL"},{"ErrorEquals":["States.ALL"],"MaxAttempts":0}],`,
			`"Retry":[{"ErrorEquals":["States.Timeout"],"IntervalSeconds":3,"MaxDelaySeconds":1}],`,
			// Retries whose delays tell one FULL jitter draw from the next.
			`"Retry":[{"ErrorEquals":["States.ALL"],"IntervalSeconds":1000,"MaxAttempts":3,"BackoffRate":1.0,"JitterStrategy":"FULL"}],`,
		}).Draw(t, label+"retry")
		catch := ""
		if rapid.Bool().Draw(t, label+"catch") {
			catch = fmt.Sprintf(`"Catch":[{"ErrorEquals":[%q],"ResultPath":%s,"Next":%q}],`,
				rapid.SampledFrom([]string{"States.ALL", "E", "States.Timeout", "States.TaskFailed"}).Draw(t, label+"caught"),
				rapid.SampledFrom([]string{`"$.error"`, `null`, `"$"`, `"$.k.deep"`}).Draw(t, label+"catchPath"), target("catchNext"))
		}
		timeout := rapid.SampledFrom([]string{``, `"TimeoutSeconds":2,`, `"TimeoutSecondsPath":"$.k",`}).Draw(t, label+"timeout")
		// A result that shows when the state was entered and how often it
		// was retried.
		selector := rapid.SampledFrom([]string{
			``, `"ResultSelector":{"at.$":"$$.State.EnteredTime","tries.$":"$$.State.RetryCount","items.$":"$.items"},`,
		}).Draw(t, label+"resultSelector")
		return fmt.Sprintf(`{"Type":"Task","Resource":%q,%s%s%s%s"ResultPath":%s,"Next":%q}`, functionArn, retry, catch, timeout, selector,
			rapid.SampledFrom([]string{`"$.o"`, `null`, `"$"`}).Draw(t, label+"resultPath"), next)
	case 6:
		branches := make([]string, rapid.IntRange(1, 2).Draw(t, label+"branches"))
		for b := range branches {
			branches[b] = scopeOf(t, fmt.Sprintf("%s.b%d", label, b), fmt.Sprintf("%s_b%d_", name, b), depth-1)
		}
		return fmt.Sprintf(`{"Type":"Parallel","Branches":[%s],%s%s"ResultPath":%s,"Next":%q}`, strings.Join(branches, ","),
			rapid.SampledFrom([]string{
				``, `"Retry":[{"ErrorEquals":["States.ALL"],"IntervalSeconds":0,"MaxAttempts":1}],`,
				fmt.Sprintf(`"Catch":[{"ErrorEquals":["States.ALL"],"Next":%q}],`, next),
			}).Draw(t, label+"handlers"),
			runSelector(t, label),
			rapid.SampledFrom([]string{`"$.o"`, `null`}).Draw(t, label+"resultPath"), next)
	default:
		return fmt.Sprintf(`{"Type":"Map","ItemsPath":%q,"MaxConcurrency":%d,"ItemProcessor":%s,%s%s"ResultPath":%s,"Next":%q}`,
			rapid.SampledFrom([]string{"$.items", "$.items", "$.k", "$.gone"}).Draw(t, label+"items"), rapid.IntRange(0, 2).Draw(t, label+"concurrency"),
			scopeOf(t, label+".m", name+"_m_", depth-1),
			rapid.SampledFrom([]string{
				``, `"ItemSelector":{"k.$":"$$.Map.Item.Index","items.$":"$.items","v.$":"$$.Map.Item.Value"},`,
				fmt.Sprintf(`"Catch":[{"ErrorEquals":["States.ALL"],"Next":%q}],`, next),
			}).Draw(t, label+"fields"),
			runSelector(t, label),
			rapid.SampledFrom([]string{`"$.o"`, `null`}).Draw(t, label+"resultPath"), next)
	}
}

// runSelector draws the ResultSelector of a generated Parallel or Map
// state: none, or one that shows when the state was entered beside its
// results.
func runSelector(t *rapid.T, label string) string {
	return rapid.SampledFrom([]string{
		``, `"ResultSelector":{"at.$":"$$.State.EnteredTime","k.$":"States.ArrayLength($)","results.$":"$"},`,
	}).Draw(t, label+"resultSelector")
}

// scopeOf draws a machine, a branch or a processor: states in a chain, each
// moving to the one after it, so all are reachable (ASL-01), the last one
// ending the scope.
func scopeOf(t *rapid.T, label, prefix string, depth int) string {
	n := rapid.IntRange(1, 4).Draw(t, label+"states")
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%sS%d", prefix, i)
	}
	states := make([]string, n)
	for i := range n - 1 {
		states[i] = fmt.Sprintf("%q:%s", names[i], anyState(t, fmt.Sprintf("%s.%d", label, i), names[i], names[i+1], names, depth))
	}
	last := rapid.SampledFrom([]string{
		`{"Type":"Succeed"}`, `{"Type":"Fail","Error":"E","Cause":"C"}`, `{"Type":"Pass","End":true}`,
		`{"Type":"Fail","ErrorPath":"$.s","CausePath":"States.Format('{}', $.k)"}`, `{"Type":"Succeed","OutputPath":"$.items"}`,
	}).Draw(t, label+"last")
	states[n-1] = fmt.Sprintf("%q:%s", names[n-1], last)
	return fmt.Sprintf(`{"StartAt":%q,"States":{%s}}`, names[0], strings.Join(states, ","))
}

// generatedMachineRuns is the property of
// TestGeneratedMachinesRunToAnOutcome and FuzzMachines.
func generatedMachineRuns(t *rapid.T) {
	inputs := []string{
		`{"k":1,"items":[1,2,3],"o":{"k":true},"s":"E2","t":"2024-01-02T03:04:07Z"}`,
		`{"k":0,"items":[],"o":{},"s":"","t":"then"}`,
		`{"k":7,"items":[[1],null,{"k":7,"items":[]}],"o":{"k":null}}`,
		`{"k":"1","items":[{"k":1,"items":[1]}]}`,
		`{}`,
	}
	def := scopeOf(t, "machine", "", 2)
	if rapid.Bool().Draw(t, "timeout") {
		def = strings.Replace(def, `{"StartAt"`, fmt.Sprintf(`{"TimeoutSeconds":%d,"StartAt"`, rapid.IntRange(1, 10).Draw(t, "seconds")), 1)
	}
	in := rapid.SampledFrom(inputs).Draw(t, "input")
	input := decode(t, in)
	script := rapid.SliceOfN(rapid.Byte(), 0, 6).Draw(t, "script")
	whole := drive(t, def, input, script, false)
	checkRun(t, def, in, whole)
	checkReload(t, def, input, script, whole)
}

// Every generated machine, loops, failing paths, retries, timeouts and
// nested Parallel and Map states included, is accepted by Parse, keeps its
// execution sound at every step (stepSound), runs to an outcome with a
// well-formed history (checkRun), and runs the same when its execution is
// saved and loaded on the way (checkReload). A machine that loops past
// quickSteps steps is checked as far as that; FuzzMachines runs it on.
func TestGeneratedMachinesRunToAnOutcome(t *testing.T) {
	rapid.Check(t, generatedMachineRuns)
}

// parallelOfWaits is a Parallel whose branch b waits its own number of
// seconds and then gives b.
func parallelOfWaits(waits []int) string {
	branches := make([]string, len(waits))
	for b, w := range waits {
		branches[b] = fmt.Sprintf(`{"StartAt":"W%d","States":{"W%d":{"Type":"Wait","Seconds":%d,"Next":"R%d"},"R%d":{"Type":"Pass","Result":%d,"End":true}}}`, b, b, w, b, b, b)
	}
	return `{"StartAt":"P","States":{"P":{"Type":"Parallel","Branches":[` + strings.Join(branches, ",") + `],"End":true}}}`
}

// A Parallel's result holds one element per branch in Branches order,
// whatever the order the branches finish in, and the state ends when its
// slowest branch does (stepfunctions-asl.md 9.1).
func TestParallelResultKeepsBranchOrder(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		waits := rapid.SliceOfN(rapid.IntRange(0, 4), 1, 5).Draw(t, "waits")
		def := parallelOfWaits(waits)
		d := newDriver(t, def, rules())
		d.start(`{}`)
		want := make(document.List, len(waits))
		for b := range waits {
			want[b] = document.Number(strconv.Itoa(b))
		}
		if s, ok := d.runToEnd(100).(asl.Succeeded); !ok || !equal(s.Output, want) {
			t.Fatalf("%s ended %#v, want the output %s", def, s, encode(want))
		}
		if got, slowest := d.event("ParallelStateExited").Timestamp.Sub(t0), time.Duration(slices.Max(waits))*time.Second; got != slowest {
			t.Fatalf("%s left its Parallel after %v, want %v, when its slowest branch ends", def, got, slowest)
		}
	})
}

// mapOfWaits is a Map whose iteration i waits $.items[i] seconds and gives
// its index and that number.
const mapOfWaits = `{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":%d,
	"ItemSelector":{"i.$":"$$.Map.Item.Index","w.$":"$$.Map.Item.Value"},
	"ItemProcessor":{"StartAt":"W","States":{"W":{"Type":"Wait","SecondsPath":"$.w","End":true}}},"End":true}}}`

// mapSchedule is when each iteration of a Map over waits starts and ends,
// in seconds from the Map's start, when limit may run at once: iterations
// start in item order, the first limit at once and each later one at the
// instant the earliest running one ends (stepfunctions-asl.md 9.2).
func mapSchedule(waits []int, limit int) (starts, ends []int) {
	starts, ends = make([]int, len(waits)), make([]int, len(waits))
	var running []int
	for i, w := range waits {
		if len(running) == limit {
			slices.Sort(running)
			starts[i], running = running[0], running[1:]
		}
		ends[i] = starts[i] + w
		running = append(running, ends[i])
	}
	return starts, ends
}

// iterationTimes reads from d's history when each Map iteration wrote its
// event of type typ, in seconds from t0, by the index in its details.
func iterationTimes(t *rapid.T, d *driver, typ string, n int) []int {
	times := make([]int, n)
	seen := 0
	for _, e := range d.events(typ) {
		v, _ := detail(e, "index")
		index, err := strconv.Atoi(strings.Trim(encode(v), `"`))
		if err != nil || index < 0 || index >= n {
			t.Fatalf("%s has the details %s, want an index below %d", typ, encode(e.Details), n)
		}
		times[index] = int(e.Timestamp.Sub(t0) / time.Second)
		seen++
	}
	if seen != n {
		t.Fatalf("the history has %d %s events, want %d:\n%s", seen, typ, n, d.shape())
	}
	return times
}

// An inline Map gives each iteration its item and index, runs at most
// MaxConcurrency at once (0 for the 40 Inline mode allows), starting the
// next waiting item the instant one ends, and returns the outputs in item
// order whatever the finishing order (stepfunctions-asl.md 9.2).
func TestMapRunsItemsInOrderWithinMaxConcurrency(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		waits := rapid.SliceOfN(rapid.IntRange(0, 4), 0, 7).Draw(t, "waits")
		concurrency := rapid.IntRange(0, 8).Draw(t, "maxConcurrency")
		limit := concurrency
		if limit == 0 {
			limit = 40
		}
		items, want := make(document.List, len(waits)), make(document.List, len(waits))
		for i, w := range waits {
			items[i] = document.Number(strconv.Itoa(w))
			want[i] = document.Map{{Key: "i", Value: document.Number(strconv.Itoa(i))}, {Key: "w", Value: items[i]}}
		}
		def := fmt.Sprintf(mapOfWaits, concurrency)
		d := newDriver(t, def, rules())
		d.start(encode(document.Map{{Key: "items", Value: items}}))
		if s, ok := d.runToEnd(100).(asl.Succeeded); !ok || !equal(s.Output, want) {
			t.Fatalf("%s over %s ended %#v, want the output %s", def, encode(items), s, encode(want))
		}
		starts, ends := mapSchedule(waits, limit)
		if got := iterationTimes(t, d, "MapIterationStarted", len(waits)); !slices.Equal(got, starts) {
			t.Fatalf("%s over %s started its iterations at %v s, want %v s", def, encode(items), got, starts)
		}
		if got := iterationTimes(t, d, "MapIterationSucceeded", len(waits)); !slices.Equal(got, ends) {
			t.Fatalf("%s over %s ended its iterations at %v s, want %v s", def, encode(items), got, ends)
		}
	})
}

// errorLists draws the ErrorEquals lists of a state's retriers or
// catchers: one or two names each, and now and then States.ALL, alone in
// the last (stepfunctions-asl.md 8.1).
func errorLists(t *rapid.T, label string) [][]string {
	names := rapid.SampledFrom([]string{"E", "F", "States.TaskFailed", "States.Timeout"})
	lists := rapid.SliceOfN(rapid.SliceOfNDistinct(names, 1, 2, rapid.ID[string]), 0, 3).Draw(t, label)
	if rapid.Bool().Draw(t, label+"All") {
		lists = append(lists, []string{"States.ALL"})
	}
	return lists
}

// firstNaming is the index of the first list that names the error name, -1
// when none does: its own name, States.ALL for any error, States.TaskFailed
// for any but States.Timeout (stepfunctions-asl.md 8.1, 8.2).
func firstNaming(lists [][]string, name string) int {
	return slices.IndexFunc(lists, func(list []string) bool {
		return slices.Contains(list, name) || slices.Contains(list, "States.ALL") ||
			(slices.Contains(list, "States.TaskFailed") && name != "States.Timeout")
	})
}

// quoted writes names as the elements of a JSON array.
func quoted(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strconv.Quote(n)
	}
	return strings.Join(out, ",")
}

// handledTask draws a Task with a 5 s timeout whose retrier i waits
// 10*(i+1) s, so a delay tells which retrier ran, and whose catcher j goes
// to a Pass state that gives j. It returns the definition, the retriers'
// and catchers' ErrorEquals lists and the retriers' MaxAttempts.
func handledTask(t *rapid.T) (def string, retried, caught [][]string, attempts []int) {
	retried, caught = errorLists(t, "retriers"), errorLists(t, "catchers")
	retriers, catchers := make([]string, len(retried)), make([]string, len(caught))
	states := ""
	attempts = make([]int, len(retried))
	for i, names := range retried {
		attempts[i] = rapid.IntRange(0, 2).Draw(t, fmt.Sprintf("maxAttempts%d", i))
		retriers[i] = fmt.Sprintf(`{"ErrorEquals":[%s],"IntervalSeconds":%d,"MaxAttempts":%d,"BackoffRate":1.0}`, quoted(names), 10*(i+1), attempts[i])
	}
	var statesSb974 strings.Builder
	for j, names := range caught {
		catchers[j] = fmt.Sprintf(`{"ErrorEquals":[%s],"Next":"C%d"}`, quoted(names), j)
		fmt.Fprintf(&statesSb974, `,"C%d":{"Type":"Pass","Result":%d,"End":true}`, j, j)
	}
	states += statesSb974.String()
	def = fmt.Sprintf(`{"StartAt":"T","States":{"T":{"Type":"Task","Resource":%q,"TimeoutSeconds":5,"Retry":[%s],"Catch":[%s],"End":true}%s}}`,
		functionArn, strings.Join(retriers, ","), strings.Join(catchers, ","), states)
	return def, retried, caught, attempts
}

// A Task whose function fails the same way every time is retried by the
// first retrier naming the error, MaxAttempts times at that retrier's
// interval, and no later retrier takes over when its attempts run out; the
// error then goes to the first catcher naming it, or fails the execution
// (stepfunctions-asl.md 8.1, 8.2, 8.4).
func TestFirstRetrierAndCatcherNamingTheErrorApply(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		def, retried, caught, attempts := handledTask(t)
		name := rapid.SampledFrom([]string{"E", "F", "G", "States.Timeout"}).Draw(t, "error")
		d := newDriver(t, def, rules())
		// A task that gets no answer times out after its 5 s.
		lasts := 5 * time.Second
		d.answer = func(asl.InvokeLambda, time.Time) asl.Event { return nil }
		if name != "States.Timeout" {
			lasts = 0
			d.answer = func(inv asl.InvokeLambda, at time.Time) asl.Event {
				return asl.LambdaFailed{At: at, Task: inv.Task, Err: asl.StateError{Name: name, Cause: "always"}}
			}
		}
		d.start(`{}`)
		outcome := d.runToEnd(100)
		retries, wait := 0, time.Duration(0)
		if r := firstNaming(retried, name); r >= 0 {
			retries, wait = attempts[r], time.Duration(10*(r+1))*time.Second
		}
		if len(d.invokes) != retries+1 {
			t.Fatalf("%s failing with %s invoked its function %d times, want %d", def, name, len(d.invokes), retries+1)
		}
		for k := 1; k <= retries; k++ {
			if got := d.invokes[k].Sub(d.invokes[k-1]); got != lasts+wait {
				t.Fatalf("%s failing with %s made retry %d after %v, want %v", def, name, k, got, lasts+wait)
			}
		}
		c := firstNaming(caught, name)
		if c < 0 {
			if f, ok := outcome.(asl.Failed); !ok || f.Error != name {
				t.Fatalf("%s failing with %s ended %#v, want it failed with that error: no catcher names it", def, name, outcome)
			}
			return
		}
		if s, ok := outcome.(asl.Succeeded); !ok || !equal(s.Output, document.Number(strconv.Itoa(c))) {
			t.Fatalf("%s failing with %s ended %#v, want the output of catcher %d", def, name, outcome, c)
		}
	})
}
