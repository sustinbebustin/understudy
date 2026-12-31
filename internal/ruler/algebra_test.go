package ruler

import (
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// eventProfiles are the profiles that match JSON events with every operator
// the properties draw; Lambda refuses some and matches no wildcard (H13).
func eventProfiles() []Profile {
	return []Profile{EventBridge{}, EventBridge{Options: Options{MalformedOr: MalformedOrOrdinaryKey}}}
}

func matchText(t *rapid.T, prof Profile, pattern, event string) bool {
	p, err := Compile([]byte(pattern), prof)
	if err != nil {
		t.Fatalf("Compile(%s): %s", pattern, err.Detail)
	}
	ok, matchErr := Match(p, []byte(event))
	if matchErr != nil {
		t.Fatalf("Match(%s, %s): %v", pattern, event, matchErr)
	}
	return ok
}

// drawFieldEvent draws an event whose field "a" is absent, a scalar or an
// array of scalars.
func drawFieldEvent(t *rapid.T) string {
	switch rapid.IntRange(0, 5).Draw(t, "event shape") {
	case 0:
		return `{"z":1}`
	case 1:
		return object(kv("a", array(scalar(drawScalar(t)), scalar(drawScalar(t))))).encode()
	}
	return object(kv("a", scalar(drawScalar(t)))).encode()
}

// checkUnion: a rule array matches exactly when one of its rules alone
// does, in any order. A string rule that is an address and a numeric rule
// beside it share Ruler's byte machine (markNumericBeside), and drawScalar
// yields addresses, so an array holding both is left out.
func checkUnion(t *rapid.T) {
	rules := rapid.SliceOfN(rapid.Custom(drawRule), 1, 4).Draw(t, "rules")
	event := drawFieldEvent(t)
	for _, prof := range eventProfiles() {
		want := false
		nodes := make([]node, len(rules))
		for i, r := range rules {
			nodes[i] = scalar(r)
			want = matchText(t, prof, `{"a":[`+r+`]}`, event) || want
		}
		shuffled := object(kv("a", array(rapid.Permutation(nodes).Draw(t, "order")...))).encode()
		if mixesAddressAndNumber(t, shuffled) {
			return
		}
		if got := matchText(t, prof, shuffled, event); got != want {
			t.Fatalf("%s against %s = %t, its rules alone say %t", shuffled, event, got, want)
		}
	}
}

func mixesAddressAndNumber(t *rapid.T, pattern string) bool {
	p, err := Compile([]byte(pattern), EventBridge{})
	if err != nil {
		t.Fatalf("Compile(%s): %s", pattern, err.Detail)
	}
	for _, m := range p.branches[0][0].matchers {
		if ip, ok := m.(matchEqualsIP); ok && ip.numericBeside {
			return true
		}
	}
	return false
}

// checkComplement: on a field with one scalar value, an anything-but rule
// matches exactly when its positive form does not. The positive form of a
// string is "exactly", as a bare address matches other spellings.
func checkComplement(t *rapid.T) {
	// Each form is a rule with X where the operand goes.
	form := rapid.SampledFrom([]struct {
		positive, negative string
		operand            func(*rapid.T) string
	}{
		{`{"exactly":X}`, `{"anything-but":X}`, drawString},
		{`{"numeric":["=",X]}`, `{"anything-but":X}`, drawNumber},
		{`{"prefix":X}`, `{"anything-but":{"prefix":X}}`, drawNonEmptyString},
		{`{"suffix":X}`, `{"anything-but":{"suffix":X}}`, drawNonEmptyString},
		{`{"equals-ignore-case":X}`, `{"anything-but":{"equals-ignore-case":X}}`, drawString},
		{`{"wildcard":X}`, `{"anything-but":{"wildcard":X}}`, drawGlob},
	}).Draw(t, "form")
	operand, event := form.operand(t), `{"a":`+drawScalar(t)+`}`
	positive, negative := strings.Replace(form.positive, "X", operand, 1), strings.Replace(form.negative, "X", operand, 1)
	for _, prof := range eventProfiles() {
		is, isNot := matchText(t, prof, `{"a":[`+positive+`]}`, event), matchText(t, prof, `{"a":[`+negative+`]}`, event)
		if is == isNot {
			t.Fatalf("%s and %s both answer %t for %s", positive, negative, is, event)
		}
	}
}

// checkUnrelatedBranch: a "$or" branch on a key no event has never changes
// what the other branch answers, on either side of it.
func checkUnrelatedBranch(t *rapid.T) {
	rule, event := drawRule(t), drawFieldEvent(t)
	if rapid.Bool().Draw(t, "cidr") {
		rule = drawCIDR(t)
	}
	unrelated := `{"unrelated":["never"]}`
	branch := `{"a":[` + rule + `]}`
	for _, prof := range eventProfiles() {
		alone := matchText(t, prof, branch, event)
		before := matchText(t, prof, `{"$or":[`+unrelated+`,`+branch+`]}`, event)
		after := matchText(t, prof, `{"$or":[`+branch+`,`+unrelated+`]}`, event)
		if before != alone || after != alone {
			t.Fatalf("%s against %s = %t, but beside an unrelated branch %t and %t", branch, event, alone, before, after)
		}
	}
}

// acceptingRule draws a rule that accepts the scalar raw.
func acceptingRule(t *rapid.T, raw string) string {
	forms := []string{raw, `{"exists":true}`}
	if raw[0] == '"' {
		forms = append(forms,
			`{"exactly":`+raw+`}`, `{"prefix":`+raw+`}`, `{"suffix":`+raw+`}`, `{"suffix":""}`,
			`{"anything-but":"no such value"}`, `{"anything-but":[1,2]}`, `{"wildcard":"*"}`)
	}
	if n, ok := comparableNumber(raw); ok {
		forms = append(forms, `{"numeric":["=",`+raw+`]}`, `{"numeric":[">=",`+raw+`]}`, `{"anything-but":"1"}`)
		if n < 1e300 {
			forms = append(forms, `{"numeric":["<",1e300]}`)
		}
	}
	return rapid.SampledFrom(forms).Draw(t, "accepting rule")
}

// patternFrom derives a pattern from an event value: one accepting rule for
// a scalar, one element for an array, so the choice is array-consistent, and
// every member with a value for an object. ok is false for a value with no
// scalar in it.
func patternFrom(t *rapid.T, v node) (p node, ok bool) {
	switch {
	case v.isObj:
		var ms []member
		for _, m := range v.members {
			if sub, ok := patternFrom(t, m.value); ok {
				ms = append(ms, kv(m.key, sub))
			}
		}
		return object(ms...), len(ms) > 0
	case v.isArr:
		if len(v.elems) == 0 {
			return node{}, false
		}
		return patternFrom(t, rapid.SampledFrom(v.elems).Draw(t, "element"))
	}
	return array(scalar(acceptingRule(t, v.scalar))), true
}

// checkFromEvent: a pattern derived from an event matches that event.
func checkFromEvent(t *rapid.T) {
	event := eventObject(3).Draw(t, "event")
	pattern, ok := patternFrom(t, event)
	if !ok {
		return
	}
	for _, prof := range eventProfiles() {
		if !matchText(t, prof, pattern.encode(), event.encode()) {
			t.Fatalf("%s does not match %s, which it was derived from", pattern.encode(), event.encode())
		}
	}
}

func TestPropertyRuleArrayIsUnion(t *testing.T) {
	t.Parallel()
	rapid.Check(t, checkUnion)
}

func TestPropertyAnythingButIsComplement(t *testing.T) {
	t.Parallel()
	rapid.Check(t, checkComplement)
}

func TestPropertyUnrelatedBranchChangesNothing(t *testing.T) {
	t.Parallel()
	rapid.Check(t, checkUnrelatedBranch)
}

func TestPropertyPatternFromEventMatches(t *testing.T) {
	t.Parallel()
	rapid.Check(t, checkFromEvent)
}
