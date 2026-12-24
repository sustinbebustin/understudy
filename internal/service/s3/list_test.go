package s3

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/api/s3api"
	"github.com/sustinbebustin/understudy/internal/awserr"
)

// keyGen draws keys from a small alphabet so prefixes, delimiters and
// shared stems collide often, plus characters encoding-type=url encodes.
func keyGen() *rapid.Generator[string] {
	return rapid.StringOfN(rapid.SampledFrom([]rune{'a', 'b', '/', '-', '+', ' ', '%', '=', 'é', '\x01'}), 1, 6, -1)
}

func sortedKeys(t *rapid.T) []string {
	keys := rapid.SliceOfDistinct(keyGen(), func(s string) string { return s }).Draw(t, "keys")
	slices.Sort(keys)
	return keys
}

// reference lists every entry in one pass the slow way: each key under
// prefix, or the common prefix up to its first delimiter after prefix,
// deduplicated, in byte order.
func reference(keys []string, prefix, delimiter string) []listed {
	var out []listed
	for _, k := range keys {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		e := listed{key: k}
		if delimiter != "" {
			if rest, _, found := strings.Cut(k[len(prefix):], delimiter); found {
				e = listed{key: prefix + rest + delimiter, prefix: true}
			}
		}
		if !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b listed) int { return strings.Compare(a.key, b.key) })
	return out
}

// TestListingPagesConcatenate checks the paging property of s3.md 9.1:
// following each page from the entry it ended at yields exactly the
// unpaginated listing, and the grouping matches the reference.
func TestListingPagesConcatenate(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		keys := sortedKeys(t)
		prefix := rapid.SampledFrom([]string{"", "a", "a/", "b"}).Draw(t, "prefix")
		delimiter := rapid.SampledFrom([]string{"", "/", "-", "a/"}).Draw(t, "delimiter")
		limit := rapid.IntRange(1, 4).Draw(t, "limit")

		ordered := orderKeys(slices.Clone(keys))
		whole, truncated := page(ordered, everyKey, listQuery{prefix: prefix, delimiter: delimiter, limit: maxListKeys})
		if truncated {
			t.Fatalf("a listing under the cap was truncated")
		}
		if want := reference(keys, prefix, delimiter); !slices.Equal(whole, want) {
			t.Fatalf("listing = %v, reference = %v", whole, want)
		}
		var paged []listed
		after := ""
		for {
			entries, more := page(ordered, everyKey, listQuery{prefix: prefix, delimiter: delimiter, after: after, limit: limit})
			if len(entries) > limit {
				t.Fatalf("page of %d entries over the limit %d", len(entries), limit)
			}
			paged = append(paged, entries...)
			if !more {
				break
			}
			after = last(entries)
		}
		if !slices.Equal(paged, whole) {
			t.Fatalf("pages = %v, unpaginated = %v", paged, whole)
		}
	})
}

// fastest is the least wall time one of five runs of fn takes, which
// leaves out what the machine was doing besides.
func fastest(fn func()) time.Duration {
	least := time.Duration(math.MaxInt64)
	for range 5 {
		start := time.Now()
		fn()
		least = min(least, time.Since(start))
	}
	return least
}

// TestPageCostDoesNotGrowWithTheKeys: a page seeks to its marker and past
// each common prefix, so it takes as long near the end of many keys as at
// their start, and as long over many keys under ten common prefixes as
// over few. Reading from the first key to the marker, or the keys under a
// common prefix, takes hundreds of times longer here, far past the 20x
// margin.
func TestPageCostDoesNotGrowWithTheKeys(t *testing.T) {
	const few, many, pages, perPage = 1_000, 100_000, 100, 10
	dirs := func(n int) []string {
		keys := make([]string, n)
		for i := range keys {
			keys[i] = fmt.Sprintf("dir-%d/object-%07d", i%10, i)
		}
		return keys
	}
	keys := dirs(many)
	large, small := orderKeys(keys), orderKeys(dirs(few))

	walk := func(marker string) func() {
		return func() {
			after := marker
			for range pages {
				entries, _ := page(large, everyKey, listQuery{after: after, limit: perPage})
				if len(entries) != perPage {
					t.Fatalf("a page after %q lists %d keys, want %d", after, len(entries), perPage)
				}
				after = last(entries)
			}
		}
	}
	// orderKeys sorted keys, so the marker leaves just the pages walked.
	early, late := fastest(walk("")), fastest(walk(keys[many-pages*perPage-1]))
	if late > 20*early {
		t.Errorf("%d pages at the end of %d keys take %s, at the start %s: a page reads the keys before its marker", pages, many, late, early)
	}

	grouped := func(ordered *orderedKeys) func() {
		return func() {
			for range pages {
				entries, _ := page(ordered, everyKey, listQuery{delimiter: "/", limit: perPage})
				if len(entries) != 10 {
					t.Fatalf("a page with a delimiter lists %d common prefixes, want 10", len(entries))
				}
			}
		}
	}
	under, over := fastest(grouped(small)), fastest(grouped(large))
	if over > 20*under {
		t.Errorf("%d pages of ten common prefixes over %d keys take %s, over %d keys %s: a page reads the keys under a common prefix", pages, many, over, few, under)
	}
}

// TestPageAsksAboutTheKeysItPasses: a page asks listable about the keys from
// its marker to the entry that shows it truncated, and about one key of
// each common prefix. The keys listable refuses between a page's entries
// are therefore part of its cost, and for ListObjects and ListObjectsV2
// those are the keys under a delete marker: a page over keys that are all
// refused asks about every one of them, and a walk still asks about each
// key at most twice, once to look for the entry past a page's last and
// once in the next page. The keys a page must not read at all, those before
// its marker and under a common prefix, are
// TestPageCostDoesNotGrowWithTheKeys.
func TestPageAsksAboutTheKeysItPasses(t *testing.T) {
	const dirs, perDir = 10, 1_000
	keys := make([]string, 0, dirs*perDir)
	for i := range dirs * perDir {
		keys = append(keys, fmt.Sprintf("dir-%d/object-%04d", i/perDir, i%perDir))
	}
	ordered := orderKeys(slices.Clone(keys))
	// oneInAHundred refuses 99 keys of each 100, as delete markers would.
	oneInAHundred := func(key string) bool { return strings.HasSuffix(key, "00") }
	noKey := func(string) bool { return false }

	for _, tc := range []struct {
		name     string
		listable func(string) bool
		q        listQuery
		entries  int
		// asked is the most keys the page may ask listable about.
		asked int
	}{
		{"ten keys after a marker", everyKey, listQuery{after: keys[len(keys)/2], limit: 10}, 10, 11},
		{"ten keys under a prefix", everyKey, listQuery{prefix: "dir-7/", limit: 10}, 10, 11},
		{"the common prefixes", everyKey, listQuery{delimiter: "/", limit: maxListKeys}, dirs, dirs},
		// The marker is a common prefix, and its first key is asked about
		// before the page knows that it lists as the marker.
		{"five common prefixes after a marker", everyKey, listQuery{delimiter: "/", after: "dir-3/", limit: 5}, 5, 7},
		{"ten keys among refused ones", oneInAHundred, listQuery{limit: 10}, 10, 10*100 + 1},
		{"refused keys alone", noKey, listQuery{limit: 10}, 0, len(keys)},
		{"refused keys alone under a prefix", noKey, listQuery{prefix: "dir-7/", limit: 10}, 0, perDir},
	} {
		asked := 0
		entries, _ := page(ordered, func(key string) bool {
			asked++
			return tc.listable(key)
		}, tc.q)
		if len(entries) != tc.entries {
			t.Errorf("%s: the page lists %d entries, want %d", tc.name, len(entries), tc.entries)
		}
		if asked > tc.asked {
			t.Errorf("%s: the page asks about %d keys, want at most %d", tc.name, asked, tc.asked)
		}
	}

	asked, listedKeys, after := 0, 0, ""
	for more := true; more; {
		var entries []listed
		entries, more = page(ordered, func(key string) bool {
			asked++
			return oneInAHundred(key)
		}, listQuery{after: after, limit: 10})
		listedKeys += len(entries)
		after = last(entries)
	}
	if want := len(keys) / 100; listedKeys != want {
		t.Errorf("a walk lists %d keys, want %d", listedKeys, want)
	}
	if asked > 2*len(keys) {
		t.Errorf("a walk of %d keys asks about %d keys, want at most twice the keys", len(keys), asked)
	}
}

// liveBucket is a bucket whose keys each hold one object.
func liveBucket(keys ...string) *Bucket {
	b := &Bucket{Name: "listing", Objects: Objects{Keys: map[string][]Version{}}}
	for _, k := range keys {
		b.Objects.Keys[k] = []Version{{ID: nullVersion, Object: &Object{StorageClass: s3api.StorageClassStandard}}}
	}
	return b
}

// TestListObjectsV2StartAfter: start-after lists the keys strictly after
// it, whether or not it names a key, and is echoed; a continuation token
// wins over it (s3.md 9.1).
func TestListObjectsV2StartAfter(t *testing.T) {
	b := liveBucket("a", "b", "c", "d")
	for _, tc := range []struct {
		name       string
		startAfter string
		token      *string
		want       []string
	}{
		{"a key", "b", nil, []string{"c", "d"}},
		{"between keys", "bb", nil, []string{"c", "d"}},
		{"after every key", "z", nil, nil},
		{"with a continuation token", "a", new(continuationToken("c")), []string{"d"}},
	} {
		out, err := listObjectsV2(&s3api.ListObjectsV2Input{Bucket: b.Name, StartAfter: new(tc.startAfter), ContinuationToken: tc.token}, b)
		if err != nil {
			t.Fatalf("%s: %s %s", tc.name, err.ID.QueryCode, err.Message)
		}
		got := make([]string, 0, len(out.Contents))
		for _, o := range out.Contents {
			got = append(got, *o.Key)
		}
		if !slices.Equal(got, tc.want) || out.StartAfter == nil || *out.StartAfter != tc.startAfter {
			t.Errorf("%s: keys %v, StartAfter %v; want %v and the echo %q", tc.name, got, out.StartAfter, tc.want, tc.startAfter)
		}
	}
}

// versionedBucket draws a bucket whose keys hold one to three versions
// each, newest first, some of them delete markers.
func versionedBucket(t *rapid.T) *Bucket {
	b := &Bucket{Name: "versions", Objects: Objects{Keys: map[string][]Version{}}}
	n := 0
	for _, k := range rapid.SliceOfDistinct(keyGen(), func(s string) string { return s }).Draw(t, "keys") {
		chain := make([]Version, rapid.IntRange(1, 3).Draw(t, "versions"))
		for i := range chain {
			n++
			chain[i] = Version{ID: fmt.Sprintf("v%03d", n)}
			if !rapid.Bool().Draw(t, "marker") {
				chain[i].Object = &Object{StorageClass: s3api.StorageClassStandard}
			}
		}
		b.Objects.Keys[k] = chain
	}
	return b
}

// versionEntries lists a ListObjectVersions page as comparable entries:
// each version and delete marker with its key, id and IsLatest, and each
// common prefix.
func versionEntries(out *s3api.ListObjectVersionsOutput) []string {
	entries := make([]string, 0, len(out.Versions)+len(out.DeleteMarkers)+len(out.CommonPrefixes))
	for _, v := range out.Versions {
		entries = append(entries, fmt.Sprintf("version %q %s latest=%t", *v.Key, *v.VersionId, *v.IsLatest))
	}
	for _, m := range out.DeleteMarkers {
		entries = append(entries, fmt.Sprintf("marker %q %s latest=%t", *m.Key, *m.VersionId, *m.IsLatest))
	}
	for _, p := range out.CommonPrefixes {
		entries = append(entries, fmt.Sprintf("prefix %q", *p.Prefix))
	}
	return entries
}

// pagedVersions follows NextKeyMarker and NextVersionIdMarker from the
// first page of in, limit entries a page, and returns every entry listed.
func pagedVersions(t *rapid.T, b *Bucket, in s3api.ListObjectVersionsInput, limit int32) []string {
	in.MaxKeys = new(limit)
	var all []string
	for range 1000 {
		out, err := listObjectVersions(&in, b)
		if err != nil {
			t.Fatalf("ListObjectVersions: %s %s", err.ID.QueryCode, err.Message)
		}
		page := versionEntries(out)
		if len(page) > int(limit) {
			t.Fatalf("a page of %d entries over max-keys %d", len(page), limit)
		}
		all = append(all, page...)
		if !*out.IsTruncated {
			return all
		}
		in.KeyMarker, in.VersionIdMarker = out.NextKeyMarker, out.NextVersionIdMarker
	}
	t.Fatalf("ListObjectVersions still truncated after 1000 pages")
	return nil
}

// TestVersionPagesConcatenate checks the paging property of s3.md 9.3:
// following NextKeyMarker and NextVersionIdMarker page by page with a
// small max-keys lists exactly the unpaginated versions, delete markers
// and common prefixes, IsLatest included, also when a key's versions span
// a page boundary.
func TestVersionPagesConcatenate(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		b := versionedBucket(t)
		in := s3api.ListObjectVersionsInput{
			Bucket:    b.Name,
			Prefix:    new(rapid.SampledFrom([]string{"", "a", "a/", "b"}).Draw(t, "prefix")),
			Delimiter: new(rapid.SampledFrom([]string{"", "/", "-"}).Draw(t, "delimiter")),
		}
		limit := rapid.Int32Range(1, 4).Draw(t, "limit")
		whole, err := listObjectVersions(&in, b)
		if err != nil || *whole.IsTruncated {
			t.Fatalf("unpaginated ListObjectVersions = %v, truncated %v", err, whole != nil && *whole.IsTruncated)
		}
		want := versionEntries(whole)
		got := pagedVersions(t, b, in, limit)
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("pages = %v, unpaginated = %v", got, want)
		}
	})
}

// TestVersionPageSplitsAKey: a page boundary inside a key's versions
// resumes at the next version of that key, which is not the latest.
func TestVersionPageSplitsAKey(t *testing.T) {
	b := &Bucket{Name: "versions", Objects: Objects{Keys: map[string][]Version{
		"a": {{ID: "a3", Object: &Object{}}, {ID: "a2"}, {ID: "a1", Object: &Object{}}},
		"b": {{ID: "b1", Object: &Object{}}},
	}}}
	first, err := listObjectVersions(&s3api.ListObjectVersionsInput{Bucket: b.Name, MaxKeys: new(int32(2))}, b)
	if err != nil {
		t.Fatal(err.Message)
	}
	if !*first.IsTruncated || *first.NextKeyMarker != "a" || *first.NextVersionIdMarker != "a2" {
		t.Fatalf("first page truncated %v at %v/%v, want truncated at a/a2", *first.IsTruncated, first.NextKeyMarker, first.NextVersionIdMarker)
	}
	second, err := listObjectVersions(&s3api.ListObjectVersionsInput{Bucket: b.Name, MaxKeys: new(int32(2)), KeyMarker: first.NextKeyMarker, VersionIdMarker: first.NextVersionIdMarker}, b)
	if err != nil {
		t.Fatal(err.Message)
	}
	want := []string{`version "a" a1 latest=false`, `version "b" b1 latest=true`}
	if got := versionEntries(second); !slices.Equal(got, want) || *second.IsTruncated {
		t.Fatalf("second page = %v, truncated %v; want %v, not truncated", got, *second.IsTruncated, want)
	}
}

// TestVersionIDMarkerNeedsKeyMarker: a version-id-marker without a
// key-marker is InvalidArgument (LocalStack aws_validated snapshot
// test_list_objects_versions_markers, step list-objects-next-version-only).
func TestVersionIDMarkerNeedsKeyMarker(t *testing.T) {
	b := &Bucket{Name: "versions"}
	id := mintVersionID(strings.Repeat("A", versionIDLen), 1)
	_, err := listObjectVersions(&s3api.ListObjectVersionsInput{Bucket: b.Name, VersionIdMarker: new(id)}, b)
	if err == nil || err.ID.QueryCode != "InvalidArgument" || err.Message != "A version-id marker cannot be specified without a key marker." {
		t.Fatalf("ListObjectVersions with only a version-id-marker = %v, want InvalidArgument", err)
	}
	if name, value := fieldOf(err.Fields, "ArgumentName"), fieldOf(err.Fields, "ArgumentValue"); name != "version-id-marker" || value != id {
		t.Fatalf("ArgumentName %q, ArgumentValue %q; want version-id-marker, %q", name, value, id)
	}
}

// TestVersionIDsCarryTheirSeq: every minted version id is of the version
// id form, keeps the random characters past the Seq digits, and reads
// back the Seq it was minted with.
func TestVersionIDsCarryTheirSeq(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		random := rapid.StringOfN(rapid.SampledFrom([]rune(versionIDChars)), versionIDLen, versionIDLen, -1).Draw(t, "random")
		seq := rapid.Uint64().Draw(t, "seq")
		id := mintVersionID(random, seq)
		if err := checkVersionID(&id); err != nil {
			t.Fatalf("minted id %q is not a version id: %s", id, err.Message)
		}
		if id[versionSeqLen:] != random[versionSeqLen:] {
			t.Fatalf("minted id %q changed the random tail of %q", id, random)
		}
		if got, ok := versionSeq(id); !ok || got != seq {
			t.Fatalf("versionSeq(%q) = %d, %v; want %d", id, got, ok, seq)
		}
	})
	if _, ok := versionSeq(nullVersion); ok {
		t.Fatal("versionSeq(null) reads a Seq")
	}
}

// TestZeroMaxKeysListsNothing: max-keys=0 is an empty page, not truncated
// (s3.md 9.1).
func TestZeroMaxKeysListsNothing(t *testing.T) {
	entries, truncated := page(orderKeys([]string{"a", "b"}), everyKey, listQuery{limit: 0})
	if len(entries) != 0 || truncated {
		t.Fatalf("page = %v, truncated %v; want no entries, not truncated", entries, truncated)
	}
}

// TestContinuationTokenRoundTrips: a token survives every key (keys hold
// at least one byte), and one understudy did not mint is refused (s3.md
// 9.1).
func TestContinuationTokenRoundTrips(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		key := rapid.StringN(1, -1, -1).Draw(t, "key")
		got, err := parseContinuationToken(continuationToken(key))
		if err != nil || got != key {
			t.Fatalf("round trip of %q = %q, %v", key, got, err)
		}
	})
	for _, bad := range []string{"", "abc", "!!", continuationToken("")} {
		if _, err := parseContinuationToken(bad); err == nil || err.ID.QueryCode != "InvalidArgument" {
			t.Errorf("token %q: got %v, want InvalidArgument", bad, err)
		}
	}
}

// TestListMaxKeysAboveCapIsEchoed: a max-keys above 1,000 is echoed as sent
// while the page holds at most 1,000 entries and is truncated
// (testdata/parity/s3/R12/05-list-max-keys-1001.json; ListObjects and
// ListObjectVersions apply the same rule, inferred).
func TestListMaxKeysAboveCapIsEchoed(t *testing.T) {
	keys := make([]string, 1001)
	for i := range keys {
		keys[i] = fmt.Sprintf("k%04d", i)
	}
	b := liveBucket(keys...)
	out, err := listObjectsV2(&s3api.ListObjectsV2Input{MaxKeys: new(int32(1001))}, b)
	if err != nil {
		t.Fatal(err.AsError())
	}
	if len(out.Contents) != 1000 || out.MaxKeys == nil || *out.MaxKeys != 1001 || out.IsTruncated == nil || !*out.IsTruncated {
		t.Errorf("V2: %d entries, MaxKeys %v, truncated %v; want 1000, 1001, true", len(out.Contents), out.MaxKeys, out.IsTruncated)
	}
	v1, err := listObjects(&s3api.ListObjectsInput{MaxKeys: new(int32(1001))}, b)
	if err != nil {
		t.Fatal(err.AsError())
	}
	if len(v1.Contents) != 1000 || v1.MaxKeys == nil || *v1.MaxKeys != 1001 {
		t.Errorf("V1: %d entries, MaxKeys %v; want 1000, 1001", len(v1.Contents), v1.MaxKeys)
	}
}

// TestListNegativeMaxKeysIsRefused: a negative max-keys is InvalidArgument
// with ArgumentName maxKeys (testdata/parity/s3/IAM-ENF/13-s3.json;
// ListObjects and ListObjectVersions inferred).
func TestListNegativeMaxKeysIsRefused(t *testing.T) {
	b := liveBucket("a")
	want := []awserr.Field{{Name: "ArgumentName", Value: "maxKeys"}, {Name: "ArgumentValue", Value: "-1"}}
	const message = "Argument maxKeys must be an integer between 0 and 2147483647"
	_, v2 := listObjectsV2(&s3api.ListObjectsV2Input{MaxKeys: new(int32(-1))}, b)
	_, v1 := listObjects(&s3api.ListObjectsInput{MaxKeys: new(int32(-1))}, b)
	_, vv := listObjectVersions(&s3api.ListObjectVersionsInput{MaxKeys: new(int32(-1))}, b)
	for name, err := range map[string]*awserr.Error{"V2": v2, "V1": v1, "Versions": vv} {
		if err == nil || err.ID.QueryCode != "InvalidArgument" || err.Message != message || !reflect.DeepEqual(err.Fields, want) {
			t.Errorf("%s: %+v, want InvalidArgument %q %v", name, err, message, want)
		}
	}
}
