package logsfilter

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"pgregory.net/rapid"
)

// allOptions are every combination of the switches.
func allOptions() []Options {
	return []Options{
		{TermBoundary: TermSubstring, FieldCount: FieldCountLastAbsorbs},
		{TermBoundary: TermSubstring, FieldCount: FieldCountExact},
		{TermBoundary: TermToken, FieldCount: FieldCountLastAbsorbs},
		{TermBoundary: TermToken, FieldCount: FieldCountExact},
	}
}

// FuzzCompileMatch checks that no pattern or message panics, that a
// rejection has a message, that every option set accepts the same patterns,
// and that compiling again, or with blanks around the pattern, answers the
// same. Seeds are the documented patterns, each beside its own message, and
// patterns that end inside an escape.
func FuzzCompileMatch(f *testing.F) {
	for _, p := range []string{`"a\`, `%a\`, `{ $.k = "a\`, `{ $.k = %a\`, `[f="a\`} {
		f.Add(p, "a")
	}
	for _, v := range corpus {
		f.Add(v.pattern, v.message())
	}
	for _, r := range residuals {
		f.Add(r.pattern, r.event)
	}
	for _, p := range securityHubPatterns {
		f.Add(p, fixtures["j7"])
	}
	f.Fuzz(func(t *testing.T, pattern, message string) {
		_, rejected := Compile(pattern)
		for _, o := range allOptions() {
			filter, err := o.Compile(pattern)
			if (err == nil) != (rejected == nil) {
				t.Fatalf("Compile(%q) = %v, but %v under %+v", pattern, rejected, err, o)
			}
			if err != nil {
				if err.Message() == "" {
					t.Fatalf("Compile(%q) = %#v, an error without a message", pattern, err)
				}
				continue
			}
			got := Match(filter, message)
			for _, same := range []string{pattern, " " + pattern + "\t"} {
				again, err := o.Compile(same)
				if err != nil {
					if utf8.RuneCountInString(same) > 1024 {
						continue
					}
					t.Fatalf("Compile accepted %q but not %q: %v", pattern, same, err)
				}
				if Match(again, message) != got {
					t.Fatalf("%q on %q = %t, but %q = %t", pattern, message, got, same, !got)
				}
			}
		}
	})
}

// quote writes s as a quoted string of the pattern syntax (rule N11).
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// FuzzQuotedTerm checks that a quoted phrase matches exactly the messages
// that contain it, and that its exclusion matches the others. A blank
// phrase matches everything.
func FuzzQuotedTerm(f *testing.F) {
	for _, s := range []string{"ERROR", `a "b" c`, `C:\x`, "%a%", "[a]", "{", "\u00e9", " ", "\u00a0", "a\nb"} {
		f.Add(s, "x"+s+"y")
		f.Add(s, "ERROR")
	}
	f.Fuzz(func(t *testing.T, phrase, message string) {
		filter, err := Compile(quote(phrase))
		if err != nil {
			if utf8.RuneCountInString(quote(phrase)) <= 1024 && utf8.ValidString(phrase) {
				t.Fatalf("Compile(%q): %v", quote(phrase), err)
			}
			return
		}
		want := strings.Contains(message, phrase) || strings.Trim(phrase, " \t\r\n") == ""
		if got := Match(filter, message); got != want {
			t.Fatalf("%q on %q = %t, want %t", quote(phrase), message, got, want)
		}
	})
}

// globRegexp writes a glob as a regular expression, the reference for
// globMatch.
func globRegexp(glob string) *regexp.Regexp {
	parts := strings.Split(glob, "*")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return regexp.MustCompile(`(?s)\A` + strings.Join(parts, `.*`) + `\z`)
}

// Every glob of up to five characters against every text of up to five: a
// matcher that places a part wrongly fails on one of them.
func TestGlobMatchOnEveryShortText(t *testing.T) {
	t.Parallel()
	// words lists every string over alphabet of at most five characters,
	// shortest first.
	words := func(alphabet string) []string {
		out := []string{""}
		for i := 0; len(out[i]) < 5; i++ {
			for _, c := range alphabet {
				out = append(out, out[i]+string(c))
			}
		}
		return out
	}
	texts := words("ab")
	for _, glob := range words("ab*") {
		reference := globRegexp(glob)
		for _, s := range texts {
			if got, want := globMatch(glob, s), reference.MatchString(s); got != want {
				t.Fatalf("globMatch(%q, %q) = %t, reference %t", glob, s, got, want)
			}
		}
	}
}

// FuzzJSONString checks a quoted JSON condition, where * is the wildcard,
// against a regular expression, and != as its complement on a member that
// is there.
func FuzzJSONString(f *testing.F) {
	for _, g := range []string{"", "*", "a*", "*a", "*a*a", "a*b*c", "a*b*bc", "**", `a"b`, `a\b`, "\u00e9*", "10"} {
		for _, s := range []string{"", "a", "abc", "aXbYc", `a"b`, `a\b`, "\u00e9t", "10"} {
			f.Add(g, s)
		}
	}
	f.Fuzz(func(t *testing.T, glob, value string) {
		if !utf8.ValidString(glob) || !utf8.ValidString(value) || len(glob) > 200 {
			return
		}
		body, err := json.Marshal(map[string]string{"k": value})
		if err != nil {
			t.Fatal(err)
		}
		want := globRegexp(glob).MatchString(value)
		for op, holds := range map[string]bool{"=": want, "!=": !want} {
			pattern := "{ $.k " + op + " " + quote(glob) + " }"
			filter, compileErr := Compile(pattern)
			if compileErr != nil {
				t.Fatalf("Compile(%q): %v", pattern, compileErr)
			}
			if got := Match(filter, string(body)); got != holds {
				t.Fatalf("%s on %s = %t, want %t", pattern, body, got, holds)
			}
		}
	})
}

// A JSON number condition compares by value whatever the spelling: scaled
// integers are the exact reference.
func TestPropertyNumericConditionsAgreeWithExactDecimals(t *testing.T) {
	t.Parallel()
	// spell writes n hundredths in one of the forms JSON and patterns share.
	spell := func(t *rapid.T, n int64) string {
		if rapid.Bool().Draw(t, "exponent") {
			return strconv.FormatInt(n, 10) + "e-2"
		}
		sign, abs := "", n
		if n < 0 {
			sign, abs = "-", -n
		}
		frac := strconv.FormatInt(100+abs%100, 10)[1:]
		return sign + strconv.FormatInt(abs/100, 10) + "." + frac
	}
	rapid.Check(t, func(t *rapid.T) {
		small := rapid.Int64Range(-300, 300)
		large := rapid.Int64Range(-999_999_999_999_999, 999_999_999_999_999)
		a := rapid.OneOf(small, large).Draw(t, "event hundredths")
		b := rapid.OneOf(small, large, rapid.Just(a)).Draw(t, "pattern hundredths")
		event, operand := spell(t, a), spell(t, b)
		for op, want := range map[string]bool{"=": a == b, "!=": a != b, "<": a < b, "<=": a <= b, ">": a > b, ">=": a >= b} {
			if got := matchJSON(t, "$.n "+op+" "+operand, `{"n":`+event+`}`); got != want {
				t.Fatalf("%s %s %s = %t, want %t", event, op, operand, got, want)
			}
			if got := Match(mustCompile(t, Options{}, "[n"+op+operand+"]"), event); got != want {
				t.Fatalf("[n%s%s] on %s = %t, want %t", op, operand, event, got, want)
			}
		}
	})
}

// A counted repetition matches between its bounds. The form without a
// minimum, {,n}, is not checked here.
func TestPropertyRegexRepetitionBounds(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		lo := rapid.IntRange(0, 6).Draw(t, "min")
		hi := rapid.IntRange(lo, 8).Draw(t, "max")
		k := rapid.IntRange(0, 10).Draw(t, "count")
		message := strings.Repeat("a", k)
		for bounds, want := range map[string]bool{
			strconv.Itoa(lo):                          k == lo,
			strconv.Itoa(lo) + ",":                    k >= lo,
			strconv.Itoa(lo) + "," + strconv.Itoa(hi): lo <= k && k <= hi,
		} {
			pattern := "%^a{" + bounds + "}$%"
			if got := Match(mustCompile(t, Options{}, pattern), message); got != want {
				t.Fatalf("%s on %q = %t, want %t", pattern, message, got, want)
			}
		}
	})
}
