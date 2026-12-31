package s3

import (
	"slices"
	"strings"
)

// maxRun is the most keys one run of an orderedKeys holds: adding or
// dropping a key moves at most this many.
const maxRun = 512

// orderedKeys is a set of keys held in byte order, the order every listing
// reports (s3.md 9.1): a listing page seeks to its marker and reads on from
// there, and a write places or drops one key, so neither costs what the set
// holds.
//
// The keys are held in runs. Each run is ascending and holds between one
// and maxRun keys, and every key of a run sorts before every key of the
// next, so a key is found by two binary searches and placing it moves the
// keys of one run only. The zero value is an empty set.
type orderedKeys struct {
	runs [][]string
}

// orderKeys is the set of keys, which are distinct. It sorts keys and keeps
// the slice.
func orderKeys(keys []string) *orderedKeys {
	slices.Sort(keys)
	x := &orderedKeys{runs: make([][]string, 0, len(keys)/(maxRun/2)+1)}
	for len(keys) > 0 {
		// Runs start half full and at their capacity, so a key added to
		// one moves it to a slice of its own.
		n := min(len(keys), maxRun/2)
		x.runs = append(x.runs, keys[:n:n])
		keys = keys[n:]
	}
	return x
}

// seek finds the first key that does not sort before key: it is
// x.runs[run][at], and run is len(x.runs) when every key sorts before key.
func (x *orderedKeys) seek(key string) (run, at int) {
	run, _ = slices.BinarySearchFunc(x.runs, key, func(r []string, key string) int {
		return strings.Compare(r[len(r)-1], key)
	})
	if run == len(x.runs) {
		return run, 0
	}
	at, _ = slices.BinarySearch(x.runs[run], key)
	return run, at
}

// add puts key in the set.
func (x *orderedKeys) add(key string) {
	run, at := x.seek(key)
	switch {
	case len(x.runs) == 0:
		x.runs = append(x.runs, []string{key})
		return
	case run == len(x.runs):
		// key sorts after every key: it extends the last run.
		run--
		at = len(x.runs[run])
	case x.runs[run][at] == key:
		return
	}
	r := slices.Insert(x.runs[run], at, key)
	if len(r) > maxRun {
		half := len(r) / 2
		x.runs = slices.Insert(x.runs, run+1, slices.Clone(r[half:]))
		r = slices.Clone(r[:half])
	}
	x.runs[run] = r
}

// remove drops key from the set.
func (x *orderedKeys) remove(key string) {
	run, at := x.seek(key)
	if run == len(x.runs) || x.runs[run][at] != key {
		return
	}
	if len(x.runs[run]) == 1 {
		x.runs = slices.Delete(x.runs, run, run+1)
		return
	}
	x.runs[run] = slices.Delete(x.runs[run], at, at+1)
}

// keyCursor reads an orderedKeys forward from one place. A change to the
// set ends its use.
type keyCursor struct {
	x       *orderedKeys
	run, at int
}

// from starts at the first key that does not sort before key.
func (x *orderedKeys) from(key string) keyCursor {
	run, at := x.seek(key)
	return keyCursor{x: x, run: run, at: at}
}

// past starts after every key under prefix: at the first key that sorts
// after prefix and does not start with it.
func (x *orderedKeys) past(prefix string) keyCursor {
	// The keys under prefix end before prefix with its last byte one
	// larger. A trailing 0xff has no larger byte, so it is dropped first;
	// nothing sorts after the keys under a prefix of 0xff bytes alone.
	end := []byte(prefix)
	for len(end) > 0 && end[len(end)-1] == 0xff {
		end = end[:len(end)-1]
	}
	if len(end) == 0 {
		return keyCursor{x: x, run: len(x.runs)}
	}
	end[len(end)-1]++
	return x.from(string(end))
}

// next returns the key the cursor is at and moves on; false after the last
// key.
func (c *keyCursor) next() (string, bool) {
	if c.run == len(c.x.runs) {
		return "", false
	}
	r := c.x.runs[c.run]
	key := r[c.at]
	c.at++
	if c.at == len(r) {
		c.run, c.at = c.run+1, 0
	}
	return key, true
}
