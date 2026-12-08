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
	ExpireKeys(ctx context.Context, keys []string) ([]string, error)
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
	take          []string
	couldNotTell  string
	stillOverHeld bool
}

// holdRefQuotas holds every scope's pull requests' ref keys to the quota recorded for it
// (#1720): where what they hold is past it, it marks the keys used least long ago, none used
// within refQuotaIdle, until what is left is within it, and the full pass that follows
// removes them by the proofs it takes of every generation. A count that falls short of
// whole is could-not-tell, and takes nothing unless even it is past the quota.
func holdRefQuotas(ctx context.Context, storage any, namespace string, now time.Time, log *slog.Logger) {
	holder, ok := storage.(refQuotaHolder)
	if !ok {
		return
	}

	takings, err := planRefQuotas(ctx, holder, namespace, now)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("could not hold pull requests' caches to their repositories' quotas; will retry",
				"error", err)
		}

		return
	}

	for _, t := range takings {
		switch {
		case t.couldNotTell != "":
			log.Info("could not tell whether a repository's pull requests' caches are within its quota",
				"scope", t.scope, "quota", t.quota, "at_least", t.bytes, "reason", t.couldNotTell)

			continue
		case len(t.take) == 0:
			if t.stillOverHeld {
				log.Warn("a repository's pull requests' caches are past its quota, and every one is in use",
					"scope", t.scope, "quota", t.quota, "bytes", t.bytes)
			}

			continue
		}

		marked, err := holder.ExpireKeys(ctx, t.take)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("could not take a repository's pull requests' caches past its quota; will retry",
					"scope", t.scope, "error", err)
			}

			continue
		}

		log.Info("took a repository's pull requests' caches past its quota, least recently used first",
			"scope", t.scope, "quota", t.quota, "bytes", t.bytes, "keys", marked, "still_over_held", t.stillOverHeld)
	}
}

// planRefQuotas decides, for every scope with a recorded quota, which of its ref keys go.
func planRefQuotas(ctx context.Context, holder refQuotaHolder, namespace string, now time.Time,
) ([]refQuotaTaking, error) {
	quotas, _, err := holder.RefQuotas(ctx)
	if err != nil || len(quotas) == 0 {
		return nil, err
	}

	report, err := holder.KeyGenerations(ctx)
	if err != nil {
		return nil, err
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
		return nil, nil
	}

	count, err := holder.KeyBytes(ctx, all)
	if err != nil {
		return nil, err
	}

	takings := make([]refQuotaTaking, 0, len(byScope))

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
				takings = append(takings, t)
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

			if now.Sub(k.LastUsed) < refQuotaIdle {
				continue
			}

			t.take = append(t.take, k.Key)
			left -= count.Bytes[k.Key]
		}

		t.stillOverHeld = left > t.quota
		takings = append(takings, t)
	}

	return takings, nil
}
