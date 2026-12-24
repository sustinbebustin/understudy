package auth_test

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awschunked"
)

const specTrailer = "x-amz-checksum-crc32c"

// specChain signs an aws-chunked body from the specification
// (https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-streaming.html,
// https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-streaming-trailers.html):
// each signature covers the one before it.
type specChain struct {
	key          []byte
	stamp, scope string
	prev         string
}

func newSpecChain(c specCredential, stamp, seed string) *specChain {
	key := []byte("AWS4" + c.secret)
	for _, part := range []string{c.date, c.region, c.service, "aws4_request"} {
		key = specHMAC(key, part)
	}
	return &specChain{key: key, stamp: stamp, scope: c.scope(), prev: seed}
}

func (s *specChain) link(algorithm string, hashes ...string) string {
	sts := strings.Join(append([]string{algorithm, s.stamp, s.scope, s.prev}, hashes...), "\n")
	s.prev = specHex(specHMAC(s.key, sts))
	return s.prev
}

func (s *specChain) chunk(data []byte) string {
	sig := s.link("AWS4-HMAC-SHA256-PAYLOAD", specHash(nil), specHash(data))
	return strconv.FormatInt(int64(len(data)), 16) + ";chunk-signature=" + sig + "\r\n" + string(data)
}

func (s *specChain) trailer(value string) string {
	line := specTrailer + ":" + value + "\n"
	return line + "\r\n" + "x-amz-trailer-signature:" + s.link("AWS4-HMAC-SHA256-TRAILER", specHash([]byte(line))) + "\r\n"
}

// signedStream is a streamed upload signed by the specification: the
// credentials auth verifies its chunks with, and the framed body.
type signedStream struct {
	header  auth.SigV4Header
	mode    awschunked.Mode
	data    []byte
	trailer string
	secret  string
	wire    []byte
}

func drawSignedStream(t *rapid.T) signedStream {
	now := time.Unix(rapid.Int64Range(946684800, 4102444800).Draw(t, "now"), 0).UTC()
	region, err := aws.KnownRegions().Parse("us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	stamp := now.Format(specStamp)
	c := specCredential{key: "AKID", secret: rapid.StringMatching(`[A-Za-z0-9/+]{40}`).Draw(t, "secret"), date: stamp[:8], region: "us-east-1", service: "s3"}
	seed := specHash([]byte(c.secret + stamp)) // stands for the header signature
	s := signedStream{
		header: auth.SigV4Header{Credential: auth.Credential{Key: c.key, Date: c.date, Region: region, Service: c.service}, Signature: seed, Time: now},
		mode:   awschunked.Signed,
		secret: c.secret,
	}
	chain := newSpecChain(c, stamp, seed)
	var b strings.Builder
	// Only the last data chunk may hold under 8,192 bytes.
	if rapid.Bool().Draw(t, "full chunk") {
		full := bytes.Repeat([]byte{rapid.Byte().Draw(t, "fill")}, 8192)
		s.data = append(s.data, full...)
		b.WriteString(chain.chunk(full) + "\r\n")
	}
	if tail := rapid.SliceOfN(rapid.Byte(), 0, 40).Draw(t, "tail"); len(tail) > 0 {
		s.data = append(s.data, tail...)
		b.WriteString(chain.chunk(tail) + "\r\n")
	}
	b.WriteString(chain.chunk(nil))
	if rapid.Bool().Draw(t, "trailer") {
		s.mode, s.trailer = awschunked.SignedTrailer, rapid.StringMatching(`[A-Za-z0-9+/]{6}==`).Draw(t, "checksum")
		b.WriteString(chain.trailer(s.trailer))
	}
	b.WriteString("\r\n")
	s.wire = []byte(b.String())
	return s
}

// decode reads wire as S3 does under signature verification.
func (s signedStream) decode(t *rapid.T, wire []byte) ([]byte, http.Header, error) {
	length, err := awschunked.ParseLength(strconv.Itoa(len(s.data)))
	if err != nil {
		t.Fatal(err)
	}
	v := auth.ChunkSignatureVerifier(s.header, s.secret)
	r := awschunked.NewReader(bytes.NewReader(wire), s.mode, awschunked.Options{
		DecodedLength: length, Trailer: specTrailer, Seed: s.header.Signature,
		OnChunkSignature: func(prev string, signed awschunked.SignedPayload, sig string) error {
			if signed.Kind == awschunked.TrailerSigned {
				return v.Trailer(prev, signed.SHA256, sig)
			}
			return v.Chunk(prev, signed.SHA256, sig)
		},
	})
	data, err := io.ReadAll(r)
	trailers, _ := r.Trailers()
	return data, trailers, err
}

// A body signed chunk by chunk as the specification says decodes to its
// data and trailer. With one byte changed it is refused, or, where the
// framing allows two spellings, decodes to the same data and trailer.
func checkSignedStream(t *rapid.T) {
	s := drawSignedStream(t)
	trailer := http.CanonicalHeaderKey(specTrailer)
	data, trailers, err := s.decode(t, s.wire)
	if err != nil || !bytes.Equal(data, s.data) || trailers.Get(trailer) != s.trailer {
		t.Fatalf("a signed stream decodes to %d bytes, trailers %v, error %v; want %d bytes and trailer %q", len(data), trailers, err, len(s.data), s.trailer)
	}
	// Half the changes land in the framing after the data, which a long
	// body would otherwise hide.
	last := len(s.wire) - 1
	i := rapid.OneOf(rapid.IntRange(0, last), rapid.IntRange(max(0, last-300), last)).Draw(t, "index")
	mutated := slices.Clone(s.wire)
	mutated[i] = rapid.Byte().Filter(func(b byte) bool { return b != s.wire[i] }).Draw(t, "byte")
	data, trailers, err = s.decode(t, mutated)
	if err == nil && (!bytes.Equal(data, s.data) || trailers.Get(trailer) != s.trailer) {
		t.Fatalf("byte %d changed from %q to %q decodes to other data or another trailer (%v) with every signature accepted", i, s.wire[i], mutated[i], trailers)
	}
	// A body cut short anywhere is refused.
	if _, _, err := s.decode(t, s.wire[:rapid.IntRange(0, last).Draw(t, "cut")]); err == nil {
		t.Fatal("a body cut short was accepted")
	}
}

func TestSignedStreamAgreesWithTheSpecification(t *testing.T) {
	rapid.Check(t, checkSignedStream)
}

func FuzzSignedStream(f *testing.F) {
	f.Fuzz(rapid.MakeFuzz(checkSignedStream))
}
