package logsfilter

import (
	"encoding/json"
	"regexp"
	"regexp/syntax"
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

// A counted repetition matches between its bounds. Either bound can be left
// out: "Either m or n can be omitted if you chose not to define a minimum or
// maximum", says AWS's syntax page of {m, n}, so {,n} counts from zero
// (logs-filter-patterns.md rule N4; documentation only, no recording).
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
			"," + strconv.Itoa(hi):                    k <= hi,
			strconv.Itoa(lo) + "," + strconv.Itoa(hi): lo <= k && k <= hi,
		} {
			pattern := "%^a{" + bounds + "}$%"
			if got := Match(mustCompile(t, Options{}, pattern), message); got != want {
				t.Fatalf("%s on %q = %t, want %t", pattern, message, got, want)
			}
		}
	})
}

// A {,n} is a repetition exactly where {0,n} would be one: where RE2 would
// start a repetition, which is where the text before it is an expression of
// its own. That leaves out the inside of a character class and the brace
// after a backslash. The reference writes the zero in at those places and
// nowhere else, so a {,n} elsewhere, a count RE2 reads as text ({,02}), {,}
// and an unclosed {,2 all reach RE2 as written: AWS's reading of them is
// unknown (logs-filter-patterns.md rule N4). A count over RE2's limit of
// 1000 is refused, as {0,1001} is.
func TestPropertyOmittedMinimumIsARepetitionWhereRE2StartsOne(t *testing.T) {
	t.Parallel()
	omitted := regexp.MustCompile(`\{,(0|[1-9]\d*)\}`)
	counts := []string{"{,2}", "{,0}", "{,02}", "{,}", "{,2", "{2,}", "{,1000}", "{,1001}"}
	// A class may open with a member ], hold a POSIX name and stay unclosed.
	// Its - makes a range of the characters around it, so the [ of a [: that
	// ends a range opens no name, while a - after a name or a \d is a member.
	class := rapid.Custom(func(t *rapid.T) string {
		open := rapid.SampledFrom([]string{"[", "[^", "[]", "[^]"}).Draw(t, "open")
		members := rapid.SliceOfN(rapid.SampledFrom(append([]string{"a", "A", "-", "[:alpha:]", "[", ":", "^", `\]`, `\d`, `\x41`}, counts...)), 0, 4).Draw(t, "members")
		closer := rapid.SampledFrom([]string{"]", "]", "]", ""}).Draw(t, "closer")
		return open + strings.Join(members, "") + closer
	})
	// A lone [ opens a class that runs on into the pieces after it.
	piece := rapid.OneOf(class, rapid.SampledFrom(append([]string{"a", "{", "}", "[", "]", "-", ":", `\{`, `\[`, `\\`, `\d`, "|", "*"}, counts...)))
	rapid.Check(t, func(t *rapid.T) {
		body := strings.Join(rapid.SliceOfN(piece, 1, 6).Draw(t, "body"), "")
		var reference strings.Builder
		copied := 0
		for _, at := range omitted.FindAllStringIndex(body, -1) {
			if _, err := syntax.Parse(body[:at[0]], syntax.Perl); err == nil {
				reference.WriteString(body[copied:at[0]] + "{0")
				copied = at[0] + 1
			}
		}
		reference.WriteString(body[copied:])
		_, wantErr := regexp.Compile(reference.String())
		got, err := compileRegex(body, 0)
		if (err == nil) != (wantErr == nil) {
			t.Fatalf("compileRegex(%q) = %v, but RE2 on %q = %v", body, err, reference.String(), wantErr)
		}
		if err == nil && got.String() != reference.String() {
			t.Fatalf("compileRegex(%q) compiled %q, want %q", body, got.String(), reference.String())
		}
	})
}
