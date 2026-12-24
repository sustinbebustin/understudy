package awschunked_test

import (
	"bytes"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/awschunked"
	"github.com/sustinbebustin/understudy/internal/fuzzseed"
)

// Reading a body allocates at most this: the reader's line buffer and
// io.ReadAll's doubling output, never a declared chunk or decoded length.
const (
	readFixedBytes   = 256 << 10
	readBytesPerByte = 16
)

// FuzzReader reads arbitrary bytes in every mode: the reader never panics,
// never returns more than the declared decoded length, never allocates by a
// length the body only claims, and what it accepts without signatures
// frames again to a body it reads back the same.
func FuzzReader(f *testing.F) {
	const sig = ";chunk-signature=" + seed
	f.Add(uint8(0), int64(5), "", []byte("5\r\nhello\r\n0\r\n\r\n"))
	f.Add(uint8(0), int64(4), "", []byte("5\r\nhello\r\n0\r\n\r\n"))
	f.Add(uint8(0), int64(6), "", []byte("5\r\nhello\r\n0\r\n\r\n"))
	f.Add(uint8(1), int64(5), "x-amz-checksum-crc32", []byte("5\r\nhello\r\n0\r\nx-amz-checksum-crc32:NhCmhg==\r\n\r\n"))
	f.Add(uint8(1), int64(5), "x-amz-checksum-crc32", []byte("5\r\nhello\r\n0\r\nx-amz-checksum-crc32:NhCmhg==\n\r\n\r\n"))
	f.Add(uint8(2), int64(5), "", []byte("5"+sig+"\r\nhello\r\n0"+sig+"\r\n\r\n"))
	f.Add(uint8(3), int64(5), "x-amz-checksum-crc32", []byte("5"+sig+"\r\nhello\r\n0"+sig+"\r\nx-amz-checksum-crc32:NhCmhg==\r\nx-amz-trailer-signature:"+seed+"\r\n\r\n"))
	f.Add(uint8(0), int64(1)<<40, "", []byte("ffffffffff\r\nhello"))
	f.Add(uint8(0), int64(0), "", []byte("ffffffffffffffffffff\r\n"))
	f.Add(uint8(0), int64(1), "", []byte("-1\r\n\r\n0\r\n\r\n"))
	f.Add(uint8(0), int64(5), "", []byte("5\nhello\n0\n\n"))
	f.Add(uint8(0), int64(5), "", []byte(strings.Repeat("0", 5000)+"5\r\nhello\r\n0\r\n\r\n"))
	f.Add(uint8(1), int64(0), "a", []byte("0\r\n"+strings.Repeat("a:b\r\n", 2000)+"\r\n"))
	f.Fuzz(func(t *testing.T, mode uint8, declared int64, trailer string, wire []byte) {
		length, err := awschunked.ParseLength(strconv.FormatInt(declared, 10))
		if err != nil {
			t.Skip()
		}
		m := allModes[int(mode)%len(allModes)]
		opts := awschunked.Options{DecodedLength: length, Trailer: trailer, Seed: seed}
		r := awschunked.NewReader(bytes.NewReader(wire), m, opts)
		var data []byte
		allocated := fuzzseed.Allocated(func() { data, err = io.ReadAll(r) })
		if limit := uint64(readFixedBytes + readBytesPerByte*len(wire)); allocated > limit {
			t.Fatalf("%v: reading %d bytes allocated %d, over %d", m, len(wire), allocated, limit)
		}
		if int64(len(data)) > declared {
			t.Fatalf("%v: the reader returned %d bytes of a body declared as %d", m, len(data), declared)
		}
		if err != nil {
			return
		}
		if int64(len(data)) != declared {
			t.Fatalf("%v: the reader accepted %d bytes of a body declared as %d", m, len(data), declared)
		}
		var again bytes.Buffer
		w := awschunked.NewWriter(&again, awschunked.PlainChunked, awschunked.WriterOptions{})
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := w.Finish(); err != nil {
			t.Fatal(err)
		}
		reread, err := io.ReadAll(awschunked.NewReader(&again, awschunked.PlainChunked, awschunked.Options{DecodedLength: length}))
		if err != nil || !bytes.Equal(reread, data) {
			t.Fatalf("%v: %d accepted bytes framed again read back as %d bytes, error %v", m, len(data), len(reread), err)
		}
	})
}
