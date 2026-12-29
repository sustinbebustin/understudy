package ruler

import (
	"fmt"
	"strings"
	"testing"
)

// BenchmarkMatch is one event matched against the patterns of a bus's rules,
// each of which wants another detail-type. EventBridge hands every rule the
// same event, so what Match does per event rather than per pattern is
// repeated once per rule.
func BenchmarkMatch(b *testing.B) {
	event := []byte(`{"version":"0","id":"1","detail-type":"type-0","source":"app.orders","account":"000000000000",` +
		`"time":"2026-01-01T00:00:00Z","region":"us-east-1","resources":[],"detail":{"state":"placed","amount":42,"note":"` +
		strings.Repeat("0123456789abcdef", 32) + `"}}`)
	for _, rules := range []int{1, 100, 300} {
		b.Run(fmt.Sprintf("rules=%d", rules), func(b *testing.B) {
			patterns := make([]*Pattern, rules)
			for i := range patterns {
				p, err := Compile(fmt.Appendf(nil, `{"source":["app.orders"],"detail-type":["type-%d"],"detail":{"state":[{"prefix":"pla"}],"amount":[{"numeric":[">",10]}]}}`, i), EventBridge{})
				if err != nil {
					b.Fatal(err)
				}
				patterns[i] = p
			}
			b.ReportAllocs()
			for b.Loop() {
				matched := 0
				for _, p := range patterns {
					ok, err := Match(p, event)
					if err != nil {
						b.Fatal(err)
					}
					if ok {
						matched++
					}
				}
				if matched != 1 {
					b.Fatalf("%d patterns matched, want 1", matched)
				}
			}
		})
	}
}
