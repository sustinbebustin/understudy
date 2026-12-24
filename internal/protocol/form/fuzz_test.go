package form_test

import (
	"cmp"
	"maps"
	"math/big"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/fuzzseed"
	"github.com/sustinbebustin/understudy/internal/protocol/form"
)

// A form allocates at most this: its nodes, each a few hundred bytes for as
// little as two bytes of key.
const (
	formFixedBytes   = 256 << 10
	formBytesPerByte = 1024
)

// number is a decimal segment's value, and false for any other segment.
func number(segment string) (*big.Int, bool) {
	if segment == "" || strings.Trim(segment, "0123456789") != "" {
		return nil, false
	}
	return new(big.Int).SetString(segment, 10)
}

// checkForm compares an accepted form with want, what net/url reads in the
// same text.
func checkForm(t *testing.T, v *form.Values, want url.Values) {
	t.Helper()
	indexes := map[*form.Node]map[string]*big.Int{}
	for key, values := range want {
		if n := strings.Count(key, ".") + 1; n > form.MaxKeySegments {
			t.Fatalf("Parse accepts the key %q of %d segments, over %d", key, n, form.MaxKeySegments)
		}
		node := v.Root()
		for segment := range strings.SplitSeq(key, ".") {
			child, ok := node.Child(segment)
			if !ok {
				t.Fatalf("Parse has no node for %q", key)
			}
			if indexes[node] == nil {
				indexes[node] = map[string]*big.Int{}
			}
			if n, ok := number(segment); ok {
				indexes[node][child.Key()] = n
			}
			node = child
		}
		if got, ok := node.Value(); !ok || got != values[0] {
			t.Fatalf("Parse reads %q = %q, %v; want %q", key, got, ok, values[0])
		}
	}
	for node, numbers := range indexes {
		inOrder := slices.SortedFunc(maps.Keys(numbers), func(a, b string) int {
			// Two spellings of one number, 2 and 02, keep their text order.
			return cmp.Or(numbers[a].Cmp(numbers[b]), strings.Compare(a, b))
		})
		got := make([]string, 0, len(inOrder))
		for _, child := range node.Indexed() {
			got = append(got, child.Key())
		}
		if !slices.Equal(got, inOrder) {
			t.Fatalf("the indexes under %q are %q, want %q", node.Key(), got, inOrder)
		}
	}
}

// FuzzParse parses arbitrary form text: it never panics, a refusal's
// message stays small, and an accepted form holds what net/url reads for
// each key, its keys within the depth limit and its indexes in numeric
// order.
func FuzzParse(f *testing.F) {
	for _, c := range fuzzseed.CorpusRequests(f, "awsQuery") {
		f.Add(string(c.Body))
	}
	for _, s := range []string{"", "&&", "=", "a", "a=%zz", "a=%", "%2E=1", "a.b=1&a=2&a.b=3", "a.1=x&a.01=y&a.99999999999999999999=z", "m.10.k=x&m.2.k=y&m.1.k=z&3=w&.4=v", strings.Repeat("a.", 40), strings.Repeat("a.", 31) + "b=c", "a+b=c+d", "\xff=\xfe", "a;b=c"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		var v *form.Values
		var perr *form.ParseError
		allocated := fuzzseed.Allocated(func() { v, perr = form.Parse(s) })
		if limit := uint64(formFixedBytes + formBytesPerByte*len(s)); allocated > limit {
			t.Fatalf("parsing %d bytes allocated %d, over %d", len(s), allocated, limit)
		}
		if perr != nil {
			if n := len(perr.Message()); n > 512 {
				t.Fatalf("the refusal of a %d-byte form is %d bytes long", len(s), n)
			}
			return
		}
		// net/url refuses ';', which a form keeps as text.
		want, err := url.ParseQuery(strings.ReplaceAll(s, ";", "%3B"))
		if err != nil {
			t.Fatalf("Parse accepts %q, net/url refuses it: %v", s, err)
		}
		checkForm(t, v, want)
	})
}
