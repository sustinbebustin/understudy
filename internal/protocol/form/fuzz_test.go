package form_test

import (
	"net/url"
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

// FuzzParse parses arbitrary form text: it never panics, a refusal's
// message stays small, and an accepted form holds what net/url reads for
// each key.
func FuzzParse(f *testing.F) {
	for _, c := range fuzzseed.CorpusRequests(f, "awsQuery") {
		f.Add(string(c.Body))
	}
	for _, s := range []string{"", "&&", "=", "a", "a=%zz", "a=%", "%2E=1", "a.b=1&a=2&a.b=3", "a.1=x&a.01=y&a.99999999999999999999=z", strings.Repeat("a.", 40), strings.Repeat("a.", 31) + "b=c", "a+b=c+d", "\xff=\xfe", "a;b=c"} {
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
		for key, values := range want {
			node := v.Root()
			for segment := range strings.SplitSeq(key, ".") {
				child, ok := node.Child(segment)
				if !ok {
					t.Fatalf("Parse(%q) has no node for %q", s, key)
				}
				node = child
			}
			if got, ok := node.Value(); !ok || got != values[0] {
				t.Fatalf("Parse(%q) reads %q = %q, %v; want %q", s, key, got, ok, values[0])
			}
			node.Indexed()
		}
	})
}
