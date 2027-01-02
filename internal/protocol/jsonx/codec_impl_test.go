package jsonx_test

import (
	"bytes"
	"testing"
	"unicode/utf8"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/protocol/jsonx"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy/document"
)

// clientText draws a string a request can carry: decodedString with bytes
// that are not UTF-8 mixed in.
func clientText() *rapid.Generator[string] {
	invalid := rapid.SampledFrom([]string{"", "\xff", "\xf2\xf2", "caf\xe9", "\xed\xa0"})
	return rapid.Custom(func(t *rapid.T) string {
		return decodedString().Draw(t, "head") + invalid.Draw(t, "invalid") + decodedString().Draw(t, "tail")
	})
}

// stored holds client text everywhere a persisted document can: a field, a
// map key, a union variant and a Verbatim value.
type stored struct {
	Text   string            `json:"text"`
	ByName map[string]string `json:"byName"`
	State  messageState      `json:"state"`
	Doc    orderedDoc        `json:"doc"`
}

// Marshal never fails on what a client sent: one string that is not UTF-8
// would otherwise keep the whole server's state from being saved. What it
// writes is UTF-8 that Unmarshal accepts and that a second save writes again.
func TestCodecSavesTextThatIsNotUTF8(t *testing.T) {
	c := testCodec(t)
	rapid.Check(t, func(t *rapid.T) {
		v := stored{
			Text:   clientText().Draw(t, "text"),
			ByName: rapid.MapOfN(clientText(), clientText(), 0, 4).Draw(t, "byName"),
			State:  inFlight{Receipt: clientText().Draw(t, "receipt")},
			Doc:    orderedDoc{{Key: clientText().Draw(t, "name"), Value: document.String(clientText().Draw(t, "value"))}},
		}
		data, err := c.Marshal(v)
		if err != nil {
			t.Fatalf("Marshal(%+q) = %v", v, err)
		}
		if !utf8.Valid(data) {
			t.Fatalf("Marshal(%+q) is not UTF-8: %q", v, data)
		}
		var back struct {
			stored
			Doc map[string]string `json:"doc"`
		}
		if err := c.Unmarshal(data, &back); err != nil {
			t.Fatalf("Unmarshal(%s) = %v", data, err)
		}
		if utf8.ValidString(v.Text) && back.Text != v.Text {
			t.Fatalf("the UTF-8 text %q reads back as %q", v.Text, back.Text)
		}
		again, err := c.Marshal(back)
		if err != nil || !bytes.Equal(again, data) {
			t.Fatalf("the loaded value saves as %s, %v; want %s", again, err, data)
		}
	})
}

// Each byte that is not UTF-8 is saved as U+FFFD, the character JSON
// and XML responses show in its place. Of two map keys that then read the
// same, one entry is kept.
func TestCodecReplacesInvalidBytes(t *testing.T) {
	for _, tt := range []struct {
		name string
		in   any
		want string
	}{
		{"a string", "caf\xe9", `"caf\ufffd"`},
		{"a lone surrogate", orderedDoc{{Key: "a", Value: document.String("\xed\xa0\x80")}}, `{"a":"\ufffd"}`},
		{"map keys that become equal", map[string]int{"\xfe": 1, "\xff": 1}, `{"\ufffd":1}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := jsonx.Marshal(tt.in)
			if err != nil {
				t.Fatal(err)
			}
			if want := bytes.ReplaceAll([]byte(tt.want), []byte(`\ufffd`), []byte("\ufffd")); !bytes.Equal(got, want) {
				t.Errorf("Marshal(%+q) = %s, want %s", tt.in, got, want)
			}
		})
	}
}
