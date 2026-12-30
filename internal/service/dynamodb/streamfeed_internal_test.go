package dynamodb

import (
	"math/big"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// TestLocalSeqAbove: Local's sequence numbers order as numbers, whatever
// zeros pad them. Text order would put 21-digit 000000000000000000010 below
// 9, and the feed must not take a record at or below the last it copied
// (dynamodb-streams.md 4.3, 8.4).
func TestLocalSeqAbove(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		// The numbers of the observation: the record after last + 1.
		{"000000000000000000005", "000000000000000000002", true},
		{"000000000000000000002", "000000000000000000002", false},
		{"000000000000000000002", "000000000000000000005", false},
		{"000000000000000000010", "9", true},
		{"9", "000000000000000000010", false},
		{"1000000000000000000000", "000000000000000000999", true},
		{"000", "0", false},
	} {
		if got := localSeqAbove(c.a, c.b); got != c.want {
			t.Errorf("localSeqAbove(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
	rapid.Check(t, func(t *rapid.T) {
		number := func(label string) (string, *big.Int) {
			digits := rapid.StringMatching(`[0-9]{1,25}`).Draw(t, label)
			text := strings.Repeat("0", rapid.IntRange(0, 5).Draw(t, label+" padding")) + digits
			n, ok := new(big.Int).SetString(text, 10)
			if !ok {
				t.Fatalf("%q is not a number", text)
			}
			return text, n
		}
		a, na := number("a")
		b, nb := number("b")
		if got, want := localSeqAbove(a, b), na.Cmp(nb) > 0; got != want {
			t.Fatalf("localSeqAbove(%q, %q) = %v, want %v", a, b, got, want)
		}
	})
}
