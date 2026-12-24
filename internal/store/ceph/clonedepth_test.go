package ceph

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// publicationsToCompact is how many publications a new key makes before one is written whole,
// that one included.
const publicationsToCompact = (maxCacheCloneDepth + 1) / 2

// kernelCloneDepth is RBD_MAX_PARENT_CHAIN_LEN, the most ancestors RBD's kernel client maps an
// image with (drivers/block/rbd.c, the same in Linux 5.15, 6.1, 6.8, 6.12 and 7.0).
const kernelCloneDepth = 16

// A BUSY KEY IS WRITTEN WHOLE EVERY EIGHTH PUBLICATION AND NO SOONER, AND NOTHING A JOB MAPS IS
// DEEPER THAN THE KERNEL TAKES (#2592). Each whole copy of a Go build cache was 22 to 38 GiB,
// and at every fourth they were nearly all a busy pool's writes.
func TestAKeyIsWrittenWholeEveryEighthPublication(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)

	const key = "acme/api/go"

	var whole []int
	previous, deepest := "", 0

	for i := range 3 * publicationsToCompact {
		now := time.Now().UTC().Add(time.Duration(i) * time.Second)

		volume, err := c.Create(t.Context(), key, 1<<30)
		if i > 0 {
			volume, err = c.Clone(t.Context(), key, "")
		}
		if err != nil {
			t.Fatalf("publication %d: %v", i+1, err)
		}
		deepest = max(deepest, f.depths[volume.Handle])

		lease, fence, err := c.acquireWriterAt(t.Context(), key, fmt.Sprintf("lease-%d", i), time.Minute, now)
		if err != nil {
			t.Fatalf("publication %d: AcquireWriter: %v", i+1, err)
		}
		candidate, err := c.snapshotAt(t.Context(), volume, now)
		if err != nil {
			t.Fatalf("publication %d: Snapshot: %v", i+1, err)
		}
		if err := c.publishCASAt(t.Context(), key, previous, candidate, lease, fence, now); err != nil {
			t.Fatalf("publication %d: PublishCAS: %v", i+1, err)
		}
		previous = candidate.Generation

		depth := f.depths[candidate.Handle]
		deepest = max(deepest, depth)
		if depth == 0 {
			whole = append(whole, i+1)
		}
		if got, found, err := c.cloneDepth(t.Context(), candidate.Handle); got != depth || !found || err != nil {
			t.Errorf("publication %d records depth %d, %v, %v, want %d", i+1, got, found, err, depth)
		}
		// WHAT AN OLDER BILLET READS, which refuses a cache recorded deeper than eight.
		if got := f.metadata[candidate.Handle][lineageField]; got != strconv.Itoa(min(depth, 8)) {
			t.Errorf("publication %d tells an older billet its depth is %q, want %d", i+1, got, min(depth, 8))
		}
	}

	if want := []int{8, 16, 24}; !slices.Equal(whole, want) {
		t.Errorf("publications %v were written whole, want %v", whole, want)
	}
	if deepest >= kernelCloneDepth {
		t.Errorf("an image %d deep was mapped, want one level inside the kernel's %d", deepest, kernelCloneDepth)
	}
}

// THE DEPTH AN IMAGE RECORDS IS NEVER READ AS LESS THAN IT IS, whichever billet wrote it. A clone
// takes its parent's metadata, so an older billet's clone carries a clone_depth it never set.
func TestACloneDepthIsReadAsNoLessThanItIs(t *testing.T) {
	t.Parallel()

	const image = "billet-cache/cache-g-1-a"

	for name, tc := range map[string]struct {
		lineage, deep string
		want          int
		unrecorded    bool
		refused       bool
	}{
		"shallow":                                  {lineage: "7", want: 7},
		"deep":                                     {lineage: "8", deep: "13", want: 13},
		"an older billet's at its own limit":       {lineage: "8", want: 8},
		"written whole by an older one":            {lineage: "0", deep: "12", want: 0},
		"grown by an older one":                    {lineage: "3", deep: "12", want: 3},
		"a stale depth under the limit":            {lineage: "8", deep: "2", want: 8},
		"a depth nothing can read":                 {lineage: "8", deep: "many", want: maxCacheCloneDepth},
		"a depth past the limit":                   {lineage: "8", deep: "99", want: maxCacheCloneDepth},
		"no depth recorded":                        {deep: "12", unrecorded: true},
		"a lineage past what any billet writes":    {lineage: "9", refused: true},
		"a lineage that is not a number of clones": {lineage: "-1", refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			c := cacheClient(t, f)
			f.images[image] = true
			f.metadata[image] = map[string]string{}
			if tc.lineage != "" {
				f.metadata[image][lineageField] = tc.lineage
			}
			if tc.deep != "" {
				f.metadata[image][deepCloneField] = tc.deep
			}

			got, found, err := c.cloneDepth(t.Context(), image)
			if got != tc.want || found == (tc.unrecorded || tc.refused) || (err != nil) != tc.refused {
				t.Errorf("cloneDepth = %d, %v, %v, want %d, unrecorded %v, refused %v",
					got, found, err, tc.want, tc.unrecorded, tc.refused)
			}
		})
	}
}

// A PURGE ASKS ONLY ABOUT THE WRITER A DELETED GENERATION WAS CLONED FROM, and about every held
// one where rbd does not say which that is.
func TestAPurgeAsksOnlyAboutTheWriterItFreed(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		unread bool
		others int
	}{
		"rbd says which writer":      {others: 1},
		"rbd does not say which one": {unread: true, others: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			c := cacheClient(t, f)
			freed, other := orphanVolume(time.Now(), 'b'), orphanVolume(time.Now(), 'c')
			generation := expiredGeneration(time.Now(), 'a')
			f.trash["id-freed"] = strings.TrimPrefix(freed, "billet-cache/")
			f.trash["id-other"] = strings.TrimPrefix(other, "billet-cache/")
			f.addVolume(generation)
			f.parents[generation] = freed + "@g1"
			f.parents["billet-cache/child"] = other + "@g1"

			if _, err := c.PurgeTrash(t.Context()); err != nil {
				t.Fatalf("PurgeTrash: %v", err)
			}
			if err := c.removeCacheImage(t.Context(), generation); err != nil {
				t.Fatalf("removeCacheImage: %v", err)
			}
			f.infoFailures = map[string]error{}
			for id, trashed := range f.trash {
				if tc.unread && "billet-cache/"+trashed == generation {
					f.infoFailures["billet-cache/"+id] = cacheExitError{code: 5, message: "rbd: unread"}
				}
			}

			if n, err := c.PurgeTrash(t.Context()); n != 2 || err != nil {
				t.Fatalf("PurgeTrash = %d, %v, want the generation and its writer deleted", n, err)
			}
			if asks := f.countCalls("trash", "rm", "billet-cache/id-other"); asks != tc.others {
				t.Errorf("the other writer was asked about %d times, want %d", asks, tc.others)
			}
		})
	}
}
