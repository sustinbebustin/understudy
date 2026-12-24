package jsonpath_test

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/protocol/jsonx"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy/document"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl/asltest"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl/jsonpath"
)

// pathSeeds are the paths the fixture definitions use and one path per
// construct of the dialect (stepfunctions-asl.md 4.5).
func pathSeeds(f *testing.F) []string {
	f.Helper()
	paths, _ := asltest.Expressions(f)
	return append(paths,
		"$", "$$", "$.a", "$.a.b[0]", "$['a b']", `$["a"]`, `$.a\.b`, "$.a.['b c']", "$[0]", "$[-1]", "$[0,1]", "$[0, -1]",
		"$[1:3]", "$[:2]", "$[-2:]", "$[::2]", "$[::-1]", "$[3:0:-2]", "$.*", "$[*]", "$..a", "$..*", "$..[0]",
		"$.a[?(@.b == 1)]", "$[?(@.b != 'x')]", "$[?(@ >= 2)]", "$[?(@.a[0] < 1.5e3)]", "$[?(@.b == null)]",
		"$.a.length()", "$..length()", "$$.Execution.Input", "$$.Map.Item.Value", `$['Test\\\"\"Name\"']`,
	)
}

// documentSeeds are inputs the path seeds read.
func documentSeeds() []string {
	return []string{
		`{"a":{"b":[1,2,3],"b c":true},"a.b":7,"a b":null}`,
		`[{"b":1,"a":[0]},{"b":"x"},{"b":null},2,[3,[4]]]`,
		`{"Execution":{"Input":{"a":1}},"Map":{"Item":{"Value":[1,2]}}}`,
		`"text"`, `0`, `null`, `[]`, `{}`,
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

// checkCanonical fails unless p's String parses again with kind k to a path
// that prints the same (the Path.String contract).
func checkCanonical(t *testing.T, src string, p jsonpath.Path, k jsonpath.Kind) jsonpath.Path {
	t.Helper()
	canonical := p.String()
	again, err := jsonpath.Parse(canonical, k)
	if err != nil {
		t.Fatalf("Parse(%q, %v) was accepted and prints %q, which Parse refuses: %v", src, k, canonical, err)
	}
	if again.String() != canonical {
		t.Fatalf("String of %q is not canonical: %q prints %q", src, canonical, again.String())
	}
	if again.IsContext() != p.IsContext() {
		t.Fatalf("%q and its canonical form %q differ on IsContext", src, canonical)
	}
	return again
}

// FuzzParse checks what the definition parser relies on for every path
// field: Parse never panics, and refuses with a *SyntaxError, or for a Plain
// Path an *UnsupportedError, quoting the path as written; a Reference Path
// is also a Plain Path, printing the same; and an accepted path's String is
// canonical.
func FuzzParse(f *testing.F) {
	for _, s := range pathSeeds(f) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		ref, refErr := jsonpath.Parse(s, jsonpath.Reference)
		plain, plainErr := jsonpath.Parse(s, jsonpath.Plain)
		if refErr != nil {
			if syntax, ok := errors.AsType[*jsonpath.SyntaxError](refErr); !ok || syntax.Path != s || syntax.Reason == "" {
				t.Fatalf("Parse(%q, Reference) = %v, want a *SyntaxError quoting the path with a reason", s, refErr)
			}
		}
		if plainErr != nil {
			syntax, isSyntax := errors.AsType[*jsonpath.SyntaxError](plainErr)
			unsupported, isUnsupported := errors.AsType[*jsonpath.UnsupportedError](plainErr)
			switch {
			case isSyntax && syntax.Path == s && syntax.Reason != "":
			case isUnsupported && unsupported.Path == s && unsupported.Construct != "":
			default:
				t.Fatalf("Parse(%q, Plain) = %v, want a *SyntaxError or *UnsupportedError quoting the path", s, plainErr)
			}
		}
		if refErr == nil {
			if plainErr != nil {
				t.Fatalf("%q is a Reference Path but not a Plain Path: %v", s, plainErr)
			}
			if ref.String() != plain.String() {
				t.Fatalf("%q prints %q as a Reference Path and %q as a Plain Path", s, ref.String(), plain.String())
			}
			checkCanonical(t, s, ref, jsonpath.Reference)
		}
		if plainErr == nil {
			checkCanonical(t, s, plain, jsonpath.Plain)
		}
	})
}

// FuzzEval checks that evaluating any accepted Plain Path on any JSON value
// never panics; that the only error is a *MissingError quoting the path;
// that a result is a JSON value; and that the canonical form of the path
// selects the same.
func FuzzEval(f *testing.F) {
	for _, s := range pathSeeds(f) {
		for _, doc := range documentSeeds() {
			f.Add(s, doc)
		}
	}
	f.Fuzz(func(t *testing.T, s, doc string) {
		p, err := jsonpath.Parse(s, jsonpath.Plain)
		if err != nil || asltest.HugeSliceStep(p.String()) {
			return
		}
		root, ok := read(doc)
		if !ok {
			return
		}
		before := encode(root)
		got, err := p.Eval(root, root)
		if after := encode(root); after != before {
			t.Fatalf("Eval(%q) changed its input from %s to %s", s, before, after)
		}
		canonical := checkCanonical(t, s, p, jsonpath.Plain)
		again, againErr := canonical.Eval(root, root)
		if err != nil {
			if missing, ok := errors.AsType[*jsonpath.MissingError](err); !ok || missing.Path != s || missing.Reason == "" {
				t.Fatalf("Eval(%q) on %s = %v, want a *MissingError quoting the path", s, doc, err)
			}
			if againErr == nil {
				t.Fatalf("Eval(%q) on %s is missing, but its canonical form %q selects %s", s, doc, canonical.String(), encode(again))
			}
			return
		}
		if got == nil {
			t.Fatalf("Eval(%q) on %s returned neither a value nor an error", s, doc)
		}
		if againErr != nil || encode(again) != encode(got) {
			t.Fatalf("Eval(%q) on %s = %s, but its canonical form %q gives %s, %v", s, doc, encode(got), canonical.String(), encode(again), againErr)
		}
	})
}

// FuzzPlace checks ResultPath's primitive on any Reference Path, input and
// value (stepfunctions-asl.md 4.4): Place never panics or changes its input;
// it fails only with a *PlaceError quoting the path; and reading the path
// back from the result gives the value placed.
func FuzzPlace(f *testing.F) {
	for _, s := range pathSeeds(f) {
		for _, doc := range documentSeeds() {
			f.Add(s, doc, `{"placed":[1]}`)
		}
	}
	f.Add("$.a.b.c", `{"a":{"b":1}}`, `2`)
	f.Add("$.a[1].c", `{"a":[{},{"c":0}]}`, `"v"`)
	f.Fuzz(func(t *testing.T, s, doc, placed string) {
		p, err := jsonpath.Parse(s, jsonpath.Reference)
		if err != nil {
			return
		}
		root, ok := read(doc)
		if !ok {
			return
		}
		v, ok := read(placed)
		if !ok {
			return
		}
		before := encode(root)
		out, err := p.Place(root, v)
		if after := encode(root); after != before {
			t.Fatalf("Place(%q) changed its input from %s to %s", s, before, after)
		}
		if err != nil {
			if refused, ok := errors.AsType[*jsonpath.PlaceError](err); !ok || refused.Path != s || refused.Reason == "" {
				t.Fatalf("Place(%q) into %s = %v, want a *PlaceError quoting the path", s, doc, err)
			}
			return
		}
		if p.IsContext() {
			t.Fatalf("Place(%q) wrote through a context path into %s", s, doc)
		}
		got, err := p.Eval(out, nil)
		if err != nil || encode(got) != encode(v) {
			t.Fatalf("after Place(%q, %s) into %s the result %s reads back %s, %v", s, placed, doc, encode(out), encode(got), err)
		}
		twice, err := p.Place(out, v)
		if err != nil || encode(twice) != encode(out) {
			t.Fatalf("placing %s at %q a second time changed %s to %s, %v", placed, s, encode(out), encode(twice), err)
		}
	})
}

// pythonSlice lists the indexes Python's seq[start:end:step] selects from a
// sequence of n items: the rule the dialect's slices follow
// (stepfunctions-asl.md 4.5). It is CPython's PySlice_AdjustIndices, in
// arbitrary precision so no bound overflows.
func pythonSlice(n int, start, end, step *int) []int {
	st := big.NewInt(1)
	if step != nil {
		st = big.NewInt(int64(*step))
	}
	length := big.NewInt(int64(n))
	clamp := func(b *int, absent, lo, hi *big.Int) *big.Int {
		if b == nil {
			return absent
		}
		v := big.NewInt(int64(*b))
		if v.Sign() < 0 {
			v.Add(v, length)
		}
		if v.Cmp(lo) < 0 {
			return lo
		}
		if v.Cmp(hi) > 0 {
			return hi
		}
		return v
	}
	var out []int
	if st.Sign() > 0 {
		i := clamp(start, big.NewInt(0), big.NewInt(0), length)
		stop := clamp(end, length, big.NewInt(0), length)
		for ; i.Cmp(stop) < 0; i = new(big.Int).Add(i, st) {
			out = append(out, int(i.Int64()))
		}
		return out
	}
	last := big.NewInt(int64(n - 1))
	i := clamp(start, last, big.NewInt(-1), last)
	stop := clamp(end, big.NewInt(-1), big.NewInt(-1), last)
	for ; i.Cmp(stop) > 0; i = new(big.Int).Add(i, st) {
		out = append(out, int(i.Int64()))
	}
	return out
}

// bound draws an optional slice bound: small values around the list's ends,
// and the extremes an int holds.
func bound(t *rapid.T, label string) *int {
	if rapid.Bool().Draw(t, label+"Absent") {
		return nil
	}
	n := rapid.OneOf(
		rapid.IntRange(-9, 9),
		rapid.SampledFrom([]int{math.MinInt64, math.MinInt64 + 1, math.MinInt32, math.MaxInt32, math.MaxInt64 - 1, math.MaxInt64}),
	).Draw(t, label)
	return &n
}

func boundText(b *int) string {
	if b == nil {
		return ""
	}
	return strconv.Itoa(*b)
}

// A slice selects what Python's slice of the same bounds selects, whatever
// the bounds: they clamp, negatives count from the end, a negative step
// walks backwards (stepfunctions-asl.md 4.5).
func TestSliceSelectsWhatPythonSlices(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(0, 7).Draw(t, "length")
		list := make(document.List, n)
		for i := range list {
			list[i] = document.Number(strconv.Itoa(i))
		}
		start, end, step := bound(t, "start"), bound(t, "end"), bound(t, "step")
		if step != nil && *step == 0 {
			// Refused at parse time: "a slice step cannot be 0".
			return
		}
		s := "$[" + boundText(start) + ":" + boundText(end)
		if step != nil {
			s += ":" + boundText(step)
		}
		s += "]"
		if asltest.HugeSliceStep(s) {
			return
		}
		p, err := jsonpath.Parse(s, jsonpath.Plain)
		if err != nil {
			t.Fatalf("Parse(%q) = %v", s, err)
		}
		got, err := p.Eval(list, nil)
		if err != nil {
			t.Fatalf("Eval(%q) on %s = %v", s, encode(list), err)
		}
		want := document.List{}
		for _, i := range pythonSlice(n, start, end, step) {
			want = append(want, list[i])
		}
		if encode(got) != encode(want) {
			t.Fatalf("Eval(%q) on %s = %s, want %s", s, encode(list), encode(got), encode(want))
		}
	})
}

// model is an independent evaluator of the indefinite steps over the same
// tree: each step maps the nodes selected so far to the nodes it selects
// from them, in document order.
type model func(nodes []document.Value) []document.Value

func childrenOf(v document.Value) []document.Value {
	switch x := v.(type) {
	case document.Map:
		out := make([]document.Value, 0, len(x))
		for _, e := range x {
			out = append(out, e.Value)
		}
		return out
	case document.List:
		return x
	case document.Null, document.Bool, document.Number, document.String:
	}
	return nil
}

// each applies pick to every node in turn.
func each(pick func(v document.Value) []document.Value) model {
	return func(nodes []document.Value) []document.Value {
		out := make([]document.Value, 0, len(nodes))
		for _, v := range nodes {
			out = append(out, pick(v)...)
		}
		return out
	}
}

// everywhere applies pick to a node and then to each of its descendants,
// depth first.
func everywhere(pick func(v document.Value) []document.Value) model {
	var visit func(v document.Value) []document.Value
	visit = func(v document.Value) []document.Value {
		out := pick(v)
		for _, c := range childrenOf(v) {
			out = append(out, visit(c)...)
		}
		return out
	}
	return each(visit)
}

func pickName(name string) func(document.Value) []document.Value {
	return func(v document.Value) []document.Value {
		if m, ok := v.(document.Map); ok {
			if x := lookup(m, name); x != nil {
				return []document.Value{x}
			}
		}
		return nil
	}
}

func pickIndexes(indexes ...int) func(document.Value) []document.Value {
	return func(v document.Value) []document.Value {
		l, ok := v.(document.List)
		if !ok {
			return nil
		}
		var out []document.Value
		for _, i := range indexes {
			if i < 0 {
				i += len(l)
			}
			if i >= 0 && i < len(l) {
				out = append(out, l[i])
			}
		}
		return out
	}
}

// drawStep draws one path step as text and as the model's reading of it.
func drawStep(t *rapid.T, label string) (string, model) {
	name := rapid.SampledFrom([]string{"a", "b", "c"}).Draw(t, label+"name")
	index := rapid.IntRange(-3, 3).Draw(t, label+"index")
	switch rapid.IntRange(0, 8).Draw(t, label+"kind") {
	case 0:
		return "." + name, each(pickName(name))
	case 1:
		return "['" + name + "']", each(pickName(name))
	case 2:
		return fmt.Sprintf("[%d]", index), each(pickIndexes(index))
	case 3:
		return rapid.SampledFrom([]string{".*", "[*]"}).Draw(t, label+"star"), each(childrenOf)
	case 4:
		other := rapid.IntRange(-3, 3).Draw(t, label+"other")
		return fmt.Sprintf("[%d,%d]", index, other), each(pickIndexes(index, other))
	case 5:
		return ".." + name, everywhere(pickName(name))
	case 6:
		return "..*", everywhere(childrenOf)
	case 7:
		return fmt.Sprintf("..[%d]", index), everywhere(pickIndexes(index))
	default:
		start, end := index, rapid.IntRange(-3, 3).Draw(t, label+"end")
		return fmt.Sprintf("[%d:%d]", start, end), each(func(v document.Value) []document.Value {
			l, ok := v.(document.List)
			if !ok {
				return nil
			}
			var out []document.Value
			for _, i := range pythonSlice(len(l), &start, &end, nil) {
				out = append(out, l[i])
			}
			return out
		})
	}
}

// smallTree draws a JSON value over the keys a, b and c, so drawn steps
// often select something.
func smallTree(t *rapid.T, depth int, label string) document.Value {
	kind := rapid.IntRange(0, 4).Draw(t, label+"kind")
	if depth == 0 {
		kind = rapid.IntRange(0, 2).Draw(t, label+"leaf")
	}
	switch kind {
	case 0:
		return document.Number(strconv.Itoa(rapid.IntRange(0, 9).Draw(t, label+"n")))
	case 1:
		return document.String(rapid.SampledFrom([]string{"", "x", "y"}).Draw(t, label+"s"))
	case 2:
		return rapid.SampledFrom([]document.Value{document.Null{}, document.Bool(true), document.Bool(false)}).Draw(t, label+"c")
	case 3:
		out := document.List{}
		for i := range rapid.IntRange(0, 4).Draw(t, label+"len") {
			out = append(out, smallTree(t, depth-1, fmt.Sprintf("%s[%d]", label, i)))
		}
		return out
	default:
		out := document.Map{}
		for _, k := range rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"a", "b", "c"}), 0, 3, rapid.ID[string]).Draw(t, label+"keys") {
			out = append(out, document.Entry{Key: k, Value: smallTree(t, depth-1, label+"."+k)})
		}
		return out
	}
}

// A Plain Path selects, step by step, what the model selects: names and
// indexes from one node, wildcards every child, unions and slices by
// position, ".." at every depth in document order; a path with only names
// and indexes gives its one node or is missing, any other the matches as an
// array (stepfunctions-asl.md 4.5).
func TestPlainPathSelectsWhatTheModelSelects(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		root := smallTree(t, 4, "in")
		var path strings.Builder
		path.WriteString("$")
		nodes := []document.Value{root}
		definite := true
		for i := range rapid.IntRange(0, 4).Draw(t, "steps") {
			text, step := drawStep(t, fmt.Sprintf("step%d", i))
			path.WriteString(text)
			nodes = step(nodes)
			if !strings.HasPrefix(text, ".") && !strings.HasPrefix(text, "['") && (!strings.HasPrefix(text, "[") || strings.ContainsAny(text, ",:*")) {
				definite = false
			}
			if strings.HasPrefix(text, "..") || text == ".*" {
				definite = false
			}
		}
		p, err := jsonpath.Parse(path.String(), jsonpath.Plain)
		if err != nil {
			t.Fatalf("Parse(%q) = %v", path.String(), err)
		}
		got, err := p.Eval(root, nil)
		if definite {
			switch {
			case len(nodes) == 0:
				if _, missing := errors.AsType[*jsonpath.MissingError](err); !missing {
					t.Fatalf("Eval(%q) on %s = %s, %v, want a *MissingError", path.String(), encode(root), text(got), err)
				}
			case err != nil || encode(got) != encode(nodes[0]):
				t.Fatalf("Eval(%q) on %s = %s, %v, want %s", path.String(), encode(root), text(got), err, encode(nodes[0]))
			}
			return
		}
		want := append(make(document.List, 0, len(nodes)), nodes...)
		if err != nil || encode(got) != encode(want) {
			t.Fatalf("Eval(%q) on %s = %s, %v, want %s", path.String(), encode(root), text(got), err, encode(want))
		}
	})
}

// referenceSteps draws the names and indexes of a Reference Path.
func referenceSteps(t *rapid.T) string {
	var b strings.Builder
	b.WriteString("$")
	for i := range rapid.IntRange(0, 5).Draw(t, "steps") {
		if rapid.IntRange(0, 3).Draw(t, fmt.Sprintf("kind%d", i)) == 0 {
			fmt.Fprintf(&b, "[%d]", rapid.IntRange(0, 3).Draw(t, fmt.Sprintf("index%d", i)))
			continue
		}
		b.WriteString("." + rapid.SampledFrom([]string{"a", "b", "c", "d"}).Draw(t, fmt.Sprintf("name%d", i)))
	}
	return b.String()
}

// What Place puts at a Reference Path, the path reads back; every sibling
// the path does not pass through is untouched; and Place fails exactly
// when a step meets a value that is not an object, or an index the array
// does not hold (stepfunctions-asl.md 4.4).
func TestPlaceThenEvalReturnsTheValue(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		root := smallTree(t, 4, "in")
		s := referenceSteps(t)
		v := smallTree(t, 2, "value")
		p := mustParse(t, s)
		before := encode(root)
		out, err := p.Place(root, v)
		if encode(root) != before {
			t.Fatalf("Place(%q) changed its input from %s to %s", s, before, encode(root))
		}
		if err != nil {
			if _, refused := errors.AsType[*jsonpath.PlaceError](err); !refused {
				t.Fatalf("Place(%q) into %s = %v, want a *PlaceError", s, before, err)
			}
			return
		}
		got, err := p.Eval(out, nil)
		if err != nil || encode(got) != encode(v) {
			t.Fatalf("after Place(%q, %s) into %s, %s reads back %s, %v", s, encode(v), before, encode(out), text(got), err)
		}
		// A definite path that existed before and does not share the placed
		// path's first step still selects the same node.
		other, want := walk(t, root)
		if other == "$" || s == "$" || firstStep(s) == firstStep(other) {
			return
		}
		q, err := jsonpath.Parse(other, jsonpath.Reference)
		if err != nil {
			t.Fatalf("Parse(%q) = %v", other, err)
		}
		kept, err := q.Eval(out, nil)
		if err != nil || encode(kept) != encode(want) {
			t.Fatalf("Place(%q) into %s changed %q from %s to %s, %v", s, before, other, encode(want), text(kept), err)
		}
	})
}

// firstStep is the root and first step of a path of shorthand names and
// indexes, such as "$.a" or "$[0]".
func firstStep(path string) string {
	rest := path[1:]
	for i := 1; i < len(rest); i++ {
		if rest[i] == '.' || rest[i] == '[' {
			return "$" + rest[:i]
		}
	}
	return path
}
