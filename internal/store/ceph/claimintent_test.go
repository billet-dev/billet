package ceph

import (
	"encoding/json"
	"errors"
	"testing"
)

// intentOf records an intent for claimID in f, as an earlier pass of c would have left it.
func intentOf(t *testing.T, f *claimFake, c *Client, step, token string) {
	t.Helper()

	value, err := json.Marshal(claimIntent{Claim: c.trashClaimName(claimID, claimBuilder), Original: claimBuilder,
		Step: step, Token: token})
	if err != nil {
		t.Fatal(err)
	}

	id := f.pool[claimIntentsImage]
	if f.meta[id] == nil {
		f.meta[id] = map[string]string{}
	}

	f.meta[id][c.claimIntentKey(claimID)] = string(value)
}

// intentsLeft is how many intents the fake's intents image holds.
func intentsLeft(f *claimFake) int { return len(f.meta[f.pool[claimIntentsImage]]) }

// A SETTLED CLAIM LEAVES NO INTENT (#1443): each step's intent is recorded and the last forgotten once
// the entry is proved back in the trash and purged.
func TestASettledClaimLeavesNoIntent(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	n, err := claimClient(t, f, claimOwner).PurgeTrash(t.Context())
	if err != nil || n != 1 || intentsLeft(f) != 0 {
		t.Fatalf("PurgeTrash = %d, %v, %d intents left; want the entry purged and no intent", n, err, intentsLeft(f))
	}

	if !f.ran("image-meta", "set", "billet-cache/"+claimIntentsImage) {
		t.Errorf("no intent was recorded: %v", f.calls)
	}
}

// AN INTENTS IMAGE THAT CANNOT BE TOLD HOLDS EVERY CLAIM (#1443): missing while a claim of the client's
// is in the pool, or unreadable, nothing of any claim is touched and the pass says why; missing with
// no claim in flight is no intents.
func TestAnIntentsImageThatCannotBeToldHoldsEveryClaim(t *testing.T) {
	t.Parallel()

	for name, prepare := range map[string]func(f *claimFake){
		"missing": func(f *claimFake) { delete(f.pool, claimIntentsImage) },
		"unreadable": func(f *claimFake) {
			delete(f.pool, claimIntentsImage)
			f.pool[claimIntentsImage] = "intents-0"
			f.metaListFailures = 0
			f.meta["intents-0"] = map[string]string{"x": "y"}
			f.intentsUnread = true
		},
	} {
		f := newClaimFake()
		c := claimClient(t, f, claimOwner)
		claim := c.trashClaimName(claimID, claimBuilder)
		f.pool[claim] = claimID
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		f.meta[claimID] = map[string]string{claimActiveKey: "active:x"}
		prepare(f)

		if _, err := c.PurgeTrash(t.Context()); err == nil {
			t.Errorf("%s: a pass whose intents could not be told said nothing", name)
		}

		if _, ok := f.pool[claim]; !ok || len(f.snaps[claimID]) != 1 || f.ran("snap", "rm") || f.ran("trash", "mv") {
			t.Errorf("%s: a held claim was acted on: pool %v, snapshots %v", name, f.pool, f.snaps[claimID])
		}
	}

	// MISSING WITH NOTHING IN FLIGHT: no intents, and a pass that purges nothing says nothing.
	f := newClaimFake()
	delete(f.pool, claimIntentsImage)

	if _, err := claimClient(t, f, claimOwner).PurgeTrash(t.Context()); err != nil {
		t.Errorf("a pass with no intents image and no claim = %v, want nothing said", err)
	}
}

// AN INTENT THAT DOES NOT PARSE IS SAID FOR A PERSON, AND ITS CLAIM IS HELD (#1443).
func TestAnIntentThatDoesNotParseIsHeldForAPerson(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)
	claim := c.trashClaimName(claimID, claimBuilder)
	f.pool[claim] = claimID
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.meta[claimID] = map[string]string{claimActiveKey: "active:x"}
	f.meta[f.pool[claimIntentsImage]] = map[string]string{c.claimIntentKey(claimID): "{not json"}

	if _, err := c.PurgeTrash(t.Context()); !errors.Is(err, errClaimForAPerson) {
		t.Fatalf("a pass with an intent that does not parse = %v, want it said for a person", err)
	}

	if _, ok := f.pool[claim]; !ok || len(f.snaps[claimID]) != 1 || f.ran("trash", "mv") {
		t.Errorf("the claim of an intent that does not parse was acted on: pool %v, snapshots %v", f.pool,
			f.snaps[claimID])
	}

	// SAID ONCE.
	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Errorf("the next pass = %v, want it said once", err)
	}
}

// INTENTS A PASS COULD NOT TELL TAKE NO NEW CLAIM (#1443): a new claim would make an intents image
// that was missing, or write over an intent a person must read.
func TestIntentsAPassCouldNotTellTakeNoNewClaim(t *testing.T) {
	t.Parallel()

	const otherID, otherBuilder = "1234567890abcd", "billet-fedcba9876543210fedcba9876543210"

	t.Run("missing, with a claim in the pool", func(t *testing.T) {
		t.Parallel()

		f := newClaimFake()
		c := claimClient(t, f, claimOwner)
		delete(f.pool, claimIntentsImage)
		f.pool[c.trashClaimName(claimID, claimBuilder)] = claimID
		f.trash[otherID] = otherBuilder
		f.snaps[otherID] = map[string]string{claimGen: "user"}

		if _, err := c.PurgeTrash(t.Context()); err == nil {
			t.Fatal("a pass whose intents could not be told said nothing")
		}

		if _, made := f.pool[claimIntentsImage]; made || f.ran("trash", "restore") {
			t.Fatalf("a new claim was taken while the intents were missing: pool %v, calls %v", f.pool, f.calls)
		}
	})

	t.Run("an intent that does not parse, for an entry back in the trash", func(t *testing.T) {
		t.Parallel()

		f := newClaimFake()
		c := claimClient(t, f, claimOwner)
		f.trash[claimID] = c.trashClaimName(claimID, claimBuilder)
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		f.meta[f.pool[claimIntentsImage]] = map[string]string{c.claimIntentKey(claimID): "{not json"}

		if _, err := c.PurgeTrash(t.Context()); !errors.Is(err, errClaimForAPerson) {
			t.Fatalf("PurgeTrash = %v, want the intent said for a person", err)
		}

		if f.ran("trash", "restore") || f.meta[f.pool[claimIntentsImage]][c.claimIntentKey(claimID)] != "{not json" {
			t.Fatalf("the entry of an intent that does not parse was claimed again: calls %v", f.calls)
		}
	})
}

// A CLAIM ITS INTENT NAMES IS THE ENTRY ONLY BY ITS ID (#1443): another image under the claim's name is
// a person's, and nothing of it is touched.
func TestAClaimItsIntentNamesIsTheEntryOnlyByItsID(t *testing.T) {
	t.Parallel()

	for _, step := range []string{stepRestoring, stepMarking, stepUnmarking, stepReturning} {
		f := newClaimFake()
		c := claimClient(t, f, claimOwner)
		claim := c.trashClaimName(claimID, claimBuilder)
		f.pool[claim] = claimID
		f.infoID[claim] = "0123456789abcd"
		intentOf(t, f, c, step, "active:T")

		if _, err := c.PurgeTrash(t.Context()); !errors.Is(err, errClaimForAPerson) {
			t.Errorf("%s: PurgeTrash = %v, want another image under the claim's name said for a person", step, err)
		}

		if len(f.meta[claimID]) != 0 || f.ran("trash", "mv") || f.ran("trash", "restore") {
			t.Errorf("%s: another image under the claim's name was acted on: meta %v, calls %v", step,
				f.meta[claimID], f.calls)
		}
	}
}

// A CLAIM KILLED AT EACH STEP IS FINISHED BY ITS INTENT (#1443): a restore that never landed, by
// restoring again; one that landed, by marking it; a return cut between its unmark and its move, or
// during the move, by moving it; and a claim already back in the trash, by forgetting its intent.
// Anything its step does not expect is left for a person.
func TestAClaimKilledAtEachStepIsFinishedByItsIntent(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		step, token string
		stage       func(f *claimFake, claim string)
		person      bool
	}{
		"restoring, not landed": {step: stepRestoring, stage: func(f *claimFake, _ string) {
			f.trash[claimID] = claimBuilder
		}},
		"restoring, landed": {step: stepRestoring, stage: func(f *claimFake, claim string) {
			f.pool[claim] = claimID
		}},
		"marking, its token landed": {step: stepMarking, token: "active:T", stage: func(f *claimFake, claim string) {
			f.pool[claim] = claimID
			f.meta[claimID] = map[string]string{claimActiveKey: "active:T"}
		}},
		"marking, another's mark": {step: stepMarking, token: "active:T", person: true,
			stage: func(f *claimFake, claim string) {
				f.pool[claim] = claimID
				f.meta[claimID] = map[string]string{claimActiveKey: "active:other"}
			}},
		"unmarking, still marked": {step: stepUnmarking, stage: func(f *claimFake, claim string) {
			f.pool[claim] = claimID
			f.meta[claimID] = map[string]string{claimActiveKey: "active:T"}
			delete(f.snaps, claimID)
		}},
		"returning, still in the pool": {step: stepReturning, stage: func(f *claimFake, claim string) {
			f.pool[claim] = claimID
			delete(f.snaps, claimID)
		}},
		"returning, already in the trash": {step: stepReturning, stage: func(f *claimFake, claim string) {
			f.trash[claimID] = claim
			delete(f.snaps, claimID)
		}},
		"returning, nowhere": {step: stepReturning, person: true, stage: func(*claimFake, string) {}},
	} {
		f := newClaimFake()
		cl := claimClient(t, f, claimOwner)
		claim := cl.trashClaimName(claimID, claimBuilder)
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		c.stage(f, claim)
		intentOf(t, f, cl, c.step, c.token)

		_, err := cl.PurgeTrash(t.Context())

		if c.person {
			if !errors.Is(err, errClaimForAPerson) || intentsLeft(f) != 1 {
				t.Errorf("%s: PurgeTrash = %v, %d intents; want it said for a person, its intent kept", name, err,
					intentsLeft(f))
			}

			continue
		}

		if err != nil || len(f.claimPool()) != 0 || len(f.trash) != 0 || intentsLeft(f) != 0 {
			t.Errorf("%s: PurgeTrash = %v, pool %v, trash %v, %d intents; want the claim finished, purged and its "+
				"intent forgotten", name, err, f.pool, f.trash, intentsLeft(f))
		}
	}
}
