package auth_test

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
)

// BenchmarkSigV4 is the parts of authenticating one awsJson request with
// the headers an SDK signs: reading its credentials, which every request
// pays, and normalizing and verifying it, which sigv4 verify adds. Sign is
// the client's share of the end-to-end benchmarks.
func BenchmarkSigV4(b *testing.B) {
	body := `{"QueueUrl":"http://localhost:4566/000000000000/work","MessageBody":"` + strings.Repeat("x", 1024) + `"}`
	signer := auth.Signer{AccessKeyID: "test", SecretAccessKey: "test", Region: aws.DefaultRegion(), Service: "sqs"}
	at := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	r := httptest.NewRequestWithContext(b.Context(), http.MethodPost, "http://localhost:4566/", strings.NewReader(body))
	for name, v := range map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AmazonSQS.SendMessage",
		"Amz-Sdk-Invocation-Id": "f3a1c0de-0000-4000-8000-000000000000", "Amz-Sdk-Request": "attempt=1; max=3",
	} {
		r.Header.Set(name, v)
	}
	auth.Sign(r, []byte(body), signer, at)
	hash := auth.Hashed{SHA256: sha256.Sum256([]byte(body))}
	vocabulary, ok := auth.VocabularyFor(awserr.JSONFamily)
	if !ok {
		b.Fatal("VocabularyFor(JSONFamily) reported false")
	}
	regions := aws.KnownRegions()
	b.Run("Parse", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := auth.Parse(r, regions); err != nil {
				b.Fatalf("Parse: %#v", err)
			}
		}
	})
	b.Run("Verify", func(b *testing.B) {
		parsed, perr := auth.Parse(r, regions)
		header, ok := parsed.(auth.SigV4Header)
		if perr != nil || !ok {
			b.Fatalf("Parse = %#v, %#v; want a SigV4Header", parsed, perr)
		}
		b.ReportAllocs()
		for b.Loop() {
			if err := auth.Verify(header, auth.Normalize(r, hash), signer.SecretAccessKey, at, vocabulary); err != nil {
				b.Fatal(err.Message)
			}
		}
	})
	b.Run("Sign", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			auth.Sign(r, []byte(body), signer, at)
		}
	})
}
