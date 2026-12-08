package app

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/store/ceph"
)

// quotaHolder is a store holding ref keys to recorded quotas, saying what it is asked.
type quotaHolder struct {
	quotas  map[string]int64
	report  ceph.GenerationReport
	count   ceph.KeyByteCount
	expired [][]string
}

func (q *quotaHolder) RefQuotas(context.Context) (map[string]int64, int, error) {
	return q.quotas, 0, nil
}

func (q *quotaHolder) KeyGenerations(context.Context) (ceph.GenerationReport, error) {
	return q.report, nil
}

func (q *quotaHolder) KeyBytes(context.Context, []string) (ceph.KeyByteCount, error) {
	return q.count, nil
}

func (q *quotaHolder) ExpireKeys(_ context.Context, keys []string) ([]string, error) {
	q.expired = append(q.expired, slices.Clone(keys))

	return keys, nil
}

const quotaNamespace = "dep/site"

// refKeyOf is a ref-scoped sticky disk key of repository under quotaNamespace.
func refKeyOf(repository, ref string) string {
	return quotaNamespace + ".scoped/untrusted/" + repository + "/any/sticky-ref/" + strings.Repeat(ref, 64) + "/npm"
}

// A REPOSITORY PAST ITS QUOTA LOSES ITS PULL REQUESTS' CACHES USED LEAST RECENTLY, UNTIL WHAT
// IS LEFT IS WITHIN IT (#1720): never one used within the hour, never another repository's
// or its default branch's, and nothing of a repository within its quota.
func TestARepositoryPastItsQuotaLosesItsLeastRecentlyUsedCaches(t *testing.T) {
	t.Parallel()

	now := time.Now()
	oldest, older, recent := refKeyOf("acme/api", "a"), refKeyOf("acme/api", "b"), refKeyOf("acme/api", "c")
	newest := refKeyOf("acme/api", "d")
	defaultBranch := quotaNamespace + ".scoped/untrusted/acme/api/any/sticky/npm"
	other := refKeyOf("acme/web", "e")

	holder := &quotaHolder{
		quotas: map[string]int64{
			quotaNamespace + ".scoped/untrusted/acme/api/": 10 << 30,
			quotaNamespace + ".scoped/untrusted/acme/web/": 10 << 30,
		},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
			{Key: newest, LastUsed: now.Add(-3 * time.Hour)},
			{Key: recent, LastUsed: now.Add(-10 * time.Minute)},
			{Key: older, LastUsed: now.Add(-5 * time.Hour)},
			{Key: oldest, LastUsed: now.Add(-9 * time.Hour)},
			{Key: defaultBranch, LastUsed: now.Add(-48 * time.Hour)},
			{Key: other, LastUsed: now.Add(-48 * time.Hour)},
		}},
		count: ceph.KeyByteCount{Bytes: map[string]int64{
			oldest: 4 << 30, older: 4 << 30, recent: 4 << 30, newest: 4 << 30, other: 9 << 30,
		}},
	}

	holdRefQuotas(t.Context(), holder, quotaNamespace, now, slog.New(slog.DiscardHandler))

	// 16 GiB OVER 10: the oldest two go, the one used within the hour is passed over, and
	// what is left (8 GiB) is within it.
	if want := [][]string{{oldest, older}}; !slices.EqualFunc(holder.expired, want, slices.Equal) {
		t.Fatalf("took %v; want %v", holder.expired, want)
	}
}

// A COUNT THAT IS ONLY "AT LEAST" AND WITHIN THE QUOTA TAKES NOTHING, AND SAYS SO (#1720); one
// past it, at least, is past it.
func TestAnAtLeastCountTakesOnlyPastItsQuota(t *testing.T) {
	t.Parallel()

	now := time.Now()
	a, b := refKeyOf("acme/api", "a"), refKeyOf("acme/api", "b")
	scope := quotaNamespace + ".scoped/untrusted/acme/api/"

	for name, tc := range map[string]struct {
		bytes int64
		take  bool
	}{
		"at least, within": {bytes: 4 << 30, take: false},
		"at least, past":   {bytes: 8 << 30, take: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			holder := &quotaHolder{
				quotas: map[string]int64{scope: 10 << 30},
				report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
					{Key: a, LastUsed: now.Add(-5 * time.Hour)}, {Key: b, LastUsed: now.Add(-4 * time.Hour)},
				}},
				count: ceph.KeyByteCount{Bytes: map[string]int64{a: tc.bytes, b: tc.bytes},
					Short: map[string]bool{a: true}},
			}

			var logs bytes.Buffer

			holdRefQuotas(t.Context(), holder, quotaNamespace, now, slog.New(slog.NewTextHandler(&logs, nil)))

			if took := len(holder.expired) > 0; took != tc.take {
				t.Fatalf("took %v; want a take %v", holder.expired, tc.take)
			}

			if !tc.take && !strings.Contains(logs.String(), "could not tell") {
				t.Fatalf("a count within its quota at least said:\n%s\nwithout saying it could not tell", logs.String())
			}
		})
	}
}

// A REPOSITORY WITH NO RECORDED QUOTA LOSES NOTHING TO ONE (#1720), and a store that holds
// none is not asked.
func TestNoRecordedQuotaTakesNothing(t *testing.T) {
	t.Parallel()

	now := time.Now()
	key := refKeyOf("acme/api", "a")

	holder := &quotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/web/": 1},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{{Key: key, LastUsed: now.Add(-48 * time.Hour)}}},
		count:  ceph.KeyByteCount{Bytes: map[string]int64{key: 100 << 30}},
	}

	holdRefQuotas(t.Context(), holder, quotaNamespace, now, slog.New(slog.DiscardHandler))

	if len(holder.expired) != 0 {
		t.Fatalf("took %v from a repository with no quota", holder.expired)
	}

	holdRefQuotas(t.Context(), struct{}{}, quotaNamespace, now, slog.New(slog.DiscardHandler))
}

// A CACHE USED WITHIN THE HOUR IS NEVER TAKEN (#1720), even where what the others hold
// leaves the repository past its quota: a job that read its pointer may be about to clone it.
func TestACacheUsedWithinTheHourIsNeverTaken(t *testing.T) {
	t.Parallel()

	now := time.Now()
	idle, recent := refKeyOf("acme/api", "a"), refKeyOf("acme/api", "b")

	holder := &quotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 2 << 30},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
			{Key: idle, LastUsed: now.Add(-9 * time.Hour)}, {Key: recent, LastUsed: now.Add(-10 * time.Minute)},
		}},
		count: ceph.KeyByteCount{Bytes: map[string]int64{idle: 4 << 30, recent: 8 << 30}},
	}

	holdRefQuotas(t.Context(), holder, quotaNamespace, now, slog.New(slog.DiscardHandler))

	if want := [][]string{{idle}}; !slices.EqualFunc(holder.expired, want, slices.Equal) {
		t.Fatalf("took %v; want %v, the cache used within the hour kept", holder.expired, want)
	}
}

// evictingHolder is a quotaHolder whose store also runs the full pass, saying in what order.
type evictingHolder struct {
	*quotaHolder
	calls []string
}

func (e *evictingHolder) ExpireKeys(ctx context.Context, keys []string) ([]string, error) {
	e.calls = append(e.calls, "expire")

	return e.quotaHolder.ExpireKeys(ctx, keys)
}

func (e *evictingHolder) Evict(context.Context, time.Duration) error {
	e.calls = append(e.calls, "evict")

	return nil
}

// THE EVICTION PASS HOLDS REPOSITORIES TO THEIR QUOTAS BEFORE ITS FULL PASS (#1720), so the
// keys it takes are removed by that pass's proofs in the same pass.
func TestTheEvictionPassHoldsQuotasBeforeItsFullPass(t *testing.T) {
	t.Parallel()

	now := time.Now()
	key := refKeyOf("acme/api", "a")

	store := &evictingHolder{quotaHolder: &quotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 1 << 30},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{{Key: key, LastUsed: now.Add(-9 * time.Hour)}}},
		count:  ceph.KeyByteCount{Bytes: map[string]int64{key: 4 << 30}},
	}}

	evictPass(t.Context(), store, func(context.Context) error { return nil }, make(chan struct{}), quotaNamespace,
		slog.New(slog.DiscardHandler))

	if want := []string{"expire", "evict"}; !slices.Equal(store.calls, want) {
		t.Fatalf("the pass ran %v; want %v", store.calls, want)
	}
}
