package ruler

import (
	"bytes"
	"encoding/json"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// fuzzProfiles are every profile whose grammar, limits or options differ.
func fuzzProfiles() []Profile {
	return []Profile{
		EventBridge{},
		EventBridge{Options: Options{MalformedOr: MalformedOrOrdinaryKey}},
		SNS{Scope: MessageAttributes},
		SNS{Scope: MessageBody},
		LambdaESM{},
	}
}

// FuzzCompileMatch checks that no pattern or event text panics, that a
// rejection always has a cause and texts, and that compiling and matching
// give the same answer twice. Seeds are the differential corpus.
func FuzzCompileMatch(f *testing.F) {
	for _, c := range diffCases() {
		f.Add(c.pattern, c.event)
	}
	f.Fuzz(func(t *testing.T, pattern, event string) {
		for _, prof := range fuzzProfiles() {
			first, err := Compile([]byte(pattern), prof)
			second, again := Compile([]byte(pattern), prof)
			if err != nil {
				if err.Cause == nil || err.Detail == "" || err.Message() == "" {
					t.Fatalf("%T: Compile(%q) = %#v, an error without a cause or text", prof, pattern, err)
				}
				if again == nil || again.Message() != err.Message() {
					t.Fatalf("%T: Compile(%q) = %q, then %v", prof, pattern, err.Message(), again)
				}
				continue
			}
			if again != nil {
				t.Fatalf("%T: Compile(%q) accepted once, then %q", prof, pattern, again.Message())
			}
			if prof.input() != InputEvent {
				continue
			}
			a, aErr := Match(first, []byte(event))
			b, bErr := Match(second, []byte(event))
			if a != b || (aErr == nil) != (bErr == nil) {
				t.Fatalf("%T: %q against %q = %t %v, then %t %v", prof, pattern, event, a, aErr, b, bErr)
			}
			if a && aErr != nil {
				t.Fatalf("%T: %q against %q matched with error %v", prof, pattern, event, aErr)
			}
		}
	})
}

// FuzzReserialize checks the one printer the package has: the text it
// writes parses again and prints as itself.
func FuzzReserialize(f *testing.F) {
	for _, c := range diffCases() {
		f.Add([]byte(c.pattern))
	}
	for _, n := range slices.Concat(comparableNumbers, incomparableNumbers) {
		f.Add([]byte(`{"n":[` + n + `]}`))
	}
	f.Fuzz(func(t *testing.T, src []byte) {
		// SyntaxError allows a sequence of values, and a policy is one.
		if _, malformed := SyntaxError(src); malformed || !json.Valid(src) {
			return
		}
		once := reserialize(src)
		if message, malformed := SyntaxError(once); malformed {
			t.Fatalf("reserialize(%q) = %q, which is not JSON: %s", src, once, message)
		}
		if twice := reserialize(once); !bytes.Equal(once, twice) {
			t.Fatalf("reserialize(%q) = %q, then %q", src, once, twice)
		}
	})
}

// exactRat is the exact value of a number comparableNumber accepts. A zero is
// taken from its float: big.Rat would raise ten to the exponent of
// 0e999999999.
func exactRat(t *testing.T, text string) *big.Rat {
	t.Helper()
	if isZeroText(text) {
		return new(big.Rat)
	}
	r, ok := new(big.Rat).SetString(text)
	if !ok {
		t.Fatalf("comparableNumber accepted %q, which big.Rat does not read", text)
	}
	return r
}

// FuzzNumericComparison checks every numeric comparison against exact
// decimal arithmetic. EventBridge matches numbers binary64 holds exactly and
// treats any other event number as no number (matching-engines.md 4.5).
func FuzzNumericComparison(f *testing.F) {
	all := slices.Concat(comparableNumbers, incomparableNumbers)
	for i, a := range all {
		f.Add(a, all[(i+1)%len(all)])
		f.Add(a, a)
	}
	holds := map[string]func(cmp int) bool{
		"=": func(c int) bool { return c == 0 }, "<": func(c int) bool { return c < 0 }, "<=": func(c int) bool { return c <= 0 },
		">": func(c int) bool { return c > 0 }, ">=": func(c int) bool { return c >= 0 },
	}
	f.Fuzz(func(t *testing.T, operand, value string) {
		if !isJSONNumber(operand) || !isJSONNumber(value) || max(len(operand), len(value)) > 400 {
			return
		}
		_, operandOK := comparableNumber(operand)
		_, valueOK := comparableNumber(value)
		for op, want := range holds {
			p, err := Compile([]byte(`{"n":[{"numeric":["`+op+`",`+operand+`]}]}`), EventBridge{})
			if (err == nil) != operandOK {
				t.Fatalf("numeric %s %s: err = %v, comparable = %t", op, operand, err, operandOK)
			}
			if err != nil {
				return
			}
			got, matchErr := Match(p, []byte(`{"n":`+value+`}`))
			if matchErr != nil {
				t.Fatalf("matching %s: %v", value, matchErr)
			}
			if expected := valueOK && want(exactRat(t, value).Cmp(exactRat(t, operand))); got != expected {
				t.Fatalf("%s %s %s = %t, exact arithmetic says %t", value, op, operand, got, expected)
			}
		}
	})
}

// globRegexp writes a wildcard operand parseGlob accepts as a regular
// expression, the reference for glob.matches.
func globRegexp(t *testing.T, pattern string) *regexp.Regexp {
	t.Helper()
	var b strings.Builder
	b.WriteString(`(?s)\A`)
	escaped := false
	for _, r := range pattern {
		switch {
		case escaped:
			b.WriteString(regexp.QuoteMeta(string(r)))
			escaped = false
		case r == '\\':
			escaped = true
		case r == '*':
			b.WriteString(`.*`)
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString(`\z`)
	re, err := regexp.Compile(b.String())
	if err != nil {
		t.Fatalf("reference for %q: %v", pattern, err)
	}
	return re
}

// FuzzWildcard checks wildcard matching against a regular expression, and
// that the complexity measure of an accepted operand stays within its cap.
func FuzzWildcard(f *testing.F) {
	for _, p := range []string{"", "*", "a*b", "*a*a*", `a\*b`, `\\*`, "*\u00e9*", "*.png", "/Users/*/dir/doc.txt"} {
		for _, s := range []string{"", "ab", "aab", "a*b", `\`, "x\u00e9y", "a.png", "/Users/me/dir/doc.txt"} {
			f.Add(p, s)
		}
	}
	f.Fuzz(func(t *testing.T, pattern, value string) {
		pattern, value = strings.ToValidUTF8(pattern, "?"), strings.ToValidUTF8(value, "?")
		if len(pattern) > 200 || len(value) > 1000 {
			return
		}
		g, rejected := parseGlob(pattern)
		if rejected != "" {
			return
		}
		if got, want := g.matches(value), globRegexp(t, pattern).MatchString(value); got != want {
			t.Fatalf("wildcard %q on %q = %t, reference %t", pattern, value, got, want)
		}
		const limit = 11
		if c := wildcardComplexity([]glob{g}, limit); c < 0 || c > limit {
			t.Fatalf("wildcardComplexity(%q) = %d, outside 0 to %d", pattern, c, limit)
		}
	})
}

// FuzzMatcherAlgebra lets the fuzzer drive the draws of the matcher
// properties in algebra_test.go.
func FuzzMatcherAlgebra(f *testing.F) {
	f.Fuzz(rapid.MakeFuzz(func(t *rapid.T) {
		properties := []func(*rapid.T){checkUnion, checkComplement, checkUnrelatedBranch, checkFromEvent}
		rapid.SampledFrom(properties).Draw(t, "property")(t)
	}))
}
