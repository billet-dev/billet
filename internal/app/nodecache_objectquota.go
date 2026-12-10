package app

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/store/ebss3"
)

// objectRefQuotaHolder is a store whose pull requests' Go caches are objects, counted exactly and
// held to their repositories' quotas (#1748): the ebs-s3 store. Its sticky disks are snapshots, whose
// bytes it cannot count, and go by age.
type objectRefQuotaHolder interface {
	RefQuotas(ctx context.Context) (map[string]int64, int, error)
	BlobKeys(ctx context.Context) ([]ebss3.BlobKeyUse, int, error)
	DropBlobKey(ctx context.Context, key string, idleSince time.Time) error
}

// objectRefQuotaTaking is what one scope's pass decided: the keys it drops, least recently used
// first, and why it dropped none where it dropped none.
type objectRefQuotaTaking struct {
	scope         string
	bytes, quota  int64
	drop          []string
	couldNotTell  bool
	stillOverHeld bool
}

// holdObjectRefQuotas holds every scope's pull requests' Go caches to its quota (#1748): where what
// its ref keys' objects hold, counted exactly, is past it, it drops the keys used least long ago,
// none used within refQuotaIdle, until what is left is within it. Keys whose names are not recorded
// are counted by none, so a scope within its quota while some are is said could-not-tell.
func holdObjectRefQuotas(ctx context.Context, storage any, namespace string, now time.Time, log *slog.Logger) {
	holder, ok := storage.(objectRefQuotaHolder)
	if !ok {
		return
	}

	takings, unreadable, unnamed, err := planObjectRefQuotas(ctx, holder, namespace, now)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("could not hold pull requests' Go caches to their repositories' quotas; will retry",
				"error", err)
		}

		return
	}

	if unreadable > 0 {
		log.Warn("some repositories' quotas for their pull requests' caches could not be read; those "+
			"repositories are held to none this pass", "unreadable", unreadable)
	}

	var dropped []string

	for _, t := range takings {
		switch {
		case t.couldNotTell:
			log.Info("could not tell whether a repository's pull requests' Go caches are within its quota: "+
				"some keys' names are not recorded", "scope", t.scope, "quota", t.quota, "at_least", t.bytes,
				"unnamed", unnamed)
		case len(t.drop) == 0 && t.stillOverHeld:
			log.Warn("a repository's pull requests' Go caches are past its quota, and every one was used within "+
				"the hour", "scope", t.scope, "quota", t.quota, "bytes", t.bytes)
		}

		for _, key := range t.drop {
			err := holder.DropBlobKey(ctx, key, now.Add(-refQuotaIdle))
			if errors.Is(err, ebss3.ErrBlobKeyInUse) {
				log.Info("kept a pull request's Go cache a job used since this pass chose it", "key", key)

				continue
			}

			if errors.Is(err, ebss3.ErrBlobKeyUsedDuringDrop) {
				log.Info("dropped what a pull request's Go cache held when this pass chose it; a job used it "+
					"meanwhile, so it keeps its name and what the job wrote", "key", key)

				continue
			}

			if err != nil {
				if ctx.Err() == nil {
					log.Warn("could not drop a pull request's Go cache past its repository's quota; will retry",
						"key", key, "error", err)
				}

				continue
			}

			dropped = append(dropped, key)
		}
	}

	if len(dropped) > 0 {
		log.Info("dropped repositories' pull requests' Go caches past their quotas, least recently used first",
			"keys", dropped)
	}
}

// planObjectRefQuotas decides, for every scope of this deployment's with a recorded quota, which of
// its ref keys' objects go.
func planObjectRefQuotas(ctx context.Context, holder objectRefQuotaHolder, namespace string, now time.Time,
) ([]objectRefQuotaTaking, int, int, error) {
	quotas, unreadable, err := holder.RefQuotas(ctx)
	if err != nil {
		return nil, 0, 0, err
	}

	// THIS DEPLOYMENT'S SCOPES ALONE, since a bucket may be shared.
	for scope := range quotas {
		if _, ours := node.CacheKeyRepository(namespace, scope+"any/sticky-ref"); !ours {
			delete(quotas, scope)
		}
	}

	if len(quotas) == 0 {
		return nil, unreadable, 0, nil
	}

	keys, unnamed, err := holder.BlobKeys(ctx)
	if err != nil {
		return nil, 0, 0, err
	}

	byScope := map[string][]ebss3.BlobKeyUse{}

	for _, k := range keys {
		if !node.CacheKeyIsRef(namespace, k.Key) {
			continue
		}

		for scope := range quotas {
			if strings.HasPrefix(k.Key, scope) {
				byScope[scope] = append(byScope[scope], k)

				break
			}
		}
	}

	var takings []objectRefQuotaTaking

	for _, scope := range slices.Sorted(maps.Keys(quotas)) {
		t := objectRefQuotaTaking{scope: scope, quota: quotas[scope]}

		for _, k := range byScope[scope] {
			t.bytes += k.Bytes
		}

		// AN "AT LEAST" WITHIN THE QUOTA COULD NOT TELL; one past it is past it.
		if t.bytes <= t.quota {
			if unnamed > 0 {
				t.couldNotTell = true
				takings = append(takings, t)
			}

			continue
		}

		// LEAST RECENTLY USED FIRST, a key used within refQuotaIdle never.
		ordered := slices.Clone(byScope[scope])
		slices.SortStableFunc(ordered, func(a, b ebss3.BlobKeyUse) int {
			if n := a.LastUsed.Compare(b.LastUsed); n != 0 {
				return n
			}

			return strings.Compare(a.Key, b.Key)
		})

		left := t.bytes

		for _, k := range ordered {
			if left <= t.quota {
				break
			}

			if now.Sub(k.LastUsed) < refQuotaIdle {
				continue
			}

			t.drop = append(t.drop, k.Key)
			left -= k.Bytes
		}

		t.stillOverHeld = left > t.quota
		takings = append(takings, t)
	}

	return takings, unreadable, unnamed, nil
}
