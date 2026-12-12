package ceph

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// The discards of two deployments and of nobody, each a root disk in the trash under its id.
const (
	discardA    = "a0a0a0a0a0a0a0"
	discardB    = "b0b0b0b0b0b0b0"
	discardNone = "c0c0c0c0c0c0c0"
)

// discardClient is a client of deployment over f, or of none when deployment is empty.
func discardClient(t *testing.T, f *claimFake, deployment string) *Client {
	t.Helper()

	opts := []Option{WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run)}
	if deployment != "" {
		opts = append(opts, WithDeployment(deployment))
	}

	c, err := New(valid(), opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

// putDiscard records in f that deployment discarded the image id.
func putDiscard(f *claimFake, deployment, id string) {
	if _, ok := f.pool[discardsImage]; !ok {
		f.pool[discardsImage] = "discards-0"
	}

	if f.meta["discards-0"] == nil {
		f.meta["discards-0"] = map[string]string{}
	}

	f.meta["discards-0"][discardKey(deployment, id)] = "{}"
}

// threeDiscards is a fake whose trash holds a discard of dep-a, one of dep-b and one recorded by
// nobody, each a root disk carrying nothing.
func threeDiscards() *claimFake {
	f := newClaimFake()

	for id, name := range map[string]string{
		discardA: "billet-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", discardB: "billet-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		discardNone: "billet-cccccccccccccccccccccccccccccccc",
	} {
		f.trash[id] = name
	}

	putDiscard(f, "dep-a", discardA)
	putDiscard(f, "dep-b", discardB)

	return f
}

// A PURGE DELETES ITS OWN DEPLOYMENT'S DISCARDS AND THOSE NOBODY RECORDED, AND NEVER ANOTHER'S
// (#1518): two deployments on one pool each purge only their own, the other's said once; a client
// that knows no deployment deletes only what nobody recorded.
func TestAPurgeDeletesOnlyItsOwnDeploymentsDiscards(t *testing.T) {
	t.Parallel()

	f := threeDiscards()
	a := discardClient(t, f, "dep-a")

	_, err := a.PurgeTrash(t.Context())
	if _, ok := f.trash[discardB]; !ok || len(f.trash) != 1 {
		t.Fatalf("dep-a's purge left the trash %v, want only dep-b's discard", f.trash)
	}

	if err == nil || !strings.Contains(err.Error(), `"dep-b"'s discard`) {
		t.Fatalf("dep-a's purge = %v, want dep-b's discard said", err)
	}

	if _, err := a.PurgeTrash(t.Context()); err != nil && strings.Contains(err.Error(), `"dep-b"'s discard`) {
		t.Fatalf("dep-a's next purge said dep-b's discard again: %v", err)
	}

	if _, err := discardClient(t, f, "dep-b").PurgeTrash(t.Context()); err != nil || len(f.trash) != 0 {
		t.Fatalf("dep-b's purge = %v, trash %v, want its own discard deleted", err, f.trash)
	}

	g := threeDiscards()

	if _, err := discardClient(t, g, "").PurgeTrash(t.Context()); err == nil || len(g.trash) != 2 ||
		g.trash[discardNone] != "" {
		t.Fatalf("a purge of no deployment = %v, trash %v, want only the discard nobody recorded deleted", err,
			g.trash)
	}
}

// A REGISTRY THAT CANNOT BE TOLD HOLDS THE PURGE (#1518): unreadable, or missing once this client has
// recorded a discard in it, nothing is deleted; missing with nothing recorded is nobody's records.
func TestAPurgeHoldsWhenTheDiscardRegistryCannotBeTold(t *testing.T) {
	t.Parallel()

	for name, stage := range map[string]func(f *claimFake, c *Client){
		"unreadable": func(f *claimFake, _ *Client) { f.discardsUnread = true },
		"missing after a record": func(f *claimFake, c *Client) {
			delete(f.pool, discardsImage)
			c.discards.recorded.Store(true)
		},
	} {
		f := threeDiscards()
		c := discardClient(t, f, "dep-a")
		stage(f, c)

		if _, err := c.PurgeTrash(t.Context()); err == nil || len(f.trash) != 3 || f.ran("trash", "rm") {
			t.Errorf("%s: PurgeTrash = %v, trash %v; want nothing deleted and the hold said", name, err, f.trash)
		}
	}

	f := threeDiscards()
	delete(f.pool, discardsImage)

	if _, err := discardClient(t, f, "dep-a").PurgeTrash(t.Context()); err != nil || len(f.trash) != 0 {
		t.Errorf("missing with nothing recorded: PurgeTrash = %v, trash %v; want every entry nobody's", err, f.trash)
	}
}

// A DISCARD IS RECORDED BEFORE ITS MOVE, AND REFUSED WITHOUT ITS RECORD (#1518), by the image's id
// and the client's deployment.
func TestADiscardIsRecordedBeforeItsMove(t *testing.T) {
	t.Parallel()

	const disk, id = "billet-dddddddddddddddddddddddddddddddd", "d0d0d0d0d0d0d0"

	f := newClaimFake()
	f.pool[disk] = id
	c := discardClient(t, f, "dep-a")

	if err := c.removeClone(t.Context(), disk); err != nil {
		t.Fatalf("removeClone = %v", err)
	}

	if f.trash[id] != disk || f.meta[f.pool[discardsImage]][discardKey("dep-a", id)] == "" {
		t.Fatalf("trash %v, registry %v; want the disk trashed and its discard recorded for dep-a", f.trash,
			f.meta[f.pool[discardsImage]])
	}

	set := slices.IndexFunc(f.calls, func(call []string) bool {
		return slices.Contains(call, "set") && slices.Contains(call, "billet-cache/"+discardsImage)
	})
	moved := slices.IndexFunc(f.calls, func(call []string) bool { return slices.Contains(call, "mv") })

	if set < 0 || moved < 0 || set > moved {
		t.Fatalf("the record was written at call %d and the move made at %d; want the record first", set, moved)
	}

	g := newClaimFake()
	g.pool[disk] = id
	g.pool[discardsImage] = "discards-0"
	g.discardWriteFailures = 1

	if err := discardClient(t, g, "dep-a").removeClone(t.Context(), disk); err == nil || g.pool[disk] != id ||
		g.ran("trash", "mv") {
		t.Fatalf("removeClone with its record refused = %v, pool %v; want the disk left in the pool", err, g.pool)
	}
}

// A RECORD GOES ONCE ITS IMAGE IS PROVED GONE (#1518), whoever's it is; one whose image is still in the
// pool or the trash stays.
func TestADiscardRecordGoesOnceItsImageIsGone(t *testing.T) {
	t.Parallel()

	const inPool = "e0e0e0e0e0e0e0"

	f := newClaimFake()
	f.pool["billet-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"] = inPool
	f.trash[discardB] = "billet-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	putDiscard(f, "dep-a", discardA)
	putDiscard(f, "dep-b", "f0f0f0f0f0f0f0")
	putDiscard(f, "dep-a", inPool)
	putDiscard(f, "dep-b", discardB)

	// AN ID RBD COULD NOT ANSWER FOR is could-not-tell, never gone.
	const unread = "90909090909090"
	putDiscard(f, "dep-a", unread)
	f.idUnread = map[string]bool{unread: true}

	_, err := discardClient(t, f, "dep-a").PurgeTrash(t.Context())
	if err != nil && !errors.Is(err, errClaimForAPerson) && !strings.Contains(err.Error(), `"dep-b"'s discard`) {
		t.Fatalf("PurgeTrash = %v", err)
	}

	left := f.meta[f.pool[discardsImage]]
	if _, ok := left[discardKey("dep-a", discardA)]; ok {
		t.Errorf("the record of a gone image stayed: %v", left)
	}

	if _, ok := left[discardKey("dep-b", "f0f0f0f0f0f0f0")]; ok {
		t.Errorf("another deployment's record of a gone image stayed: %v", left)
	}

	if _, ok := left[discardKey("dep-a", inPool)]; !ok {
		t.Errorf("the record of an image still in the pool went: %v", left)
	}

	if _, ok := left[discardKey("dep-b", discardB)]; !ok {
		t.Errorf("the record of an entry still in the trash went: %v", left)
	}

	if _, ok := left[discardKey("dep-a", unread)]; !ok {
		t.Errorf("the record of an image rbd could not answer for went: %v", left)
	}
}
