package ceph

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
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

// AN IDENTITY WITHOUT THE CAPS STILL MAKES HOMES, UNGUARDED; ANY OTHER FAILURE OF THE GUARD, THE GENERATION OR THE
// READ BEFORE THE CREATE FAILS THE START BEFORE ANY KEY IS GIVEN.
func TestEnsureFailsBeforeAKeyWhereItsGuardCouldNotBeTold(t *testing.T) {
	t.Parallel()

	denied := reply{err: cacheExitError{code: exitEACCES, message: "exit status 13: Error EACCES: access denied"}}
	broken := reply{err: cacheExitError{code: 110, message: "exit status 110: Error ETIMEDOUT"}}

	for what, c := range map[string]struct {
		prefix string
		answer reply
		ok     bool
	}{
		"a guard refused for the caps":      {"fs subvolume snapshot create", denied, true},
		"a generation refused for the caps": {"fs subvolume metadata set", denied, true},
		"a guard that could not be told":    {"fs subvolume snapshot create", broken, false},
		"a generation not moved":            {"fs subvolume metadata set", broken, false},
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
		len(f.commands()) != 1 {
		t.Errorf("a home not read before its create: %v after %v; want a failure and nothing more asked", err,
			f.commands())
	}
}

// A GUARDED HOME IS REMOVED BY ITS OWN GUARD, UNDER READY, AND THEN `RM`: its generation and snapshots read before
// ready, the guard named for its admitted incarnation deleted only after ready answered, then the subvolume.
func TestAGuardedHomeIsRemovedByItsGuardUnderReadyThenRm(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)

	admitted, err := h.State(t.Context(), homeOwner)
	if err != nil {
		t.Fatal(err)
	}

	before := len(f.commands())
	readyAt := -1

	err = h.Remove(t.Context(), homeOwner, admitted, false, func(ctx context.Context) (context.Context,
		context.CancelFunc, error,
	) {
		readyAt = len(f.commands()) - before

		return readyNow(ctx)
	})
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}

	commands := f.commands()[before:]
	metadata := indexOf(commands, "fs subvolume metadata get homes "+name)
	listed := indexOf(commands, "fs subvolume snapshot ls homes "+name)
	guard := indexOf(commands, "fs subvolume snapshot rm homes "+name+" "+guardName(homeIncarnation)+" ")
	rm := indexOf(commands, "fs subvolume rm homes "+name)

	if metadata < 0 || listed < 0 || metadata >= readyAt || listed >= readyAt || guard != readyAt || rm != guard+1 {
		t.Errorf("a guarded removal: generation at %d, snapshots at %d, ready at %d, guard at %d, rm at %d:\n%s",
			metadata, listed, readyAt, guard, rm, strings.Join(commands, "\n"))
	}

	if !f.isRemoved(name) {
		t.Error("the home was not removed")
	}
}

// A REMOVAL IS REFUSED, NOTHING DELETED, WHERE THE HOME IS NOT AS ADMITTED: its generation moved, its guard gone with
// no run of it to have deleted it, a guard it was not admitted with, or a snapshot billet never takes; and a ready
// that refuses deletes no guard.
func TestARemovalDeletesNothingOfAHomeNotAsAdmitted(t *testing.T) {
	t.Parallel()

	for what, c := range map[string]struct {
		change  func(f *homesFake, name string, admitted *HomeState)
		resumed bool
		refuse  bool
		want    error
	}{
		"a generation moved": {change: func(f *homesFake, name string, _ *HomeState) {
			f.generation[name] = "fedcba9876543210"
		}, want: ErrHomeGivenSince},
		"a guard gone, a first run": {change: func(f *homesFake, name string, _ *HomeState) {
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
		err = h.Remove(t.Context(), homeOwner, admitted, c.resumed, ready)
		commands := f.commands()[before:]

		switch {
		case err == nil:
			t.Errorf("%s: Remove = nil; want a refusal", what)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%s: Remove = %v; want %v", what, err, c.want)
		}

		if indexOf(commands, "fs subvolume snapshot rm") >= 0 || indexOf(commands, "fs subvolume rm") >= 0 {
			t.Errorf("%s: the cluster was asked to delete: %v", what, commands)
		}
	}
}

// A RUN THAT TOOK A REMOVAL OVER MAY FIND ITS GUARD GONE, deleted by the run before it, and removes the home.
func TestATakenOverRemovalMayFindItsGuardGone(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)

	admitted, err := h.State(t.Context(), homeOwner)
	if err != nil {
		t.Fatal(err)
	}

	f.snapshots[name] = nil

	if err := h.Remove(t.Context(), homeOwner, admitted, true, readyNow); err != nil || !f.isRemoved(name) {
		t.Errorf("a taken-over removal whose guard is gone: %v, removed %v", err, f.isRemoved(name))
	}
}

// A STALE RUN'S `RM` IS REFUSED BY THE CLUSTER: a removal whose home was removed and made again after its last read
// deletes no guard of the new home's (its own is not there) and its `rm` answers ENOTEMPTY, which is could-not-tell,
// never the home proved gone; the new home and its guard stay.
func TestAStaleRunsRmIsRefusedByTheNewHomesGuard(t *testing.T) {
	t.Parallel()

	const since = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"

	f, h, name := guardedHome(t)

	admitted, err := h.State(t.Context(), homeOwner)
	if err != nil {
		t.Fatal(err)
	}

	err = h.Remove(t.Context(), homeOwner, admitted, false, func(ctx context.Context) (context.Context,
		context.CancelFunc, error,
	) {
		// THE HOME REMOVED AND MADE AGAIN while this run waited at its ready.
		f.mu.Lock()
		f.incarnation = since
		f.snapshots[name] = []string{guardName(since)}
		f.generation[name] = "fedcba9876543210"
		f.mu.Unlock()

		return readyNow(ctx)
	})

	if err == nil || errors.Is(err, ErrHomeGivenSince) {
		t.Errorf("a stale run: Remove = %v; want the cluster's refusal, could-not-tell", err)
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

	for _, what := range []string{"fs subvolume metadata get", "fs subvolume snapshot ls", "fs subvolume snapshot rm",
		"fs subvolume metadata set", "fs subvolume snapshot create", "fs subvolume rm"} {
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

	for _, what := range []string{"metadata get", "snapshot ls", "snapshot rm", "metadata set", "snapshot create"} {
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
