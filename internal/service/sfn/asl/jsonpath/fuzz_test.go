package jsonpath_test

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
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

// refStep is one step of a Reference Path: a member name, or with isIndex
// an array index.
type refStep struct {
	name    string
	index   int
	isIndex bool
}

// placeModel is ResultPath's rule written out (stepfunctions-asl.md 4.4).
// cur is the node the steps start from, nil when it does not exist yet. A
// name step goes into an object's member, or makes the object when there is
// no node; an index step goes into an element the array holds; no other
// step can be taken. The node after the last step becomes v: an existing
// member keeps its place and a new one goes last, as in the documented
// example. It reports false for a path that cannot be placed.
func placeModel(cur document.Value, steps []refStep, v document.Value) (document.Value, bool) {
	if len(steps) == 0 {
		return v, true
	}
	s := steps[0]
	if s.isIndex {
		l, isList := cur.(document.List)
		if !isList || s.index >= len(l) {
			return nil, false
		}
		inner, ok := placeModel(l[s.index], steps[1:], v)
		out := slices.Clone(l)
		out[s.index] = inner
		return out, ok
	}
	m, isMap := cur.(document.Map)
	if !isMap && cur != nil {
		return nil, false
	}
	inner, ok := placeModel(lookup(m, s.name), steps[1:], v)
	out := slices.Clone(m)
	if i := slices.IndexFunc(out, func(e document.Entry) bool { return e.Key == s.name }); i >= 0 {
		out[i].Value = inner
		return out, ok
	}
	return append(out, document.Entry{Key: s.name, Value: inner}), ok
}

// quotedName reads a name from the text after "['" of a canonical path up
// to its closing "']": a backslash takes the next character literally. It
// returns the name and the text after the bracket.
func quotedName(s string) (name, rest string, ok bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
			if i == len(s) {
				return "", "", false
			}
			b.WriteByte(s[i])
		case '\'':
			rest, ok = strings.CutPrefix(s[i+1:], "]")
			return b.String(), rest, ok
		default:
			b.WriteByte(s[i])
		}
	}
	return "", "", false
}

// stepsOf reads the steps of a Reference Path from its canonical text
// (Path.String): .name for a name of letters, digits, _ and -, ['name'] for
// any other, [n] for an index. It reports false for text of another form.
func stepsOf(canonical string) ([]refStep, bool) {
	rest, ok := strings.CutPrefix(canonical, "$")
	steps := []refStep{}
	for ok && rest != "" {
		var s refStep
		switch {
		case strings.HasPrefix(rest, "['"):
			s.name, rest, ok = quotedName(rest[2:])
		case rest[0] == '[':
			var digits string
			digits, rest, ok = strings.Cut(rest[1:], "]")
			n, err := strconv.Atoi(digits)
			s, ok = refStep{index: n, isIndex: true}, ok && err == nil && n >= 0
		case rest[0] == '.':
			end := strings.IndexAny(rest[1:], ".[")
			if end < 0 {
				end = len(rest) - 1
			}
			s.name, rest, ok = rest[1:1+end], rest[1+end:], end > 0
		default:
			ok = false
		}
		steps = append(steps, s)
	}
	return steps, ok
}

// checkPlaced fails unless Place did with path p, as written in s, what
// placeModel does with its steps: it refused, with a *PlaceError quoting the
// path, exactly when the model cannot place, a "$$" path among them; and
// otherwise it returned the model's value, from which the path reads v back
// and into which placing v again changes nothing.
func checkPlaced(t fataler, s string, p jsonpath.Path, root, v, out document.Value, err error) {
	steps, isReference := stepsOf(p.String())
	want, placeable := placeModel(root, steps, v)
	if p.IsContext() {
		placeable = false
	} else if !isReference {
		t.Fatalf("the Reference Path %q prints as %q, which is not names and indexes", s, p.String())
	}
	if err != nil {
		if refused, ok := errors.AsType[*jsonpath.PlaceError](err); !ok || refused.Path != s || refused.Reason == "" {
			t.Fatalf("Place(%q) into %s = %v, want a *PlaceError quoting the path", s, encode(root), err)
		}
	}
	if (err == nil) != placeable {
		t.Fatalf("Place(%q, %s) into %s = %s, %v; the path can be placed: %t", s, encode(v), encode(root), text(out), err, placeable)
	}
	if !placeable {
		return
	}
	if encode(out) != encode(want) {
		t.Fatalf("Place(%q, %s) into %s = %s, want %s", s, encode(v), encode(root), encode(out), encode(want))
	}
	got, err := p.Eval(out, nil)
	if err != nil || encode(got) != encode(v) {
		t.Fatalf("after Place(%q, %s) into %s the result %s reads back %s, %v", s, encode(v), encode(root), encode(out), text(got), err)
	}
	twice, err := p.Place(out, v)
	if err != nil || encode(twice) != encode(out) {
		t.Fatalf("placing %s at %q a second time changed %s to %s, %v", encode(v), s, encode(out), text(twice), err)
	}
}

// FuzzPlace checks ResultPath's primitive on any Reference Path, input and
// value (stepfunctions-asl.md 4.4): Place never panics or changes its
// input, and it places or refuses as the model does (checkPlaced).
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
		checkPlaced(t, s, p, root, v, out, err)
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

// The kinds of step drawStep draws.
const (
	stepName = iota
	stepQuotedName
	stepIndex
	stepWildcard
	stepUnion
	stepDescendName
	stepDescendAll
	stepDescendIndex
	stepSlice
	stepFilter
)

// stepKinds are the kinds of step that can select from hint: names from an
// object, positions from an array, and from either a wildcard, a descent or
// a filter. For a scalar they are every kind, all of which select nothing.
func stepKinds(hint document.Value) []int {
	anywhere := []int{stepWildcard, stepDescendName, stepDescendAll, stepDescendIndex, stepFilter}
	switch hint.(type) {
	case document.Map:
		return append(anywhere, stepName, stepName, stepName, stepQuotedName, stepQuotedName)
	case document.List:
		return append(anywhere, stepIndex, stepIndex, stepUnion, stepUnion, stepSlice, stepSlice, stepFilter)
	case document.Null, document.Bool, document.Number, document.String:
	}
	return append(anywhere, stepName, stepQuotedName, stepIndex, stepUnion, stepSlice)
}

// nameIn draws a member name: four times in five one hint holds, when it is
// an object that holds any.
func nameIn(t *rapid.T, label string, hint document.Value) string {
	if m, ok := hint.(document.Map); ok && len(m) > 0 && rapid.IntRange(0, 4).Draw(t, label+"held") > 0 {
		return m[rapid.IntRange(0, len(m)-1).Draw(t, label)].Key
	}
	return rapid.SampledFrom([]string{"a", "b", "c"}).Draw(t, label)
}

// indexIn draws an array index: four times in five one hint holds, counted
// from either end, when it is an array that holds any.
func indexIn(t *rapid.T, label string, hint document.Value) int {
	if l, ok := hint.(document.List); ok && len(l) > 0 && rapid.IntRange(0, 4).Draw(t, label+"held") > 0 {
		return rapid.IntRange(-len(l), len(l)-1).Draw(t, label)
	}
	return rapid.IntRange(-3, 3).Draw(t, label)
}

// sliceOf is the model of the slice [start:end].
func sliceOf(start, end int) func(document.Value) []document.Value {
	return func(v document.Value) []document.Value {
		l, ok := v.(document.List)
		if !ok {
			return nil
		}
		var out []document.Value
		for _, i := range pythonSlice(len(l), &start, &end, nil) {
			out = append(out, l[i])
		}
		return out
	}
}

// filterModel reports whether a filter's comparison holds of got, the value
// its reference selects, nil when it selects none. Only == against a number
// is recorded (stepfunctions-asl.md 4.5); the rest is understudy's reading
// (ASL-19): a missing value never matches, values of different JSON types
// are unequal, numbers compare by value, and only numbers and strings are
// ordered.
func filterModel(got document.Value, op string, literal document.Value) bool {
	if got == nil {
		return false
	}
	order, ordered := 0, false
	switch a := got.(type) {
	case document.Number:
		if b, ok := literal.(document.Number); ok {
			x, _ := new(big.Rat).SetString(string(a))
			y, _ := new(big.Rat).SetString(string(b))
			order, ordered = x.Cmp(y), true
		}
	case document.String:
		if b, ok := literal.(document.String); ok {
			order, ordered = strings.Compare(string(a), string(b)), true
		}
	case document.Bool, document.Null:
		same := encode(got) == encode(literal)
		return (op == "==" && same) || (op == "!=" && !same)
	case document.List, document.Map:
	}
	if !ordered {
		return op == "!="
	}
	return map[string]bool{"==": order == 0, "!=": order != 0, "<": order < 0, "<=": order <= 0, ">": order > 0, ">=": order >= 0}[op]
}

// drawReference draws what a filter compares, as text and as a selector
// from the value under test: the value itself, a member or an element. Four
// times in five it is one subject holds: a member of an object, an element
// of an array, a scalar itself.
func drawReference(t *rapid.T, label string, subject document.Value) (text string, ref func(document.Value) []document.Value) {
	kind := rapid.IntRange(0, 2).Draw(t, label+"ref")
	if rapid.IntRange(0, 4).Draw(t, label+"refHeld") > 0 {
		switch subject.(type) {
		case document.Map:
			kind = 0
		case document.List:
			kind = 1
		case document.Null, document.Bool, document.Number, document.String:
			kind = 2
		}
	}
	switch kind {
	case 0:
		name := nameIn(t, label+"refName", subject)
		return "@." + name, pickName(name)
	case 1:
		index := indexIn(t, label+"refIndex", subject)
		return fmt.Sprintf("@[%d]", index), pickIndexes(index)
	}
	return "@", func(v document.Value) []document.Value { return []document.Value{v} }
}

// drawLiteral draws the literal a filter compares with, as text and as a
// value: three times in four one of found, when there is any, so that the
// comparison often holds. A number is written in one of three ways.
func drawLiteral(t *rapid.T, label string, found []document.Value) (string, document.Value) {
	literal := rapid.SampledFrom([]document.Value{
		document.Number("0"), document.Number("3"), document.Number("7"), document.String(""), document.String("x"),
		document.String("y"), document.Bool(true), document.Bool(false),
		document.Null{},
	}).Draw(t, label+"literal")
	if len(found) > 0 && rapid.IntRange(0, 3).Draw(t, label+"found") > 0 {
		literal = found[rapid.IntRange(0, len(found)-1).Draw(t, label+"which")]
	}
	switch x := literal.(type) {
	case document.String:
		return "'" + string(x) + "'", literal
	case document.Number:
		return string(x) + rapid.SampledFrom([]string{"", ".0", "e0"}).Draw(t, label+"form"), literal
	case document.Bool, document.Null, document.List, document.Map:
	}
	return encode(literal), literal
}

// drawFilter draws a filter step, [?(@<ref> <op> <literal>)], and its
// model: of an array it keeps the elements the comparison holds of, and an
// object it tests as itself (understudy's reading of Jayway, ASL-19). The
// reference and the literal are drawn to fit what the filter tests in hint:
// its elements, or hint itself when it is an object.
func drawFilter(t *rapid.T, label string, hint document.Value) (string, model) {
	subjects := []document.Value{hint}
	if l, ok := hint.(document.List); ok && len(l) > 0 {
		subjects = l
	}
	refText, ref := drawReference(t, label, subjects[rapid.IntRange(0, len(subjects)-1).Draw(t, label+"subject")])
	var found []document.Value
	for _, s := range subjects {
		for _, v := range ref(s) {
			if isScalar(v) {
				found = append(found, v)
			}
		}
	}
	literalText, literal := drawLiteral(t, label, found)
	op := rapid.SampledFrom([]string{"==", "!=", "<", "<=", ">", ">="}).Draw(t, label+"op")
	holds := func(v document.Value) bool {
		got := ref(v)
		return len(got) == 1 && filterModel(got[0], op, literal)
	}
	return fmt.Sprintf("[?(%s %s %s)]", refText, op, literalText), each(func(v document.Value) []document.Value {
		var out []document.Value
		switch x := v.(type) {
		case document.List:
			for _, e := range x {
				if holds(e) {
					out = append(out, e)
				}
			}
		case document.Map:
			if holds(x) {
				out = append(out, x)
			}
		case document.Null, document.Bool, document.Number, document.String:
		}
		return out
	})
}

// drawStep draws one path step as text and as the model's reading of it,
// and reports whether it is a name or an index, the steps of a definite
// path. It draws a kind of step that can select from one of containers, the
// arrays and objects the path selects so far, and reads its names and
// indexes off that one four times in five, so most steps select something.
func drawStep(t *rapid.T, label string, containers []document.Value) (string, model, bool) {
	var hint document.Value = document.Null{}
	if len(containers) > 0 {
		hint = containers[rapid.IntRange(0, len(containers)-1).Draw(t, label+"from")]
	}
	name, index := nameIn(t, label+"name", hint), indexIn(t, label+"index", hint)
	switch rapid.SampledFrom(stepKinds(hint)).Draw(t, label+"kind") {
	case stepName:
		return "." + name, each(pickName(name)), true
	case stepQuotedName:
		return "['" + name + "']", each(pickName(name)), true
	case stepIndex:
		return fmt.Sprintf("[%d]", index), each(pickIndexes(index)), true
	case stepWildcard:
		return rapid.SampledFrom([]string{".*", "[*]"}).Draw(t, label+"star"), each(childrenOf), false
	case stepUnion:
		other := indexIn(t, label+"other", hint)
		return fmt.Sprintf("[%d,%d]", index, other), each(pickIndexes(index, other)), false
	case stepDescendName:
		return ".." + name, everywhere(pickName(name)), false
	case stepDescendAll:
		return "..*", everywhere(childrenOf), false
	case stepDescendIndex:
		return fmt.Sprintf("..[%d]", index), everywhere(pickIndexes(index)), false
	case stepSlice:
		// Mostly an end after the start; either may count from the end.
		end := index + rapid.IntRange(-1, 3).Draw(t, label+"end")
		return fmt.Sprintf("[%d:%d]", index, end), each(sliceOf(index, end)), false
	}
	text, step := drawFilter(t, label, hint)
	return text, step, false
}

// pathTree draws a JSON value for paths to step into: an array or an
// object over the keys a, b and c, seldom empty, whose children are again
// such trees two times in three while depth lasts and smallTree scalars
// otherwise.
func pathTree(t *rapid.T, depth int, label string) document.Value {
	child := func(label string) document.Value {
		if depth > 1 && rapid.IntRange(0, 2).Draw(t, label+"deeper") > 0 {
			return pathTree(t, depth-1, label)
		}
		return smallTree(t, 0, label)
	}
	// One array in ten and one object in ten are empty.
	if rapid.Bool().Draw(t, label+"array") {
		out := make(document.List, rapid.SampledFrom([]int{0, 1, 1, 2, 2, 2, 3, 3, 3, 4}).Draw(t, label+"len"))
		for i := range out {
			out[i] = child(fmt.Sprintf("%s[%d]", label, i))
		}
		return out
	}
	keys := rapid.SampledFrom([][]string{
		{}, {"a"}, {"b"}, {"a", "b"}, {"b", "a"}, {"c", "a"}, {"c", "b"}, {"a", "b", "c"}, {"a", "b", "c"}, {"b", "c", "a"},
	}).Draw(t, label+"keys")
	out := make(document.Map, len(keys))
	for i, k := range keys {
		out[i] = document.Entry{Key: k, Value: child(label + "." + k)}
	}
	return out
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

// drawPath draws a Plain Path of up to four steps over root, each drawn to
// select from what the steps before it select (drawStep). Once those are
// scalars only, or nothing, no step selects anything, and the path stops
// there three times in four. It returns the path's text, the nodes the
// model selects, and whether the path is definite: names and indexes only.
func drawPath(t *rapid.T, root document.Value) (text string, nodes []document.Value, definite bool) {
	var path strings.Builder
	path.WriteString("$")
	nodes, definite = []document.Value{root}, true
	for i := range rapid.SampledFrom([]int{0, 1, 2, 2, 3, 3, 4, 4}).Draw(t, "steps") {
		containers := slices.DeleteFunc(slices.Clone(nodes), isScalar)
		if len(containers) == 0 && rapid.IntRange(0, 3).Draw(t, fmt.Sprintf("stop%d", i)) > 0 {
			break
		}
		text, step, one := drawStep(t, fmt.Sprintf("step%d", i), containers)
		path.WriteString(text)
		nodes = step(nodes)
		definite = definite && one
	}
	return path.String(), nodes, definite
}

// A Plain Path selects, step by step, what the model selects: names and
// indexes from one node, wildcards every child, unions and slices by
// position, ".." at every depth in document order, a filter the elements
// its comparison holds of (filterModel); a path with only names and indexes
// gives its one node or is missing, any other the matches as an array
// (stepfunctions-asl.md 4.5).
func TestPlainPathSelectsWhatTheModelSelects(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		root := pathTree(t, 4, "in")
		path, nodes, definite := drawPath(t, root)
		p, err := jsonpath.Parse(path, jsonpath.Plain)
		if err != nil {
			t.Fatalf("Parse(%q) = %v", path, err)
		}
		got, err := p.Eval(root, nil)
		if definite {
			switch {
			case len(nodes) == 0:
				if _, missing := errors.AsType[*jsonpath.MissingError](err); !missing {
					t.Fatalf("Eval(%q) on %s = %s, %v, want a *MissingError", path, encode(root), text(got), err)
				}
			case err != nil || encode(got) != encode(nodes[0]):
				t.Fatalf("Eval(%q) on %s = %s, %v, want %s", path, encode(root), text(got), err, encode(nodes[0]))
			}
			return
		}
		want := append(make(document.List, 0, len(nodes)), nodes...)
		if err != nil || encode(got) != encode(want) {
			t.Fatalf("Eval(%q) on %s = %s, %v, want %s", path, encode(root), text(got), err, encode(want))
		}
	})
}

// A filter keeps, in order, the elements of an array its comparison holds
// of, and an object when the comparison holds of the object itself
// (filterModel), for every operator, kind of reference and type of literal.
func TestFilterKeepsWhatItsComparisonHoldsOf(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		root := pathTree(t, 2, "in")
		step, kept := drawFilter(t, "filter", root)
		p, err := jsonpath.Parse("$"+step, jsonpath.Plain)
		if err != nil {
			t.Fatalf("Parse(%q) = %v", "$"+step, err)
		}
		got, err := p.Eval(root, nil)
		want := append(document.List{}, kept([]document.Value{root})...)
		if err != nil || encode(got) != encode(want) {
			t.Fatalf("Eval(%q) on %s = %s, %v, want %s", "$"+step, encode(root), text(got), err, encode(want))
		}
	})
}

// refStepAt draws the next step of a Reference Path at the node v, nil when
// the steps before it lead nowhere. Five times in six it is a member an
// object holds, or an index up to one past an array's last. Otherwise, and
// at any other node, it is one of the names a to d, which an object may
// lack, or now and then an index.
func refStepAt(t *rapid.T, label string, v document.Value) refStep {
	follows := rapid.IntRange(0, 5).Draw(t, label+"follows") > 0
	switch x := v.(type) {
	case document.Map:
		if follows && len(x) > 0 {
			return refStep{name: x[rapid.IntRange(0, len(x)-1).Draw(t, label+"member")].Key}
		}
	case document.List:
		if follows {
			return refStep{index: rapid.IntRange(0, len(x)).Draw(t, label+"element"), isIndex: true}
		}
	case document.Null, document.Bool, document.Number, document.String:
	}
	if rapid.IntRange(0, 3).Draw(t, label+"kind") == 0 {
		return refStep{index: rapid.IntRange(0, 2).Draw(t, label+"index"), isIndex: true}
	}
	return refStep{name: rapid.SampledFrom([]string{"a", "b", "c", "d"}).Draw(t, label+"name")}
}

// isScalar reports whether v is a number, a string, a boolean or null.
func isScalar(v document.Value) bool {
	switch v.(type) {
	case document.Null, document.Bool, document.Number, document.String:
		return true
	case document.List, document.Map:
	}
	return false
}

// referenceInto draws a Reference Path of up to five steps that mostly
// follows root (refStepAt), as text and as steps. At a scalar, into which
// no step can be taken, it stops three times in four.
func referenceInto(t *rapid.T, root document.Value) (string, []refStep) {
	var b strings.Builder
	b.WriteString("$")
	n := rapid.SampledFrom([]int{2, 3, 1, 4, 5, 0}).Draw(t, "steps")
	steps := make([]refStep, 0, n)
	at := root
	for i := range n {
		if isScalar(at) && rapid.IntRange(0, 3).Draw(t, fmt.Sprintf("stop%d", i)) > 0 {
			break
		}
		s := refStepAt(t, fmt.Sprintf("step%d", i), at)
		steps = append(steps, s)
		var next []document.Value
		switch {
		case s.isIndex:
			fmt.Fprintf(&b, "[%d]", s.index)
			next = pickIndexes(s.index)(at)
		case rapid.IntRange(0, 3).Draw(t, fmt.Sprintf("quoted%d", i)) == 0:
			b.WriteString("['" + s.name + "']")
			next = pickName(s.name)(at)
		default:
			b.WriteString("." + s.name)
			next = pickName(s.name)(at)
		}
		at = nil
		if len(next) == 1 {
			at = next[0]
		}
	}
	return b.String(), steps
}

// Place puts a value at a Reference Path as the model does (checkPlaced;
// stepfunctions-asl.md 4.4): it overwrites the node the path names, makes
// the objects missing on the way, and leaves everything else as it was. It
// refuses exactly when a name step meets a value that is not an object or
// an index step a value that is not an array holding that index. It never
// changes its input.
func TestPlaceAgreesWithTheModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		root := pathTree(t, 4, "in")
		s, steps := referenceInto(t, root)
		v := smallTree(t, 2, "value")
		p := mustParse(t, s)
		if read, ok := stepsOf(p.String()); !ok || !slices.Equal(read, steps) {
			t.Fatalf("the Reference Path %q prints as %q, which reads as the steps %+v, want %+v", s, p.String(), read, steps)
		}
		before := encode(root)
		out, err := p.Place(root, v)
		if encode(root) != before {
			t.Fatalf("Place(%q) changed its input from %s to %s", s, before, encode(root))
		}
		checkPlaced(t, s, p, root, v, out, err)
	})
}
