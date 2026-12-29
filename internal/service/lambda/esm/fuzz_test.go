package esm_test

import (
	"encoding/json"
	"testing"
	"unicode/utf8"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/service/lambda/esm"
)

func bodyRecord(body string, queue aws.ARN) esm.Record {
	return esm.NewRecord(&sqsapi.Message{MessageId: new("m"), Body: &body}, queue)
}

// FuzzFilters checks that no filter or body panics, that an accepted filter
// answers the same twice and beside another, and that a body is read as
// JSON exactly when it is JSON (lambda-events.md 2.4): the body's own text
// is a rule that matches a scalar JSON body bare and any other text quoted.
func FuzzFilters(f *testing.F) {
	for _, p := range []string{
		`{"body":["plain-string"]}`, `{"body":{"kind":["order"]}}`, `{"messageId":["m"]}`, `{"body":{"n":[{"numeric":[">",10,"<=",20]}]}}`,
		`{"body":{"id":[{"prefix":"ord-"}]}}`, `{"body":{"$or":[{"a":[1]},{"b":[{"exists":false}]}]}}`, `{"body":[{"anything-but":["x"]}]}`, `{"body":`, `{}`,
	} {
		for _, b := range []string{"plain-string", `{"kind":"order","n":15,"id":"ord-1"}`, `"plain-string"`, "15", " null ", "", `{"a":1}{`} {
			f.Add(p, b)
		}
	}
	queue := queueARN(f, "arn:aws:sqs:us-east-1:000000000000:q")
	f.Fuzz(func(t *testing.T, pattern, body string) {
		if !utf8.ValidString(body) {
			return // SQS stores no such body
		}
		r := bodyRecord(body, queue)
		match := func(patterns ...string) bool {
			filters, err := esm.CompileFilters(patterns)
			if err != nil {
				t.Fatalf("CompileFilters(%q): %s", patterns, err.Message())
			}
			ok, matchErr := filters.Match(&r)
			if matchErr != nil {
				t.Fatalf("Match(%q) under %q: %v", body, patterns, matchErr)
			}
			return ok
		}
		if _, err := esm.CompileFilters([]string{pattern}); err == nil {
			const never = `{"messageId":["other"]}`
			got := match(pattern)
			for _, patterns := range [][]string{{pattern}, {pattern, never}, {never, pattern}} {
				if match(patterns...) != got {
					t.Fatalf("%q on %q = %t alone, but not in %q", pattern, body, got, patterns)
				}
			}
			if !match(pattern, `{"messageId":["m"]}`) {
				t.Fatalf("%q hides the filter beside it that matches", pattern)
			}
		} else if err.Message() == "" {
			t.Fatalf("CompileFilters(%q) refused without a text", pattern)
		}

		quoted, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid([]byte(body)) {
			if !match(`{"body":[` + string(quoted) + `]}`) {
				t.Fatalf("body %q does not match its own text", body)
			}
			return
		}
		var tree any
		if json.Unmarshal([]byte(body), &tree) != nil {
			return
		}
		switch tree.(type) {
		case map[string]any, []any:
			return
		}
		if !match(`{"body":[` + body + `]}`) {
			t.Fatalf("scalar JSON body %q does not match itself", body)
		}
	})
}

// A mapping's filters are ORed, so their order never decides a record.
func TestPropertyFilterOrderIsIrrelevant(t *testing.T) {
	t.Parallel()
	queue := queueARN(t, "arn:aws:sqs:us-east-1:000000000000:q")
	rapid.Check(t, func(t *rapid.T) {
		filter := rapid.SampledFrom([]string{
			`{"body":{"kind":["order"]}}`, `{"body":{"kind":["refund"]}}`, `{"body":{"n":[{"numeric":[">",10]}]}}`,
			`{"body":{"n":[{"exists":false}]}}`, `{"body":["plain"]}`, `{"body":{"kind":[{"anything-but":"order"}]}}`, `{"awsRegion":["us-west-2"]}`,
		})
		filters := rapid.SliceOfN(filter, 1, 5).Draw(t, "filters")
		r := bodyRecord(rapid.SampledFrom([]string{
			"plain", `{"kind":"order"}`, `{"kind":"refund","n":11}`, `{"n":10}`, `{"kind":["order","x"],"n":"11"}`, `[1]`, "3",
		}).Draw(t, "body"), queue)
		match := func(patterns []string) bool {
			f, err := esm.CompileFilters(patterns)
			if err != nil {
				t.Fatalf("CompileFilters(%q): %s", patterns, err.Message())
			}
			ok, matchErr := f.Match(&r)
			if matchErr != nil {
				t.Fatal(matchErr)
			}
			return ok
		}
		want := false
		for _, p := range filters {
			want = match([]string{p}) || want
		}
		if got := match(rapid.Permutation(filters).Draw(t, "order")); got != want {
			t.Fatalf("%q on %q = %t, each alone says %t", filters, r.Body, got, want)
		}
	})
}
