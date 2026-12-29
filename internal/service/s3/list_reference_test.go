package s3

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/api/s3api"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
)

// The reference: the listings as they were before they read an
// orderedKeys. Each page collected the keys it lists from the bucket's map,
// sorted them and scanned from the first key, which is plainly the byte
// order and grouping of s3.md 9.1 to 9.3 and costs the whole bucket. The
// functions below are that code unchanged, kept for the tests here: a
// listing must report exactly what they report.

// refPage is page over a sorted slice of the keys to list.
func refPage(keys []string, q listQuery) (entries []listed, truncated bool) {
	if q.limit == 0 {
		return nil, false
	}
	for i := 0; i < len(keys); i++ {
		if k := keys[i]; k <= q.after || !strings.HasPrefix(k, q.prefix) {
			continue
		}
		e, n := refEntry(q, keys[i:])
		i += n - 1
		if e.key <= q.after {
			continue
		}
		if len(entries) == q.limit {
			return entries, true
		}
		entries = append(entries, e)
	}
	return entries, false
}

// refEntry is the entry keys[0] lists as and how many keys it covers.
func refEntry(q listQuery, keys []string) (e listed, n int) {
	k := keys[0]
	if q.delimiter == "" {
		return listed{key: k}, 1
	}
	j := strings.Index(k[len(q.prefix):], q.delimiter)
	if j < 0 {
		return listed{key: k}, 1
	}
	common := k[:len(q.prefix)+j+len(q.delimiter)]
	n = 1
	for n < len(keys) && strings.HasPrefix(keys[n], common) {
		n++
	}
	return listed{key: common, prefix: true}, n
}

// refLiveKeys are the keys whose current version is an object, sorted.
func refLiveKeys(o Objects) []string {
	keys := make([]string, 0, len(o.Keys))
	for k := range o.Keys {
		if _, ok := o.live(k); ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// refVersionItems is versionItems over the bucket's sorted keys.
func refVersionItems(b *Bucket, p listParams, keyMarker, versionMarker string) []versionItem {
	if p.limit == 0 {
		return nil
	}
	var items []versionItem
	if versionMarker != "" && strings.HasPrefix(keyMarker, p.prefix) {
		chain := b.Objects.Keys[keyMarker]
		for j := resumeAt(chain, versionMarker); j < len(chain); j++ {
			items = append(items, versionItem{key: keyMarker, version: chain[j], latest: j == 0})
		}
	}
	entries, _ := refPage(slices.Sorted(maps.Keys(b.Objects.Keys)), listQuery{prefix: p.prefix, delimiter: p.delimiter, after: keyMarker, limit: p.limit + 1})
	for _, e := range entries {
		if len(items) > p.limit {
			break
		}
		if e.prefix {
			items = append(items, versionItem{key: e.key, prefix: true})
			continue
		}
		for j, v := range b.Objects.Keys[e.key] {
			items = append(items, versionItem{key: e.key, version: v, latest: j == 0})
		}
	}
	return items
}

// refUploadItems is uploadItems over the sorted keys of the uploads.
func refUploadItems(u Uploads, q listQuery, idMarker string) ([]uploadItem, *awserr.Error) {
	byKey := map[string][]*Upload{}
	for _, x := range u.ByID {
		byKey[x.Key] = append(byKey[x.Key], x)
	}
	for _, xs := range byKey {
		slices.SortFunc(xs, func(a, b *Upload) int { return cmp.Or(a.Initiated.Compare(b.Initiated), cmp.Compare(a.ID, b.ID)) })
	}
	var items []uploadItem
	if idMarker != "" {
		xs := byKey[q.after]
		i := slices.IndexFunc(xs, func(x *Upload) bool { return x.ID == idMarker })
		if i < 0 {
			return nil, errInvalidArgument("Invalid uploadId marker", "upload-id-marker", idMarker)
		}
		if strings.HasPrefix(q.after, q.prefix) {
			for _, x := range xs[i+1:] {
				items = append(items, uploadEntry{upload: x})
			}
		}
	}
	if q.limit == 0 {
		return nil, nil
	}
	entries, _ := refPage(slices.Sorted(maps.Keys(byKey)), listQuery{prefix: q.prefix, delimiter: q.delimiter, after: q.after, limit: q.limit + 1})
	for _, e := range entries {
		if len(items) > q.limit {
			break
		}
		if e.prefix {
			items = append(items, prefixEntry{prefix: e.key})
			continue
		}
		for _, x := range byKey[e.key] {
			items = append(items, uploadEntry{upload: x})
		}
	}
	return items, nil
}

// queryGen draws a page query over keys: a prefix and a marker that are
// empty, a key, the start of a key (so a marker falls on and inside common
// prefixes) or any bytes; a delimiter of one or two bytes, also one that
// ends in 0xff; and a limit from none to past every key.
func queryGen(keys []string) *rapid.Generator[listQuery] {
	place := rapid.Custom(func(t *rapid.T) string {
		if len(keys) == 0 || rapid.IntRange(0, 3).Draw(t, "any bytes") == 0 {
			return byteKeyGen(0).Draw(t, "bytes")
		}
		key := rapid.SampledFrom(keys).Draw(t, "key")
		return key[:rapid.IntRange(0, len(key)).Draw(t, "length")]
	})
	return rapid.Custom(func(t *rapid.T) listQuery {
		return listQuery{
			prefix:    place.Draw(t, "prefix"),
			delimiter: rapid.SampledFrom([]string{"", "/", "a", "/a", "\xff", "a\xff", "\x00"}).Draw(t, "delimiter"),
			after:     place.Draw(t, "after"),
			limit:     rapid.SampledFrom([]int{0, 1, 2, 3, 5, maxListKeys}).Draw(t, "limit"),
		}
	})
}

// versionMarkerGen draws a version-id-marker for a listing of b after
// keyMarker: none, a version the marker key holds, or an id it does not.
func versionMarkerGen(b *Bucket, keyMarker string) *rapid.Generator[string] {
	return rapid.Custom(func(t *rapid.T) string {
		chain := b.Objects.Keys[keyMarker]
		switch choice := rapid.IntRange(0, 3).Draw(t, "version marker"); {
		case choice == 0:
			return ""
		case choice == 1 || len(chain) == 0:
			return mintVersionID(strings.Repeat("A", versionIDLen), rapid.Uint64Range(0, 80).Draw(t, "seq"))
		}
		return rapid.SampledFrom(chain).Draw(t, "version").ID
	})
}

// checkListings fails unless a page of b's live keys and a page of its
// versions, for a drawn query, are what the reference lists.
func checkListings(t *rapid.T, b *Bucket) {
	q := queryGen(slices.Collect(maps.Keys(b.Objects.Keys))).Draw(t, "query")

	got, more := b.Objects.pageLive(q)
	want, wantMore := refPage(refLiveKeys(b.Objects), q)
	if !slices.Equal(got, want) || more != wantMore {
		t.Fatalf("a page of live keys for %+v = %+v, truncated %v; the reference lists %+v, truncated %v", q, got, more, want, wantMore)
	}

	p := listParams{prefix: q.prefix, delimiter: q.delimiter, limit: q.limit}
	versionMarker := versionMarkerGen(b, q.after).Draw(t, "version-id-marker")
	gotItems, wantItems := versionItems(b, p, q.after, versionMarker), refVersionItems(b, p, q.after, versionMarker)
	if !reflect.DeepEqual(gotItems, wantItems) {
		t.Fatalf("a page of versions for %+v after version %q = %+v; the reference lists %+v", q, versionMarker, gotItems, wantItems)
	}
}

// TestListingsMatchTheReference: whatever writes a bucket took, and
// whenever its keys were first put in order (at its first key, at a
// listing in between, or again after a snapshot round trip dropped the
// order), ListObjects, ListObjectsV2 and ListObjectVersions page exactly
// what the reference pages (s3.md 9.1, 9.3), for any prefix, delimiter,
// marker and limit, in a bucket of a few keys and in one whose keys fill
// several runs of the order.
func TestListingsMatchTheReference(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		b := &Bucket{Name: "listing"}
		if rapid.Bool().Draw(t, "read from a snapshot") {
			// A bucket decoded from a snapshot holds a map and no order.
			b.Objects.Keys = map[string][]Version{}
		}
		if rapid.Bool().Draw(t, "large") {
			// 7919 is a prime, so the keys arrive in neither byte nor
			// numeric order, under two prefixes; one key in seven is deleted
			// under a marker.
			const n = 3 * maxRun
			for i := range n {
				key := fmt.Sprintf("%c/%d", "ab"[i%2], i*7919%n)
				b.Objects.add(key, nextVersion(b, false, &Object{StorageClass: s3api.StorageClassStandard}))
				if i%7 == 0 {
					b.Objects.add(key, nextVersion(b, true, nil))
				}
			}
		}
		for range rapid.IntRange(0, 60).Draw(t, "steps") {
			key := byteKeyGen(1).Draw(t, "key")
			switch step := rapid.IntRange(0, 11).Draw(t, "step"); {
			case step < 6:
				b.Objects.add(key, nextVersion(b, rapid.Bool().Draw(t, "versioned"), &Object{StorageClass: s3api.StorageClassStandard}))
			case step < 8:
				b.Objects.add(key, nextVersion(b, rapid.Bool().Draw(t, "versioned"), nil))
			case step < 10:
				if chain := b.Objects.Keys[key]; len(chain) > 0 {
					b.Objects.remove(key, rapid.SampledFrom(chain).Draw(t, "removed").ID)
				}
			case step == 10:
				checkListings(t, b)
			default:
				b.Objects.ordered = nil
			}
		}
		for range 4 {
			checkListings(t, b)
		}
		if got, want := rest(b.Objects.inOrder().from("")), slices.Sorted(maps.Keys(b.Objects.Keys)); !slices.Equal(got, want) {
			t.Fatalf("the bucket's order holds %q, its keys are %q", got, want)
		}
	})
}

// nextVersion is the next version of b, a delete marker when obj is nil:
// one with a minted id when versioned, else a null version, as a bucket
// whose versioning changed holds both.
func nextVersion(b *Bucket, versioned bool, obj *Object) Version {
	seq := b.nextSeq()
	id := nullVersion
	if versioned {
		id = mintVersionID(strings.Repeat("A", versionIDLen), seq)
	}
	return Version{ID: id, Seq: seq, Object: obj}
}

// TestUploadListingMatchesTheReference: ListMultipartUploads pages exactly
// what the reference pages (s3.md 9.2), for any uploads in progress,
// prefix, delimiter, key-marker, upload-id-marker and limit.
func TestUploadListingMatchesTheReference(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var u Uploads
		n := rapid.IntRange(0, 12).Draw(t, "uploads")
		keys := make([]string, 0, n)
		for i := range n {
			x := &Upload{
				ID:        fmt.Sprintf("upload-%02d", i),
				Key:       byteKeyGen(1).Draw(t, "key"),
				Initiated: clock.FromWire(time.Unix(rapid.Int64Range(0, 2).Draw(t, "initiated"), 0)),
			}
			u.add(x)
			keys = append(keys, x.Key)
		}
		q := queryGen(keys).Draw(t, "query")
		idMarker := ""
		if len(keys) > 0 && rapid.Bool().Draw(t, "with an upload-id-marker") {
			x := u.ByID[fmt.Sprintf("upload-%02d", rapid.IntRange(0, len(keys)-1).Draw(t, "marker upload"))]
			idMarker = x.ID
			if rapid.IntRange(0, 3).Draw(t, "marker of another key") > 0 {
				q.after = x.Key
			}
		}
		got, gotErr := uploadItems(u, q, idMarker)
		want, wantErr := refUploadItems(u, q, idMarker)
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotErr, wantErr) {
			t.Fatalf("a page of uploads for %+v after upload %q = %+v, %v; the reference lists %+v, %v", q, idMarker, got, gotErr, want, wantErr)
		}
	})
}
