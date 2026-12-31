package s3

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// rest reads the keys from the cursor's place to the last.
func rest(c keyCursor) []string {
	var keys []string
	for k, ok := c.next(); ok; k, ok = c.next() {
		keys = append(keys, k)
	}
	return keys
}

// checkRuns fails unless x holds its keys as orderedKeys says: in runs of
// one to maxRun keys, ascending through every run.
func checkRuns(t rapid.TB, x *orderedKeys) {
	t.Helper()
	last := ""
	for i, r := range x.runs {
		if len(r) == 0 || len(r) > maxRun {
			t.Fatalf("run %d holds %d keys, want 1 to %d", i, len(r), maxRun)
		}
		for j, k := range r {
			if (i > 0 || j > 0) && k <= last {
				t.Fatalf("run %d holds %q after %q", i, k, last)
			}
			last = k
		}
	}
}

// byteKeyGen draws short keys over bytes that collide often and include
// the two ends of the byte order, 0x00 and 0xff, which no UTF-8 key holds
// but the order must still place.
func byteKeyGen(minLen int) *rapid.Generator[string] {
	return rapid.Map(rapid.SliceOfN(rapid.SampledFrom([]byte{0x00, 'a', 'b', '/', 0xff}), minLen, 5), func(b []byte) string { return string(b) })
}

// TestOrderedKeysHoldTheSetInOrder: after any adds and removes, on a set
// that started empty or was built from keys, the set reads back as its keys
// in byte order and its runs keep their bounds. The keys are numbers
// without padding, whose byte order is not their numeric order, drawn from
// a space either small, so that adds and removes meet and the set empties,
// or large and with many ops, so that runs fill and split.
func TestOrderedKeysHoldTheSetInOrder(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		space, fewest := 48, 0
		if rapid.Bool().Draw(t, "large") {
			space, fewest = 4096, 2000
		}
		held := map[string]bool{}
		x := &orderedKeys{}
		if rapid.Bool().Draw(t, "built") {
			for _, n := range rapid.SliceOfNDistinct(rapid.IntRange(0, space-1), 0, 1500, rapid.ID).Draw(t, "initial") {
				held[strconv.Itoa(n)] = true
			}
			x = orderKeys(slices.Collect(maps.Keys(held)))
		}
		// One op in two adds, or two in three, so a large set grows.
		adds := rapid.IntRange(1, 2).Draw(t, "adds") * space
		for _, op := range rapid.SliceOfN(rapid.IntRange(0, adds+space-1), fewest, 3000).Draw(t, "ops") {
			key := strconv.Itoa(op % space)
			if op < adds {
				x.add(key)
				held[key] = true
			} else {
				x.remove(key)
				delete(held, key)
			}
		}
		checkRuns(t, x)
		want := slices.Sorted(maps.Keys(held))
		if got := rest(x.from("")); !slices.Equal(got, want) {
			t.Fatalf("the set reads back as %d keys %v, want %d keys %v", len(got), got, len(want), want)
		}
		probe := strconv.Itoa(rapid.IntRange(0, space-1).Draw(t, "probe"))
		at, _ := slices.BinarySearch(want, probe)
		if got := rest(x.from(probe)); !slices.Equal(got, want[at:]) {
			t.Fatalf("from(%q) reads %v, want %v", probe, got, want[at:])
		}
	})
}

// TestOrderedKeysRunsSplitAndEmpty: a set filled far past one run, in an
// order that is neither ascending nor descending, splits into runs within
// their bounds; emptied in another order it drops each run as its last key
// goes, down to no run at all, and reads back in order throughout.
func TestOrderedKeysRunsSplitAndEmpty(t *testing.T) {
	const n = 5000
	x := &orderedKeys{}
	held := map[string]bool{}
	check := func() {
		t.Helper()
		checkRuns(t, x)
		if got, want := rest(x.from("")), slices.Sorted(maps.Keys(held)); !slices.Equal(got, want) {
			t.Fatalf("the set of %d keys reads back as %d keys", len(want), len(got))
		}
	}
	// 7919 and 104729 are primes, so each walk visits every number below n
	// once.
	for i := range n {
		key := strconv.Itoa(i * 7919 % n)
		x.add(key)
		held[key] = true
	}
	check()
	if len(x.runs) < n/maxRun {
		t.Fatalf("%d keys are held in %d runs, want at least %d", n, len(x.runs), n/maxRun)
	}
	for i := range n {
		key := strconv.Itoa(i * 104729 % n)
		x.remove(key)
		delete(held, key)
		if i%500 == 0 {
			check()
		}
	}
	check()
	if len(x.runs) != 0 {
		t.Fatalf("the emptied set keeps %d runs", len(x.runs))
	}
}

// TestOrderedKeysSeek: from starts at the first key not before its
// argument, and past after every key under its argument, for any bytes: a
// prefix that ends in 0xff has no next byte to stop at, and one of 0xff
// alone is followed by nothing.
func TestOrderedKeysSeek(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		keys := rapid.SliceOfDistinct(byteKeyGen(1), rapid.ID).Draw(t, "keys")
		x := orderKeys(slices.Clone(keys))
		slices.Sort(keys)
		probe := byteKeyGen(0).Draw(t, "probe")

		from := slices.IndexFunc(keys, func(k string) bool { return k >= probe })
		if from < 0 {
			from = len(keys)
		}
		if got := rest(x.from(probe)); !slices.Equal(got, keys[from:]) {
			t.Fatalf("from(%q) reads %q, want %q", probe, got, keys[from:])
		}
		past := slices.IndexFunc(keys, func(k string) bool { return k > probe && !strings.HasPrefix(k, probe) })
		if past < 0 {
			past = len(keys)
		}
		if got := rest(x.past(probe)); !slices.Equal(got, keys[past:]) {
			t.Fatalf("past(%q) reads %q, want %q", probe, got, keys[past:])
		}
	})
}
