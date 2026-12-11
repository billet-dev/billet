package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/store/ebss3"
)

// THE EBS-S3 STORE IS THE HOLDER the pass asserts, or the pass holds nothing on a real node.
var _ objectRefQuotaHolder = (*ebss3.Store)(nil)

// objectQuotaHolder is an ebs-s3 store as the pass reads it, saying what it was asked to drop.
type objectQuotaHolder struct {
	quotas  map[string]int64
	keys    []ebss3.BlobKeyUse
	unnamed int
	inUse   map[string]bool
	failing map[string]error
	dropped []string
	cutoffs []time.Time
}

func (q *objectQuotaHolder) RefQuotas(context.Context) (map[string]int64, int, error) {
	return q.quotas, 0, nil
}

func (q *objectQuotaHolder) BlobKeys(context.Context) ([]ebss3.BlobKeyUse, int, error) {
	return q.keys, q.unnamed, nil
}

func (q *objectQuotaHolder) DropBlobKey(_ context.Context, key string, idleSince time.Time) error {
	q.cutoffs = append(q.cutoffs, idleSince)
	if q.inUse[key] {
		return ebss3.ErrBlobKeyInUse
	}

	if err := q.failing[key]; err != nil {
		return err
	}

	q.dropped = append(q.dropped, key)

	return nil
}

// goRefKeyOf is a pull request's Go cache key of repository under quotaNamespace.
func goRefKeyOf(repository, ref string) string {
	return quotaNamespace + ".scoped/untrusted/" + repository + "/any/go-ref/" + strings.Repeat(ref, 64)
}

// A REPOSITORY PAST ITS QUOTA LOSES ITS PULL REQUESTS' GO CACHES USED LEAST RECENTLY, UNTIL WHAT IS
// LEFT IS WITHIN IT (#1748): never one used within the hour, never another repository's or its
// default branch's, and each drop asked to prove its key idle since the hour before the pass.
func TestARepositoryPastItsQuotaLosesItsLeastRecentlyUsedGoCaches(t *testing.T) {
	t.Parallel()

	now := time.Now()
	oldest, older, recent := goRefKeyOf("acme/api", "a"), goRefKeyOf("acme/api", "b"), goRefKeyOf("acme/api", "c")
	newest := goRefKeyOf("acme/api", "d")
	defaultBranch := quotaNamespace + ".scoped/untrusted/acme/api/any/go/x"
	other := goRefKeyOf("acme/web", "e")

	holder := &objectQuotaHolder{
		quotas: map[string]int64{
			quotaNamespace + ".scoped/untrusted/acme/api/": 10 << 30,
			quotaNamespace + ".scoped/untrusted/acme/web/": 10 << 30,
		},
		keys: []ebss3.BlobKeyUse{
			{Key: newest, Bytes: 4 << 30, LastUsed: now.Add(-3 * time.Hour)},
			{Key: recent, Bytes: 4 << 30, LastUsed: now.Add(-10 * time.Minute)},
			{Key: older, Bytes: 4 << 30, LastUsed: now.Add(-5 * time.Hour)},
			{Key: oldest, Bytes: 4 << 30, LastUsed: now.Add(-9 * time.Hour)},
			{Key: defaultBranch, Bytes: 100 << 30, LastUsed: now.Add(-48 * time.Hour)},
			{Key: other, Bytes: 9 << 30, LastUsed: now.Add(-48 * time.Hour)},
		},
	}

	holdObjectRefQuotas(t.Context(), holder, quotaNamespace, now, slog.New(slog.DiscardHandler))

	// 16 GiB OVER 10: the oldest two go, and what is left (8 GiB) is within it.
	if want := []string{oldest, older}; !slices.Equal(holder.dropped, want) {
		t.Fatalf("dropped %v; want %v", holder.dropped, want)
	}

	for _, cutoff := range holder.cutoffs {
		if !cutoff.Equal(now.Add(-refQuotaIdle)) {
			t.Fatalf("a drop was asked to prove its key idle since %s; want %s", cutoff, now.Add(-refQuotaIdle))
		}
	}
}

// A GO CACHE USED WITHIN THE HOUR IS NEVER DROPPED (#1748), whatever the rest hold, and one a job
// used after the pass chose it is kept on the store's refusal.
func TestAGoCacheUsedWithinTheHourOrSinceItWasChosenIsKept(t *testing.T) {
	t.Parallel()

	now := time.Now()
	idle, recent, raced := goRefKeyOf("acme/api", "a"), goRefKeyOf("acme/api", "b"), goRefKeyOf("acme/api", "c")

	holder := &objectQuotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 1 << 30},
		keys: []ebss3.BlobKeyUse{
			{Key: idle, Bytes: 4 << 30, LastUsed: now.Add(-2 * time.Hour)},
			{Key: recent, Bytes: 4 << 30, LastUsed: now.Add(-time.Minute)},
			{Key: raced, Bytes: 4 << 30, LastUsed: now.Add(-3 * time.Hour)},
		},
		inUse: map[string]bool{raced: true},
	}

	// A DROP THAT FAILED STOPS NO OTHER: the raced key is asked after it.
	failed := goRefKeyOf("acme/api", "f")
	holder.keys = append(holder.keys, ebss3.BlobKeyUse{Key: failed, Bytes: 4 << 30, LastUsed: now.Add(-4 * time.Hour)})
	holder.failing = map[string]error{failed: errors.New("S3 refused the delete")}

	var logs bytes.Buffer

	holdObjectRefQuotas(t.Context(), holder, quotaNamespace, now, slog.New(slog.NewTextHandler(&logs, nil)))

	if want := []string{idle}; !slices.Equal(holder.dropped, want) {
		t.Fatalf("dropped %v; want only %v", holder.dropped, want)
	}

	if len(holder.cutoffs) != 3 {
		t.Fatalf("asked %d drops; want the failed one, the raced one and the idle one", len(holder.cutoffs))
	}

	for _, cutoff := range holder.cutoffs {
		if !cutoff.Equal(now.Add(-refQuotaIdle)) {
			t.Fatalf("a drop was asked to prove its key idle since %s; want %s", cutoff, now.Add(-refQuotaIdle))
		}
	}

	if !strings.Contains(logs.String(), "could not drop a pull request's Go cache past its repository's quota") {
		t.Fatalf("a failed drop said:\n%s", logs.String())
	}

	if !strings.Contains(logs.String(), "kept a pull request's Go cache a job used since this pass chose it") {
		t.Fatalf("a drop the store refused said:\n%s", logs.String())
	}
}

// KEYS WHOSE NAMES ARE NOT RECORDED ARE COUNTED BY NONE (#1748): a repository within its quota on
// what is named could not tell, and drops nothing; one past it on that alone is past it.
func TestUnnamedKeysMakeACountWithinItsQuotaCouldNotTell(t *testing.T) {
	t.Parallel()

	now := time.Now()
	a, b := goRefKeyOf("acme/api", "a"), goRefKeyOf("acme/api", "b")

	for name, tc := range map[string]struct {
		bytes int64
		drop  bool
	}{
		"within": {bytes: 4 << 30},
		// EVERY KEY OF ITS SCOPE UNNAMED: nothing counted, and still could not tell.
		"none named": {bytes: -1},
		"past":       {bytes: 8 << 30, drop: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			holder := &objectQuotaHolder{
				quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 10 << 30},
				keys: []ebss3.BlobKeyUse{
					{Key: a, Bytes: tc.bytes, LastUsed: now.Add(-5 * time.Hour)},
					{Key: b, Bytes: tc.bytes, LastUsed: now.Add(-4 * time.Hour)},
				},
				unnamed: 3,
			}
			if tc.bytes < 0 {
				holder.keys = nil
			}

			var logs bytes.Buffer

			holdObjectRefQuotas(t.Context(), holder, quotaNamespace, now, slog.New(slog.NewTextHandler(&logs, nil)))

			if dropped := len(holder.dropped) > 0; dropped != tc.drop {
				t.Fatalf("dropped %v; want a drop %v", holder.dropped, tc.drop)
			}

			if !tc.drop && !strings.Contains(logs.String(), "could not tell") {
				t.Fatalf("a count within its quota at least said:\n%s\nwithout saying it could not tell", logs.String())
			}
		})
	}
}

// A QUOTA THAT IS NO REPOSITORY'S OF THIS DEPLOYMENT HOLDS NOTHING (#1748): another deployment's in
// a shared bucket, or one in this namespace whose scope names no repository; and a store that is not
// one of objects is not asked.
func TestAnotherDeploymentsQuotaDropsNothing(t *testing.T) {
	t.Parallel()

	now := time.Now()
	theirs := "other/site.scoped/untrusted/acme/api/any/go-ref/" + strings.Repeat("a", 64)

	holder := &objectQuotaHolder{
		quotas: map[string]int64{
			"other/site.scoped/untrusted/acme/api/":    1,
			quotaNamespace + ".scoped/untrusted/acme/": 1,
		},
		keys: []ebss3.BlobKeyUse{
			{Key: theirs, Bytes: 100 << 30, LastUsed: now.Add(-48 * time.Hour)},
			{Key: goRefKeyOf("acme/api", "a"), Bytes: 100 << 30, LastUsed: now.Add(-48 * time.Hour)},
		},
	}

	holdObjectRefQuotas(t.Context(), holder, quotaNamespace, now, slog.New(slog.DiscardHandler))

	if len(holder.dropped) != 0 {
		t.Fatalf("dropped %v under another deployment's quota", holder.dropped)
	}

	holdObjectRefQuotas(t.Context(), struct{}{}, quotaNamespace, now, slog.New(slog.DiscardHandler))
}

// evictingObjectHolder is an ebs-s3 store an eviction pass runs, saying in what order.
type evictingObjectHolder struct {
	*objectQuotaHolder

	calls []string
}

func (e *evictingObjectHolder) DropBlobKey(ctx context.Context, key string, idleSince time.Time) error {
	e.calls = append(e.calls, "drop")

	return e.objectQuotaHolder.DropBlobKey(ctx, key, idleSince)
}

func (e *evictingObjectHolder) Evict(context.Context, time.Duration) error {
	e.calls = append(e.calls, "evict")

	return nil
}

// THE EVICTION PASS HOLDS AN EBS-S3 SITE'S REPOSITORIES TO THEIR QUOTAS (#1748), before its age
// eviction.
func TestTheEvictionPassHoldsAnObjectStoresQuotas(t *testing.T) {
	t.Parallel()

	now := time.Now()
	key := goRefKeyOf("acme/api", "a")

	store := &evictingObjectHolder{objectQuotaHolder: &objectQuotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 1 << 30},
		keys:   []ebss3.BlobKeyUse{{Key: key, Bytes: 4 << 30, LastUsed: now.Add(-9 * time.Hour)}},
	}}

	evictPass(t.Context(), store, func(context.Context) error { return nil }, make(chan struct{}), quotaNamespace,
		nil, slog.New(slog.DiscardHandler))

	if want := []string{"drop", "evict"}; !slices.Equal(store.calls, want) {
		t.Fatalf("the pass ran %v; want %v", store.calls, want)
	}
}
