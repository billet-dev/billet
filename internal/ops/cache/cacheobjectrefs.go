package cache

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"text/tabwriter"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/humanize"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/store/ebss3"
)

// objectRefReader is what the status reads of an ebs-s3 site's pull requests' caches (#1748): the
// store, or a test's.
type objectRefReader interface {
	RefBytes(ctx context.Context, keep func(key string) bool) ([]ebss3.RefKeyBytes, int, error)
	RefQuotas(ctx context.Context) (map[string]int64, int, error)
}

// openObjectRefs opens a node's ebs-s3 store under namespace, the owner its node keys it by.
var openObjectRefs = func(cfg *config.Config, namespace string) (objectRefReader, error) {
	store, err := ebss3.New(*cfg.Node.EBSS3, namespace, awscreds.Default())
	if err != nil {
		// NOT the typed nil: a nil *Store in the interface would pass a nil check.
		return nil, err
	}

	return store, nil
}

// objectRefSum is one repository's pull requests' caches on ebs-s3: its Go caches' objects,
// counted exactly (at least, where some key's name is not recorded), and its sticky disks' snapshots
// at most their volumes' sizes.
type objectRefSum struct {
	goKeys, stickyKeys int
	goBytes, sticky    int64
	unsized            int
}

// printObjectRefBytes names what an ebs-s3 site holds of pull requests' ref-scoped caches, by
// repository (#1748). Nothing is said where there are none; a read it cannot make is said.
func printObjectRefBytes(ctx context.Context, w io.Writer, cfg *config.Config) {
	namespace, err := nodeCacheNamespace(cfg)
	if err != nil {
		fmt.Fprintf(w, "\npull requests' ref-scoped caches: UNCHECKED: this node's cache namespace: %v\n", err)

		return
	}

	store, err := openObjectRefs(cfg, namespace)
	if err != nil {
		fmt.Fprintf(w, "\npull requests' ref-scoped caches: UNCHECKED: %v\n", err)

		return
	}

	keys, unnamed, err := store.RefBytes(ctx, func(key string) bool { return node.CacheKeyIsRef(namespace, key) })
	if err != nil {
		fmt.Fprintf(w, "\npull requests' ref-scoped caches: UNCHECKED: %v\n", err)

		return
	}

	if len(keys) == 0 {
		// SAID ONLY WHERE A REPOSITORY'S QUOTA IS RECORDED: a site with none has no pull requests' caches
		// to tell.
		if quotas, err := refQuotasByRepository(ctx, store, namespace); unnamed > 0 && (err != nil || len(quotas) > 0) {
			fmt.Fprintf(w, "\npull requests' ref-scoped caches on ebs-s3: none named; %d Go cache key(s) of any "+
				"kind have no readable name recorded, so could not tell whose they are\n", unnamed)
		}

		return
	}

	sums := map[string]*objectRefSum{}

	for _, k := range keys {
		name, _ := node.CacheKeyRepository(namespace, k.Key)

		sum := sums[name]
		if sum == nil {
			sum = &objectRefSum{}
			sums[name] = sum
		}

		if k.AtMost {
			sum.stickyKeys++
			sum.sticky += k.Bytes
			sum.unsized += k.Unsized

			continue
		}

		sum.goKeys++
		sum.goBytes += k.Bytes
	}

	fmt.Fprintln(w, "\npull requests' ref-scoped caches on ebs-s3: GO is what their Go caches' objects hold, "+
		"counted exactly and held to the repository's QUOTA; STICKY is at most what their sticky disks' "+
		"snapshots hold, the sizes of the volumes they were taken of, which go by age alone:")

	if unnamed > 0 {
		fmt.Fprintf(w, "  %d Go cache key(s) of any kind have no readable name recorded, so "+
			"every GO is at least\n", unnamed)
	}

	quotas, quotasErr := refQuotasByRepository(ctx, store, namespace)
	if quotasErr != nil {
		fmt.Fprintf(w, "  QUOTA UNCHECKED: %v\n", quotasErr)
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  KEYS\tGO\tSTICKY\tQUOTA\tREPOSITORY")

	for _, name := range slices.Sorted(maps.Keys(sums)) {
		sum := sums[name]

		goShown := humanize.Bytes(sum.goBytes)
		if unnamed > 0 {
			goShown = "at least " + goShown
		}

		sticky := "-"
		if sum.stickyKeys > 0 {
			sticky = "at most " + humanize.Bytes(sum.sticky)
			if sum.unsized > 0 {
				sticky += fmt.Sprintf(" plus %d snapshot(s) EC2 has not sized", sum.unsized)
			}
		}

		quota := "-"
		if q, ok := quotas[name]; ok {
			quota = humanize.Bytes(q)
		}

		fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\t%s\n", sum.goKeys+sum.stickyKeys, goShown, sticky, quota, name)
	}

	_ = tw.Flush()
}
