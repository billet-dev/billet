package ceph

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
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

// guardName is the guard taken of incarnation.
func guardName(incarnation string) string { return guardPrefix + incarnation }

// generationRe is a generation as Ensure writes it: 64 random bits, lower-case hex.
var generationRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

// GenerationValid reports whether g is a generation as a home's metadata holds one.
func GenerationValid(g string) bool { return generationRe.MatchString(g) }

// HomeState is a home as a removal is admitted for it: its incarnation, "" for a home proved absent; its
// generation, "" where its metadata holds none; and whether it holds its guard.
type HomeState struct {
	Incarnation string
	Generation  string
	Guarded     bool
}

// Validate refuses a state no read of a home answers.
func (s HomeState) Validate() error {
	switch {
	case s.Incarnation == "" && (s.Generation != "" || s.Guarded):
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

// generation is name's generation, "" for none, read with `fs subvolume metadata get`, whose answer with --format
// json is the value between two newlines. Exit 2 is ENOENT both for a key never set (with nothing on stderr) and
// for a subvolume that is not there (measured), so its "" holds only once the home is read again after it, still
// there and still the same incarnation, which stateOf, its one caller, does after every read.
func (h *Homes) generation(ctx context.Context, name string) (string, error) {
	out, err := h.cmd(ctx, "fs", "subvolume", "metadata", "get", h.cfg.FS, name, homeGenerationKey,
		"--group_name", h.cfg.Group)

	switch {
	case err == nil:
		g, prefixed := bytes.CutPrefix(out, []byte("\n"))
		g, suffixed := bytes.CutSuffix(g, []byte("\n"))

		if !prefixed || !suffixed || !GenerationValid(string(g)) {
			return "", fmt.Errorf("ceph: the home %s's generation is not one billet writes", name)
		}

		return string(g), nil
	case exitedWith(err, exitENOENT):
		return "", nil
	case exitedWith(err, exitEACCES):
		return "", fmt.Errorf("%w: `fs subvolume metadata get` is refused", ErrRemovalUnavailable)
	default:
		return "", fmt.Errorf("ceph: the home %s's generation could not be read: %w", name, err)
	}
}

// snapshots is every snapshot name's subvolume holds, from `fs subvolume snapshot ls`, whose answer with --format
// json is a JSON list of objects naming each, between two newlines (measured). Read strictly: a list of objects of
// exactly one member, a name, each named once.
func (h *Homes) snapshots(ctx context.Context, name string) ([]string, error) {
	out, err := h.cmd(ctx, "fs", "subvolume", "snapshot", "ls", h.cfg.FS, name, "--group_name", h.cfg.Group)

	switch {
	case exitedWith(err, exitEACCES):
		return nil, fmt.Errorf("%w: `fs subvolume snapshot ls` is refused", ErrRemovalUnavailable)
	case err != nil:
		return nil, fmt.Errorf("ceph: the home %s's snapshots could not be listed: %w", name, err)
	}

	if !utf8.Valid(out) {
		return nil, fmt.Errorf("ceph: the home %s's snapshots are not listed as `snapshot ls` lists them", name)
	}

	dec := json.NewDecoder(bytes.NewReader(out))
	dec.DisallowUnknownFields()

	var listed []struct {
		Name *string `json:"name"`
	}

	if err := dec.Decode(&listed); err != nil || dec.More() || listed == nil {
		return nil, fmt.Errorf("ceph: the home %s's snapshots are not listed as `snapshot ls` lists them", name)
	}

	names := make([]string, 0, len(listed))

	for _, s := range listed {
		if s.Name == nil || *s.Name == "" || slices.Contains(names, *s.Name) {
			return nil, fmt.Errorf("ceph: the home %s's snapshots are not listed as `snapshot ls` lists them", name)
		}

		names = append(names, *s.Name)
	}

	return names, nil
}
