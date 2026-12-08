package app

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/store/ceph"
)

// refQuotaHolder is a store that holds a repository's pull requests' ref keys to a quota
// recorded in it (#1720): the Ceph store.
type refQuotaHolder interface {
	RefQuotas(ctx context.Context) (map[string]int64, int, error)
	KeyGenerations(ctx context.Context) (ceph.GenerationReport, error)
	KeyBytes(ctx context.Context, keys []string) (ceph.KeyByteCount, error)
	SetQuotaMarks(ctx context.Context, scopes []string, take []ceph.QuotaMark) ([]string, error)
}

// refQuotaIdle is how long a ref key must have gone unused before a quota takes it, the
// grace a job that read its pointer lock-free has to clone it, as the full pass gives a
// key taken.
const refQuotaIdle = time.Hour

// refQuotaTaking is what holdRefQuotas decided for one scope: the keys it takes, least
// recently used first, and why it took none where it took none.
type refQuotaTaking struct {
	scope         string
	bytes, quota  int64
	take          []ceph.QuotaMark
	couldNotTell  string
	stillOverHeld bool
	// going is what keys with no pointer hold, removed already or soon.
	going int64
}

// refQuotaPlan is a pass's decision for every scope with a recorded quota.
type refQuotaPlan struct {
	scopes     []string
	takings    []refQuotaTaking
	unreadable int
}

// holdRefQuotas holds every scope's pull requests' ref keys to the quota recorded for it
// (#1720): where what they hold is past it, it marks the keys used least long ago, none used
// within refQuotaIdle, until what is left is within it, and withdraws every other mark of
// every scope with a quota, so a repository back within its own keeps what it holds; the
// full pass that follows removes the marked keys by the proofs it takes of every generation.
// A count that falls short of whole is could-not-tell, and takes nothing unless even it is
// past the quota.
func holdRefQuotas(ctx context.Context, storage any, namespace string, now time.Time, log *slog.Logger) {
	holder, ok := storage.(refQuotaHolder)
	if !ok {
		return
	}

	plan, err := planRefQuotas(ctx, holder, namespace, now)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("could not hold pull requests' caches to their repositories' quotas; will retry",
				"error", err)
		}

		return
	}

	if plan.unreadable > 0 {
		log.Warn("some repositories' quotas for their pull requests' caches could not be read; those "+
			"repositories are held to none this pass", "unreadable", plan.unreadable)
	}

	if len(plan.scopes) == 0 {
		return
	}

	var take []ceph.QuotaMark

	for _, t := range plan.takings {
		switch {
		case t.couldNotTell != "":
			log.Info("could not tell whether a repository's pull requests' caches are within its quota",
				"scope", t.scope, "quota", t.quota, "at_least", t.bytes, "reason", t.couldNotTell)
		case len(t.take) == 0 && t.stillOverHeld:
			log.Warn("a repository's pull requests' caches are past its quota, and every one is in use or going",
				"scope", t.scope, "quota", t.quota, "bytes", t.bytes, "going", t.going)
		}

		take = append(take, t.take...)
	}

	marked, err := holder.SetQuotaMarks(ctx, plan.scopes, take)

	// STOPPED AT ITS BUDGET ALONE is no failure; anything joined to it, such as the lock's
	// release, is.
	if onlyBudgetStop(err) {
		log.Info("set some repositories' quota marks within the pass's budget; the next pass sets the rest",
			"keys", marked)

		return
	}

	if err != nil {
		if ctx.Err() == nil {
			log.Warn("could not take repositories' pull requests' caches past their quotas; will retry",
				"error", err, "keys", marked)
		}

		return
	}

	if len(marked) > 0 {
		log.Info("took repositories' pull requests' caches past their quotas, least recently used first",
			"keys", marked)
	}
}

// planRefQuotas decides, for every scope with a recorded quota, which of its ref keys go.
func planRefQuotas(ctx context.Context, holder refQuotaHolder, namespace string, now time.Time,
) (refQuotaPlan, error) {
	quotas, unreadable, err := holder.RefQuotas(ctx)
	if err != nil {
		return refQuotaPlan{}, err
	}

	// THIS DEPLOYMENT'S SCOPES ALONE, since a pool may be shared, and another's marks are its
	// own passes' to set.
	for scope := range quotas {
		if _, ours := node.CacheKeyRepository(namespace, scope+"any/sticky-ref"); !ours {
			delete(quotas, scope)
		}
	}

	plan := refQuotaPlan{scopes: slices.Sorted(maps.Keys(quotas)), unreadable: unreadable}
	if len(quotas) == 0 {
		return plan, nil
	}

	report, err := holder.KeyGenerations(ctx)
	if err != nil {
		return refQuotaPlan{}, err
	}

	byScope := map[string][]ceph.KeyGenerations{}
	var all []string

	for _, k := range report.Keys {
		if !node.CacheKeyIsRef(namespace, k.Key) {
			continue
		}

		for scope := range quotas {
			if strings.HasPrefix(k.Key, scope) {
				byScope[scope] = append(byScope[scope], k)
				all = append(all, k.Key)

				break
			}
		}
	}

	if len(all) == 0 {
		return plan, nil
	}

	count, err := holder.KeyBytes(ctx, all)
	if err != nil {
		return refQuotaPlan{}, err
	}

	for _, scope := range slices.Sorted(maps.Keys(byScope)) {
		keys := byScope[scope]
		t := refQuotaTaking{scope: scope, quota: quotas[scope]}

		short := count.Unreadable > 0
		for _, k := range keys {
			t.bytes += count.Bytes[k.Key]
			short = short || count.Short[k.Key]
		}

		// AN "AT LEAST" WITHIN THE QUOTA COULD NOT TELL; one past it is past it.
		if t.bytes <= t.quota {
			if short {
				t.couldNotTell = "some of its caches' bytes could not be counted"
				plan.takings = append(plan.takings, t)
			}

			continue
		}

		// LEAST RECENTLY USED FIRST, a key used within refQuotaIdle never.
		slices.SortStableFunc(keys, func(a, b ceph.KeyGenerations) int {
			if n := a.LastUsed.Compare(b.LastUsed); n != 0 {
				return n
			}

			return cmp.Compare(a.Key, b.Key)
		})

		left := t.bytes
		for _, k := range keys {
			if left <= t.quota {
				break
			}

			// NOTHING COUNTED IS NOTHING FREED, a key used within the hour may be cloned yet, and
			// one with no pointer is going already, its bytes counted as left until they are.
			if k.Current == "" {
				t.going += count.Bytes[k.Key]

				continue
			}

			if now.Sub(k.LastUsed) < refQuotaIdle || count.Bytes[k.Key] == 0 {
				continue
			}

			t.take = append(t.take, ceph.QuotaMark{Key: k.Key, LastUsed: k.LastUsed})
			left -= count.Bytes[k.Key]
		}

		t.stillOverHeld = left > t.quota
		plan.takings = append(plan.takings, t)
	}

	return plan, nil
}

// onlyBudgetStop says err is SetQuotaMarks' stop at its budget and nothing else, however it was
// joined: the cache lock's release joins its own error, nil or not, to its work's.
func onlyBudgetStop(err error) bool {
	if err == ceph.ErrQuotaMarkBudget { //nolint:errorlint // the sentinel itself, never one wrapping it
		return true
	}

	joined, ok := err.(interface{ Unwrap() []error }) //nolint:errorlint // a join's own parts, one level
	if !ok || len(joined.Unwrap()) == 0 {
		return false
	}

	for _, e := range joined.Unwrap() {
		if !onlyBudgetStop(e) {
			return false
		}
	}

	return true
}
