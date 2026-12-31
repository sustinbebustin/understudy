//go:build rulerdiff

package ruler

import (
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// randomDiffCases is the number of generated cases each differential run
// gives Java Ruler beside the fixed corpus.
const randomDiffCases = 20000

// TestJavaRulerRandomDifferential gives generated patterns and events to
// understudy and to the Java Event Ruler, as TestJavaRulerDifferential does
// for the corpus, and reports every different answer. The cases come from
// fixed seeds, so a failure repeats. A rejection is compared by its first
// line, as doc.go did for its 30000 mutated patterns; the corpus compares
// locations.
//
// The generators leave out the inputs executed Ruler answers against its own
// documentation: the shared values, empty keys and wildcards beside
// equals-ignore-case forms (rulerDefects has the first cases), a path the
// event spells in two ways, and a prefix or suffix operand of one double
// quote, which Ruler matches against the closing quote it stores with "".
func TestJavaRulerRandomDifferential(t *testing.T) {
	gen := rapid.Custom(func(t *rapid.T) diffCase {
		if rapid.Bool().Draw(t, "one field") {
			return diffCase{object(kv("a", diffRules(t))).encode(), drawFieldEvent(t)}
		}
		return diffCase{diffPattern(t, 2).encode(), diffEvent(t, 3).encode()}
	})
	cases := make([]diffCase, randomDiffCases)
	for i := range cases {
		cases[i] = gen.Example(i)
	}
	matched, disagreements := 0, 0
	for i, answer := range runJavaRuler(t, cases) {
		got, _, _ := strings.Cut(understudyAnswer(cases[i]), "\n")
		want, _, _ := strings.Cut(answer, "\n")
		if want == "match: true" {
			matched++
		}
		if got != want {
			disagreements++
			t.Errorf("pattern %s event %s: understudy %q, Java Ruler %q", cases[i].pattern, cases[i].event, got, want)
		}
	}
	t.Logf("%d random cases, %d of them matches, %d disagreements", len(cases), matched, disagreements)
}

// diffRules draws a rule array without a wildcard beside an
// equals-ignore-case form.
func diffRules(t *rapid.T) node {
	rules := rapid.SliceOfN(rapid.OneOf(rapid.Custom(drawRule), rapid.Custom(drawCIDR)), 1, 3).Draw(t, "rules")
	has := func(op string) bool {
		return slices.ContainsFunc(rules, func(r string) bool { return strings.Contains(r, op) })
	}
	if has(`"wildcard"`) && has(`"equals-ignore-case"`) {
		rules = rules[:1]
	}
	es := make([]node, len(rules))
	for i, r := range rules {
		es[i] = scalar(r)
	}
	return array(es...)
}

func diffPattern(t *rapid.T, depth int) node {
	keys := rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"a", "b", "a.b"}), 1, 2, rapid.ID).Draw(t, "keys")
	ms := make([]member, 0, len(keys)+1)
	for _, k := range keys {
		if depth > 0 && rapid.IntRange(0, 2).Draw(t, "nest") == 0 {
			ms = append(ms, kv(k, diffPattern(t, depth-1)))
			continue
		}
		ms = append(ms, kv(k, diffRules(t)))
	}
	if depth > 0 && rapid.IntRange(0, 3).Draw(t, "or") == 0 {
		ms = append(ms, kv("$or", array(object(kv("c", diffRules(t))), object(kv("d", diffRules(t))))))
	}
	return object(rapid.Permutation(ms).Draw(t, "order")...)
}

func diffEvent(t *rapid.T, depth int) node {
	keys := rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"a", "b", "c", "d"}), 0, 4, rapid.ID).Draw(t, "keys")
	ms := make([]member, len(keys))
	for i, k := range keys {
		ms[i] = kv(k, diffValue(t, depth))
	}
	return object(ms...)
}

func diffValue(t *rapid.T, depth int) node {
	if depth > 0 {
		switch rapid.IntRange(0, 5).Draw(t, "value kind") {
		case 4:
			return array(rapid.SliceOfN(rapid.Custom(func(t *rapid.T) node { return diffValue(t, depth-1) }), 0, 3).Draw(t, "elements")...)
		case 5:
			return diffEvent(t, depth-1)
		}
	}
	return scalar(drawScalar(t))
}
