package jsonpath_test

import (
	"errors"
	"testing"

	"github.com/sustinbebustin/understudy/internal/protocol/smithy/document"
	"github.com/sustinbebustin/understudy/internal/service/sfn/asl/jsonpath"
)

// Each Plain construct of stepfunctions-asl.md 4.5 prints in a canonical
// form that parses again to the same form; the canonical spelling is
// understudy's.
func TestPlainPathCanonicalForm(t *testing.T) {
	tests := []struct{ in, want string }{
		{"$.vals[-3:]", "$.vals[-3:]"},
		{"$.a[0,1]", "$.a[0,1]"},
		{"$.a[0:2]", "$.a[0:2]"},
		{"$.a[::2]", "$.a[::2]"},
		{"$[*][*]", "$[*][*]"},
		{"$.*", "$[*]"},
		{"$.order..product", "$.order..product"},
		{"$..*", "$..*"},
		{"$..['a b']", "$..['a b']"},
		{"$.abc.['def ghi']", "$.abc['def ghi']"},
		{`$.store\.book`, "$['store.book']"},
		{`$['it\'s']`, `$['it\'s']`},
		{`$["dq"]`, "$.dq"},
		{"$.users[?(@.status == 0)]", "$.users[?(@.status == 0)]"},
		{`$.a[?(@['x y'] != "s")]`, `$.a[?(@['x y'] != 's')]`},
		{"$.a[?(@.b>=1.5)]", "$.a[?(@.b >= 1.5)]"},
		{"$.a[?(@ == null)]", "$.a[?(@ == null)]"},
		{"$.a[?(@.b==AMOUNT_PAID)]", "$.a[?(@.b == 'AMOUNT_PAID')]"},
		{"$$.Execution.Input", "$$.Execution.Input"},
	}
	for _, tt := range tests {
		p, err := jsonpath.Parse(tt.in, jsonpath.Plain)
		if err != nil {
			t.Errorf("Parse(%q) = %v", tt.in, err)
			continue
		}
		if p.String() != tt.want {
			t.Errorf("Parse(%q).String() = %q, want %q", tt.in, p.String(), tt.want)
		}
		q, err := jsonpath.Parse(p.String(), jsonpath.Plain)
		if err != nil || q.String() != p.String() {
			t.Errorf("Parse(%q) = %q, %v; want the same canonical form", p.String(), q.String(), err)
		}
	}
}

// End finds the whole of a path that is followed by another argument or the
// end of the list, whether or not understudy supports the path.
func TestEndOfAPathArgument(t *testing.T) {
	for _, path := range []string{
		"$", "$$.Execution.Id", "$.a[0,1]", "$['c,)]']", `$["c',)"]`, `$['it\'s,)']`,
		"$.a.f(1,(2))", "$.a.f(x')')",
		"$.a[?(@.b == 'x,)]')].c", "$.a[(@.length-1)]", "$.a[?(@.b == O'Brien)]",
		"$.a[?(@.b =~ /it's/)]", `$.a[?(@.b =~ /x\)\)/)]`, `$.a[?(@.b =~ /a\]\]x/)]`, `$.a[(@.b =~ /^\(x/)]`,
	} {
		for _, rest := range []string{"", ", 'x')", ")"} {
			const before = "f('(', "
			s := before + path + rest
			if got, want := jsonpath.End(s, len(before)), len(before)+len(path); got != want {
				t.Errorf("End(%q, %d) = %d, want %d", s, len(before), got, want)
			}
		}
	}
	for _, s := range []string{"$['a, 1)", "$.a[0, 1)", "$.a[?(@.b == 1], 2"} {
		if got := jsonpath.End(s, 0); got != len(s) {
			t.Errorf("End(%q, 0) = %d, want %d: nothing ends an unterminated path", s, got, len(s))
		}
	}
}

// A "$$" path reads the context object (stepfunctions-asl.md 4.7).
func TestIsContext(t *testing.T) {
	for s, want := range map[string]bool{"$$.Map.Item.Value": true, "$$": true, "$.a": false, "$": false} {
		p, err := jsonpath.Parse(s, jsonpath.Reference)
		if err != nil || p.IsContext() != want {
			t.Errorf("Parse(%q).IsContext() = %v, %v; want %v", s, p.IsContext(), err, want)
		}
	}
}

// Only a backslash before a double quote in a single-quoted name is recorded
// (stepfunctions-asl.md 4.5). Every other backslash in quotes is dropped and
// the character after it taken literally, by understudy's choice (ASL-19).
func TestQuotedEscapesUnrecorded(t *testing.T) {
	for _, tt := range []struct{ path, input string }{
		{`$['it\'s']`, `{"it's":"found"}`},
		{`$['a\\b']`, `{"a\\b":"found"}`},
		{`$['a\b']`, `{"ab":"found"}`},
		{`$["a\"b"]`, `{"a\"b":"found"}`},
		{`$["a\'b"]`, `{"a'b":"found"}`},
	} {
		got, err := parse(t, tt.path, jsonpath.Reference).Eval(decode(t, tt.input), nil)
		if err != nil || !equal(got, document.String("found")) {
			t.Errorf("Eval(%s) on %s = %v, %v; want \"found\"", tt.path, tt.input, got, err)
		}
	}
	filter := `$[?(@.b == 'x\"y')]`
	got, err := parse(t, filter, jsonpath.Plain).Eval(decode(t, `[{"b":"x\"y"}]`), nil)
	if err != nil || !equal(got, decode(t, `[{"b":"x\"y"}]`)) {
		t.Errorf("Eval(%s) = %v, %v; want the element whose b is x\"y", filter, got, err)
	}
}

// Malformed filters, slices and name lists do not parse.
func TestParseRefusesMalformedPlainConstructs(t *testing.T) {
	for _, s := range []string{
		"$.a[?()]", "$.a[?( )]", "$.a[?(@.b]", "$.a[?(@[x] == 1)]",
		"$.a[?(@.b == )]", "$.a[?(@.b == 'x' 2)]", `$.a[?(@.b\) == 1)]`,
		"$.a[0::0]", "$.a[1,]", "$.a['b',]", "$.a['b',0]", "$.a['b','c'", "$.a[?@.b == 1]", "$.a[*", "$...a", "$.a b",
	} {
		p, err := jsonpath.Parse(s, jsonpath.Plain)
		if _, ok := errors.AsType[*jsonpath.SyntaxError](err); !ok {
			t.Errorf("Parse(%q) = %q, %v; want a *SyntaxError", s, p.String(), err)
		}
	}
}
