package intrinsic_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/protocol/jsonx"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl/asltest"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl/intrinsic"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl/jsonpath"
)

// callSeeds are the calls the fixture definitions use and one call per
// function and argument form (stepfunctions-asl.md 5.1, 5.2).
func callSeeds(f *testing.F) []string {
	f.Helper()
	_, calls := asltest.Expressions(f)
	return append(calls,
		`States.Format('{} \{\} \\ \' {}', $.s, 1)`, `States.Format($.s, $.a)`, `States.StringToJson($.j)`,
		`States.JsonToString($)`, `States.Array()`, `States.Array('a', 1, 1.5e3, true, false, null, $.a, $$.Execution.Id)`,
		`States.ArrayPartition($.a, 2)`, `States.ArrayContains($.a, 1.0)`, `States.ArrayRange(1, 9, 2)`,
		`States.ArrayRange(9, 1, -2)`, `States.ArrayGetItem($.a, 0)`, `States.ArrayLength($.a)`, `States.ArrayUnique($.a)`,
		`States.Base64Encode($.s)`, `States.Base64Decode('aGk=')`, `States.Hash($.s, 'SHA-256')`,
		`States.JsonMerge($.o, $.o, false)`, `States.MathRandom(1, 10)`, `States.MathRandom(1, 10, 7)`,
		`States.MathAdd(2147483647, -1)`, `States.StringSplit($.s, ' ,')`, `States.UUID()`,
		`States.ArrayGetItem(States.StringSplit($.s, ' '), States.MathAdd(States.ArrayLength($.a), -1))`,
		`States.Array($.a[0], $.a[-1], $.a[0:2], $..x, $.a[?(@ > 1)])`,
	)
}

// inputSeeds are inputs the call seeds read.
func inputSeeds() []string {
	return []string{
		`{"a":[1,2,2,3.0],"s":"a b,c","j":"{\"k\":[1]}","o":{"k":{"x":1}},"n":2147483647,"Execution":{"Id":"x"}}`,
		`{"a":[],"s":"","j":"","o":{}}`,
		`{}`,
	}
}

// fixed is the Source of the fuzz targets: one UUID and the start of every
// range.
type fixed struct{}

func (fixed) UUID() string                { return "00000000-0000-4000-8000-000000000000" }
func (fixed) Random(start, _ int64) int64 { return start }

// FuzzParse checks that the definition parser can hand any string to Parse:
// it never panics, refuses with a *SyntaxError quoting the expression, and
// keeps an accepted call's text and function name.
func FuzzParse(f *testing.F) {
	for _, s := range callSeeds(f) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		c, err := intrinsic.Parse(s)
		if err != nil {
			if syntax, ok := errors.AsType[*intrinsic.SyntaxError](err); !ok || syntax.Expr != s || syntax.Reason == "" {
				t.Fatalf("Parse(%q) = %v, want a *SyntaxError quoting the expression with a reason", s, err)
			}
			return
		}
		if c.Text() != s {
			t.Fatalf("Parse(%q).Text() = %q, want the call as written", s, c.Text())
		}
		if !strings.HasPrefix(c.Function(), "States.") || !strings.HasPrefix(s, c.Function()+"(") {
			t.Fatalf("Parse(%q).Function() = %q, want the name the call starts with", s, c.Function())
		}
	})
}

// FuzzEval checks that evaluating any accepted call on any JSON input never
// panics; that it fails only with a *FunctionError carrying AWS's detail or
// with the *jsonpath.MissingError of a path argument; and that with a fixed
// Source the result is a JSON value that is the same every time.
func FuzzEval(f *testing.F) {
	for _, s := range callSeeds(f) {
		for _, in := range inputSeeds() {
			f.Add(s, in)
		}
	}
	f.Fuzz(func(t *testing.T, s, in string) {
		c, err := intrinsic.Parse(s)
		if err != nil || asltest.HugeSliceStep(s) {
			return
		}
		d := jsonx.NewDecoder([]byte(in))
		input, err := d.ReadValue()
		if err == nil {
			err = d.End()
		}
		if err != nil {
			return
		}
		got, err := c.Eval(input, input, fixed{})
		again, againErr := c.Eval(input, input, fixed{})
		if err != nil {
			fe, isFunction := errors.AsType[*intrinsic.FunctionError](err)
			_, isMissing := errors.AsType[*jsonpath.MissingError](err)
			if !isMissing && (!isFunction || fe.Detail == "") {
				t.Fatalf("%s on %s = %v, want a *FunctionError with a detail or a *jsonpath.MissingError", s, in, err)
			}
			if againErr == nil || againErr.Error() != err.Error() {
				t.Fatalf("%s on %s failed with %v, then gave %v", s, in, err, againErr)
			}
			return
		}
		if got == nil {
			t.Fatalf("%s on %s returned neither a value nor an error", s, in)
		}
		text := encode(got)
		if strings.HasPrefix(text, "<unencodable") {
			t.Fatalf("%s on %s returned a value that is not JSON: %s", s, in, text)
		}
		if againErr != nil || encode(again) != text {
			t.Fatalf("%s on %s = %s, then %s, %v", s, in, text, encode(again), againErr)
		}
	})
}
