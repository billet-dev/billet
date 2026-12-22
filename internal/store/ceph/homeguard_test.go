package ceph

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/agentauth"
)

// guardedHome is a fake whose home for homeOwner was made by Ensure (absent before it), so it holds its guard and a
// generation, and the home's name.
func guardedHome(t *testing.T) (*homesFake, *Homes, string) {
	t.Helper()

	f := newHomesFake()
	h := newTestHomes(t, f)
	name := h.Name(homeOwner)
	f.removed[name] = true

	if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	return f, h, name
}

// indexOf is the index of the first command starting with prefix, or -1.
func indexOf(commands []string, prefix string) int {
	return slices.IndexFunc(commands, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

// A HOME ENSURE MAKES IS GUARDED BEFORE ITS KEY, AND EVERY GIVING MOVES ITS GENERATION; A HOME THERE ALREADY IS
// NEVER GUARDED (#2244): the guard is named for the incarnation the home was made as, taken after the `create` and
// before the authorize, as is the generation; a second Ensure takes no guard and moves the generation.
func TestEnsureGuardsAHomeItMakesAndMovesItsGenerationEachGiving(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)

	commands := f.commands()
	create := indexOf(commands, "fs subvolume create homes "+name)
	guard := indexOf(commands, "fs subvolume snapshot create homes "+name+" "+guardName(homeIncarnation)+" ")
	generation := indexOf(commands, "fs subvolume metadata set homes "+name+" billet-generation ")
	authorize := indexOf(commands, "fs subvolume authorize homes "+name)

	if create < 0 || guard <= create || generation <= guard || authorize <= generation {
		t.Fatalf("a home made: create at %d, guard at %d, generation at %d, authorize at %d; want them in that order:"+
			"\n%s", create, guard, generation, authorize, strings.Join(commands, "\n"))
	}

	first, err := h.State(t.Context(), homeOwner)
	if err != nil || first != (HomeState{Incarnation: homeIncarnation, Generation: first.Generation, Guarded: true}) ||
		!GenerationValid(first.Generation) {
		t.Fatalf("the state of a home made: %+v, %v", first, err)
	}

	before := len(f.commands())

	if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); err != nil {
		t.Fatalf("Ensure again: %v", err)
	}

	if again := f.commands()[before:]; indexOf(again, "fs subvolume snapshot create") >= 0 {
		t.Errorf("a home there already was given a guard: %v", again)
	}

	second, err := h.State(t.Context(), homeOwner)
	if err != nil || !second.Guarded || second.Generation == first.Generation || !GenerationValid(second.Generation) {
		t.Errorf("the state after a second giving: %+v, %v; the first was %+v", second, err, first)
	}
}

// AN IDENTITY WITHOUT THE CAPS STILL MAKES HOMES, UNGUARDED, whose guard or generation commands are all refused;
// ANY OTHER FAILURE OF THE GUARD, THE GENERATION OR THE READ BEFORE THE CREATE, a generation read and its write
// refused among them, FAILS THE START BEFORE ANY KEY IS GIVEN.
func TestEnsureFailsBeforeAKeyWhereItsGuardCouldNotBeTold(t *testing.T) {
	t.Parallel()

	denied := reply{err: cacheExitError{code: exitEACCES, message: "exit status 13: Error EACCES: access denied"}}
	broken := reply{err: cacheExitError{code: 110, message: "exit status 110: Error ETIMEDOUT"}}

	for what, c := range map[string]struct {
		prefix string
		answer reply
		ok     bool
	}{
		"a guard refused for the caps":            {"fs subvolume snapshot create", denied, true},
		"the generation's caps gone":              {"fs subvolume metadata", denied, true},
		"a generation read and its write refused": {"fs subvolume metadata set", denied, false},
		"a guard that could not be told":          {"fs subvolume snapshot create", broken, false},
		"a generation not moved":                  {"fs subvolume metadata set", broken, false},
	} {
		f := newHomesFake()
		h := newTestHomes(t, f)
		f.removed[h.Name(homeOwner)] = true
		f.answer[c.prefix] = c.answer

		_, err := h.Ensure(t.Context(), homeOwner, homeCompute)
		authorized := indexOf(f.commands(), "fs subvolume authorize") >= 0

		switch {
		case c.ok && (err != nil || !authorized):
			t.Errorf("%s: Ensure = %v, authorized %v; want the home given, unguarded", what, err, authorized)
		case !c.ok && (err == nil || authorized):
			t.Errorf("%s: Ensure = %v, authorized %v; want it failed before any key", what, err, authorized)
		}
	}

	// THE READ BEFORE THE CREATE could not tell whether the home was there, so nothing is made or given.
	f := newHomesFake()
	f.answer["fs subvolume info"] = reply{err: cacheExitError{code: 110, message: "exit status 110"}}

	if _, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute); err == nil ||
		!slices.Equal(f.commands()[:min(1, len(f.commands()))], []string{"mon dump"}) || len(f.commands()) != 2 {
		t.Errorf("a home not read before its create: %v after %v; want a failure and nothing more asked", err,
			f.commands())
	}
}

// A GUARDED HOME IS REMOVED BY ITS OWN GUARD, UNDER READY, MARKED FIRST, AND THEN `RM` UNDER READY AGAIN (#2244): its
// generation, mark and snapshots read before ready; under the first ready the home marked as being removed by this
// removal at its generation, read again, then the guard named for its admitted incarnation deleted; ready asked again;
// then the subvolume.
func TestAGuardedHomeIsRemovedByItsGuardUnderReadyThenRm(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)

	admitted, err := h.State(t.Context(), homeOwner)
	if err != nil {
		t.Fatal(err)
	}

	before := len(f.commands())

	var readies []int

	err = h.Remove(t.Context(), homeOwner, admitted, testRemoval, func(ctx context.Context) (context.Context,
		context.CancelFunc, error,
	) {
		readies = append(readies, len(f.commands())-before)

		return readyNow(ctx)
	})
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}

	commands := f.commands()[before:]
	metadata := indexOf(commands, "fs subvolume metadata get homes "+name+" billet-generation")
	listed := indexOf(commands, "fs subvolume snapshot ls homes "+name)
	mark := indexOf(commands, "fs subvolume metadata set homes "+name+" "+
		removingKey(homeIncarnation, admitted.Generation)+" "+testRemoval+" ")
	guard := indexOf(commands, "fs subvolume snapshot rm homes "+name+" "+guardName(homeIncarnation)+" ")
	rm := indexOf(commands, "fs subvolume rm homes "+name)

	if len(readies) != 2 || metadata < 0 || listed < 0 || metadata >= readies[0] || listed >= readies[0] ||
		mark != readies[0] || guard <= mark || readies[1] != guard+1 || rm != readies[1] {
		t.Errorf("a guarded removal: generation at %d, snapshots at %d, readies at %v, mark at %d, guard at %d, rm "+
			"at %d:\n%s", metadata, listed, readies, mark, guard, rm, strings.Join(commands, "\n"))
	}

	// BETWEEN THE MARK AND THE GUARD'S DELETE, the home read again as the incarnation and generation admitted.
	if between := commands[mark+1 : guard]; indexOf(between, "fs subvolume info homes "+name) < 0 ||
		indexOf(between, "fs subvolume metadata get homes "+name+" billet-generation") < 0 {
		t.Errorf("between the mark and the guard's delete: %v; want the home's incarnation and generation read again",
			between)
	}

	if !f.isRemoved(name) {
		t.Error("the home was not removed")
	}
}

// A REMOVAL IS REFUSED, NOTHING MARKED OR DELETED, WHERE THE HOME IS NOT AS ADMITTED: its generation moved, its
// guard gone with no removal's mark to say a run deleted it, a guard it was not admitted with, or a snapshot billet
// never takes; and a ready that refuses marks and deletes nothing.
func TestARemovalDeletesNothingOfAHomeNotAsAdmitted(t *testing.T) {
	t.Parallel()

	for what, c := range map[string]struct {
		change func(f *homesFake, name string, admitted *HomeState)
		refuse bool
		want   error
	}{
		"a generation moved": {change: func(f *homesFake, name string, _ *HomeState) {
			f.generation[name] = "fedcba9876543210"
		}, want: ErrHomeGivenSince},
		"a guard gone, no removal's mark": {change: func(f *homesFake, name string, _ *HomeState) {
			f.snapshots[name] = nil
		}, want: ErrGuardGone},
		"a guard it was not admitted with": {change: func(_ *homesFake, _ string, admitted *HomeState) {
			admitted.Guarded = false
		}},
		"a snapshot billet never takes": {change: func(f *homesFake, name string, _ *HomeState) {
			f.snapshots[name] = append(f.snapshots[name], "theirs")
		}},
		"a ready that refuses": {change: func(*homesFake, string, *HomeState) {}, refuse: true},
	} {
		f, h, name := guardedHome(t)

		admitted, err := h.State(t.Context(), homeOwner)
		if err != nil {
			t.Fatal(err)
		}

		c.change(f, name, &admitted)

		ready := readyNow
		if c.refuse {
			ready = func(context.Context) (context.Context, context.CancelFunc, error) {
				return nil, nil, errors.New("the run lost its claim")
			}
		}

		before := len(f.commands())
		err = h.Remove(t.Context(), homeOwner, admitted, testRemoval, ready)
		commands := f.commands()[before:]

		switch {
		case err == nil:
			t.Errorf("%s: Remove = nil; want a refusal", what)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%s: Remove = %v; want %v", what, err, c.want)
		}

		if indexOf(commands, "fs subvolume snapshot rm") >= 0 || indexOf(commands, "fs subvolume rm") >= 0 ||
			indexOf(commands, "fs subvolume metadata set") >= 0 {
			t.Errorf("%s: the cluster was asked to mark or delete: %v", what, commands)
		}
	}
}

// A GUARD GONE UNDER ITS INCARNATION'S MARK AT ITS GENERATION IS A RUN'S DOING, AND ONE GONE WITHOUT IT NEVER IS
// (#2244): a run marks the home before it deletes the guard, so a later run that finds the guard gone and that mark
// there carries the removal out; one that finds it gone and no mark, a mark at another generation (a stale run's on a
// home given again) or under another incarnation's key refuses, again and again, whatever phase the ledger says.
func TestAGuardGoneIsARemovalsOnlyUnderItsMark(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)

	admitted, err := h.State(t.Context(), homeOwner)
	if err != nil {
		t.Fatal(err)
	}

	f.snapshots[name] = nil
	other := "fedcba9876543210fedcba9876543210"

	for what, mark := range map[string]func(){
		"no mark":                         func() {},
		"a mark at another generation":    func() { f.mark(name, homeIncarnation, other, "fedcba9876543210") },
		"another incarnation's mark only": func() { f.mark(name, "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6", other, admitted.Generation) },
	} {
		f.mu.Lock()
		f.removing[name] = nil
		f.mu.Unlock()
		mark()

		if err := h.Remove(t.Context(), homeOwner, admitted, testRemoval, readyNow); !errors.Is(err, ErrGuardGone) ||
			f.isRemoved(name) {
			t.Fatalf("a guard gone, %s: %v, removed %v; want ErrGuardGone, the home kept", what, err,
				f.isRemoved(name))
		}
	}

	// A RUN OF ANOTHER REMOVAL (one abandoned since) MARKED IT AT ITS GENERATION: this one carries it out.
	f.mark(name, homeIncarnation, other, admitted.Generation)

	if err := h.Remove(t.Context(), homeOwner, admitted, testRemoval, readyNow); err != nil || !f.isRemoved(name) {
		t.Errorf("a guard gone under a removal's mark: %v, removed %v; want the home removed", err, f.isRemoved(name))
	}
}

// A STALE RUN'S `RM` IS REFUSED BY THE CLUSTER: a removal whose home was removed and made again after it read the home
// again (R6) and deleted its guard asks `rm` of the new home, which the cluster refuses for that home's own guard
// (ErrHomeHoldsSnapshot), never the home proved gone; the new home and its guard stay. One made again before its
// read again is refused there, nothing deleted.
func TestAStaleRunsRmIsRefusedByTheNewHomesGuard(t *testing.T) {
	t.Parallel()

	const since = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"

	f, h, name := guardedHome(t)

	admitted, err := h.State(t.Context(), homeOwner)
	if err != nil {
		t.Fatal(err)
	}

	before := len(f.commands())
	readies := 0

	err = h.Remove(t.Context(), homeOwner, admitted, testRemoval, func(ctx context.Context) (context.Context,
		context.CancelFunc, error,
	) {
		// THE HOME REMOVED AND MADE AGAIN while this run waited at its second ready, its guard deleted.
		readies++

		if readies == 2 {
			f.mu.Lock()
			f.incarnation = since
			f.snapshots[name] = []string{guardName(since)}
			f.generation[name] = "fedcba9876543210"
			f.mu.Unlock()
		}

		return readyNow(ctx)
	})

	commands := f.commands()[before:]

	if !errors.Is(err, ErrHomeHoldsSnapshot) ||
		indexOf(commands, "fs subvolume snapshot rm homes "+name+" "+guardName(homeIncarnation)+" ") < 0 ||
		indexOf(commands, "fs subvolume rm homes "+name) < 0 {
		t.Errorf("a stale run: Remove = %v after\n%s\nwant its old guard's delete asked, then `rm` refused by the "+
			"cluster", err, strings.Join(commands, "\n"))
	}

	if f.isRemoved(name) || !slices.Equal(f.snapshots[name], []string{guardName(since)}) {
		t.Errorf("the home made since: removed %v, snapshots %v; want it there holding its guard", f.isRemoved(name),
			f.snapshots[name])
	}
}

// THE PROBE ASKS EVERY COMMAND A REMOVAL AND A GUARD RUN, and one refused for the caps is ErrRemovalUnavailable
// naming it, nothing asked after it.
func TestTheRemovalProbeNamesEachCommandItsCapsRefuse(t *testing.T) {
	t.Parallel()

	for _, what := range []string{"fs subvolume metadata get", "fs subvolume snapshot ls",
		"fs subvolume authorized_list", "fs subvolume snapshot rm", "fs subvolume metadata set",
		"fs subvolume snapshot create", "fs subvolume rm"} {
		f := newHomesFake()
		f.answer[what+" homes "+removalProbeName] = reply{err: cacheExitError{code: exitEACCES,
			message: "exit status 13"}}

		err := newTestHomes(t, f).RemovalAvailable(t.Context())
		if !errors.Is(err, ErrRemovalUnavailable) || !strings.Contains(err.Error(), "`"+what+"`") {
			t.Errorf("%s refused: RemovalAvailable = %v; want ErrRemovalUnavailable naming it", what, err)
		}

		if last := f.commands()[len(f.commands())-1]; !strings.HasPrefix(last, what+" ") {
			t.Errorf("%s refused: something was asked after it: %s", what, last)
		}
	}

	f := newHomesFake()
	if err := newTestHomes(t, f).RemovalAvailable(t.Context()); err != nil {
		t.Fatalf("an identity with every cap: %v", err)
	}

	for _, what := range []string{"metadata get", "snapshot ls", "authorized_list", "snapshot rm", "metadata set",
		"snapshot create"} {
		if indexOf(f.commands(), "fs subvolume "+what+" homes "+removalProbeName) < 0 {
			t.Errorf("the probe never asked `fs subvolume %s`", what)
		}
	}
}

// A HOME'S SNAPSHOTS AND GENERATION ARE READ STRICTLY, as 20.2.3 prints them with --format json: anything else is
// could-not-tell, never no guard or no generation.
func TestAHomesStateIsReadStrictly(t *testing.T) {
	t.Parallel()

	for what, a := range map[string]struct{ prefix, out string }{
		"a listing that is not a list": {"fs subvolume snapshot ls", "\n{}\n"},
		"a listing that is null":       {"fs subvolume snapshot ls", "\nnull\n"},
		"a snapshot without a name":    {"fs subvolume snapshot ls", "\n[{}]\n"},
		"its guard named twice": {"fs subvolume snapshot ls", "\n[{\"name\": \"" + guardName(homeIncarnation) +
			"\"}, {\"name\": \"" + guardName(homeIncarnation) + "\"}]\n"},
		"a snapshot of another shape":         {"fs subvolume snapshot ls", "\n[{\"name\": \"a\", \"size\": 1}]\n"},
		"a generation billet never sets":      {"fs subvolume metadata get", "\nnot-a-generation\n"},
		"a generation without its lines":      {"fs subvolume metadata get", "0123456789abcdef"},
		"a generation without its first line": {"fs subvolume metadata get", "0123456789abcdef\n"},
		"a name twice in one entry": {"fs subvolume snapshot ls",
			"\n[{\"name\": \"theirs\", \"name\": \"" + guardName(homeIncarnation) + "\"}]\n"},
		"a name spelled otherwise":  {"fs subvolume snapshot ls", "\n[{\"Name\": \"" + guardName(homeIncarnation) + "\"}]\n"},
		"a listing with more after": {"fs subvolume snapshot ls", "\n[]]\n"},
	} {
		f := newHomesFake()
		f.answer[a.prefix] = reply{out: []byte(a.out)}

		if state, err := newTestHomes(t, f).State(t.Context(), homeOwner); err == nil {
			t.Errorf("%s: State = %+v; want could-not-tell", what, state)
		}
	}

	// A KEY NEVER SET IS NONE, on the incarnation's word read again; a home with neither is a legacy home.
	f := newHomesFake()
	if state, err := newTestHomes(t, f).State(t.Context(), homeOwner); err != nil ||
		state != (HomeState{Incarnation: homeIncarnation}) {
		t.Errorf("a legacy home: State = %+v, %v; want its incarnation alone", state, err)
	}
}

// A GENERATION READ ABSENT IS NONE ONLY ON THE HOME'S WORD (#2244): `metadata get` answers exit 2 both for a key
// never set and for a subvolume that is not there, so a home made again while it was read (another incarnation
// there by the read after it) is a home given since, never a home without a generation.
func TestAGenerationReadAbsentIsNoneOnlyOnTheHomesWord(t *testing.T) {
	t.Parallel()

	const since = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"

	f := newHomesFake()
	f.before = func(key string) {
		// THE HOME REMOVED AND MADE AGAIN AS ITS GENERATION IS READ: the read answers ENOENT, the next another
		// incarnation.
		if strings.HasPrefix(key, "fs subvolume metadata get ") {
			f.incarnation = since
		}
	}

	if state, err := newTestHomes(t, f).State(t.Context(), homeOwner); !errors.Is(err, ErrHomeGivenSince) {
		t.Errorf("a home made again as its generation was read: State = %+v, %v; want ErrHomeGivenSince", state, err)
	}
}

// A HOME A REMOVAL BEGAN DELETING IS NEVER GIVEN AGAIN (#2244): a start finds its incarnation's mark at the home's
// generation and gives no key; a mark at another generation (a stale run's, on a home given again) or under another
// incarnation's key stops nothing; and an identity without the caps, which reads no mark, gives it as before.
func TestEnsureNeverGivesAHomeBeingRemoved(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)

	f.mark(name, homeIncarnation, testRemoval, "fedcba9876543210")
	f.mark(name, "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6", testRemoval, f.generation[name])

	if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); err != nil {
		t.Fatalf("a home marked at another generation, and under another incarnation's key: Ensure = %v; want it "+
			"given", err)
	}

	f.mark(name, homeIncarnation, testRemoval, f.generation[name])
	given := f.generation[name]
	before := len(f.commands())

	_, err := h.Ensure(t.Context(), homeOwner, homeCompute)
	if commands := f.commands()[before:]; !errors.Is(err, ErrHomeBeingRemoved) ||
		indexOf(commands, "fs subvolume authorize") >= 0 || f.generation[name] != given {
		t.Errorf("a start of a home being removed: %v after %v; want ErrHomeBeingRemoved, nothing given", err, commands)
	}

	f.answer["fs subvolume metadata get"] = reply{err: cacheExitError{code: exitEACCES, message: "exit status 13"}}
	f.answer["fs subvolume metadata set"] = reply{err: cacheExitError{code: exitEACCES, message: "exit status 13"}}

	if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); err != nil {
		t.Errorf("an identity without the caps: Ensure = %v; want the home given as before", err)
	}
}

// A START NEVER DELETES A GUARD (#2244): a start that made the home keeps the guard it took, even where another start
// gave it a generation meanwhile, since nothing the cluster answers says whose a snapshot is.
func TestEnsureNeverDeletesAGuard(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	h := newTestHomes(t, f)
	name := h.Name(homeOwner)
	f.removed[name] = true
	f.before = func(key string) {
		if strings.HasPrefix(key, "fs subvolume snapshot create homes "+name) {
			f.generation[name] = "fedcba9876543210"
		}
	}

	if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	if indexOf(f.commands(), "fs subvolume snapshot rm") >= 0 ||
		!slices.Equal(f.snapshots[name], []string{guardName(homeIncarnation)}) {
		t.Errorf("a start deleted a guard: %v, snapshots %v", f.commands(), f.snapshots[name])
	}
}

// A MARK SET AS A START GIVES A KEY IS SEEN JUST BEFORE THE KEY (E6.5, #2244): a removal that marks the home after
// the start read it unmarked and before the start moves its generation finds the generation unmoved and goes on, so
// the start reads the mark again after its move, at the generation it read before, and gives nothing.
func TestAMarkSetAsAStartGivesAKeyIsSeenBeforeTheKey(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)
	read := f.generation[name]
	f.before = func(key string) {
		if strings.HasPrefix(key, "fs subvolume metadata set homes "+name+" billet-generation ") {
			f.before = nil
			f.mark(name, homeIncarnation, testRemoval, read)
		}
	}

	before := len(f.commands())

	if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); !errors.Is(err, ErrHomeBeingRemoved) ||
		indexOf(f.commands()[before:], "fs subvolume authorize") >= 0 {
		t.Errorf("a start the home was marked under: %v after %v; want ErrHomeBeingRemoved, no key", err,
			f.commands()[before:])
	}
}

// A MARK THAT FINDS THE HOME GONE, OR GIVEN AGAIN AS IT WAS SET, DELETES NOTHING (R5, R6, #2244): one answered ENOENT
// asks no guard's delete and no `rm` and proves the home's absence; one whose home's generation moved as it was set
// is refused, the guard kept; and a second ready that refuses, after the guard went, asks no `rm`, the home kept under
// its mark, which a later run of a removal carries out.
func TestAMarkThatFindsTheHomeChangedDeletesNothing(t *testing.T) {
	t.Parallel()

	setMark := func(name string) string { return "fs subvolume metadata set homes " + name + " billet-removing-" }

	// GONE AS IT WAS MARKED.
	f, h, name := guardedHome(t)
	admitted := mustState(t, h)
	f.before = func(key string) {
		if strings.HasPrefix(key, setMark(name)) {
			f.before = nil
			f.removed[name] = true
			f.snapshots[name] = nil
		}
	}

	before := len(f.commands())
	err := h.Remove(t.Context(), homeOwner, admitted, testRemoval, readyNow)

	commands := f.commands()[before:]
	mark := indexOf(commands, setMark(name))

	if err != nil || mark < 0 || indexOf(commands, "fs subvolume snapshot rm") >= 0 ||
		indexOf(commands, "fs subvolume rm") >= 0 ||
		indexOf(commands[mark+1:], "fs subvolumegroup getpath homes billet") < 0 ||
		indexOf(commands[mark+1:], "fs subvolume info homes "+name) < 0 {
		t.Errorf("a home gone as it was marked: %v after %v; want its absence proved after the mark, nothing deleted",
			err, commands)
	}

	// GONE AS IT WAS MARKED, AND THERE AGAIN BY ITS PROOF: not proved gone, and nothing deleted.
	f, h, name = guardedHome(t)
	admitted = mustState(t, h)
	f.before = func(key string) {
		switch {
		case strings.HasPrefix(key, setMark(name)):
			f.removed[name] = true
		case f.isRemoved(name) && strings.HasPrefix(key, "fs subvolumegroup getpath"):
			f.before = nil
			f.removed[name] = false
		}
	}

	before = len(f.commands())
	err = h.Remove(t.Context(), homeOwner, admitted, testRemoval, readyNow)

	if commands := f.commands()[before:]; err == nil || indexOf(commands, "fs subvolume snapshot rm") >= 0 ||
		indexOf(commands, "fs subvolume rm") >= 0 {
		t.Errorf("a home there again by its proof: %v after %v; want could-not-tell, nothing deleted", err, commands)
	}

	// GIVEN AGAIN AS IT WAS MARKED.
	f, h, name = guardedHome(t)
	admitted = mustState(t, h)
	f.before = func(key string) {
		if strings.HasPrefix(key, setMark(name)) {
			f.before = nil
			f.generation[name] = "fedcba9876543210"
		}
	}

	before = len(f.commands())
	err = h.Remove(t.Context(), homeOwner, admitted, testRemoval, readyNow)

	if commands := f.commands()[before:]; !errors.Is(err, ErrHomeGivenSince) ||
		indexOf(commands, "fs subvolume snapshot rm") >= 0 || len(f.snapshots[name]) != 1 {
		t.Errorf("a home given again as it was marked: %v after %v; want ErrHomeGivenSince, its guard kept", err,
			commands)
	}

	// MADE AGAIN AS IT WAS MARKED, a home made before generations, which holds none: its incarnation read again is
	// what refuses it, no `rm` asked of the home there now.
	f = newHomesFake()
	h = newTestHomes(t, f)
	name = h.Name(homeOwner)
	admitted = mustState(t, h)
	f.before = func(key string) {
		if strings.HasPrefix(key, setMark(name)) {
			f.before = nil
			f.incarnation = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"
		}
	}

	before = len(f.commands())
	err = h.Remove(t.Context(), homeOwner, admitted, testRemoval, readyNow)

	if commands := f.commands()[before:]; !errors.Is(err, ErrHomeGivenSince) ||
		indexOf(commands, "fs subvolume rm") >= 0 {
		t.Errorf("a legacy home made again as it was marked: %v after %v; want ErrHomeGivenSince, no rm", err, commands)
	}

	// MADE AGAIN, UNGUARDED, BETWEEN ITS GENERATION'S READ AND ITS INCARNATION'S, a home made before generations, as a
	// make whose guard never came would leave it: the generation read first, the incarnation then, so the home there
	// now is seen as another and nothing is asked of it.
	f = newHomesFake()
	h = newTestHomes(t, f)
	name = h.Name(homeOwner)
	admitted = mustState(t, h)
	marked := false
	f.before = func(key string) {
		switch {
		case strings.HasPrefix(key, setMark(name)):
			marked = true
		case marked && strings.HasPrefix(key, "fs subvolume metadata get homes "+name+" billet-generation"):
			f.before = nil
			f.incarnation = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"
		}
	}

	before = len(f.commands())
	err = h.Remove(t.Context(), homeOwner, admitted, testRemoval, readyNow)

	if commands := f.commands()[before:]; !errors.Is(err, ErrHomeGivenSince) ||
		indexOf(commands, "fs subvolume rm") >= 0 {
		t.Errorf("a legacy home made again as its generation was read again: %v after %v; want ErrHomeGivenSince, "+
			"no rm", err, commands)
	}

	// A SECOND READY THAT REFUSES.
	f, h, name = guardedHome(t)
	admitted = mustState(t, h)
	readies := 0

	err = h.Remove(t.Context(), homeOwner, admitted, testRemoval, func(ctx context.Context) (context.Context,
		context.CancelFunc, error,
	) {
		readies++

		if readies == 2 {
			return nil, nil, errors.New("the run lost its claim")
		}

		return readyNow(ctx)
	})

	if err == nil || indexOf(f.commands(), "fs subvolume rm homes "+name) >= 0 || f.isRemoved(name) ||
		len(f.snapshots[name]) != 0 {
		t.Fatalf("a second ready that refuses: %v, removed %v, snapshots %v; want no rm, the home there, unguarded",
			err, f.isRemoved(name), f.snapshots[name])
	}

	if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); !errors.Is(err, ErrHomeBeingRemoved) {
		t.Errorf("a start of the home left marked: %v; want ErrHomeBeingRemoved", err)
	}

	if err := h.Remove(t.Context(), homeOwner, admitted, testRemoval, readyNow); err != nil || !f.isRemoved(name) {
		t.Errorf("a later run of the removal: %v, removed %v; want the home removed", err, f.isRemoved(name))
	}
}

// A GROUP WHOSE HOMES WERE GIVEN GENERATIONS SAYS SO ON THE CLUSTER (#2244): every giving that moves one makes the
// generations marker, a `create` there already changing nothing; and Check fails where the marker is there and the identity's caps no longer
// move generations, warns only where it is not, and fails where whether it is there could not be told.
func TestAGroupGivenGenerationsHoldsItsIdentityToTheirCaps(t *testing.T) {
	t.Parallel()

	f, h, _ := guardedHome(t)

	if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); err != nil {
		t.Fatal(err)
	}

	marks := 0
	for _, c := range f.commands() {
		if strings.HasPrefix(c, "fs subvolume create homes "+generationsMarker+" ") {
			marks++
		}
	}

	// AT EVERY GIVING THAT MOVED A GENERATION: the guarded home's first and its second.
	if marks != 2 || f.isRemoved(generationsMarker) {
		t.Fatalf("the marker was made %d times, there %v; want at each of the two givings, there", marks, !f.isRemoved(generationsMarker))
	}

	refused := reply{err: cacheExitError{code: exitEACCES, message: "exit status 13"}}
	stalled := reply{err: cacheExitError{code: 110, message: "exit status 110: Error ETIMEDOUT"}}

	// THE GENERATION'S OWN COMMANDS DECIDE, whatever the removal's probe said: a refusal of `snapshot rm` alone leaves
	// generations moved, and fails nothing; a refusal or a stall of the generation's commands, where the marker is
	// there, fails the check, as does a marker that could not be read.
	for what, c := range map[string]struct {
		there   bool
		answers map[string]reply
		fails   bool
	}{
		"given, the generation's caps gone": {there: true, fails: true,
			answers: map[string]reply{"fs subvolume metadata get homes " + removalProbeName: refused}},
		"given, the generation's probe stalled": {there: true, fails: true,
			answers: map[string]reply{"fs subvolume metadata get homes " + removalProbeName: stalled}},
		"given, the generation's write refused": {there: true, fails: true,
			answers: map[string]reply{"fs subvolume metadata set homes " + removalProbeName: refused}},
		"given, the generation's write stalled": {there: true, fails: true,
			answers: map[string]reply{"fs subvolume metadata set homes " + removalProbeName: stalled}},
		"given, only a snapshot's removal refused": {there: true, fails: false,
			answers: map[string]reply{"fs subvolume snapshot rm homes " + removalProbeName: refused}},
		"never given, the caps gone": {there: false, fails: false,
			answers: map[string]reply{"fs subvolume metadata get homes " + removalProbeName: refused}},
		"whether given, unread": {there: true, fails: true,
			answers: map[string]reply{"fs subvolume info homes " + generationsMarker: stalled}},
	} {
		g := newHomesFake()
		g.removed[generationsMarker] = !c.there

		for k, v := range c.answers {
			g.answer[k] = v
		}

		_, err := newTestHomes(t, g).Check(t.Context())

		switch {
		case c.fails && (err == nil || !strings.Contains(err.Error(), "generations")):
			t.Errorf("%s: Check = %v; want it failed for the group's generations", what, err)
		case !c.fails && err != nil:
			t.Errorf("%s: Check = %v; want it passed", what, err)
		}
	}
}

// NO HOME IS EVER NAMED AS ONE OF THE GROUP'S OTHER SUBVOLUMES (#2244): a home's name is `h` and 32 lower-case hex
// digits, a SHA-256's first half (Name), which every name billet gives anything else in the group fails, since each
// holds a letter past `f` or a dash; so nothing billet does to a home by its name reaches them, and they are never
// read as a home.
func TestNoHomeIsNamedAsTheGroupsOtherSubvolumes(t *testing.T) {
	t.Parallel()

	home := regexp.MustCompile(`^h[0-9a-f]{32}$`)

	for _, other := range []string{generationsMarker, removalProbeName, checkAbsentSubvolume} {
		if home.MatchString(other) {
			t.Errorf("%q is a home's name", other)
		}
	}

	h := newTestHomes(t, newHomesFake())

	for org := int64(1); org <= 50; org++ {
		for user := int64(1); user <= 50; user++ {
			if name := h.Name(agentauth.Owner{Org: org, User: user}); !home.MatchString(name) {
				t.Fatalf("owner %d/%d's home is named %q, not h and 32 hex digits", org, user, name)
			}
		}
	}
}

// mustState is homeOwner's home's state, failing the test where it could not be read.
func mustState(t *testing.T, h *Homes) HomeState {
	t.Helper()

	state, err := h.State(t.Context(), homeOwner)
	if err != nil {
		t.Fatalf("State: %v", err)
	}

	return state
}

// ENSURE ASKS ITS FENCE BEFORE EACH CHANGE IT MAKES (#2244): before the subvolume's `create`, its guard, the group's
// generations marker, its generation and the key's authorize, in that order; a fence that refuses at any of them stops that change and every
// one after it, so a give whose caller lost its claim changes nothing more of the cluster.
func TestEnsureAsksItsFenceBeforeEachChange(t *testing.T) {
	t.Parallel()

	changes := []string{"fs subvolume create homes h", "fs subvolume snapshot create",
		"fs subvolume create homes " + generationsMarker, "fs subvolume metadata set", "fs subvolume authorize"}

	for refuse := 1; refuse <= len(changes); refuse++ {
		f := newHomesFake()
		h := newTestHomes(t, f)
		f.removed[h.Name(homeOwner)] = true
		asked := 0

		_, err := h.EnsureFenced(t.Context(), homeOwner, homeCompute, func(context.Context) error {
			asked++

			if asked == refuse {
				return errors.New("the claim is lost")
			}

			return nil
		})

		commands := f.commands()

		if err == nil || asked != refuse {
			t.Errorf("refused at fence %d: Ensure = %v after %d asks; want it refused there", refuse, err, asked)
		}

		for i, change := range changes {
			sent := indexOf(commands, change) >= 0
			if want := i < refuse-1; sent != want {
				t.Errorf("refused at fence %d: %q sent %v; want %v:\n%s", refuse, change, sent, want,
					strings.Join(commands, "\n"))
			}
		}
	}
}

// A RUN HELD AT ITS FIRST READY WHILE ITS HOME IS REMOVED AND MADE AGAIN CHANGES NOTHING OF THE NEW HOME (#2244): its
// mark lands under the old incarnation's key, where nothing reads it, its read again finds another incarnation and
// stops before any delete, and the new home is still given.
func TestARunHeldBeforeItsMarkChangesNothingOfTheHomeMadeSince(t *testing.T) {
	t.Parallel()

	const since = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"

	f, h, name := guardedHome(t)
	admitted := mustState(t, h)
	readies := 0

	err := h.Remove(t.Context(), homeOwner, admitted, testRemoval, func(ctx context.Context) (context.Context,
		context.CancelFunc, error,
	) {
		readies++

		// THE HOME REMOVED AND MADE AGAIN, guarded, while this run waited at its first ready.
		if readies == 1 {
			f.mu.Lock()
			f.incarnation = since
			f.snapshots[name] = []string{guardName(since)}
			f.generation[name] = "fedcba9876543210"
			f.mu.Unlock()
		}

		return readyNow(ctx)
	})

	if !errors.Is(err, ErrHomeGivenSince) || indexOf(f.commands(), "fs subvolume snapshot rm") >= 0 ||
		indexOf(f.commands(), "fs subvolume rm homes "+name) >= 0 {
		t.Fatalf("a run held before its mark: %v after %v; want ErrHomeGivenSince, nothing deleted", err, f.commands())
	}

	// THE NEW HOME READS UNMARKED AND GUARDED, so a start gives it (the fake's keys name the first incarnation's path,
	// so its Ensure is held to that elsewhere; what decides here is the mark, which Ensure reads as State does).
	if got := mustState(t, h); got != (HomeState{Incarnation: since, Generation: "fedcba9876543210", Guarded: true}) {
		t.Errorf("the home made since, after the held run marked it: %+v; want it unmarked, guarded", got)
	}

	if err := h.notBeingRemoved(t.Context(), name, since, "fedcba9876543210"); err != nil {
		t.Errorf("a start of the home made since: %v; want it not refused", err)
	}
}

// A START THAT COULD NOT READ THE GENERATION NEVER WRITES ONE (#2244): its identity's path is decided at its first
// read, so one whose read is refused and whose write would be let through moves nothing, and gives as before.
func TestAStartThatCouldNotReadTheGenerationNeverWritesOne(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)
	given := f.generation[name]
	f.answer["fs subvolume metadata get homes "+name+" billet-generation"] = reply{err: cacheExitError{
		code: exitEACCES, message: "exit status 13"}}
	before := len(f.commands())

	if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	if commands := f.commands()[before:]; indexOf(commands, "fs subvolume metadata set") >= 0 ||
		f.generation[name] != given {
		t.Errorf("a start whose generation's read was refused: %v, generation %s; want no write, %s", commands,
			f.generation[name], given)
	}
}

// A LIVE MARK SURVIVES A STALE RUN'S (#2244): a removal at the home's generation G2 marked it; a stale run admitted
// at G1 marks it under G1's key, which leaves G2's as it was, so a start still finds the home being removed.
func TestALiveMarkSurvivesAStaleRunsMark(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)
	live := f.generation[name]
	f.mark(name, homeIncarnation, testRemoval, live)

	if err := h.markRemoving(t.Context(), name, homeIncarnation, "0123456789abcdef", "fedcba9876543210fedcba9876543210"); err != nil {
		t.Fatalf("the stale run's mark: %v", err)
	}

	if got, _ := f.getMetadata(name, removingKey(homeIncarnation, live)); got != testRemoval {
		t.Errorf("the live mark reads %q after the stale run's; want %q", got, testRemoval)
	}

	if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); !errors.Is(err, ErrHomeBeingRemoved) {
		t.Errorf("a start after the stale run's mark: %v; want ErrHomeBeingRemoved", err)
	}
}

// A HOME GONE AS IT WAS READ AGAIN, ITS MARK SET, IS PROVED GONE, AND ONE THERE AGAIN BY ITS PROOF IS NOT (R6, #2244).
func TestAHomeGoneAsItWasReadAgainIsProvedGone(t *testing.T) {
	t.Parallel()

	for what, back := range map[string]bool{"gone": false, "there again by its proof": true} {
		f, h, name := guardedHome(t)
		admitted := mustState(t, h)
		marked, readAgain := false, false
		f.before = func(key string) {
			switch {
			case strings.HasPrefix(key, "fs subvolume metadata set homes "+name+" billet-removing-"):
				marked = true
			case marked && !readAgain && strings.HasPrefix(key, "fs subvolume info homes "+name):
				// GONE AFTER ITS GENERATION WAS READ AGAIN, BEFORE ITS INCARNATION WAS.
				readAgain = true
				f.removed[name] = true
				f.snapshots[name] = nil
			case readAgain && back && strings.HasPrefix(key, "fs subvolumegroup getpath"):
				// MADE AGAIN BY ITS PROOF: another incarnation, holding nothing of the one gone.
				f.before = nil
				f.removed[name] = false
				f.incarnation = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"
				delete(f.generation, name)
				delete(f.removing, name)
			}
		}

		before := len(f.commands())
		err := h.Remove(t.Context(), homeOwner, admitted, testRemoval, readyNow)
		commands := f.commands()[before:]

		switch {
		case indexOf(commands, "fs subvolume snapshot rm") >= 0 || indexOf(commands, "fs subvolume rm") >= 0:
			t.Errorf("%s: something was deleted: %v", what, commands)
		case !back && err != nil:
			t.Errorf("%s: Remove = %v; want the home proved gone", what, err)
		case back && err == nil:
			t.Errorf("%s: Remove = nil; want could-not-tell", what)
		}
	}
}

// AN INFO NAMING TWO PATHS IS REFUSED BEFORE ANYTHING OF THE GENERATION IS READ OR MOVED (#2244): read strictly, as a
// removal reads it, so no start acts on an incarnation whose mark it would never read.
func TestAnInfoNamingTwoPathsIsRefusedBeforeTheGeneration(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)
	f.answer["fs subvolume info homes "+name] = reply{out: []byte(`{"bytes_quota": 1073741824, "data_pool": ` +
		`"cephfs.homes.data", "path": "/volumes/billet/` + name + `/` + homeIncarnation + `", "Path": ` +
		`"/volumes/billet/` + name + `/0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6", "pool_namespace": ` +
		`"fsvolumens__billet_` + name + `", "state": "complete", "type": "subvolume"}`)}
	before := len(f.commands())

	_, err := h.Ensure(t.Context(), homeOwner, homeCompute)
	if commands := f.commands()[before:]; err == nil || indexOf(commands, "fs subvolume metadata") >= 0 ||
		indexOf(commands, "fs subvolume authorize") >= 0 {
		t.Errorf("an info naming two paths: %v after %v; want it refused before the generation", err, commands)
	}
}

// THE GENERATIONS MARKER IS MADE BEFORE THE GENERATION IT RECORDS (#2244): a write that then fails leaves the marker
// there, the safe side, so no home of the group ever holds a generation its group's marker does not say.
func TestTheGenerationsMarkerComesBeforeItsGeneration(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)
	f.removed[generationsMarker] = true
	f.answer["fs subvolume metadata set homes "+name+" billet-generation"] = reply{err: cacheExitError{code: 110,
		message: "exit status 110"}}

	if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); err == nil {
		t.Fatal("Ensure = nil; want its generation's failed write to fail it")
	}

	if f.isRemoved(generationsMarker) {
		t.Error("the generation's write was asked with the marker not there")
	}
}
