package ceph

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// KeyGenerations is one cache key's generations in the pool, as the cache index
// records them.
type KeyGenerations struct {
	Key string
	// Generations is how many of the key's recorded generations are still images
	// in the pool. Superseded is how many of those its pointer positively no longer
	// names: a key with no pointer has superseded nothing anyone can tell.
	Generations int
	Superseded  int
	// Of the superseded, Fresh is how many were used within the superseded grace,
	// which eviction waits out, and Held how many a live active record names, which
	// eviction keeps: the index's own reasons (#1523). The rest wait for a later
	// generation of their lineage to go, each being the clone parent of the writer the
	// next one was published from, or for the sweep; SupersededReasons says which.
	Fresh int
	Held  int
	// Current is the generation the key's pointer names, "" when none does.
	Current string
	// LastUsed is the latest use any of its records gives.
	LastUsed time.Time
	// RecordedBytes is what its present generations' records say their writers wrote, a
	// generation recorded without a count adding nothing: near what they hold, from the index
	// alone, where KeyBytes asks rbd.
	RecordedBytes int64
}

// GenerationReport is the pool's generations by key.
type GenerationReport struct {
	// Keys are most generations first.
	Keys []KeyGenerations
	// Generations is how many distinct generations the pool holds that a record
	// names: one shared by two keys counts once here and once in each key's row.
	Generations int
	// Unrecorded is how many generation images the pool holds that no record names:
	// candidates whose publication has not recorded them yet or never will. One a
	// node abandoned keeps every superseded generation of its lineage behind it until
	// eviction takes it, an hour after it was made once no session names it (#1523).
	Unrecorded int
	// Unreadable is how many pointer and generation records could not be read, so
	// how far the counts may fall short.
	Unreadable int
}

// KeyByteCount is what the pool holds for some keys, by rbd's own count (#1720).
type KeyByteCount struct {
	// Bytes is each key's: of every generation of it the pool still holds, the objects
	// the generation's image holds itself and those of the writer it was published from,
	// which it keeps in the trash. A key with none is left out.
	Bytes map[string]int64
	// Short names each key a generation of which was recorded without its writer's
	// count, so whose bytes are at least what Bytes says.
	Short map[string]bool
	// Unreadable is how many generation records could not be read, whose key cannot
	// be told, so any count may be low.
	Unreadable int
}

// duListing is rbd du's answer: a row for each snapshot of an image and one for its
// head, whose sum is what the image holds itself, its clone parent's not among it.
type duListing struct {
	Images []struct {
		Name     string `json:"name"`
		UsedSize int64  `json:"used_size"`
	} `json:"images"`
}

// KeyBytes counts what the pool holds for each of keys from one read of the index, one
// listing of the pool and one `rbd du` of it, whatever it holds (#1720).
func (c *Client) KeyBytes(ctx context.Context, keys []string) (KeyByteCount, error) {
	count := KeyByteCount{Bytes: map[string]int64{}, Short: map[string]bool{}}
	if len(keys) == 0 {
		return count, nil
	}

	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		return KeyByteCount{}, err
	}

	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}

	type generation struct {
		key string
		own *int64
	}

	byImage := map[string][]generation{}
	seen := map[[2]string]bool{}

	for name, value := range metadata {
		if !strings.HasPrefix(name, cacheMetaPrefix+"generation.") {
			continue
		}

		var record cachePointer
		if json.Unmarshal([]byte(value), &record) != nil || record.Key == "" || record.Handle == "" {
			count.Unreadable++

			continue
		}

		if !want[record.Key] || seen[[2]string{record.Key, record.Handle}] {
			continue
		}

		seen[[2]string{record.Key, record.Handle}] = true
		image := strings.TrimPrefix(record.Handle, c.cfg.CachePool+"/")
		byImage[image] = append(byImage[image], generation{key: record.Key, own: record.OwnBytes})
	}

	images, err := c.cacheImages(ctx)
	if err != nil {
		return KeyByteCount{}, err
	}

	present := make(map[string]bool, len(images))
	for _, name := range images {
		present[name] = true
	}

	out, err := c.rbdOutputWithin(ctx, duBound, true, "du", "-p", c.cfg.CachePool)
	if err != nil {
		return KeyByteCount{}, fmt.Errorf("ceph: read the cache pool's usage: %w", err)
	}

	var du duListing
	if err := json.Unmarshal(out, &du); err != nil {
		return KeyByteCount{}, fmt.Errorf("ceph: %s did not answer with a json usage list: %w", c.bin, err)
	}

	held := map[string]int64{}
	listed := map[string]bool{}

	for _, row := range du.Images {
		held[row.Name] += row.UsedSize
		listed[row.Name] = true
	}

	for image, generations := range byImage {
		// A GENERATION WHOSE IMAGE IS GONE holds nothing: eviction removes the image
		// before its record.
		if !present[image] {
			continue
		}

		for _, g := range generations {
			count.Bytes[g.key] += held[image]
			// ONE RBD DU PASSED OVER, as it does an image it cannot open, saying so only on
			// its standard error, is could-not-tell, never nothing.
			if g.own == nil || !listed[image] {
				count.Short[g.key] = true
			}

			if g.own != nil {
				count.Bytes[g.key] += *g.own
			}
		}
	}

	return count, nil
}

// ownBytesBound bounds the count of a writer's own bytes, which costs its publication
// that long at most: with its object map valid rbd du reads that map alone.
const ownBytesBound = 5 * time.Second

// ownBytes is what an image holds itself, by rbd's count, its clone parent's not among
// it; nil when rbd could not say within ownBytesBound, which publishes all the same
// (#1720).
func (c *Client) ownBytes(ctx context.Context, handle string) *int64 {
	ctx, cancel := context.WithTimeout(ctx, ownBytesBound)
	defer cancel()

	out, err := c.rbdCmd(ctx, true, "du", handle)
	if err != nil {
		return nil
	}

	var du duListing
	if json.Unmarshal(out, &du) != nil || len(du.Images) == 0 {
		return nil
	}

	var total int64
	for _, row := range du.Images {
		total += row.UsedSize
	}

	return &total
}

// KeyGenerations counts each key's generations from the cache index and the pool's
// listing: two commands whatever the pool holds, neither taking the cache lock.
//
// SAID BEFORE CEPH SAYS IT. On 2026-11-07 one key held 845 generations and most of a
// full pool (#799); eviction now bounds that, and this is how an operator sees a key
// that eviction cannot keep up with, or whose generations something still pins.
//
// A record whose image is gone is not counted: eviction removes the image before
// its record, and an interrupted pass leaves the record for the next. A record that
// cannot be read is counted as unreadable, never as nothing.
func (c *Client) KeyGenerations(ctx context.Context) (GenerationReport, error) {
	return c.keyGenerationsAt(ctx, c.now())
}

func (c *Client) keyGenerationsAt(ctx context.Context, now time.Time) (GenerationReport, error) {
	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		return GenerationReport{}, err
	}

	images, err := c.cacheImages(ctx)
	if err != nil {
		return GenerationReport{}, err
	}

	present := make(map[string]bool, len(images))
	for _, name := range images {
		present[c.cfg.CachePool+"/"+name] = true
	}

	var report GenerationReport

	current := map[string]string{}
	byKey := map[string]*KeyGenerations{}
	handles := map[string]map[string]bool{}
	all := map[string]bool{}
	held := map[string]bool{}
	used := map[string]time.Time{}
	counted := map[[2]string]bool{}

	entry := func(key string) *KeyGenerations {
		if byKey[key] == nil {
			byKey[key] = &KeyGenerations{Key: key}
			handles[key] = map[string]bool{}
		}

		return byKey[key]
	}

	for name, value := range metadata {
		pointer := strings.HasPrefix(name, cacheMetaPrefix+"pointer.")
		generation := strings.HasPrefix(name, cacheMetaPrefix+"generation.")

		if strings.HasPrefix(name, cacheMetaPrefix+"active.") {
			var active cacheActive
			if json.Unmarshal([]byte(value), &active) == nil && now.Before(active.Expires) {
				held[active.Handle] = true
			}

			continue
		}

		if !pointer && !generation {
			continue
		}

		var record cachePointer
		if json.Unmarshal([]byte(value), &record) != nil || record.Key == "" || record.Handle == "" {
			report.Unreadable++

			continue
		}

		if record.UsedAt.After(used[record.Handle]) {
			used[record.Handle] = record.UsedAt
		}

		e := entry(record.Key)
		if record.UsedAt.After(e.LastUsed) {
			e.LastUsed = record.UsedAt
		}

		if pointer {
			current[record.Key] = record.Handle

			continue
		}

		if present[record.Handle] {
			// ONCE, by whichever of a generation's records says it.
			if at := [2]string{record.Key, record.Handle}; record.OwnBytes != nil && !counted[at] {
				counted[at] = true
				e.RecordedBytes += *record.OwnBytes
			}

			handles[record.Key][record.Handle] = true
			all[record.Handle] = true
		}
	}

	// UNRECORDED AS EVICTION READS IT: no text of the index names it, an active record or
	// a record that does not decode included.
	var text strings.Builder
	for key, value := range metadata {
		text.WriteString(key + " " + value + "\n")
	}

	index := text.String()

	for _, name := range images {
		if kind, _, ok := cacheImageName(name); ok && kind == "g" && !strings.Contains(index, name) {
			report.Unrecorded++
		}
	}

	report.Generations = len(all)
	report.Keys = make([]KeyGenerations, 0, len(byKey))

	for key, e := range byKey {
		e.Current = current[key]
		e.Generations = len(handles[key])

		// SUPERSEDED ONLY ON A POSITIVE READING, as eviction reads it: the key's
		// pointer names another generation. A first publication stopped between its
		// generation record and its pointer has superseded nothing.
		if e.Current != "" {
			for handle := range handles[key] {
				if handle == e.Current {
					continue
				}

				e.Superseded++

				switch {
				case held[handle]:
					e.Held++
				case now.Sub(used[handle]) < supersededGrace:
					e.Fresh++
				}
			}
		}

		if e.Generations > 0 || e.Current != "" {
			report.Keys = append(report.Keys, *e)
		}
	}

	slices.SortFunc(report.Keys, func(a, b KeyGenerations) int {
		if n := cmp.Compare(b.Generations, a.Generations); n != 0 {
			return n
		}

		return cmp.Compare(a.Key, b.Key)
	})

	return report, nil
}

// SupersededReason is why a superseded generation is still in the pool.
type SupersededReason string

// The reasons, from the index first and then from rbd. A reason that cannot be read is
// ReasonUnread, never one that says the generation could go.
const (
	ReasonHeld     SupersededReason = "held by a job's active record"
	ReasonOtherKey SupersededReason = "kept by another key"
	ReasonFresh    SupersededReason = "used within the superseded grace"
	ReasonMapped   SupersededReason = "mapped on this host"
	ReasonClone    SupersededReason = "read by a clone"
	ReasonSweep    SupersededReason = "nothing holds it; the next sweep takes it"
	ReasonUnread   SupersededReason = "could not tell"
	// ReasonGone is a generation whose image is no longer in the pool, which a report
	// leaves out: eviction removes the image before its record.
	ReasonGone SupersededReason = "gone"
)

// GenerationReason is one superseded generation of a key and why it is kept.
type GenerationReason struct {
	Handle string
	Reason SupersededReason
	// Detail is what holds it: the clone that reads it, and whether that clone is in
	// the trash, a retired writer waiting for the generation published from it to go;
	// or why rbd could not tell.
	Detail string
}

// SupersededReasons says why each superseded generation of key is still in the pool:
// the index's reasons, then this host's mappings, then the clones that read each of its
// snapshots (`rbd children --all`, the trash included). Asked of one key, since it costs
// a few rbd commands a generation.
func (c *Client) SupersededReasons(ctx context.Context, key string) ([]GenerationReason, error) {
	if err := checkCacheKey(key); err != nil {
		return nil, err
	}

	now := c.now()

	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		return nil, err
	}

	held := map[string]bool{}
	// pointers is each key's current generation; recordedBy the keys whose records name
	// each generation, which eviction asks every one of.
	pointers := map[string]string{}
	recordedBy := map[string][]string{}
	unreadable := 0

	var handles []string

	for name, value := range metadata {
		pointer := strings.HasPrefix(name, cacheMetaPrefix+"pointer.")

		switch {
		case strings.HasPrefix(name, cacheMetaPrefix+"active."):
			var active cacheActive
			if json.Unmarshal([]byte(value), &active) == nil && now.Before(active.Expires) {
				held[active.Handle] = true
			}
		case pointer, strings.HasPrefix(name, cacheMetaPrefix+"generation."):
			var record cachePointer
			if json.Unmarshal([]byte(value), &record) != nil || record.Key == "" || record.Handle == "" {
				// ONE OF THIS KEY'S OWN RECORDS UNREAD IS COULD-NOT-TELL, never a key with
				// nothing superseded.
				if name == pointerKey(key) || strings.HasPrefix(name, cacheMetaPrefix+"generation."+cacheDigest(key)+".") {
					unreadable++
				}

				continue
			}

			if pointer {
				pointers[record.Key] = record.Handle

				continue
			}

			recordedBy[record.Handle] = append(recordedBy[record.Handle], record.Key)
			if record.Key != key {
				continue
			}

			handles = append(handles, record.Handle)
		}
	}

	if unreadable > 0 {
		return nil, fmt.Errorf("ceph: %d of %s's index records could not be read, so what keeps its generations "+
			"cannot be told", unreadable, key)
	}

	current := pointers[key]
	if current == "" {
		return nil, nil
	}

	// ANOTHER KEY KEEPS IT, as eviction reads it, when that key's pointer names it or that
	// key has no pointer at all.
	keptByAnother := func(handle string) string {
		for other, at := range pointers {
			if other != key && at == handle {
				return "the current generation of " + other
			}
		}

		for _, other := range recordedBy[handle] {
			if _, ok := pointers[other]; !ok {
				return "recorded by " + other + ", which has no pointer"
			}
		}

		return ""
	}

	slices.Sort(handles)
	handles = slices.Compact(handles)

	var reasons []GenerationReason

	// ONLY WHAT THE POOL STILL LISTS: eviction removes an image before its record, and a
	// record that outlived its image keeps nothing.
	images, err := c.cacheImages(ctx)
	if err != nil {
		return nil, err
	}

	present := make(map[string]bool, len(images))
	for _, name := range images {
		present[c.cfg.CachePool+"/"+name] = true
	}

	for _, handle := range handles {
		if handle == current || !present[handle] {
			continue
		}

		reason := GenerationReason{Handle: handle}

		other := keptByAnother(handle)

		switch {
		case held[handle]:
			reason.Reason = ReasonHeld
		case other != "":
			reason.Reason, reason.Detail = ReasonOtherKey, other
		default:
			reason.Reason, reason.Detail = c.supersededUse(ctx, handle, now)
		}

		if reason.Reason != ReasonGone {
			reasons = append(reasons, reason)
		}
	}

	return reasons, nil
}

// supersededUse judges a superseded generation nothing in the index holds as eviction
// does (evictGeneration): fresh by the image's own use, or its name's time where it
// records none, never the index's; a use it cannot date is could-not-tell, which
// eviction keeps too; and past the grace, what rbd says keeps it.
func (c *Client) supersededUse(ctx context.Context, handle string, now time.Time) (SupersededReason, string) {
	_, name, _ := strings.Cut(handle, "/")
	usedAt, dated := cacheTimeFromName(name)

	value, found, err := c.metaGet(ctx, handle, cacheMetaPrefix+"used_at")
	if err != nil {
		return ReasonUnread, err.Error()
	}

	if found {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, value); parseErr == nil {
			usedAt, dated = parsed, true
		}
	}

	switch {
	case !dated:
		return ReasonUnread, "when it was last used cannot be told"
	case now.Sub(usedAt) < supersededGrace:
		return ReasonFresh, ""
	default:
		return c.supersededHold(ctx, handle)
	}
}

// supersededHold asks rbd what keeps a superseded generation nothing in the index
// holds.
func (c *Client) supersededHold(ctx context.Context, handle string) (SupersededReason, string) {
	_, name, _ := strings.Cut(handle, "/")

	mapped, err := c.mappedDevices(ctx, name)
	if err != nil {
		return ReasonUnread, err.Error()
	}

	if len(mapped) > 0 {
		return ReasonMapped, strings.Join(mapped, ", ")
	}

	out, err := c.rbdCmd(ctx, true, "snap", "ls", "--all", handle)
	if err != nil && isNoSuchFile(err) {
		return ReasonGone, ""
	}

	if err != nil {
		return ReasonUnread, err.Error()
	}

	var snapshots []struct {
		ID *uint64 `json:"id"`
	}
	if err := json.Unmarshal(out, &snapshots); err != nil || snapshots == nil {
		return ReasonUnread, "rbd did not list its snapshots as json"
	}

	for _, snapshot := range snapshots {
		if snapshot.ID == nil {
			return ReasonUnread, "rbd listed a snapshot without its id"
		}

		out, err := c.rbdCmd(ctx, true, "children", "--all", handle, "--snap-id",
			strconv.FormatUint(*snapshot.ID, 10))
		if err != nil {
			// GONE BETWEEN THE TWO READS only as the pool's own listing says.
			if isNoSuchFile(err) {
				if listed, listErr := c.cacheImages(ctx); listErr == nil &&
					!slices.Contains(listed, strings.TrimPrefix(handle, c.cfg.CachePool+"/")) {
					return ReasonGone, ""
				}
			}

			return ReasonUnread, err.Error()
		}

		var children []struct {
			Image string `json:"image"`
			Trash bool   `json:"trash"`
		}
		if err := json.Unmarshal(out, &children); err != nil || children == nil {
			return ReasonUnread, "rbd did not list its clones as json"
		}

		if len(children) > 0 {
			where := ""
			if children[0].Trash {
				where = " (in the trash)"
			}

			return ReasonClone, children[0].Image + where
		}
	}

	return ReasonSweep, ""
}

// refQuotaKey is the cache index's record of the quota a scope's ref keys are held to.
func refQuotaKey(scope string) string { return cacheMetaPrefix + "refquota." + cacheDigest(scope) }

// refQuota is a scope's quota as the index records it.
type refQuota struct {
	Scope string `json:"scope"`
	Bytes int64  `json:"bytes"`
}

// RecordRefQuota records in the cache index that scope's ref keys are held to bytes
// together (#1720), so whichever node sweeps the pool holds them to it; written only
// where it differs from what is recorded. The scope is the caller's, a prefix of the keys.
func (c *Client) RecordRefQuota(ctx context.Context, scope string, bytes int64) error {
	if scope == "" || bytes <= 0 {
		return fmt.Errorf("ceph: a ref quota needs a scope and a size above zero, not %q and %d", scope, bytes)
	}

	// IN THE CLIENT'S OWN STORE (#2369): a quota is what its eviction removes by, so it is written where this
	// node's eviction runs, never where the configuration has moved.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	key := refQuotaKey(scope)

	var recorded refQuota
	if found, err := c.readJSON(ctx, key, &recorded); err != nil {
		return err
	} else if found && recorded == (refQuota{Scope: scope, Bytes: bytes}) {
		return nil
	}

	return c.writeJSON(ctx, key, refQuota{Scope: scope, Bytes: bytes})
}

// RefQuotas is every scope's recorded quota (#1720), and how many records could not be
// read, whose scopes cannot be told.
func (c *Client) RefQuotas(ctx context.Context) (map[string]int64, int, error) {
	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		return nil, 0, err
	}

	quotas := map[string]int64{}
	unreadable := 0

	for name, value := range metadata {
		if !strings.HasPrefix(name, cacheMetaPrefix+"refquota.") {
			continue
		}

		var q refQuota
		if json.Unmarshal([]byte(value), &q) != nil || q.Scope == "" || q.Bytes <= 0 ||
			name != refQuotaKey(q.Scope) {
			unreadable++

			continue
		}

		quotas[q.Scope] = q.Bytes
	}

	return quotas, unreadable, nil
}

// QuotaMark is a key a quota takes, as the plan that chose it read it: its last use, which
// a use since makes the plan stale for it.
type QuotaMark struct {
	Key      string
	LastUsed time.Time
	// Leave says the plan could not judge the key, so a mark it has stands and one it lacks
	// is not made: could-not-tell withdraws nothing (#1733). A key already going, a mark of
	// which stands and whose pointer is gone, is still marked whole.
	Leave bool
}

// SetQuotaMarks makes the quota marks of the keys under scopes exactly take (#1720), but for
// the keys it leaves as they are (QuotaMark.Leave), which it does not answer, under the cache lock: a key of take is marked, its pointer and every generation record of it, so the
// lineage its pointer kept goes with it, only where neither its pointer nor its current
// generation was used since the plan read it nor within supersededGrace, and no job's live
// active record holds the key; every other mark under scopes is withdrawn,
// so a repository back within its quota, or a key used since, keeps what it holds. A key
// with no pointer a mark of which stands has every generation record marked, since a quota's
// removal is under way and an earlier mark may have been cut short; a first publication cut
// short between its record and its pointer under such a key goes with it, as its retry
// within publishWindow rewrites the record unmarked. The full pass and
// the superseded sweep remove a marked generation once unused for supersededGrace, by the
// proofs they take of every generation they remove. It answers the keys it left marked, and
// writes only what changes, for at most quotaMarkBudget, answering ErrQuotaMarkBudget with
// the marked keys its last hold reached once it stops there.
//
// WITH NO SCOPES IT CONCERNS THE KEYS OF take ALONE (#2712): it marks them by the same rules and
// touches no other key, not even one whose removal is under way.
func (c *Client) SetQuotaMarks(ctx context.Context, scopes []string, take []QuotaMark) ([]string, error) {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return nil, pinErr
	}

	wanted, leave := map[string]time.Time{}, map[string]bool{}
	for _, m := range take {
		if err := checkCacheKey(m.Key); err != nil {
			return nil, err
		}

		if m.Leave {
			leave[m.Key] = true

			continue
		}

		wanted[m.Key] = m.LastUsed
	}

	inScope := func(key string) bool {
		if len(scopes) == 0 {
			_, ok := wanted[key]

			return ok
		}

		return slices.ContainsFunc(scopes, func(scope string) bool { return scope != "" && strings.HasPrefix(key, scope) })
	}

	pass := quotaMarkPass{wanted: wanted, leave: leave, inScope: inScope}

	// IN SHORT HOLDS, as eviction takes the lock (upkeepHeldEnough): a job waiting to clone
	// gives up after a minute, which one hold for the whole budget would spend.
	//
	// EVERY HOLD APPLIES THE WHOLE PLAN, FROM ITS FIRST KEY, and one that finds nothing left
	// to write ends the pass, so what a finished pass leaves is its own plan whole. Going on
	// from a key would let two hosts' passes, taking turns at the lock, leave marks of both
	// plans, more than either chose.
	for first := true; ; first = false {
		use := upkeepFor(ctx, "setting quota marks")
		if !first {
			use = lockAgain(use)
		}

		var (
			more bool
			held time.Time
		)

		err := c.withCacheLock(use, c.now(), func(now time.Time) error {
			held = c.now()

			var err error
			more, err = c.setQuotaMarksHeld(ctx, now, &pass)

			return err
		})
		// ITS RELEASE INCLUDED, which still holds the lock.
		if !held.IsZero() {
			pass.spent += c.now().Sub(held)
		}
		if err != nil || !more {
			return pass.marked, err
		}
		// THE RELEASE CAN SPEND THE LAST OF IT, and the lock is not taken to find that out.
		if pass.spent >= 2*quotaMarkBudget {
			return pass.marked, errors.Join(ErrQuotaMarkBudget, ctx.Err())
		}
	}
}

// quotaMarkPass is one SetQuotaMarks across the holds of the cache lock it takes.
type quotaMarkPass struct {
	wanted  map[string]time.Time
	leave   map[string]bool
	inScope func(key string) bool
	// marked are the keys the last hold found or left marked, and spent how long the holds
	// took together.
	marked []string
	spent  time.Duration
	// writing is the key last written, which the pass finishes past its budget.
	writing string
}

// errQuotaHoldSpent ends a hold that has more to write.
var errQuotaHoldSpent = errors.New("ceph: the hold is spent")

// setQuotaMarksHeld applies a pass's plan under the cache lock its caller holds, until
// upkeepHeldEnough and never fewer than one write, and reports whether anything is
// left to write.
func (c *Client) setQuotaMarksHeld(ctx context.Context, now time.Time, pass *quotaMarkPass) (bool, error) {
	err := c.applyQuotaMarks(ctx, now, pass)
	slices.Sort(pass.marked)

	if errors.Is(err, errQuotaHoldSpent) {
		return true, nil
	}

	return false, err
}

func (c *Client) applyQuotaMarks(ctx context.Context, now time.Time, pass *quotaMarkPass) error {
	type record struct {
		name   string
		record cachePointer
	}

	started := c.now()
	pass.marked = nil

	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		return err
	}

	held := map[string]bool{}
	pointers := map[string]*record{}
	generations := map[string][]*record{}

	for name, value := range metadata {
		switch {
		case strings.HasPrefix(name, cacheMetaPrefix+"active."):
			var active cacheActive
			// A JOB HOLDS ITS KEY, whichever generation it cloned: its publication expects
			// the key's pointer, which a mark would have the pass remove.
			if json.Unmarshal([]byte(value), &active) == nil && now.Before(active.Expires) {
				held[active.Key] = true
			}
		case strings.HasPrefix(name, cacheMetaPrefix+"pointer."):
			var pointer cachePointer
			if json.Unmarshal([]byte(value), &pointer) == nil && pass.inScope(pointer.Key) {
				pointers[pointer.Key] = &record{name: name, record: pointer}
			}
		case strings.HasPrefix(name, cacheMetaPrefix+"generation."):
			var generation cachePointer
			if json.Unmarshal([]byte(value), &generation) == nil && pass.inScope(generation.Key) {
				generations[generation.Key] = append(generations[generation.Key], &record{name: name, record: generation})
			}
		}
	}

	wrote, unwithdrawn := false, false

	write := func(r *record, mark bool) error {
		if r.record.Expired == mark {
			return nil
		}

		if mark && unwithdrawn {
			return ErrQuotaMarkBudget
		}

		// THE BUDGET ENDS A PASS BETWEEN KEYS, so it leaves no key half marked; a hold ends
		// between any two writes, since a key's lineage can be long, and the next one judges
		// the key again from its first record. FINISHING A KEY HAS A BOUND TOO, as much
		// again: another host's pass that wants the key otherwise can undo each write.
		budget := quotaMarkBudget
		if r.record.Key == pass.writing {
			budget *= 2
		}

		holding := c.now().Sub(started)
		if pass.spent+holding >= budget {
			return ErrQuotaMarkBudget
		}

		// NOR IS ANOTHER KEY BEGUN AS THE PASS'S OWN TIME RUNS OUT (lastWriteMargin).
		if r.record.Key != pass.writing && lastWrites(ctx) {
			return ErrQuotaMarkBudget
		}

		if wrote && c.upkeepHeldEnough(started) {
			return errQuotaHoldSpent
		}

		wrote, pass.writing = true, r.record.Key

		r.record.Expired = mark

		return c.writeJSON(ctx, r.name, r.record)
	}

	keys := slices.Collect(maps.Keys(pointers))
	for key := range generations {
		if _, ok := pointers[key]; !ok {
			keys = append(keys, key)
		}
	}

	slices.Sort(keys)

	// THE KEY LAST WRITTEN FIRST, so one an earlier hold left half marked is finished before
	// another key's writes can spend what is left.
	slices.SortStableFunc(keys, func(a, b string) int {
		switch {
		case a == b:
			return 0
		case a == pass.writing:
			return -1
		case b == pass.writing:
			return 1
		default:
			return 0
		}
	})

	// PAST ITS BUDGET NOTHING MORE IS WRITTEN, and the keys that already stand marked are
	// still found, for the answer.
	var stopped error

	// WITHDRAWN BEFORE ANYTHING IS MARKED: a pass its budget ends must leave no mark standing on a
	// key back within its quota, which the full pass after it would remove for good.
	// So one that could not withdraw makes no mark either (unwithdrawn).
	for _, withdrawing := range []bool{true, false} {
		for _, key := range keys {
			pointer, hasPointer := pointers[key]
			if !hasPointer {
				if withdrawing {
					continue
				}

				// A KEY WITH NO POINTER A MARK OF WHICH STANDS IS GOING, and its whole lineage
				// with it, should a mark have been cut short.
				if !slices.ContainsFunc(generations[key], func(r *record) bool { return r.record.Expired }) {
					continue
				}

				for _, r := range generations[key] {
					if err := write(r, true); errors.Is(err, ErrQuotaMarkBudget) {
						stopped = err

						break
					} else if err != nil {
						return err
					}
				}

				continue
			}

			if pass.leave[key] {
				continue
			}

			// ITS LAST USE IS ITS POINTER'S OR ITS CURRENT GENERATION'S, which a clone by name
			// refreshes alone.
			used := pointer.record.UsedAt
			for _, g := range generations[key] {
				if g.record.Generation == pointer.record.Generation && g.record.UsedAt.After(used) {
					used = g.record.UsedAt
				}
			}

			lastUsed, ok := pass.wanted[key]
			mark := ok && !used.After(lastUsed) && now.Sub(used) >= supersededGrace && !held[key]
			if mark == withdrawing {
				continue
			}

			// THE POINTER LAST WHEN MARKING AND FIRST WHEN WITHDRAWING, so a write that fails
			// leaves the pointer unmarked, which keeps its generation and its key in the next
			// pass, never a marked pointer the full pass removes ahead of a lineage left unmarked.
			order := append(slices.Clone(generations[key]), pointer)
			if !mark {
				order = append([]*record{pointer}, generations[key]...)
			}

			for _, r := range order {
				if err := write(r, mark); errors.Is(err, ErrQuotaMarkBudget) {
					stopped, mark, unwithdrawn = err, false, unwithdrawn || withdrawing

					break
				} else if err != nil {
					return err
				}
			}

			if mark {
				pass.marked = append(pass.marked, key)
			}
		}
	}

	return stopped
}

// quotaMarkBudget bounds how long one SetQuotaMarks holds the cache lock, its holds together.
const quotaMarkBudget = time.Minute

// ErrQuotaMarkBudget says SetQuotaMarks stopped at its budget, what it answers marked and
// a later pass the rest.
var ErrQuotaMarkBudget = errors.New("ceph: stopped setting quota marks at their budget; a later pass sets the rest")

// duBound bounds one `rbd du` of the whole cache pool, which reads every image's object map
// and so takes longer the more the pool holds than the store's bound on one command.
const duBound = 2 * time.Minute
