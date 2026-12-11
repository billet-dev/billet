package cache

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/humanize"
	"github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// keyGenerationsShown is how many keys the status names, most generations first.
const keyGenerationsShown = 10

// keyGenerationReader is what printKeyGenerations reads: the Ceph store, or a test's.
type keyGenerationReader interface {
	KeyGenerations(ctx context.Context) (ceph.GenerationReport, error)
	KeyBytes(ctx context.Context, keys []string) (ceph.KeyByteCount, error)
	RefQuotas(ctx context.Context) (map[string]int64, int, error)
	SupersededReasons(ctx context.Context, key string) ([]ceph.GenerationReason, error)
}

// openKeyGenerations opens the site's store for a node with a ceph block.
var openKeyGenerations = func(cfg *config.CephConfig) (keyGenerationReader, error) {
	client, err := ceph.New(*cfg)
	if err != nil {
		// NOT the typed nil: a nil *Client in the interface would pass a nil check.
		return nil, err
	}

	return client, nil
}

// reportKeyGenerations prints each key's generations on a node whose site stores
// its caches in Ceph (#799). A read it cannot make is said and fails nothing: the
// rest of the status does not depend on it. It runs rbd as the invoking account,
// which on a node the host role converged is root's keyring.
//
// why names a key whose superseded generations are each explained (#1523), from rbd as
// well as the index; empty explains none, since that costs a few commands a generation.
func reportKeyGenerations(ctx context.Context, w io.Writer, cfg *config.Config, now time.Time, why string) {
	// WHEREVER THE NODE CACHES IN EBS-S3, which it does beside a Ceph block too (nodeCacheStore).
	if cfg.Node != nil && cfg.Node.EBSS3 != nil {
		printObjectRefBytes(ctx, w, cfg)
	}

	if cfg.Node == nil || cfg.Node.Ceph == nil {
		if why != "" {
			fmt.Fprintln(w, "\n--why needs this node's ceph block, which names the cache pool")
		}

		return
	}

	client, err := openKeyGenerations(cfg.Node.Ceph)
	if err != nil {
		fmt.Fprintf(w, "\ncache generations UNCHECKED: %v\n", err)

		return
	}

	report, err := client.KeyGenerations(ctx)
	if err != nil {
		fmt.Fprintf(w, "\ncache generations UNCHECKED: %v\n", err)

		return
	}

	printKeyGenerations(w, report, cfg.Node.Ceph.CachePool, now)
	printRefBytes(ctx, w, cfg, client, report)

	if why == "" {
		return
	}

	reasons, err := client.SupersededReasons(ctx, why)
	if err != nil {
		fmt.Fprintf(w, "\nwhy %s's superseded generations are kept: UNCHECKED: %v\n", why, err)

		return
	}

	printSupersededReasons(w, why, reasons)
}

// printRefBytes names what the pool holds of pull requests' ref-scoped caches, by
// repository (#1720), which only age and the pool's fill bound until a quota does. Nothing
// is said where there are none; a read it cannot make is said.
func printRefBytes(ctx context.Context, w io.Writer, cfg *config.Config, client keyGenerationReader,
	report ceph.GenerationReport,
) {
	namespace, err := nodeCacheNamespace(cfg)
	if err != nil {
		// SAID ONLY WHERE A KEY MAY BE ONE, by its spelling: a pool with none has none to tell.
		if slices.ContainsFunc(report.Keys, func(k ceph.KeyGenerations) bool {
			return strings.Contains(k.Key, "/sticky-ref/") || strings.Contains(k.Key, "/go-ref/")
		}) {
			fmt.Fprintf(w, "\npull requests' ref-scoped caches: UNCHECKED: this node's cache namespace: %v\n",
				err)
		}

		return
	}

	byRepository := map[string][]string{}
	for _, k := range report.Keys {
		if node.CacheKeyIsRef(namespace, k.Key) {
			name, _ := node.CacheKeyRepository(namespace, k.Key)
			byRepository[name] = append(byRepository[name], k.Key)
		}
	}

	if len(byRepository) == 0 {
		return
	}

	var all []string
	for _, keys := range byRepository {
		all = append(all, keys...)
	}

	count, err := client.KeyBytes(ctx, all)
	if err != nil {
		fmt.Fprintf(w, "\npull requests' ref-scoped caches: UNCHECKED: %v\n", err)

		return
	}

	fmt.Fprintln(w, "\npull requests' ref-scoped caches (sticky disks and Go), bounded by age, the pool's fill "+
		"and the repository's QUOTA; "+
		"BYTES is what their generations and the writes each was published from hold, over the generation each "+
		"was first cloned from, which it keeps:")

	if count.Unreadable > 0 {
		fmt.Fprintf(w, "  %d generation record(s) could not be read, so every sum is at least\n", count.Unreadable)
	}

	quotas, quotasErr := refQuotasByRepository(ctx, client, namespace)
	if quotasErr != nil {
		fmt.Fprintf(w, "  QUOTA UNCHECKED: %v\n", quotasErr)
	}

	sums := sumRefBytes(byRepository, count)

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  KEYS\tBYTES\tQUOTA\tREPOSITORY")

	for _, name := range slices.Sorted(maps.Keys(sums)) {
		sum := sums[name]

		shown := humanize.Bytes(sum.bytes)
		if sum.atLeast {
			shown = "at least " + shown
		}

		quota := "-"
		if q, ok := quotas[name]; ok {
			quota = humanize.Bytes(q)
		}

		fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\n", sum.keys, shown, quota, name)
	}

	_ = tw.Flush()
}

// refByteSum is one repository's pull requests' ref-scoped sticky disks: how many keys,
// and what the pool holds for them, at least so many where a count fell short.
type refByteSum struct {
	keys    int
	bytes   int64
	atLeast bool
}

// sumRefBytes sums count by the repositories its keys are grouped under, for the text
// status and the JSON one alike: a record that could not be read, whose key cannot be
// told, makes every sum at least.
func sumRefBytes(byRepository map[string][]string, count ceph.KeyByteCount) map[string]refByteSum {
	sums := make(map[string]refByteSum, len(byRepository))

	for name, keys := range byRepository {
		sum := refByteSum{keys: len(keys), atLeast: count.Unreadable > 0}
		for _, k := range keys {
			sum.bytes += count.Bytes[k]
			sum.atLeast = sum.atLeast || count.Short[k]
		}

		sums[name] = sum
	}

	return sums
}

// printSupersededReasons names each superseded generation of key and what keeps it.
func printSupersededReasons(w io.Writer, key string, reasons []ceph.GenerationReason) {
	fmt.Fprintf(w, "\nsuperseded generations of %s: %d\n", key, len(reasons))

	if len(reasons) == 0 {
		return
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  GENERATION\tKEPT BECAUSE\tBY")

	for _, r := range reasons {
		by := r.Detail
		if by == "" {
			by = "-"
		}

		fmt.Fprintf(tw, "  %s\t%s\t%s\n", r.Handle, r.Reason, by)
	}

	_ = tw.Flush()

	fmt.Fprintln(w, "  A generation read by a clone waits for that clone: a retired writer in the trash goes "+
		"once the generation published from it goes, so a key's lineage unwinds from its newest end.")
}

// printKeyGenerations names the keys holding the most generations in the pool.
func printKeyGenerations(w io.Writer, report ceph.GenerationReport, pool string, now time.Time) {
	keys := report.Keys

	// DISTINCT HERE, BY KEY BELOW: a generation two keys share counts once in the
	// total and once in each key's row, so the rows can add up to more.
	fmt.Fprintf(w, "\ncache generations in %s: %d distinct across %d key(s); one that keys share is "+
		"in each key's row\n", pool, report.Generations, len(keys))

	if report.Unreadable > 0 {
		fmt.Fprintf(w, "  %d index record(s) could not be read, so these counts may be low\n", report.Unreadable)
	}

	// AN ABANDONED CANDIDATE KEEPS ITS LINEAGE (#1523), so it is said beside the keys.
	if report.Unrecorded > 0 {
		fmt.Fprintf(w, "  %d candidate(s) no record names: publications in flight, or abandoned ones, each of "+
			"which keeps the superseded generations of its lineage until eviction takes it, an hour after it "+
			"was made once no session of its node names it\n", report.Unrecorded)
	}

	if len(keys) == 0 {
		return
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  GENERATIONS\tSUPERSEDED\tFRESH\tHELD\tLAST USED\tKEY")

	for i, k := range keys {
		if i == keyGenerationsShown {
			break
		}

		used := "never"
		if !k.LastUsed.IsZero() {
			used = now.Sub(k.LastUsed).Round(time.Minute).String() + " ago"
		}

		fmt.Fprintf(tw, "  %d\t%d\t%d\t%d\t%s\t%s\n", k.Generations, k.Superseded, k.Fresh, k.Held, used, k.Key)
	}

	_ = tw.Flush()

	if len(keys) > keyGenerationsShown {
		fmt.Fprintf(w, "  (and %d more key(s))\n", len(keys)-keyGenerationsShown)
	}

	fmt.Fprintln(w, "  FRESH: superseded and used within the hour eviction waits, by the index's records (eviction "+
		"reads each image's own use, which --why shows). HELD: named by a job's active "+
		"record. The rest wait for a later generation of their lineage, or the next sweep: "+
		"`billet cache status --why KEY` says which.")
}

// refQuotaReader is what the status reads a repository's quota from.
type refQuotaReader interface {
	RefQuotas(ctx context.Context) (map[string]int64, int, error)
}

// refQuotasByRepository is each repository's recorded quota for its pull requests'
// caches under namespace (#1720), by the repository's name; a record that could not be
// read makes every quota unread, since its repository cannot be told.
func refQuotasByRepository(ctx context.Context, client refQuotaReader, namespace string) (map[string]int64, error) {
	quotas, unreadable, err := client.RefQuotas(ctx)
	if err != nil {
		return nil, err
	}

	if unreadable > 0 {
		return nil, fmt.Errorf("%d quota record(s) could not be read", unreadable)
	}

	byRepository := map[string]int64{}

	for scope, quota := range quotas {
		// THE SCOPE IS A KEY'S PREFIX, its trust, owner and repository: a key under it names them.
		if name, ok := node.CacheKeyRepository(namespace, scope+"any/sticky-ref"); ok {
			byRepository[name] = quota
		}
	}

	return byRepository, nil
}
