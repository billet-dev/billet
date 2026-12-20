package ceph

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/config"
)

// A HOME'S GUARD AND ITS GENERATION (#2244), measured on billet-testceph (20.2.3, 2026-12-19).
//
// THE GUARD is one snapshot of a home's subvolume, taken by the Ensure that made it, right after its `create` and
// before any key is authorized, so it is taken of an empty home: what an owner writes after it, and deletes, is never
// kept by it (64 MiB written and deleted after it came back to the pool's figure before, and a deleted file was not
// readable from it). `fs subvolume rm` refuses a subvolume holding a snapshot (ENOTEMPTY), so a removal deletes the
// guard named for the incarnation it was admitted for and only then asks `rm`: one carried out against a home made
// again since names a guard that home does not hold (ENOENT) and its `rm` is refused, however late it asks. A home's
// own key can neither take a snapshot in its home's .snap (EPERM, its mds cap carries no `s`) nor remove the guard.
//
// THE GENERATION is a value of the subvolume's metadata every giving of a key moves, before the key is authorized,
// so a removal admitted for one giving is refused for a home given since, a restored ledger's included. It survives
// authorize, a `create` of the subvolume there, deauthorize and evict, and a subvolume made again under the name has
// none.
//
// A HOME WITH NO GUARD (made before this, or by an identity without the caps) is never given one later, which would
// keep everything it holds; its removal is protected by its incarnation and generation read just before `rm`, and
// by `rm` refusing any snapshot. A home made again after its removal gets a guard, so a stale removal's `rm` is
// refused by the cluster there too.

// guardPrefix starts a guard's name; the rest is the incarnation it was taken of.
const guardPrefix = "billet-guard-"

// homeGenerationKey is the subvolume metadata key a home's generation is kept under.
const homeGenerationKey = "billet-generation"

// removingKey is the subvolume metadata key a removal of incarnation sets just before it deletes the home's guard,
// or, for a home without one, before its `rm` (#2244), to removingMark: a key of each incarnation's own, so a stale
// run's mark, written on a home made again after its last read, lands on its own incarnation's key and never
// replaces the mark of the home there. A home holding its incarnation's mark at its generation is never given again
// (Ensure refuses it, before it moves the generation and again just before it gives a key): a run whose host stopped
// after the guard went, its removal abandoned meanwhile, would otherwise `rm` a home given again unguarded. And a
// guard a removal was admitted with is taken for gone by a run only where that mark is there at its generation, which
// only a run sets before it deletes a guard, so a guard something else deleted refuses every run. A mark at another
// generation (a stale run's, on a home given again since) counts for nothing.
func removingKey(incarnation string) string { return "billet-removing-" + incarnation }

// removingMark is the mark removal sets, admitted at generation ("" for a home that held none).
func removingMark(removal, generation string) string {
	if generation == "" {
		generation = "none"
	}

	return removal + ":" + generation
}

// markedAt is whether mark, a home's removingKey, was set at generation: false for none or another generation's,
// and an error for a value no removal writes.
func markedAt(mark, generation string) (bool, error) {
	if mark == "" {
		return false, nil
	}

	removal, marked, ok := strings.Cut(mark, ":")
	if !ok || !removalIDRe.MatchString(removal) || (marked != "none" && !GenerationValid(marked)) {
		return false, errors.New("ceph: the home's removal mark is not one billet writes")
	}

	if generation == "" {
		generation = "none"
	}

	return marked == generation, nil
}

// removalIDRe is a removal's id as the ledger mints it, which the marker holds.
var removalIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ErrHomeBeingRemoved is a start asked to give a home whose removal began deleting it (removingKey): it is never
// given again, and is removed, by its removal or one asked again.
var ErrHomeBeingRemoved = errors.New("ceph: the home's removal began deleting it, so it is never given again; " +
	"carry the removal out, or ask for it again")

// guardName is the guard taken of incarnation.
func guardName(incarnation string) string { return guardPrefix + incarnation }

// generationRe is a generation as Ensure writes it: 64 random bits, lower-case hex.
var generationRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

// GenerationValid reports whether g is a generation as a home's metadata holds one.
func GenerationValid(g string) bool { return generationRe.MatchString(g) }

// HomeState is a home as a removal is admitted for it: its incarnation, "" for a home proved absent; its
// generation, "" where its metadata holds none; whether it holds its guard; and whether a removal began deleting it
// (removingKey), which no admission records and only a run reads.
type HomeState struct {
	Incarnation string
	Generation  string
	Guarded     bool
	Removing    bool
}

// Validate refuses a state no read of a home answers.
func (s HomeState) Validate() error {
	switch {
	case s.Incarnation == "" && (s.Generation != "" || s.Guarded || s.Removing):
		return errors.New("ceph: a home read absent holds no generation and no guard")
	case s.Incarnation != "" && !config.CephFSIncarnationValid(s.Incarnation):
		return fmt.Errorf("ceph: %q is no home's incarnation", s.Incarnation)
	case s.Generation != "" && !GenerationValid(s.Generation):
		return errors.New("ceph: a home's generation is 16 lower-case hex digits")
	}

	return nil
}

// newGeneration is a fresh generation.
func newGeneration() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}

	return hex.EncodeToString(b[:]), nil
}

// generation is name's generation, "" for none (metadata).
func (h *Homes) generation(ctx context.Context, name string) (string, error) {
	g, err := h.metadata(ctx, name, homeGenerationKey)
	if err == nil && g != "" && !GenerationValid(g) {
		return "", fmt.Errorf("ceph: the home %s's generation is not one billet writes", name)
	}

	return g, err
}

// metadata is name's value of key, "" for none, read with `fs subvolume metadata get`, whose answer with --format
// json is the value between two newlines. Exit 2 is ENOENT both for a key never set (with nothing on stderr) and
// for a subvolume that is not there (measured), so its "" holds only once the home is read again after it, still
// there and still the same incarnation, which its callers do. EACCES is ErrRemovalUnavailable.
func (h *Homes) metadata(ctx context.Context, name, key string) (string, error) {
	out, err := h.cmd(ctx, "fs", "subvolume", "metadata", "get", h.cfg.FS, name, key, "--group_name", h.cfg.Group)

	switch {
	case err == nil:
		v, prefixed := bytes.CutPrefix(out, []byte("\n"))
		v, suffixed := bytes.CutSuffix(v, []byte("\n"))

		if !prefixed || !suffixed || len(v) == 0 || !utf8.Valid(v) || bytes.ContainsAny(v, "\n\r") {
			return "", fmt.Errorf("ceph: the home %s's %s is not as `metadata get` prints one", name, key)
		}

		return string(v), nil
	case exitedWith(err, exitENOENT):
		return "", nil
	case exitedWith(err, exitEACCES):
		return "", fmt.Errorf("%w: `fs subvolume metadata get` is refused", ErrRemovalUnavailable)
	default:
		return "", fmt.Errorf("ceph: the home %s's %s could not be read: %w", name, key, err)
	}
}

// snapshots is every snapshot name's subvolume holds, from `fs subvolume snapshot ls`, whose answer with --format
// json is a JSON list of objects naming each, between two newlines (measured). Read strictly, token by token: one
// array of objects each of exactly one member spelled `name`, a non-empty string, no name twice, and nothing after
// the array. Go's decoder takes the last of two members of one name and matches names without regard to case, so
// an object naming two would be read as either; this reads it as neither.
func (h *Homes) snapshots(ctx context.Context, name string) ([]string, error) {
	out, err := h.cmd(ctx, "fs", "subvolume", "snapshot", "ls", h.cfg.FS, name, "--group_name", h.cfg.Group)

	switch {
	case exitedWith(err, exitEACCES):
		return nil, fmt.Errorf("%w: `fs subvolume snapshot ls` is refused", ErrRemovalUnavailable)
	case err != nil:
		return nil, fmt.Errorf("ceph: the home %s's snapshots could not be listed: %w", name, err)
	}

	names, err := snapshotNames(out)
	if err != nil {
		return nil, fmt.Errorf("ceph: the home %s's snapshots are not listed as `snapshot ls` lists them: %w", name,
			err)
	}

	return names, nil
}

// snapshotNames reads a `snapshot ls` answer strictly (snapshots).
func snapshotNames(out []byte) ([]string, error) {
	if !utf8.Valid(out) {
		return nil, errors.New("it is not UTF-8")
	}

	dec := json.NewDecoder(bytes.NewReader(out))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return nil, errors.New("it is not one JSON array")
	}

	names := []string{}

	for dec.More() {
		if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
			return nil, errors.New("an entry is not an object")
		}

		if tok, err := dec.Token(); err != nil || tok != "name" {
			return nil, errors.New("an entry's one member is not its name")
		}

		tok, err := dec.Token()

		value, ok := tok.(string)
		if err != nil || !ok || value == "" || slices.Contains(names, value) {
			return nil, errors.New("an entry's name is not a string of its own")
		}

		if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
			return nil, errors.New("an entry holds more than its name")
		}

		names = append(names, value)
	}

	if tok, err := dec.Token(); err != nil || tok != json.Delim(']') {
		return nil, errors.New("its array does not end")
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("something follows its array")
	}

	return names, nil
}
