package xmlw_test

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/fuzzseed"
	"github.com/sustinbebustin/understudy/internal/protocol/xmlw"
)

// A document allocates at most this: encoding/xml's buffers and one node
// per element, which takes four bytes to write.
const (
	xmlFixedBytes   = 256 << 10
	xmlBytesPerByte = 1024
)

func xmlDepth(n *xmlw.Node) int {
	deepest := 0
	for _, c := range n.Children {
		deepest = max(deepest, xmlDepth(c))
	}
	return deepest + 1
}

// prefixed puts a decoded local name back under a prefix: encoding/xml takes
// a name such as 0 after one and not alone. It leaves a name that kept its
// colon (":a", "a:") as it came.
func prefixed(prefix, name string) string {
	if strings.Contains(name, ":") {
		return name
	}
	return prefix + ":" + name
}

// writeNode writes n as a new document would, each attribute under a prefix
// of its own: two that differ only in their prefix share a local name.
func writeNode(b *strings.Builder, n *xmlw.Node) {
	name := prefixed("n", n.Name)
	b.WriteString("<" + name)
	for i, a := range n.Attrs {
		b.WriteString(" " + prefixed("n"+strconv.Itoa(i), a.Name) + `="` + strings.NewReplacer("&", "&amp;", "<", "&lt;", `"`, "&quot;", "\r", "&#13;", "\n", "&#10;", "\t", "&#9;").Replace(a.Value) + `"`)
	}
	b.WriteString(">" + strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\r", "&#13;").Replace(n.Text))
	for _, c := range n.Children {
		writeNode(b, c)
	}
	b.WriteString("</" + name + ">")
}

// refusedMarkup finds in a well-formed document what Decode must not accept:
// a directive (<!DOCTYPE ...>), or a reference to an entity XML does not
// define itself. It passes over comments, CDATA sections and processing
// instructions, whose text is neither.
func refusedMarkup(doc string) (string, bool) {
	for {
		i := strings.IndexAny(doc, "<&")
		if i < 0 {
			return "", false
		}
		doc = doc[i:]
		if doc[0] == '&' {
			name, _, _ := strings.Cut(doc[1:], ";")
			if !strings.HasPrefix(name, "#") && !slices.Contains([]string{"amp", "lt", "gt", "quot", "apos"}, name) {
				return "&" + name, true
			}
			doc = doc[1:]
			continue
		}
		start, end := "<", ""
		switch {
		case strings.HasPrefix(doc, "<!--"):
			start, end = "<!--", "-->"
		case strings.HasPrefix(doc, "<![CDATA["):
			start, end = "<![CDATA[", "]]>"
		case strings.HasPrefix(doc, "<?"):
			start, end = "<?", "?>"
		case strings.HasPrefix(doc, "<!"):
			return doc, true
		}
		_, doc, _ = strings.Cut(doc[len(start):], end)
	}
}

// FuzzDecode decodes arbitrary bytes: no panic, no DOCTYPE or entity
// accepted, nesting and memory bounded, and an accepted tree written out
// plainly decodes to itself.
func FuzzDecode(f *testing.F) {
	for _, c := range fuzzseed.CorpusRequests(f, "restXml") {
		f.Add(c.Body)
	}
	for _, s := range []string{
		"", "<a/>", "<a", "<a></b>", "<a/><b/>", "<a>&lt;&#x41;&#0;</a>", "<a>&bogus;</a>", `<?xml version="1.0" encoding="UTF-16"?><a/>`, `<?xml version="1.1"?><a/>`,
		`<!DOCTYPE a [<!ENTITY x "x"><!ENTITY y "&x;&x;">]><a>&y;</a>`, `<!DOCTYPE a SYSTEM "http://localhost/"><a/>`, "<a><!-- -- --></a>", "<a><![CDATA[]]>]]></a>",
		`<!DOCTYPE a [<!ENTITY x "x">]><a>ok</a>`, "<!-- <!DOCTYPE a> &x; --><a><![CDATA[<!DOCTYPE a>&x;]]></a><?p <!a> &x;?>",
		strings.Repeat("<a>", 40), strings.Repeat("<a>", 32) + strings.Repeat("</a>", 32), strings.Repeat("<a>", 33) + strings.Repeat("</a>", 33), `<a b="1" b="2"/>`, `<a x:b="1" y:b="2"/>`, "<a:b:c/>", "<a:0/>", "<:a/>", "\xef\xbb\xbf<a/>", "\xff\xfe<a/>",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, doc []byte) {
		var root *xmlw.Node
		var err error
		allocated := fuzzseed.Allocated(func() { root, err = xmlw.Decode(bytes.NewReader(doc), int64(len(doc))) })
		if limit := uint64(xmlFixedBytes + xmlBytesPerByte*len(doc)); allocated > limit {
			t.Fatalf("decoding %d bytes allocated %d, over %d", len(doc), allocated, limit)
		}
		if err != nil {
			if _, ok := errors.AsType[*xmlw.MalformedXMLError](err); !ok {
				t.Fatalf("Decode(%q) error = %v, want a *MalformedXMLError", doc, err)
			}
			return
		}
		if markup, found := refusedMarkup(string(doc)); found {
			t.Fatalf("Decode accepts %q, which holds %q", doc, markup)
		}
		if d := xmlDepth(root); d > xmlw.MaxDepth {
			t.Fatalf("Decode accepts %d levels, over %d", d, xmlw.MaxDepth)
		}
		var b strings.Builder
		writeNode(&b, root)
		again, err := xmlw.Decode(strings.NewReader(b.String()), int64(b.Len()))
		if err != nil {
			t.Fatalf("Decode accepts %q and refuses the same tree as %q: %v", doc, b.String(), err)
		}
		// Not cmp.Diff, whose time doubles with each level of nesting.
		if !reflect.DeepEqual(root, again) {
			t.Fatalf("%q does not read back the same from %q", doc, b.String())
		}
	})
}
