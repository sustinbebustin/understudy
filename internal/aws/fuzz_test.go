package aws_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/aws"
)

// FuzzParseARN parses arbitrary text: an accepted ARN formats back to the
// text and keeps its non-empty elements, and a refusal is an *ARNError.
func FuzzParseARN(f *testing.F) {
	for _, s := range []string{
		"arn:aws:s3:::bucket/key", "arn:aws:iam::aws:policy/name", "arn:aws:lambda:us-east-1:000000000000:function:f:1", "arn:aws:sqs:us-east-1:000000000000:",
		"arn", "arn:", "arn:::::", "arn:::::r", "arn:aws::::r", "ARN:aws:s3:::b", "arn:aws:s3:::b:::", " arn:aws:s3:::b", "", "\xff", strings.Repeat(":", 1000),
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		a, err := aws.ParseARN(s)
		if err != nil {
			if _, ok := errors.AsType[*aws.ARNError](err); !ok || a != (aws.ARN{}) {
				t.Fatalf("ParseARN(%q) = %#v, %v; want no ARN and an *ARNError", s, a, err)
			}
			return
		}
		if a.String() != s || a.Partition == "" || a.Service == "" || a.Resource == "" {
			t.Fatalf("ParseARN(%q) = %#v, which formats as %q", s, a, a)
		}
		if strings.Contains(a.Partition+a.Service+a.Region+a.Account, ":") {
			t.Fatalf("ParseARN(%q) = %#v has a colon before the resource", s, a)
		}
	})
}
