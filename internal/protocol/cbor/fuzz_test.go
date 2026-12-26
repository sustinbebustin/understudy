package cbor_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/fuzzseed"
	"github.com/sustinbebustin/understudy/internal/protocol/cbor"
)

// A decode allocates at most this: a value and a slice slot for every byte,
// doubled as containers grow, never the lengths a head declares.
const (
	cborFixedBytes   = 64 << 10
	cborBytesPerByte = 512
)

// FuzzDecode checks the properties malformed-input handling rests on
// (wire-cbor.md section 7): Decode never panics, failing only with a
// *MalformedError that names its problem, allocates by the bytes it is
// given, and a tree it accepts encodes canonically and decodes back to
// itself. Seeds are the rpcv2Cbor compliance bodies, heads declaring more
// than they hold, and every regression input under testdata/fuzz.
func FuzzDecode(f *testing.F) {
	for _, body := range fuzzseed.CorpusBodies(f, "rpcv2Cbor") {
		f.Add(body)
	}
	for _, hostile := range []string{
		"\x9b\x00\x00\x00\x00\xff\xff\xff\xff", "\xbb\x7f\xff\xff\xff\xff\xff\xff\xff", "\x7b\x00\x00\x00\x00\xff\xff\xff\xff", "\x5b\xff\xff\xff\xff\xff\xff\xff\xff",
		strings.Repeat("\x9a\x00\x00\xff\xff", 100), strings.Repeat("\x9f", 200), strings.Repeat("\x81", 129), strings.Repeat("\xc0", 200) + "\x00",
	} {
		f.Add([]byte(hostile))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		var v cbor.Value
		var err error
		allocated := fuzzseed.Allocated(func() { v, err = cbor.Decode(body) })
		if limit := uint64(cborFixedBytes + cborBytesPerByte*len(body)); allocated > limit {
			t.Fatalf("decoding %d bytes allocated %d, over %d", len(body), allocated, limit)
		}
		if err != nil {
			if malformed, ok := errors.AsType[*cbor.MalformedError](err); !ok || malformed.Problem == 0 {
				t.Fatalf("Decode(%x) error = %v, want a *MalformedError naming its problem", body, err)
			}
			return
		}
		canonical, err := cbor.Encode(v)
		if err != nil {
			t.Fatalf("Encode of the tree decoded from %x: %v", body, err)
		}
		again, err := cbor.Decode(canonical)
		if err != nil {
			t.Fatalf("accepted %x but rejected its canonical form %x: %v", body, canonical, err)
		}
		if !sameValue(again, v) {
			t.Fatalf("accepted %x as\n%s\nbut its canonical form %x decodes to\n%s", body, diag(v), canonical, diag(again))
		}
		if twice, err := cbor.Encode(again); err != nil || !bytes.Equal(twice, canonical) {
			t.Fatalf("re-encoding is not canonical: %x then %x (%v)", canonical, twice, err)
		}
	})
}
