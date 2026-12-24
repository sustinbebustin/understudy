package filterpolicy_test

import (
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/service/sns/filterpolicy"
)

// FuzzCompileMatch checks that no policy, attribute or body panics, that a
// refusal carries an SNS reason, that a policy keeps its text, and that
// compiling and matching twice agree in both scopes (sns.md 6.5). Number
// attributes get any text, as a stored message may hold one.
func FuzzCompileMatch(f *testing.F) {
	for _, p := range []string{
		`{"k":["a"]}`, `{"k":[{"prefix":"a"}]}`, `{"k":[{"anything-but":["a",1]}]}`, `{"k":[{"numeric":[">",0,"<=",150]}]}`,
		`{"k":[{"exists":false}]}`, `{"k":[{"wildcard":"a*b"}]}`, `{"k":[{"cidr":"10.0.0.0/8"}]}`, `{"k":[{"equals-ignore-case":"A"}]}`,
		`{"$or":[{"k":["a"]},{"k":["b"]}]}`, `{"k":{"n":[1]}}`, `{"k":[1e309]}`, `{"k":[]}`, `{"k":`, `{}`, ``,
	} {
		for _, v := range []string{"a", "1.0", `["a",1,null]`, `[`, "10.0.0.1", "\xff", ""} {
			f.Add(p, v, `{"k":"a"}`)
			f.Add(p, "x", `{"k":`+v+`}`)
		}
	}
	f.Fuzz(func(t *testing.T, text, v, body string) {
		inputs := [][]delivery.MessageAttribute{
			nil,
			{{Name: "k", Value: delivery.StringAttribute{Value: v}}},
			{{Name: "k", Value: delivery.StringAttribute{Label: "Array", Value: v}}},
			{{Name: "k", Value: delivery.NumberAttribute{Value: v}}},
			{{Name: "k", Value: delivery.BinaryAttribute{}}},
		}
		for _, scope := range []filterpolicy.Scope{filterpolicy.MessageAttributes, filterpolicy.MessageBody} {
			p, err := filterpolicy.Compile(text, scope)
			q, again := filterpolicy.Compile(text, scope)
			if err != nil {
				if !strings.HasPrefix(err.Reason, "FilterPolicy: ") && err.Reason != "Filter policy scope MessageAttributes does not support nested filter policy" {
					t.Fatalf("Compile(%q) reason %q is not an SNS FilterPolicy reason", text, err.Reason)
				}
				if again == nil || again.Reason != err.Reason {
					t.Fatalf("Compile(%q) = %q, then %v", text, err.Reason, again)
				}
				continue
			}
			if again != nil || p.String() != text {
				t.Fatalf("Compile(%q) reads back %q, then %v", text, p.String(), again)
			}
			for _, attrs := range inputs {
				a, aErr := p.Match(attrs, body)
				b, bErr := q.Match(attrs, body)
				if a != b || (aErr == nil) != (bErr == nil) || (a && aErr != nil) {
					t.Fatalf("%s %q on %+v, %q = %t %v, then %t %v", scope, text, attrs, body, a, aErr, b, bErr)
				}
			}
		}
	})
}

// FuzzReference lets the fuzzer drive the draws of checkReference.
func FuzzReference(f *testing.F) {
	f.Fuzz(rapid.MakeFuzz(checkReference))
}
