package checksum_test

import (
	"encoding/base64"
	"testing"

	"github.com/sustinbebustin/understudy/internal/checksum"
)

// FuzzChecksum checks every algorithm over arbitrary bytes and a client's
// arbitrary header value: a digest does not depend on how the bytes were
// split, the CRCs of two parts combine to the CRC of the whole, a sum's own
// text verifies, and any other text verifies only when it is the same
// canonical base64.
func FuzzChecksum(f *testing.F) {
	f.Add([]byte("123456789"), uint16(4), "y/Q5Jg==")
	f.Add([]byte{}, uint16(0), "AAAAAA==")
	f.Add([]byte("a"), uint16(1), "AAAAAA==\n")
	f.Add(make([]byte, 1025), uint16(1000), "////")
	f.Add(make([]byte, 241), uint16(240), "AAAAAB==")
	f.Fuzz(func(t *testing.T, data []byte, at uint16, value string) {
		cut := int(at) % (len(data) + 1)
		for _, alg := range checksum.Algorithms() {
			whole := sumOf(t, alg, data)
			h, err := checksum.New(alg)
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range [][]byte{data[:cut], data[cut:]} {
				if _, err := h.Write(part); err != nil {
					t.Fatal(err)
				}
			}
			if split := h.Checksum(); split != whole {
				t.Fatalf("%v of %x is %v whole and %v split at %d", alg, data, whole, split, cut)
			}
			if err := checksum.Verify(whole.String(), whole); err != nil {
				t.Fatalf("%v refuses its own text: %v", alg, err)
			}
			if checksum.Verify(value, whole) == nil && value != base64.StdEncoding.EncodeToString(whole.Bytes()) {
				t.Fatalf("%v accepts %q for %v", alg, value, whole)
			}
			if !alg.Combinable() {
				continue
			}
			combined, err := checksum.Combine(alg, []checksum.Part{
				{Sum: sumOf(t, alg, data[:cut]), Size: int64(cut)}, {Sum: sumOf(t, alg, data[cut:]), Size: int64(len(data) - cut)},
			})
			if err != nil || combined != whole {
				t.Fatalf("%v parts split at %d combine to %v, error %v; the whole is %v", alg, cut, combined, err, whole)
			}
		}
	})
}
