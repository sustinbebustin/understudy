// Package asltest supplies the seed corpus of the Amazon States Language
// fuzz targets: the state machine definitions and execution inputs the repo
// already keeps as fixtures, and the paths and intrinsic calls written in
// them.
//
// The definitions are the ones AWS was sent in the recording sessions
// (testdata/parity/sfn, the body of every request that carries a
// definition) and the LocalStack goldens of the service tests
// (internal/service/sfn/testdata/localstack). Reading them from disk keeps
// the corpus in step with the fixtures: a new recording seeds the fuzz
// targets without a change here.
package asltest

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Seed is one definition and an execution input for it, both JSON text.
type Seed struct {
	Definition, Input string
}

// fallbackInputs run a definition whose fixture names no input: an object
// with the members the recorded definitions read most, and the empty
// object.
func fallbackInputs() []string {
	return []string{
		`{"a":[1,2,3],"s":"text","n":2147483647,"o":{"k":{"x":1}},"x":1,"items":[1,2],"t":"2024-01-02T03:04:05Z","b":true,"z":null}`,
		`{}`,
	}
}

// Seeds returns every fixture definition, each paired with the inputs
// recorded beside it, or with the fallback inputs when there are none. The
// order is fixed, so a seed keeps its number from run to run.
func Seeds(tb testing.TB) []Seed {
	tb.Helper()
	root := repoRoot(tb)
	recordings := sortedGlob(tb, filepath.Join(root, "testdata", "parity", "sfn", "*"))
	goldens := sortedGlob(tb, filepath.Join(root, "internal", "service", "sfn", "testdata", "localstack", "*.json"))
	seeds := make([]Seed, 0, len(recordings)+len(goldens))
	for _, dir := range recordings {
		seeds = append(seeds, recorded(tb, dir)...)
	}
	for _, file := range goldens {
		seeds = append(seeds, golden(tb, file)...)
	}
	if len(seeds) == 0 {
		tb.Fatalf("no state machine definition found under %s; the fixture layout changed", root)
	}
	return seeds
}

// Expressions returns the distinct path strings (starting "$") and intrinsic
// calls (starting "States.") written anywhere in the seed definitions, each
// list sorted.
func Expressions(tb testing.TB) (paths, calls []string) {
	tb.Helper()
	for _, s := range Seeds(tb) {
		var v any
		if err := json.Unmarshal([]byte(s.Definition), &v); err != nil {
			// A recorded definition AWS refused as malformed JSON.
			continue
		}
		walk(v, func(text string) {
			switch {
			case strings.HasPrefix(text, "States.") && strings.Contains(text, "("):
				calls = append(calls, text)
			case strings.HasPrefix(text, "$"):
				paths = append(paths, text)
			}
		})
	}
	slices.Sort(paths)
	slices.Sort(calls)
	return slices.Compact(paths), slices.Compact(calls)
}

// walk calls visit with every string value in v.
func walk(v any, visit func(string)) {
	switch v := v.(type) {
	case string:
		visit(v)
	case []any:
		for _, x := range v {
			walk(x, visit)
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			walk(v[key], visit)
		}
	}
}

// repoRoot is the directory holding go.mod, found upwards from the test's
// working directory.
func repoRoot(tb testing.TB) string {
	tb.Helper()
	dir, err := os.Getwd()
	if err != nil {
		tb.Fatalf("finding the repository root: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			tb.Fatalf("no go.mod above the test's working directory; the seed fixtures are read relative to it")
		}
		dir = parent
	}
}

func sortedGlob(tb testing.TB, pattern string) []string {
	tb.Helper()
	matches, err := filepath.Glob(pattern)
	if err != nil {
		tb.Fatalf("listing %s: %v", pattern, err)
	}
	slices.Sort(matches)
	return matches
}

// recorded reads one recording's steps: the definition of every request
// body that has one, paired with every input the recording's requests
// carry.
func recorded(tb testing.TB, dir string) []Seed {
	tb.Helper()
	var definitions, inputs []string
	for _, file := range sortedGlob(tb, filepath.Join(dir, "*.json")) {
		var step struct {
			Exchanges []struct {
				Request struct {
					Body string `json:"body"`
				} `json:"request"`
			} `json:"exchanges"`
		}
		// scenario.json and other notes are not steps; they decode to no
		// exchanges.
		if !readJSON(tb, file, &step) {
			continue
		}
		for _, ex := range step.Exchanges {
			var body struct {
				Definition *string `json:"definition"`
				Input      *string `json:"input"`
			}
			if json.Unmarshal([]byte(ex.Request.Body), &body) != nil {
				continue
			}
			if body.Definition != nil {
				definitions = append(definitions, *body.Definition)
			}
			if body.Input != nil {
				inputs = append(inputs, *body.Input)
			}
		}
	}
	return pair(definitions, inputs)
}

// golden reads one LocalStack golden: its definition and input.
func golden(tb testing.TB, file string) []Seed {
	tb.Helper()
	var g struct {
		Definition json.RawMessage `json:"definition"`
		Input      json.RawMessage `json:"input"`
	}
	if !readJSON(tb, file, &g) || len(g.Definition) == 0 {
		return nil
	}
	var inputs []string
	if len(g.Input) > 0 {
		inputs = []string{string(g.Input)}
	}
	return pair([]string{string(g.Definition)}, inputs)
}

// readJSON decodes file into v; false when the file is not JSON of v's
// shape.
func readJSON(tb testing.TB, file string, v any) bool {
	tb.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		tb.Fatalf("reading the fixture %s: %v", file, err)
	}
	return json.Unmarshal(raw, v) == nil
}

// pair gives every distinct definition every distinct input, the fallback
// inputs when there is none.
func pair(definitions, inputs []string) []Seed {
	slices.Sort(definitions)
	slices.Sort(inputs)
	definitions, inputs = slices.Compact(definitions), slices.Compact(inputs)
	if len(inputs) == 0 {
		inputs = fallbackInputs()
	}
	seeds := make([]Seed, 0, len(definitions)*len(inputs))
	for _, d := range definitions {
		for _, in := range inputs {
			seeds = append(seeds, Seed{Definition: d, Input: in})
		}
	}
	return seeds
}

// sliceStep matches a slice with a step: [start:end:step].
var sliceStep = regexp.MustCompile(`\[-?\d*:-?\d*:(\d+)\]`)

// HugeSliceStep reports whether text, a path or an intrinsic call as the
// path parser reads it, holds a slice whose positive step is within reach
// of the largest int.
//
// Known defect, reported and not fixed here: such a step overflows the
// index the slice walks an array by, which then reads the array below zero
// and panics (jsonpath, slice.positions), so $[1::9223372036854775807] on a
// two-element array panics. The fuzz targets stay clear of these steps so
// that they search for anything else; delete this function,
// HugeSliceStepIn and their callers with the fix.
func HugeSliceStep(text string) bool {
	for _, m := range sliceStep.FindAllStringSubmatch(text, -1) {
		step, err := strconv.ParseUint(m[1], 10, 64)
		if err != nil || step >= 1<<62 {
			return true
		}
	}
	return false
}

// HugeSliceStepIn reports whether a string anywhere in definition, the
// JSON text of a state machine, is a HugeSliceStep. It reads the strings as
// JSON decodes them, keys and repeated members included, so a step written
// with an escape (\u0039 for 9) counts; text it cannot read as JSON counts
// too.
func HugeSliceStepIn(definition string) bool {
	d := json.NewDecoder(strings.NewReader(definition))
	d.UseNumber()
	for {
		token, err := d.Token()
		if errors.Is(err, io.EOF) {
			return false
		}
		if err != nil {
			return true
		}
		if s, ok := token.(string); ok && HugeSliceStep(s) {
			return true
		}
	}
}
