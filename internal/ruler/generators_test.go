package ruler

import (
	"slices"
	"strconv"
	"strings"

	"pgregory.net/rapid"
)

// edgeStrings are values and operands where string rules have edges: case
// folds that change length, characters outside the BMP, text that reads as a
// number, a literal or an address, and wildcard metacharacters.
var edgeStrings = []string{
	"", "a", "b", "ab", "aB", "AB", "abc", "abab", "aab", "a*b", `a\b`, "a.b", `a"b`, "\t", " ",
	"\u00e9", "\u00c9", "e\u0301", "\u00df", "SS", "ss", "\u1e9e", "\u017f", "s", "\u212a", "k", "\u0131", "I", "\u0130", "i\u0307",
	"\u0149", "\ufb01", "FI", "\u03a3", "\u03c3", "\u03c2", "\U0001f600", "a\U0001f600", "\U00010400", "\U00010428", "\ue000", "\uffff",
	"0", "1", "10", "1.0", "1e1", "0A", "true", "null",
	"10.0.0.1", "10.0.0.255", "010.0.0.1", "10.0.0.1 ", "::", "::1", "2001:db8::1", "2001:0DB8:0:0:0:0:0:1", "::ffff:10.0.0.1",
}

// comparableNumbers are JSON numbers Ruler compares by value, with several
// spellings of one value and neighbors at the edge of binary64's precision.
var comparableNumbers = []string{
	"0", "-0", "0.0", "0e5", "1", "1.0", "10e-1", "0.1", "0.10", "1e-1", "-1", "-1.0", "10", "1e1", "1E+1", "300", "3.0e2",
	"5000000000", "5000000001", "5e9", "4999999999.999999", "123456789012345", "1234567890123456",
	"9007199254740991", "9007199254740992", "0.30000000000000004", "0.3", "4.9e-324", "1e22", "1e23", "0.000001", "1e-6",
}

// incomparableNumbers are JSON numbers binary64 cannot hold, which Ruler
// compares by text only (V20 to V23).
var incomparableNumbers = []string{"9007199254740993", "12345678901234567890", "0.1234567890123456789", "1e400", "1e-400"}

func drawString(t *rapid.T) string {
	return quoteJSON(rapid.SampledFrom(edgeStrings).Draw(t, "string"))
}

func drawNonEmptyString(t *rapid.T) string {
	return quoteJSON(rapid.SampledFrom(edgeStrings[1:]).Draw(t, "non-empty string"))
}

func drawNumber(t *rapid.T) string {
	return rapid.SampledFrom(comparableNumbers).Draw(t, "number")
}

// drawGlob draws a wildcard operand without consecutive "*", which Ruler
// rejects.
func drawGlob(t *rapid.T) string {
	parts := rapid.SliceOfN(rapid.SampledFrom([]string{"*", "a", "b", "ab", `\*`, `\\`, "\u00e9", "\U0001f600"}), 0, 5).Draw(t, "glob")
	return quoteJSON(strings.Join(slices.CompactFunc(parts, func(a, b string) bool { return a == "*" && b == "*" }), ""))
}

// drawScalar draws an event value.
func drawScalar(t *rapid.T) string {
	switch rapid.IntRange(0, 9).Draw(t, "scalar kind") {
	case 0:
		return rapid.SampledFrom([]string{"true", "false", "null"}).Draw(t, "literal")
	case 1:
		return rapid.SampledFrom(incomparableNumbers).Draw(t, "incomparable number")
	case 2, 3, 4:
		return drawNumber(t)
	}
	return drawString(t)
}

// drawOperand draws one operand or a list of up to three.
func drawOperand(t *rapid.T, draw func(*rapid.T) string) string {
	es := make([]string, rapid.IntRange(1, 3).Draw(t, "list length"))
	for i := range es {
		es[i] = draw(t)
	}
	if len(es) == 1 && rapid.Bool().Draw(t, "bare operand") {
		return es[0]
	}
	return "[" + strings.Join(es, ",") + "]"
}

// ruleForms draws one rule of each form except cidr, a list a property can
// index. A string rule may be an IP literal, which Ruler compiles to an
// address range.
var ruleForms = []func(*rapid.T) string{
	drawScalar,
	func(t *rapid.T) string { return `{"exactly":` + drawString(t) + `}` },
	func(t *rapid.T) string { return `{"prefix":` + drawString(t) + `}` },
	func(t *rapid.T) string { return `{"suffix":` + drawString(t) + `}` },
	func(t *rapid.T) string { return `{"equals-ignore-case":` + drawString(t) + `}` },
	func(t *rapid.T) string { return `{"prefix":{"equals-ignore-case":` + drawString(t) + `}}` },
	func(t *rapid.T) string { return `{"suffix":{"equals-ignore-case":` + drawString(t) + `}}` },
	func(t *rapid.T) string { return `{"wildcard":` + drawGlob(t) + `}` },
	func(t *rapid.T) string { return `{"anything-but":` + drawOperand(t, drawString) + `}` },
	func(t *rapid.T) string { return `{"anything-but":` + drawOperand(t, drawNumber) + `}` },
	func(t *rapid.T) string {
		return `{"anything-but":{"prefix":` + drawOperand(t, drawNonEmptyString) + `}}`
	},
	func(t *rapid.T) string {
		return `{"anything-but":{"suffix":` + drawOperand(t, drawNonEmptyString) + `}}`
	},
	func(t *rapid.T) string {
		return `{"anything-but":{"equals-ignore-case":` + drawOperand(t, drawString) + `}}`
	},
	func(t *rapid.T) string { return `{"anything-but":{"wildcard":` + drawOperand(t, drawGlob) + `}}` },
	func(t *rapid.T) string {
		op := rapid.SampledFrom([]string{"=", "<", "<=", ">", ">="}).Draw(t, "comparison")
		return `{"numeric":["` + op + `",` + drawNumber(t) + `]}`
	},
	func(t *rapid.T) string {
		return `{"exists":` + strconv.FormatBool(rapid.Bool().Draw(t, "exists")) + `}`
	},
}

func drawRule(t *rapid.T) string { return rapid.SampledFrom(ruleForms).Draw(t, "form")(t) }

func drawCIDR(t *rapid.T) string {
	addr := rapid.SampledFrom([]string{"10.0.0.1", "0.0.0.0", "2001:db8::1", "::"}).Draw(t, "address")
	return `{"cidr":"` + addr + "/" + strconv.Itoa(rapid.IntRange(0, 31).Draw(t, "bits")) + `"}`
}

// quoteJSON writes s as a JSON string, escaping only what JSON requires.
func quoteJSON(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20:
			b.WriteString(`\u00`)
			b.WriteString(strconv.FormatInt(int64(r>>4), 16))
			b.WriteString(strconv.FormatInt(int64(r&0xF), 16))
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
