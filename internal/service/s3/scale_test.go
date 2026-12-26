package s3_test

import (
	"fmt"
	"runtime"
	"sync"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/s3api"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// allocatedPerCall is the heap bytes each of n calls to fn allocates, on
// average.
func allocatedPerCall(n uint64, fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range n {
		fn()
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / n
}

// Listings are in byte order of the key (s3.md 9.1), and a bucket keeps
// its keys in that order, so a page allocates what it lists whatever the
// bucket holds. Collecting and sorting the bucket's keys for each page
// would allocate 16 bytes a key, 64 KB here beside the 7 to 15 KB of a
// page, far past the 2x margin. A bucket read from a snapshot puts its keys
// in order once, at its first listing, not at each. What a page reads, as
// distinct from what it allocates, is TestPageCostDoesNotGrowWithTheKeys.
func TestListPageCostDoesNotGrowWithTheBucket(t *testing.T) {
	const few, many, sample = 100, 4_000, 50
	runObjects(t, func(h *harness) {
		h.createBucket("big")
		fill := func(from, to int) {
			for i := from; i < to; i++ {
				h.put("big", fmt.Sprintf("dir-%d/object-%07d", i%10, i), "x")
			}
		}
		ten := new(int32(10))
		pages := []struct {
			name string
			// list lists one page and returns how many entries it holds.
			list func() int
			want int
		}{
			{"ListObjects after a marker", func() int {
				out := ok(h, who{}, s3api.OpListObjects, &s3api.ListObjectsInput{Bucket: "big", MaxKeys: ten, Marker: new("dir-5/")})
				return len(out.Contents)
			}, 10},
			{"ListObjectsV2 after start-after", func() int {
				out := ok(h, who{}, s3api.OpListObjectsV2, &s3api.ListObjectsV2Input{Bucket: "big", MaxKeys: ten, StartAfter: new("dir-5/")})
				return len(out.Contents)
			}, 10},
			{"ListObjectsV2 under a prefix", func() int {
				out := ok(h, who{}, s3api.OpListObjectsV2, &s3api.ListObjectsV2Input{Bucket: "big", Prefix: new("dir-7/object-000000")})
				return len(out.Contents)
			}, 1},
			{"ListObjectsV2 with a delimiter", func() int {
				out := ok(h, who{}, s3api.OpListObjectsV2, &s3api.ListObjectsV2Input{Bucket: "big", Delimiter: new("/")})
				return len(out.CommonPrefixes)
			}, 10},
			{"ListObjectVersions after a key marker", func() int {
				out := ok(h, who{}, s3api.OpListObjectVersions, &s3api.ListObjectVersionsInput{Bucket: "big", MaxKeys: ten, KeyMarker: new("dir-5/")})
				return len(out.Versions)
			}, 10},
		}
		measure := func() []uint64 {
			costs := make([]uint64, len(pages))
			for i, p := range pages {
				if got := p.list(); got != p.want {
					h.Fatalf("%s lists %d entries, want %d", p.name, got, p.want)
				}
				costs[i] = allocatedPerCall(sample, func() { p.list() })
			}
			return costs
		}
		compare := func(state string, small, large []uint64) {
			for i, p := range pages {
				if large[i] > 2*small[i] {
					h.Errorf("%s of %s allocates %d bytes a page, of a bucket of %d keys %d: a page costs the bucket", p.name, state, large[i], few, small[i])
				}
			}
		}

		fill(0, few)
		small := measure()
		fill(few, many)
		compare(fmt.Sprintf("a bucket of %d keys", many), small, measure())

		sections, err := h.svc.Export()
		if err != nil {
			h.Fatalf("Export: %v", err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if err := h.svc.Import(sections); err != nil {
			h.Fatalf("Import: %v", err)
		}
		compare(fmt.Sprintf("a bucket of %d keys read from a snapshot", many), small, measure())
	})
}

// TestFirstListingsAfterAnImportRunTogether: a bucket read from a snapshot
// puts its keys in order inside its first listing, which is a read. Reads
// of one bucket exclude each other (store.Read), so listings sent together
// right after an import each answer every key, and under -race none of
// them is seen building the order beside another.
func TestFirstListingsAfterAnImportRunTogether(t *testing.T) {
	const keys, readers = 300, 8
	runObjects(t, func(h *harness) {
		h.createBucket("loaded")
		for i := range keys {
			h.put("loaded", fmt.Sprintf("dir-%d/object-%03d", i%10, i), "x")
		}
		sections, err := h.svc.Export()
		if err != nil {
			h.Fatalf("Export: %v", err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if err := h.svc.Import(sections); err != nil {
			h.Fatalf("Import: %v", err)
		}
		var wg sync.WaitGroup
		listed := make([]int, readers)
		for i := range readers {
			wg.Go(func() {
				if i%2 == 0 {
					if out, err := invoke(h, s3api.OpListObjectsV2, &s3api.ListObjectsV2Input{Bucket: "loaded"}); err == nil {
						listed[i] = len(out.Contents)
					}
					return
				}
				if out, err := invoke(h, s3api.OpListObjectVersions, &s3api.ListObjectVersionsInput{Bucket: "loaded"}); err == nil {
					listed[i] = len(out.Versions)
				}
			})
		}
		wg.Wait()
		for i, n := range listed {
			if n != keys {
				h.Errorf("reader %d lists %d keys, want %d", i, n, keys)
			}
		}
	})
}
