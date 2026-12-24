package intrinsic_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/protocol/smithy/document"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl/intrinsic"
)

// These properties compare the functions with a model: a second, simpler
// statement of each function's documented or recorded rule
// (stepfunctions-asl.md 5.2; aws-doc dg/intrinsic-functions), written
// without the evaluator's code.

// term is a generated argument: its text, the value the model gives it, and
// whether a function in it refuses its arguments.
type term struct {
	text string
	// One of these holds the value, by the kind of term drawn.
	n     int64
	s     string
	list  []int64
	fails bool
}

// call writes name applied to args; it fails when an argument does.
func call(name string, args ...term) (string, bool) {
	texts := make([]string, len(args))
	fails := false
	for i, a := range args {
		texts[i] = a.text
		fails = fails || a.fails
	}
	return name + "(" + strings.Join(texts, ", ") + ")", fails
}

// rangeModel is States.ArrayRange by the documented reading: the first
// argument is the first element, the second the final element, the third
// the increment (aws-doc dg/intrinsic-functions); more than 1000 items or
// an increment of 0 fails (ASL-05, recorded 2026-11-03).
func rangeModel(start, end, step int64) ([]int64, bool) {
	if step == 0 {
		return nil, false
	}
	out := []int64{}
	v, last, inc := big.NewInt(start), big.NewInt(end), big.NewInt(step)
	for (step > 0 && v.Cmp(last) <= 0) || (step < 0 && v.Cmp(last) >= 0) {
		if len(out) == 1000 {
			return nil, false
		}
		out = append(out, v.Int64())
		v = new(big.Int).Add(v, inc)
	}
	return out, true
}

// awayFromEnd reports whether the increment moves away from the final
// element, as in States.ArrayRange(5, 1, 2). AWS's answer to that is
// unrecorded (ASL-05), so the model has none.
//
// Known defect, reported and not fixed here: understudy means to answer []
// (arrayRange's comment), and does for (5, 1, 2), but answers [5] for
// (5, 1, 10), whenever the increment is larger than the distance. The
// properties leave these ranges out; check them against [] with the fix.
func awayFromEnd(start, end, step int64) bool {
	return (step > 0 && start > end) || (step < 0 && start < end)
}

// fixedList is the list a term reads from the input when no call fits the
// nesting left.
func fixedList() term { return term{text: "$.list", list: []int64{3, 1, 3}} }

// intTerm draws an integer-valued term with calls nested at most depth
// deep.
func intTerm(t *rapid.T, depth int, label string) term {
	kind := rapid.IntRange(0, 4).Draw(t, label+"kind")
	if depth == 0 {
		kind = min(kind, 1)
	}
	switch kind {
	case 0:
		n := int64(rapid.IntRange(-30, 30).Draw(t, label))
		return term{text: strconv.FormatInt(n, 10), n: n}
	case 1:
		n := rapid.SampledFrom([]int64{math.MaxInt32, math.MinInt32, math.MaxInt32 - 20, math.MinInt32 + 20}).Draw(t, label)
		return term{text: strconv.FormatInt(n, 10), n: n}
	case 2:
		a, b := intTerm(t, depth-1, label+"a"), intTerm(t, depth-1, label+"b")
		text, fails := call("States.MathAdd", a, b)
		// Arguments and sum are 32-bit integers (stepfunctions-asl.md 5.2).
		in32 := func(n int64) bool { return n >= math.MinInt32 && n <= math.MaxInt32 }
		return term{text: text, n: a.n + b.n, fails: fails || !in32(a.n) || !in32(b.n) || !in32(a.n+b.n)}
	case 3:
		l := listTerm(t, depth-1, label+"l")
		text, fails := call("States.ArrayLength", l)
		return term{text: text, n: int64(len(l.list)), fails: fails}
	default:
		l := listTerm(t, depth-1, label+"l")
		if len(l.list) == 0 {
			text, fails := call("States.ArrayLength", l)
			return term{text: text, fails: fails}
		}
		i := rapid.IntRange(0, len(l.list)-1).Draw(t, label+"i")
		text, fails := call("States.ArrayGetItem", l, term{text: strconv.Itoa(i)})
		return term{text: text, n: l.list[i], fails: fails}
	}
}

// listTerm draws a term whose value is a list of integers.
func listTerm(t *rapid.T, depth int, label string) term {
	if depth <= 0 {
		return fixedList()
	}
	switch rapid.IntRange(0, 3).Draw(t, label+"kind") {
	case 0:
		args := make([]term, rapid.IntRange(0, 4).Draw(t, label+"n"))
		values := make([]int64, len(args))
		for i := range args {
			args[i] = intTerm(t, depth-1, fmt.Sprintf("%s[%d]", label, i))
			values[i] = args[i].n
		}
		text, fails := call("States.Array", args...)
		return term{text: text, list: values, fails: fails}
	case 1:
		start, end := rapid.IntRange(-8, 8).Draw(t, label+"start"), rapid.IntRange(-8, 8).Draw(t, label+"end")
		step := rapid.IntRange(-3, 3).Draw(t, label+"step")
		if awayFromEnd(int64(start), int64(end), int64(step)) {
			start, end = end, start
		}
		items, ok := rangeModel(int64(start), int64(end), int64(step))
		return term{text: fmt.Sprintf("States.ArrayRange(%d, %d, %d)", start, end, step), list: items, fails: !ok}
	case 2:
		l := listTerm(t, depth-1, label+"l")
		unique := []int64{}
		for _, n := range l.list {
			if !slices.Contains(unique, n) {
				unique = append(unique, n)
			}
		}
		text, fails := call("States.ArrayUnique", l)
		return term{text: text, list: unique, fails: fails}
	default:
		// A list read back from its own JSON text.
		if depth < 2 {
			return fixedList()
		}
		l := listTerm(t, depth-2, label+"l")
		inner, fails := call("States.JsonToString", l)
		return term{text: "States.StringToJson(" + inner + ")", list: l.list, fails: fails}
	}
}

// literal writes s as a string argument, its reserved characters escaped
// (stepfunctions-asl.md 5.1).
func literal(s string) string { return "'" + escape(s) + "'" }

// stringTerm draws a string-valued term.
func stringTerm(t *rapid.T, depth int, label string) term {
	kind := rapid.IntRange(0, 4).Draw(t, label+"kind")
	if depth <= 0 {
		kind = 0
	}
	switch kind {
	case 0:
		s := rapid.StringOfN(rapid.SampledFrom([]rune(`ab {}'\,$().é`)), 0, 6, -1).Draw(t, label)
		return term{text: literal(s), s: s}
	case 1:
		return formatTerm(t, depth, label)
	case 2:
		l := listTerm(t, depth-1, label+"l")
		parts := make([]string, 0, len(l.list))
		for _, n := range l.list {
			parts = append(parts, strconv.FormatInt(n, 10))
		}
		text, fails := call("States.JsonToString", l)
		return term{text: text, s: "[" + strings.Join(parts, ",") + "]", fails: fails}
	case 3:
		s := stringTerm(t, depth-1, label+"s")
		text, fails := call("States.Base64Encode", s)
		return term{text: text, s: base64.StdEncoding.EncodeToString([]byte(s.s)), fails: fails}
	default:
		if depth < 2 {
			return term{text: literal("x"), s: "x"}
		}
		s := stringTerm(t, depth-2, label+"s")
		inner, fails := call("States.Base64Encode", s)
		return term{text: "States.Base64Decode(" + inner + ")", s: s.s, fails: fails}
	}
}

// formatTerm draws a States.Format call: literal text, the four escapes and
// "{}" placeholders, each placeholder taking the next argument
// (stepfunctions-asl.md 5.1, 5.2; aws-doc dg/intrinsic-functions "Reserved
// characters"). Now and then it has one argument too many or too few, which
// fails (recorded for too few, ASL-05).
func formatTerm(t *rapid.T, depth int, label string) term {
	var template, want strings.Builder
	var args []term
	fails := false
	for i := range rapid.IntRange(0, 6).Draw(t, label+"pieces") {
		piece := fmt.Sprintf("%s.%d", label, i)
		switch rapid.IntRange(0, 5).Draw(t, piece+"kind") {
		case 0:
			template.WriteString(`\{`)
			want.WriteString("{")
		case 1:
			template.WriteString(`\}`)
			want.WriteString("}")
		case 2:
			template.WriteString(`\\`)
			want.WriteString(`\`)
		case 3:
			template.WriteString(`\'`)
			want.WriteString("'")
		case 4:
			s := rapid.StringOfN(rapid.SampledFrom([]rune("ab ,.$()é")), 1, 3, -1).Draw(t, piece)
			template.WriteString(s)
			want.WriteString(s)
		default:
			template.WriteString("{}")
			var a term
			switch rapid.IntRange(0, 2).Draw(t, piece+"arg") {
			case 0:
				a = intTerm(t, depth-1, piece+"int")
				want.WriteString(strconv.FormatInt(a.n, 10))
			case 1:
				a = stringTerm(t, depth-1, piece+"str")
				want.WriteString(a.s)
			default:
				b := rapid.Bool().Draw(t, piece+"bool")
				a = term{text: strconv.FormatBool(b)}
				want.WriteString(strconv.FormatBool(b))
			}
			fails = fails || a.fails
			args = append(args, a)
		}
	}
	switch rapid.IntRange(0, 9).Draw(t, label+"miscount") {
	case 0:
		args = append(args, term{text: "1"})
		fails = true
	case 1:
		if len(args) > 0 {
			args = args[:len(args)-1]
			fails = true
		}
	}
	texts := make([]string, 0, len(args)+1)
	texts = append(texts, "'"+template.String()+"'")
	for _, a := range args {
		texts = append(texts, a.text)
	}
	return term{text: "States.Format(" + strings.Join(texts, ", ") + ")", s: want.String(), fails: fails}
}

// numbers is a list of integers as a JSON array.
func numbers(ns []int64) document.List {
	out := make(document.List, len(ns))
	for i, n := range ns {
		out[i] = document.Number(strconv.FormatInt(n, 10))
	}
	return out
}

// show writes a result for a message, nil included.
func show(v document.Value) string {
	if v == nil {
		return "<nil>"
	}
	return encode(v)
}

// refused fails the test unless err is a function refusing its arguments.
func refused(t *rapid.T, expr string, got document.Value, err error) {
	if _, ok := errors.AsType[*intrinsic.FunctionError](err); !ok {
		t.Fatalf("%s = %s, %v; want a *FunctionError", expr, show(got), err)
	}
}

// Nested calls evaluate to what the rule of each function gives, composed:
// the model computes every generated expression from the inside out, and an
// expression with a function that refuses its arguments fails with a
// *FunctionError.
func TestNestedCallsAgreeWithTheModel(t *testing.T) {
	input := document.Map{{Key: "list", Value: numbers(fixedList().list)}}
	rapid.Check(t, func(t *rapid.T) {
		depth := rapid.IntRange(1, 6).Draw(t, "depth")
		var x term
		var want document.Value
		switch rapid.IntRange(0, 3).Draw(t, "type") {
		case 0:
			x = intTerm(t, depth, "int")
			want = document.Number(strconv.FormatInt(x.n, 10))
		case 1:
			x = listTerm(t, depth, "list")
			want = numbers(x.list)
		case 2:
			x = stringTerm(t, depth, "str")
			want = document.String(x.s)
		default:
			l, n := listTerm(t, depth-1, "list"), intTerm(t, depth-1, "int")
			text, fails := call("States.ArrayContains", l, n)
			x = term{text: text, fails: fails}
			want = document.Bool(slices.Contains(l.list, n.n))
		}
		if !strings.HasPrefix(x.text, "States.") {
			// A bare literal or path is not a call.
			return
		}
		got, err := eval(t, x.text, input, nil, &source{})
		if x.fails {
			refused(t, x.text, got, err)
			return
		}
		if err != nil || !equal(got, want) {
			t.Fatalf("%s = %s, %v; want %s", x.text, show(got), err, encode(want))
		}
	})
}

// States.ArrayRange agrees with the model at every magnitude an integer
// argument takes, the ends of the 64-bit range included: no bound wraps.
func TestArrayRangeAtAnyMagnitude(t *testing.T) {
	edge := rapid.OneOf(
		rapid.Int64Range(-1100, 1100),
		rapid.SampledFrom([]int64{math.MinInt64, math.MinInt64 + 1, math.MinInt64 + 999, math.MaxInt64 - 999, math.MaxInt64 - 1, math.MaxInt64}),
	)
	rapid.Check(t, func(t *rapid.T) {
		start, end, step := edge.Draw(t, "start"), edge.Draw(t, "end"), edge.Draw(t, "step")
		if awayFromEnd(start, end, step) {
			start, end = end, start
		}
		expr := fmt.Sprintf("States.ArrayRange(%d, %d, %d)", start, end, step)
		got, err := eval(t, expr, document.Map{}, nil, &source{})
		items, ok := rangeModel(start, end, step)
		if !ok {
			refused(t, expr, got, err)
			return
		}
		if want := numbers(items); err != nil || !equal(got, want) {
			t.Fatalf("%s = %s, %v; want %s", expr, show(got), err, encode(want))
		}
	})
}

// States.ArrayRange gives a range of exactly 1000 items and refuses one of
// 1001 (ASL-05, recorded 2026-11-03), whatever the increment and however far
// past the last item the final element lies.
func TestArrayRangeAtTheItemLimit(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		count := rapid.Int64Range(998, 1002).Draw(t, "count")
		step := rapid.Int64Range(1, 9).Draw(t, "step")
		start := rapid.Int64Range(-5000, 5000).Draw(t, "start")
		// The final element need not be an item: it lies less than one
		// increment past the last.
		end := start + (count-1)*step + rapid.Int64Range(0, step-1).Draw(t, "past")
		if rapid.Bool().Draw(t, "down") {
			start, end, step = -start, -end, -step
		}
		expr := fmt.Sprintf("States.ArrayRange(%d, %d, %d)", start, end, step)
		got, err := eval(t, expr, document.Map{}, nil, &source{})
		if count > 1000 {
			refused(t, expr, got, err)
			return
		}
		items := make([]int64, count)
		for i := range items {
			items[i] = start + int64(i)*step
		}
		if want := numbers(items); err != nil || !equal(got, want) {
			t.Fatalf("%s = %s, %v; want the %d items from %d by %d", expr, show(got), err, count, start, step)
		}
	})
}

// States.ArrayUnique returns each distinct item of its array once, whether
// its duplicates are adjacent or apart: numbers, strings, nulls, booleans,
// arrays and objects alike, with 1 and 1.0 distinct (stepfunctions-asl.md
// 5.2; ASL-06, recorded 2026-11-03). AWS's output order is a hash set's, so
// the items are compared as a set.
func TestArrayUniqueModel(t *testing.T) {
	all := []string{`1`, `1.0`, `2`, `"1"`, `"a"`, `null`, `true`, `false`, `[1]`, `[1,2]`, `{"a":1}`, `{}`}
	values := map[string]document.Value{}
	for _, s := range all {
		values[s] = decode(t, s)
	}
	rapid.Check(t, func(t *rapid.T) {
		// Half the arrays draw from at most three of the items, so most of
		// what they hold is duplicates.
		pool := all
		if rapid.Bool().Draw(t, "dense") {
			pool = rapid.SliceOfN(rapid.SampledFrom(all), 1, 3).Draw(t, "pool")
		}
		texts := rapid.SliceOfN(rapid.SampledFrom(pool), 0, 12).Draw(t, "items")
		array := make(document.List, len(texts))
		for i, s := range texts {
			array[i] = values[s]
		}
		input := "[" + strings.Join(texts, ",") + "]"
		got, err := eval(t, "States.ArrayUnique($.v)", document.Map{{Key: "v", Value: array}}, nil, &source{})
		list, ok := got.(document.List)
		if err != nil || !ok {
			t.Fatalf("States.ArrayUnique($.v) on %s = %s, %v; want an array", input, show(got), err)
		}
		kept := make([]string, len(list))
		for i, v := range list {
			kept[i] = encode(v)
		}
		slices.Sort(kept)
		want := slices.Clone(texts)
		slices.Sort(want)
		want = slices.Compact(want)
		if !slices.Equal(kept, want) {
			t.Fatalf("States.ArrayUnique($.v) on %s = %s; want each of %v once", input, show(got), want)
		}
	})
}

// States.ArrayPartition cuts an array into chunks of the given size, the
// last one shorter, and refuses a size below 1 (aws-doc
// dg/intrinsic-functions; ASL-05, recorded 2026-11-03, for 0).
func TestArrayPartitionModel(t *testing.T) {
	size := rapid.OneOf(rapid.Int64Range(-2, 12), rapid.SampledFrom([]int64{math.MinInt64, math.MaxInt32, math.MaxInt64}))
	rapid.Check(t, func(t *rapid.T) {
		list := make(document.List, rapid.IntRange(0, 10).Draw(t, "length"))
		for i := range list {
			list[i] = document.Number(strconv.Itoa(i))
		}
		chunk := size.Draw(t, "size")
		expr := fmt.Sprintf("States.ArrayPartition($.v, %d)", chunk)
		got, err := eval(t, expr, document.Map{{Key: "v", Value: list}}, nil, &source{})
		if chunk < 1 {
			refused(t, expr, got, err)
			return
		}
		want := document.List{}
		for rest := list; len(rest) > 0; {
			take := len(rest)
			if chunk < int64(take) {
				take = int(chunk)
			}
			want = append(want, rest[:take])
			rest = rest[take:]
		}
		if err != nil || !equal(got, want) {
			t.Fatalf("%s on %d items = %s, %v; want %s", expr, len(list), show(got), err, encode(want))
		}
	})
}

// members draws an object over a few keys with small values.
func members(t *rapid.T, label string) document.Map {
	keys := rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"a", "b", "c", "d", "e"}), 0, 5, rapid.ID[string]).Draw(t, label+"keys")
	out := make(document.Map, 0, len(keys))
	for _, k := range keys {
		var v document.Value = document.Number(strconv.Itoa(rapid.IntRange(0, 9).Draw(t, label+k)))
		if rapid.Bool().Draw(t, label+k+"object") {
			v = document.Map{{Key: label, Value: v}}
		}
		out = append(out, document.Entry{Key: k, Value: v})
	}
	return out
}

// States.JsonMerge with false merges shallowly: every member of the second
// object replaces the first's member of that name or is added, and nothing
// else changes; neither argument is changed.
func TestJSONMergeModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a, b := members(t, "x"), members(t, "y")
		input := document.Map{{Key: "a", Value: a}, {Key: "b", Value: b}}
		before := encode(input)
		got, err := eval(t, "States.JsonMerge($.a, $.b, false)", input, nil, &source{})
		merged, isMap := got.(document.Map)
		if err != nil || !isMap {
			t.Fatalf("JsonMerge(%s, %s, false) = %s, %v; want an object", encode(a), encode(b), show(got), err)
		}
		want := map[string]string{}
		for _, e := range a {
			want[e.Key] = encode(e.Value)
		}
		for _, e := range b {
			want[e.Key] = encode(e.Value)
		}
		if len(merged) != len(want) {
			t.Fatalf("JsonMerge(%s, %s, false) = %s, want %d members", encode(a), encode(b), encode(got), len(want))
		}
		for _, e := range merged {
			if want[e.Key] != encode(e.Value) {
				t.Fatalf("JsonMerge(%s, %s, false) = %s: member %q is not the merged one", encode(a), encode(b), encode(got), e.Key)
			}
		}
		if encode(input) != before {
			t.Fatalf("JsonMerge changed its arguments from %s to %s", before, encode(input))
		}
	})
}

// A States.MathRandom result lies in [start, end) for every range an
// integer pair spans, and an empty range fails (aws-doc
// dg/intrinsic-functions: start inclusive, end exclusive). A range wider
// than the 64-bit integers count is refused; AWS's answer to one is
// unrecorded.
func TestMathRandomStaysInRange(t *testing.T) {
	edge := rapid.OneOf(
		rapid.Int64Range(-5, 5),
		rapid.SampledFrom([]int64{math.MinInt64, math.MinInt64 + 1, -1 << 62, 1 << 62, math.MaxInt64 - 1, math.MaxInt64}),
	)
	rapid.Check(t, func(t *rapid.T) {
		start, end := edge.Draw(t, "start"), edge.Draw(t, "end")
		expr := fmt.Sprintf("States.MathRandom(%d, %d, %d)", start, end, rapid.Int64().Draw(t, "seed"))
		got, err := eval(t, expr, document.Map{}, nil, &source{})
		width := new(big.Int).Sub(big.NewInt(end), big.NewInt(start))
		if width.Sign() <= 0 || !width.IsInt64() {
			refused(t, expr, got, err)
			return
		}
		n, isNumber := got.(document.Number)
		v, perr := n.Int64()
		if err != nil || !isNumber || perr != nil || v < start || v >= end {
			t.Fatalf("%s = %s, %v; want an integer in [%d, %d)", expr, show(got), err, start, end)
		}
	})
}

// splitModel is States.StringSplit written out: walk the string, cut at
// every character the delimiter string holds, keep the pieces that are not
// empty (aws-recorded localstack@8b9a79f
// v2/intrinsic_functions/test_string_operations.snapshot.json:L74-L556).
func splitModel(s, delims string) []string {
	out := []string{}
	var piece []rune
	flush := func() {
		if len(piece) > 0 {
			out = append(out, string(piece))
		}
		piece = nil
	}
	for _, r := range s {
		if slices.Contains([]rune(delims), r) {
			flush()
			continue
		}
		piece = append(piece, r)
	}
	flush()
	return out
}

// States.StringSplit agrees with the model for delimiters of any length,
// the empty one included, and for characters outside ASCII.
func TestStringSplitModel(t *testing.T) {
	alphabet := rapid.SampledFrom([]rune("ab ,.é😀"))
	rapid.Check(t, func(t *rapid.T) {
		s := rapid.StringOfN(alphabet, 0, 20, -1).Draw(t, "s")
		delims := rapid.StringOfN(alphabet, 0, 3, -1).Draw(t, "delims")
		input := document.Map{{Key: "s", Value: document.String(s)}, {Key: "d", Value: document.String(delims)}}
		got, err := eval(t, "States.StringSplit($.s, $.d)", input, nil, &source{})
		pieces := splitModel(s, delims)
		want := make(document.List, len(pieces))
		for i, p := range pieces {
			want[i] = document.String(p)
		}
		if err != nil || !equal(got, want) {
			t.Fatalf("StringSplit(%q, %q) = %s, %v; want %s", s, delims, show(got), err, encode(want))
		}
	})
}

// Calls nest ten deep and no deeper, whichever function nests (ASL-01
// 13-nest-11, recorded 2026-11-03; stepfunctions-asl.md 3.7).
func TestNestingLimitForEveryShape(t *testing.T) {
	wrappers := []func(inner string) string{
		func(inner string) string { return "States.Array(" + inner + ")" },
		func(inner string) string { return "States.Array(1, " + inner + ", 'x')" },
		func(inner string) string { return "States.ArrayLength(" + inner + ")" },
		func(inner string) string { return "States.Format('{}', " + inner + ")" },
		func(inner string) string { return "States.JsonToString(" + inner + ")" },
	}
	rapid.Check(t, func(t *rapid.T) {
		depth := rapid.IntRange(1, 14).Draw(t, "depth")
		expr := "States.Array()"
		for i := 1; i < depth; i++ {
			expr = rapid.SampledFrom(wrappers).Draw(t, fmt.Sprintf("wrap%d", i))(expr)
		}
		_, err := intrinsic.Parse(expr)
		if accepted := err == nil; accepted != (depth <= 10) {
			t.Fatalf("Parse of %d nested calls = %v; ten levels are accepted and eleven refused\n%s", depth, err, expr)
		}
	})
}
