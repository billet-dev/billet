package ceph

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ours is an intent of c's for claimID, claimed from its builder's name.
func ours(c *Client, step, token string) claimIntent {
	return claimIntent{Claim: c.trashClaimName(claimID, claimBuilder), Original: claimBuilder, From: claimBuilder,
		Step: step, Token: token}
}

// putIntent records in for claimID at seq in f, as an earlier pass of c would have left it.
func putIntent(t *testing.T, f *claimFake, c *Client, seq uint64, in claimIntent) {
	t.Helper()

	value, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}

	id := f.pool[claimIntentsImage]
	if f.meta[id] == nil {
		f.meta[id] = map[string]string{}
	}

	f.meta[id][c.claimIntentKey(claimID, seq)] = string(value)
}

// intentsLeft is how many intent keys the fake's intents image holds.
func intentsLeft(f *claimFake) int { return len(f.meta[f.pool[claimIntentsImage]]) }

// intentWrites are the keys and steps of every intent write f was asked, in order.
func intentWrites(t *testing.T, f *claimFake) ([]string, []string) {
	t.Helper()

	var keys, steps []string

	for _, call := range f.calls {
		if !slices.Contains(call, "set") || !slices.Contains(call, "billet-cache/"+claimIntentsImage) {
			continue
		}

		var in claimIntent
		if err := json.Unmarshal([]byte(call[len(call)-1]), &in); err != nil {
			t.Fatalf("an intent write of %q", call[len(call)-1])
		}

		keys, steps = append(keys, call[len(call)-2]), append(steps, in.Step)
	}

	return keys, steps
}

// marksWritten counts the writes of a claim's mark f was asked.
func marksWritten(f *claimFake) int {
	n := 0

	for _, call := range f.calls {
		if slices.Contains(call, "set") && slices.Contains(call, claimActiveKey) {
			n++
		}
	}

	return n
}

// A SETTLED CLAIM RECORDS EACH STEP BEFORE IT, EACH UNDER A KEY OF ITS OWN, AND LEAVES NO INTENT (#1443).
func TestASettledClaimRecordsEachStepAndLeavesNoIntent(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.trash[claimID] = claimBuilder
	f.snaps[claimID] = map[string]string{claimGen: "user"}

	n, err := claimClient(t, f, claimOwner).PurgeTrash(t.Context())
	if err != nil || n != 1 || intentsLeft(f) != 0 {
		t.Fatalf("PurgeTrash = %d, %v, %d intents left; want the entry purged and no intent", n, err, intentsLeft(f))
	}

	keys, steps := intentWrites(t, f)
	if want := []string{stepRestoring, stepMarking, stepMarked, stepUnmarking, stepReturning}; !slices.Equal(steps,
		want) {
		t.Fatalf("the intents recorded = %v, want %v", steps, want)
	}

	if !slices.IsSorted(keys) || len(slices.Compact(slices.Clone(keys))) != len(keys) {
		t.Fatalf("the intent keys %v are not each a new, higher key", keys)
	}
}

// A STEP WHOSE INTENT CANNOT BE WRITTEN IS NOT TAKEN (#1443), and the next pass finishes the claim by
// the intent before it.
func TestAStepWhoseIntentCannotBeWrittenIsNotTaken(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		ok    int
		check func(f *claimFake) bool
	}{
		"its restore": {ok: 0, check: func(f *claimFake) bool {
			return !f.ran("trash", "restore") && f.trash[claimID] == claimBuilder
		}},
		"its mark":   {ok: 1, check: func(f *claimFake) bool { return marksWritten(f) == 0 && len(f.claimPool()) == 1 }},
		"its return": {ok: 4, check: func(f *claimFake) bool { return !f.ran("trash", "mv") && len(f.claimPool()) == 1 }},
	} {
		f := newClaimFake()
		f.trash[claimID] = claimBuilder
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		f.intentWritesOK, f.intentWriteFailures = c.ok, 1
		cl := claimClient(t, f, claimOwner)

		if _, err := cl.PurgeTrash(t.Context()); err == nil || !c.check(f) {
			t.Errorf("%s: PurgeTrash = %v, pool %v, trash %v; want the step not taken", name, err, f.pool, f.trash)

			continue
		}

		// THE NEXT PASS FINISHES IT, by its intent or, for the restore, by a new claim.
		cl.trashHeldMu.Lock()
		cl.trashHeld = nil
		cl.trashHeldMu.Unlock()

		if _, err := cl.PurgeTrash(t.Context()); err != nil || len(f.claimPool()) != 0 || len(f.trash) != 0 ||
			intentsLeft(f) != 0 {
			t.Errorf("%s: the next pass = %v, pool %v, trash %v, %d intents; want it finished and purged", name, err,
				f.pool, f.trash, intentsLeft(f))
		}
	}
}

// A MOVE BACK THAT ANSWERED SUCCESS SPENDS ITS INTENT (#1443): one whose forget failed is recorded
// returned, the purge's delete by the id forgets it, and a person's later restore of the claim is
// never moved again.
func TestAMoveBackThatAnsweredSuccessSpendsItsIntent(t *testing.T) {
	t.Parallel()

	t.Run("forgotten by the purge's delete", func(t *testing.T) {
		t.Parallel()

		f := newClaimFake()
		f.trash[claimID] = claimBuilder
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		f.intentRemoveFailures = 1

		n, err := claimClient(t, f, claimOwner).PurgeTrash(t.Context())
		if n != 1 || len(f.trash) != 0 || intentsLeft(f) != 0 {
			t.Fatalf("PurgeTrash = %d, %v, trash %v, %d intents; want it purged and its intent forgotten", n, err,
				f.trash, intentsLeft(f))
		}

		if _, steps := intentWrites(t, f); steps[len(steps)-1] != stepReturned {
			t.Fatalf("the intents recorded = %v, want the last returned", steps)
		}
	})

	t.Run("a person's restore after a move whose forget and returned both failed", func(t *testing.T) {
		t.Parallel()

		f := newClaimFake()
		f.trash[claimID] = claimBuilder
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		f.intentRemoveFailures = 1
		f.intentWritesOK, f.intentWriteFailures = 5, 1
		c := claimClient(t, f, claimOwner)
		claim := c.trashClaimName(claimID, claimBuilder)

		if _, err := c.settleCarriedGenerations(t.Context(), claimBuilder, claimID); err == nil {
			t.Fatal("a move whose intent could be neither forgotten nor recorded returned said nothing")
		}

		delete(f.trash, claimID)
		f.pool[claim] = claimID
		f.calls = nil

		if errs := c.finishOwnTrashClaims(t.Context()); !errors.Is(errors.Join(errs...), errClaimForAPerson) ||
			f.ran("trash", "mv") {
			t.Fatalf("recovery = %v, calls %v; want the person's restore left for them", errs, f.calls)
		}
	})

	t.Run("a person's restore after it", func(t *testing.T) {
		t.Parallel()

		f := newClaimFake()
		f.trash[claimID] = claimBuilder
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		f.intentRemoveFailures = 1
		c := claimClient(t, f, claimOwner)
		claim := c.trashClaimName(claimID, claimBuilder)

		if settled, err := c.settleCarriedGenerations(t.Context(), claimBuilder, claimID); err != nil || !settled {
			t.Fatalf("settleCarriedGenerations = %t, %v, want it settled, its intent recorded returned", settled, err)
		}

		// A PERSON RESTORES THE RETURNED CLAIM.
		delete(f.trash, claimID)
		f.pool[claim] = claimID
		f.calls = nil

		if errs := c.finishOwnTrashClaims(t.Context()); !errors.Is(errors.Join(errs...), errClaimForAPerson) {
			t.Fatalf("recovery = %v, want the person's restore left for them", errs)
		}

		if f.ran("trash", "mv") || f.pool[claim] != claimID {
			t.Fatalf("a person's restore of a returned claim was moved again: pool %v, calls %v", f.pool, f.calls)
		}
	})
}

// AN INTENTS IMAGE THAT CANNOT BE TOLD HOLDS EVERY CLAIM AND TAKES NO NEW ONE (#1443): missing while a
// claim of the client's is in the pool, or unreadable; missing with no claim in flight is no intents.
func TestAnIntentsImageThatCannotBeToldHoldsEveryClaim(t *testing.T) {
	t.Parallel()

	const otherID, otherBuilder = "1234567890abcd", "billet-fedcba9876543210fedcba9876543210"

	for name, prepare := range map[string]func(f *claimFake){
		"missing":    func(f *claimFake) { delete(f.pool, claimIntentsImage) },
		"unreadable": func(f *claimFake) { f.intentsUnread = true },
	} {
		f := newClaimFake()
		c := claimClient(t, f, claimOwner)
		claim := c.trashClaimName(claimID, claimBuilder)
		f.pool[claim] = claimID
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		f.meta[claimID] = map[string]string{claimActiveKey: "active:x"}
		f.trash[otherID] = otherBuilder
		f.snaps[otherID] = map[string]string{claimGen: "user"}
		prepare(f)

		if _, err := c.PurgeTrash(t.Context()); err == nil {
			t.Errorf("%s: a pass whose intents could not be told said nothing", name)
		}

		if _, ok := f.pool[claim]; !ok || len(f.snaps[claimID]) != 1 || f.ran("snap", "rm") || f.ran("trash", "mv") ||
			f.ran("trash", "restore") {
			t.Errorf("%s: a held claim was acted on, or a new one taken: pool %v, calls %v", name, f.pool, f.calls)
		}

		if _, made := f.pool[claimIntentsImage]; name == "missing" && made {
			t.Errorf("missing: a pass made the intents image while its claims were held")
		}
	}

	// UNREADABLE WITH NOTHING IN FLIGHT STILL HOLDS: only an exit status of ENOENT is a missing image.
	unread := newClaimFake()
	unread.intentsUnread = true
	unread.trash[otherID] = otherBuilder
	unread.snaps[otherID] = map[string]string{claimGen: "user"}

	if _, err := claimClient(t, unread, claimOwner).PurgeTrash(t.Context()); err == nil || unread.ran("trash", "restore") {
		t.Errorf("a pass whose intents could not be read = %v, calls %v; want it said and no claim taken", err,
			unread.calls)
	}

	// MISSING WITH NOTHING IN FLIGHT: no intents, and a pass that purges nothing says nothing.
	f := newClaimFake()
	delete(f.pool, claimIntentsImage)

	if _, err := claimClient(t, f, claimOwner).PurgeTrash(t.Context()); err != nil {
		t.Errorf("a pass with no intents image and no claim = %v, want nothing said", err)
	}
}

// AN INTENT THAT DOES NOT PARSE IS SAID FOR A PERSON, ONCE, AND ITS CLAIM IS HELD (#1443), in the pool or
// back in the trash.
func TestAnIntentThatDoesNotParseIsHeldForAPerson(t *testing.T) {
	t.Parallel()

	for name, stage := range map[string]func(f *claimFake, c *Client){
		"in the pool": func(f *claimFake, c *Client) {
			f.pool[c.trashClaimName(claimID, claimBuilder)] = claimID
			f.meta[claimID] = map[string]string{claimActiveKey: "active:x"}
		},
		"back in the trash": func(f *claimFake, c *Client) { f.trash[claimID] = c.trashClaimName(claimID, claimBuilder) },
	} {
		f := newClaimFake()
		c := claimClient(t, f, claimOwner)
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		stage(f, c)

		// A GOOD KEY BESIDE IT DOES NOT LET THE ID GO.
		putIntent(t, f, c, 2, ours(c, stepMarked, "active:x"))
		f.meta[f.pool[claimIntentsImage]][c.claimIntentKey(claimID, 1)] = "{not json"

		if _, err := c.PurgeTrash(t.Context()); !errors.Is(err, errClaimForAPerson) {
			t.Errorf("%s: PurgeTrash = %v, want the intent said for a person", name, err)
		}

		if len(f.snaps[claimID]) != 1 || f.ran("trash", "mv") || f.ran("trash", "restore") || intentsLeft(f) != 2 {
			t.Errorf("%s: the claim of an intent that does not parse was acted on: calls %v", name, f.calls)
		}

		if _, err := c.PurgeTrash(t.Context()); errors.Is(err, errClaimForAPerson) {
			t.Errorf("%s: the next pass said it again: %v", name, err)
		}
	}
}

// A CLAIM ITS INTENT NAMES IS THE ENTRY ONLY BY ITS ID (#1443): another image under the claim's name is
// a person's, and nothing of it is touched.
func TestAClaimItsIntentNamesIsTheEntryOnlyByItsID(t *testing.T) {
	t.Parallel()

	for _, step := range []string{stepRestoring, stepMarking, stepMarked, stepUnmarking, stepReturning} {
		f := newClaimFake()
		c := claimClient(t, f, claimOwner)
		claim := c.trashClaimName(claimID, claimBuilder)
		f.pool[claim] = claimID
		f.infoID[claim] = "0123456789abcd"
		f.meta[claimID] = map[string]string{claimActiveKey: "active:T"}
		putIntent(t, f, c, 1, ours(c, step, "active:T"))

		if errs := c.finishOwnTrashClaims(t.Context()); !errors.Is(errors.Join(errs...), errClaimForAPerson) {
			t.Errorf("%s: recovery = %v, want another image under the claim's name said for a person", step, errs)
		}

		if f.meta[claimID][claimActiveKey] != "active:T" || f.ran("trash", "mv") || f.ran("trash", "restore") {
			t.Errorf("%s: another image under the claim's name was acted on: meta %v, calls %v", step,
				f.meta[claimID], f.calls)
		}
	}
}

// AN INTENT THAT LANDED LATE IS READ BELOW THE NEWER ONE (#1443): recovery acts on an id's highest key,
// so a restoring write applied after the marking one does not have a second token written.
func TestAnIntentThatLandedLateIsReadBelowTheNewerOne(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)
	// A CLOCK BELOW EVERY KEY, as one stepped back across a restart: the writes go above what was read.
	c.clock = func() time.Time { return time.Unix(0, 1) }
	claim := c.trashClaimName(claimID, claimBuilder)
	f.pool[claim] = claimID
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.meta[claimID] = map[string]string{claimActiveKey: "active:T"}
	putIntent(t, f, c, 7, ours(c, stepMarking, "active:T"))
	putIntent(t, f, c, 3, ours(c, stepRestoring, ""))

	if errs := c.finishOwnTrashClaims(t.Context()); len(errs) != 0 {
		t.Fatalf("recovery = %v, want the claim finished by its newest intent", errs)
	}

	if marksWritten(f) != 0 || f.trash[claimID] != claim || len(f.snaps[claimID]) != 0 || intentsLeft(f) != 0 {
		t.Fatalf("the claim was not finished by its newest intent alone: %d marks written, trash %v, %d intents",
			marksWritten(f), f.trash, intentsLeft(f))
	}

	if keys, _ := intentWrites(t, f); len(keys) == 0 || keys[0] <= c.claimIntentKey(claimID, 7) {
		t.Fatalf("recovery wrote the intent keys %v, want each above the highest it read", keys)
	}
}

// A CLAIM KILLED AT EACH STEP IS FINISHED OR REFUSED BY ITS INTENT ALONE (#1443): recovery, run without
// the purge's settle, restores again a restore that never landed (from the name it was claimed under,
// a returned claim's included), marks one that landed (since the listing too), moves back a return cut
// short, forgets an intent its entry has passed, and leaves anything its step does not expect for a
// person.
func TestAClaimKilledAtEachStepIsFinishedByItsIntent(t *testing.T) {
	t.Parallel()

	const (
		finished  = "finished"
		forgotten = "forgotten"
		person    = "person"
		// kept is an intent left, newest returned, for the purge's delete by the id to spend.
		kept = "kept"
	)

	for name, c := range map[string]struct {
		step, token string
		from        func(c *Client) string
		stage       func(f *claimFake, claim string)
		want        string
	}{
		"restoring, not landed": {step: stepRestoring, want: finished, stage: func(f *claimFake, _ string) {
			f.trash[claimID] = claimBuilder
		}},
		"restoring a returned claim, not landed": {step: stepRestoring, want: finished,
			from: func(c *Client) string { return c.trashClaimName(claimID, claimBuilder) },
			stage: func(f *claimFake, claim string) {
				f.trash[claimID] = claim
			}},
		"restoring, landed": {step: stepRestoring, want: finished, stage: func(f *claimFake, claim string) {
			f.pool[claim] = claimID
		}},
		"restoring, half landed": {step: stepRestoring, want: finished, stage: func(f *claimFake, claim string) {
			f.pool[claim] = claimID
			f.trash[claimID] = claimBuilder
		}},
		"restoring, landed since the listing": {step: stepRestoring, want: finished,
			stage: func(f *claimFake, _ string) {
				f.trash[claimID] = claimBuilder
				f.landsLost = map[string]bool{claimID: true}
			}},
		"restoring, another restore took it": {step: stepRestoring, want: forgotten,
			stage: func(f *claimFake, _ string) {
				f.trash[claimID] = claimBuilder
				f.taken[claimID] = true
			}},
		"marking, its token landed": {step: stepMarking, token: "active:T", want: finished,
			stage: func(f *claimFake, claim string) {
				f.pool[claim] = claimID
				f.meta[claimID] = map[string]string{claimActiveKey: "active:T"}
			}},
		"marking, another's mark": {step: stepMarking, token: "active:T", want: person,
			stage: func(f *claimFake, claim string) {
				f.pool[claim] = claimID
				f.meta[claimID] = map[string]string{claimActiveKey: "active:other"}
			}},
		"marked, in the pool": {step: stepMarked, token: "active:T", want: finished,
			stage: func(f *claimFake, claim string) {
				f.pool[claim] = claimID
				f.meta[claimID] = map[string]string{claimActiveKey: "active:T"}
			}},
		"marked, back in the trash": {step: stepMarked, want: forgotten, stage: func(f *claimFake, claim string) {
			f.trash[claimID] = claim
		}},
		"unmarking, still marked": {step: stepUnmarking, want: finished, stage: func(f *claimFake, claim string) {
			f.pool[claim] = claimID
			f.meta[claimID] = map[string]string{claimActiveKey: "active:T"}
			delete(f.snaps, claimID)
		}},
		"unmarking, back in the trash": {step: stepUnmarking, want: forgotten, stage: func(f *claimFake, claim string) {
			f.trash[claimID] = claim
			delete(f.snaps, claimID)
		}},
		"returning, still in the pool": {step: stepReturning, want: finished, stage: func(f *claimFake, claim string) {
			f.pool[claim] = claimID
			delete(f.snaps, claimID)
		}},
		"returning, already in the trash": {step: stepReturning, want: kept,
			stage: func(f *claimFake, claim string) {
				f.trash[claimID] = claim
				delete(f.snaps, claimID)
			}},
		"returning, deleted by its id": {step: stepReturning, want: forgotten, stage: func(*claimFake, string) {}},
		"unmarking, nowhere":           {step: stepUnmarking, want: person, stage: func(*claimFake, string) {}},
		"restoring, gone from both":    {step: stepRestoring, want: forgotten, stage: func(*claimFake, string) {}},
		"restoring a returned claim, in the pool": {step: stepRestoring, want: person,
			from: func(c *Client) string { return c.trashClaimName(claimID, claimBuilder) },
			stage: func(f *claimFake, claim string) {
				f.pool[claim] = claimID
			}},
		"returning, in the pool and the trash at once": {step: stepReturning, want: kept,
			stage: func(f *claimFake, claim string) {
				f.pool[claim] = claimID
				f.trash[claimID] = claim
				delete(f.snaps, claimID)
			}},
		"unmarking, in the pool and the trash at once": {step: stepUnmarking, want: person,
			stage: func(f *claimFake, claim string) {
				f.pool[claim] = claimID
				f.trash[claimID] = claim
				delete(f.snaps, claimID)
			}},
		"restoring a returned claim, in the pool since the listing": {step: stepRestoring, want: person,
			from: func(c *Client) string { return c.trashClaimName(claimID, claimBuilder) },
			stage: func(f *claimFake, claim string) {
				f.trash[claimID] = claim
				f.landsLost = map[string]bool{claimID: true}
			}},
		"returned, in the pool again": {step: stepReturned, want: person, stage: func(f *claimFake, claim string) {
			f.pool[claim] = claimID
			delete(f.snaps, claimID)
		}},
		"returned, in the trash": {step: stepReturned, want: kept, stage: func(f *claimFake, claim string) {
			f.trash[claimID] = claim
			delete(f.snaps, claimID)
		}},
		"returned, purged": {step: stepReturned, want: forgotten, stage: func(*claimFake, string) {}},
	} {
		f := newClaimFake()
		cl := claimClient(t, f, claimOwner)
		claim := cl.trashClaimName(claimID, claimBuilder)
		f.snaps[claimID] = map[string]string{claimGen: "user"}
		c.stage(f, claim)

		in := ours(cl, c.step, c.token)
		if c.from != nil {
			in.From = c.from(cl)
		}

		putIntent(t, f, cl, 1, in)

		errs := errors.Join(cl.finishOwnTrashClaims(t.Context())...)

		switch c.want {
		case finished:
			if errs != nil || f.trash[claimID] != claim || len(f.snaps[claimID]) != 0 || len(f.claimPool()) != 0 ||
				intentsLeft(f) != 0 || !f.ran("trash", "mv") {
				t.Errorf("%s: recovery = %v, pool %v, trash %v, %d intents; want the claim moved back finished and "+
					"its intent forgotten", name, errs, f.pool, f.trash, intentsLeft(f))
			}
		case forgotten:
			if errs != nil || intentsLeft(f) != 0 || f.ran("trash", "mv") || f.ran("snap", "rm") {
				t.Errorf("%s: recovery = %v, %d intents, calls %v; want its intent forgotten and nothing moved", name,
					errs, intentsLeft(f), f.calls)
			}
		case kept:
			if errs != nil || intentsLeft(f) == 0 || cl.intentKeys.step(claimID) != stepReturned ||
				f.ran("trash", "mv") || f.ran("snap", "rm") {
				t.Errorf("%s: recovery = %v, %d intents, step %q; want it kept, returned, and nothing moved", name,
					errs, intentsLeft(f), cl.intentKeys.step(claimID))
			}
		case person:
			if !errors.Is(errs, errClaimForAPerson) || intentsLeft(f) != 1 || f.ran("trash", "mv") ||
				f.ran("snap", "rm") || marksWritten(f) != 0 {
				t.Errorf("%s: recovery = %v, %d intents; want it said for a person, its intent kept", name, errs,
					intentsLeft(f))
			}
		}
	}
}

// AN INTENT KEY IS THIS CLIENT'S, ITS ID AND ITS SEQUENCE, OR IT DOES NOT PARSE.
func TestAnIntentKeyIsItsIDAndItsSequence(t *testing.T) {
	t.Parallel()

	c := claimClient(t, newClaimFake(), claimOwner)
	key := c.claimIntentKey(claimID, 42)

	rest, ok := strings.CutPrefix(key, c.claimIntentsOwn())
	if id, seq, parsed := parseIntentKey(rest); !ok || !parsed || id != claimID || seq != 42 {
		t.Fatalf("parseIntentKey(%q) = %q, %d, %t", rest, id, seq, parsed)
	}

	for _, rest := range []string{claimID, claimID + ".42", claimID + ".0000000000000000004x", "../x.00000000000000000001"} {
		if _, _, parsed := parseIntentKey(rest); parsed {
			t.Errorf("parseIntentKey(%q) parsed", rest)
		}
	}

	if other := claimClient(t, newClaimFake(), "another-owner"); strings.HasPrefix(key, other.claimIntentsOwn()) {
		t.Fatal("another client's intents prefix reads this client's key")
	}
}

// A WRITE GOES ABOVE EVERY KEY READ, OF ANY ID (#1443): a clock stepped back across a restart still
// writes above what the first read found.
func TestAnIntentWriteGoesAboveEveryKeyRead(t *testing.T) {
	t.Parallel()

	var k intentKeys

	k.saw("other", []string{"x"}, 1_000)

	key := func(seq uint64) string { return strconv.FormatUint(seq, 10) }
	if got := k.next(claimID, time.Unix(0, 1), key); got != "1001" {
		t.Fatalf("the next write's sequence = %s, want 1001", got)
	}
}

// THE PURGE'S DELETE DOES NOT FORGET A HELD INTENT (#1443): one that does not parse is kept for a
// person, even once its entry is gone.
func TestThePurgesDeleteDoesNotForgetAHeldIntent(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)
	f.trash[claimID] = c.trashClaimName(claimID, claimBuilder)
	putIntent(t, f, c, 1, ours(c, stepReturning, ""))
	f.meta[f.pool[claimIntentsImage]][c.claimIntentKey(claimID, 2)] = "{not json"

	if _, err := c.PurgeTrash(t.Context()); !errors.Is(err, errClaimForAPerson) {
		t.Fatalf("PurgeTrash = %v, want the intent said for a person", err)
	}

	if !f.ran("trash", "rm") || len(f.trash) != 0 || intentsLeft(f) != 2 {
		t.Fatalf("trash rm ran %t, trash %v, %d intents left; want the entry deleted and its held intent kept whole",
			f.ran("trash", "rm"), f.trash, intentsLeft(f))
	}
}

// A RESTORE THIS PROCESS SAW SUCCEED IS ITS OWN, under whatever name (#1443): a returned claim re-claimed
// under its own name, whose mark could not be read, is finished by the same process's next pass, not
// left as a person's restore.
func TestARestoreThisProcessSawSucceedIsItsOwn(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	c := claimClient(t, f, claimOwner)
	claim := c.trashClaimName(claimID, claimBuilder)
	f.trash[claimID] = claim
	f.snaps[claimID] = map[string]string{claimGen: "user"}
	f.metaListFailures = claimMarkReads

	if settled, err := c.settleCarriedGenerations(t.Context(), claim, claimID); err == nil || settled {
		t.Fatalf("settleCarriedGenerations = %t, %v, want its mark unread", settled, err)
	}

	if f.pool[claim] != claimID || marksWritten(f) != 0 {
		t.Fatalf("pool %v, %d marks; want the claim restored and unmarked", f.pool, marksWritten(f))
	}

	if errs := c.finishOwnTrashClaims(t.Context()); len(errs) != 0 || f.trash[claimID] != claim ||
		len(f.snaps[claimID]) != 0 || intentsLeft(f) != 0 {
		t.Fatalf("recovery = %v, trash %v, %d intents; want the process's own restore finished", errs, f.trash,
			intentsLeft(f))
	}
}

// A RETURN KILLED PARTWAY IS FINISHED BY THE PURGE (#1443): a `trash mv` killed after it landed leaves
// its entry pending, which `trash rm` refuses (measured on billet-testceph, rbd 20.2.0 against a 20.2.3 cluster, 2026-12-12);
// recovery records it returned, and the purge finishes the move by its name, deletes it by its id
// and forgets its intent. With no intent of this client's, the claim name is left for an operator.
func TestAReturnKilledPartwayIsFinishedByThePurge(t *testing.T) {
	t.Parallel()

	for name, intent := range map[string]bool{"with its intent": true, "with none": false} {
		f := newClaimFake()
		c := claimClient(t, f, claimOwner)
		f.trash[claimID] = c.trashClaimName(claimID, claimBuilder)
		f.movePending = map[string]bool{claimID: true}

		if intent {
			putIntent(t, f, c, 1, ours(c, stepReturning, ""))
		}

		n, err := c.PurgeTrash(t.Context())

		if !intent {
			if err == nil || len(f.trash) != 1 || f.ran("trash", "mv") {
				t.Errorf("%s: PurgeTrash = %d, %v, trash %v; want the pending claim left for an operator", name, n, err,
					f.trash)
			}

			continue
		}

		if err != nil || n != 1 || len(f.trash) != 0 || intentsLeft(f) != 0 {
			t.Errorf("%s: PurgeTrash = %d, %v, trash %v, %d intents; want its move finished, the entry deleted and its "+
				"intent forgotten", name, n, err, f.trash, intentsLeft(f))
		}
	}
}

// A RETURN KILLED BEFORE IT DROPPED THE NAME IS FINISHED BY THE PURGE (#1443): its entry moving, its name
// still the entry's, listed in the pool and the trash at once; recovery records it returned and the purge,
// told it is moving (117), finishes the move by its name and deletes it. A held id is not finished.
func TestAReturnKilledBeforeItDroppedTheNameIsFinishedByThePurge(t *testing.T) {
	t.Parallel()

	for name, held := range map[string]bool{"its intent read": false, "its id held": true} {
		f := newClaimFake()
		c := claimClient(t, f, claimOwner)
		claim := c.trashClaimName(claimID, claimBuilder)
		f.pool[claim] = claimID
		f.trash[claimID] = claim
		f.movePending = map[string]bool{claimID: true}
		putIntent(t, f, c, 1, ours(c, stepReturning, ""))

		if held {
			// RETURNED IN THIS PROCESS'S MEMORY FROM AN EARLIER PASS, and now a key that does not parse.
			c.intentKeys.setStep(claimID, stepReturned)
			f.meta[f.pool[claimIntentsImage]][c.claimIntentKey(claimID, 2)] = "{not json"
		}

		n, err := c.PurgeTrash(t.Context())

		if held {
			if !f.movePending[claimID] || len(f.trash) != 1 {
				t.Errorf("%s: PurgeTrash = %d, %v, trash %v; want the held claim's move left alone", name, n, err,
					f.trash)
			}

			continue
		}

		if err != nil || n != 1 || len(f.trash) != 0 || len(f.claimPool()) != 0 || intentsLeft(f) != 0 {
			t.Errorf("%s: PurgeTrash = %d, %v, pool %v, trash %v, %d intents; want its move finished, the entry "+
				"deleted and its intent forgotten", name, n, err, f.pool, f.trash, intentsLeft(f))
		}
	}
}
