package filterpolicy_test

import (
	"encoding/json"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/service/sns/filterpolicy"
)

// valueAsBody pairs an attribute with the JSON body that holds the same
// value.
type valueAsBody struct {
	attribute delivery.AttributeValue
	body      string
}

// valuesAsBodies reads v as each attribute type it is a value of: a String,
// a Number when it is a JSON number, and a String.Array when it is a JSON
// array of scalars. It is empty for text SNS never holds in an attribute,
// "" (sns.md 4.2) and invalid UTF-8, and for text long enough to hold a
// number over Jackson's limit of 1000 digits, which only a body reads as
// malformed.
func valuesAsBodies(t *testing.T, v string) []valueAsBody {
	t.Helper()
	if v == "" || len(v) > 1000 || !utf8.ValidString(v) {
		return nil
	}
	quoted, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	out := []valueAsBody{{delivery.StringAttribute{Value: v}, `{"k":` + string(quoted) + `}`}}
	var elems []json.RawMessage
	switch {
	case !json.Valid([]byte(v)):
	case (v[0] == '-' || '0' <= v[0] && v[0] <= '9') && strings.TrimSpace(v) == v:
		out = append(out, valueAsBody{delivery.NumberAttribute{Value: v}, `{"k":` + v + `}`})
	case v[0] == '[' && json.Unmarshal([]byte(v), &elems) == nil:
		if !slices.ContainsFunc(elems, func(e json.RawMessage) bool { return e[0] == '[' || e[0] == '{' }) {
			out = append(out, valueAsBody{delivery.StringAttribute{Label: "Array", Value: v}, `{"k":` + v + `}`})
		}
	}
	return out
}

// FuzzCompileMatch checks that no policy, attribute or body panics, that a
// refusal carries an SNS reason, that a policy keeps its text, and that
// compiling and matching twice agree in both scopes (sns.md 6.5). A body
// that is not a JSON object is filtered out without an error, and a policy
// both scopes accept answers the same for an attribute as for a body that
// holds its value (sns.md 6.3). Number attributes get any text, as a stored
// message may hold one.
func FuzzCompileMatch(f *testing.F) {
	f.Add(" {\"k\":[\"a\"]}\n", "a", `{"k":"a"}`)
	for _, body := range []string{"plain text", `"a"`, `["a"]`, "15", `{"k":"a"`, `{"k":"a"}{}`} {
		f.Add(`{"k":["a"]}`, "a", body)
		f.Add(`{"k":[{"exists":false}]}`, "a", body)
	}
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
				if scope == filterpolicy.MessageBody && !isJSONObject(body) && (a || aErr != nil) {
					t.Fatalf("%q on %q, which is not a JSON object, = %t %v, want it filtered out", text, body, a, aErr)
				}
			}
		}

		byAttribute, err := filterpolicy.Compile(text, filterpolicy.MessageAttributes)
		if err != nil {
			return
		}
		byBody, err := filterpolicy.Compile(text, filterpolicy.MessageBody)
		if err != nil {
			t.Fatalf("Compile(%q) is accepted for MessageAttributes only: %q", text, err.Reason)
		}
		for _, same := range valuesAsBodies(t, v) {
			got, gotErr := byAttribute.Match([]delivery.MessageAttribute{{Name: "k", Value: same.attribute}}, "")
			want, wantErr := byBody.Match(nil, same.body)
			if got != want || (gotErr == nil) != (wantErr == nil) {
				t.Fatalf("%q on the attribute %+v = %t %v, but on the body %q = %t %v", text, same.attribute, got, gotErr, same.body, want, wantErr)
			}
		}
	})
}

func isJSONObject(body string) bool {
	return json.Valid([]byte(body)) && strings.HasPrefix(strings.TrimLeft(body, " \t\r\n"), "{")
}

// FuzzReference lets the fuzzer drive the draws of checkReference. Its seeds
// are random draws, long enough for the check to finish.
func FuzzReference(f *testing.F) {
	for seed := range byte(32) {
		draws := make([]byte, 4096)
		if _, err := rand.NewChaCha8([32]byte{seed}).Read(draws); err != nil {
			f.Fatal(err)
		}
		f.Add(draws)
	}
	f.Fuzz(rapid.MakeFuzz(checkReference))
}
