package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/agentauth"
)

// readyNow lets a removal go under the context it was asked under.
// testRemoval is the removal a test's Remove is asked for.
const testRemoval = "0123456789abcdef0123456789abcdef"

func readyNow(ctx context.Context) (context.Context, context.CancelFunc, error) {
	return ctx, func() {}, nil
}

// WHETHER A HOME CAN BE REMOVED IS ASKED OF A NAME NO HOME HAS (#1465): ENOENT is the cap
// there, EACCES its absence, and anything else could-not-tell, never either.
func TestAHomesRemovalIsProbedOnANameNoHomeHas(t *testing.T) {
	t.Parallel()

	probe := "fs subvolume rm homes " + removalProbeName + " --group_name billet"

	f := newHomesFake()
	if err := newTestHomes(t, f).RemovalAvailable(t.Context()); err != nil {
		t.Fatalf("an identity with the cap answered %v", err)
	}

	if !slices.Contains(f.commands(), probe) {
		t.Fatalf("the probe ran %v; want %q, a name no home is given", f.commands(), probe)
	}

	// A SUBVOLUME OF THE PROBE'S NAME THAT IS THERE IS NEVER REMOVED: could-not-tell, no rm.
	present := newHomesFake()
	delete(present.removed, removalProbeName)

	if err := newTestHomes(t, present).RemovalAvailable(t.Context()); err == nil || errors.Is(err,
		ErrRemovalUnavailable) || slices.Contains(present.commands(), probe) {
		t.Fatalf("a probe name that is there answered %v after %v; want could-not-tell and no removal", err,
			present.commands())
	}

	for name, c := range map[string]struct {
		r    reply
		want error
	}{
		"no cap":    {reply{err: cacheExitError{code: exitEACCES, message: "Error EACCES"}}, ErrRemovalUnavailable},
		"a timeout": {reply{err: errors.New("signal: killed")}, nil},
		"found":     {reply{}, nil},
	} {
		f := newHomesFake()
		f.answer[probe] = c.r

		err := newTestHomes(t, f).RemovalAvailable(t.Context())

		switch {
		case err == nil:
			t.Errorf("%s: answered nil", name)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%s: answered %v; want %v", name, err, c.want)
		case c.want == nil && errors.Is(err, ErrRemovalUnavailable):
			t.Errorf("%s: could-not-tell was read as the cap's absence: %v", name, err)
		}
	}
}

// A HOME IS REMOVED ONLY ON PROOF ITS SUBVOLUME IS GONE: removed, or already gone, and then
// read absent from a group that is there; an identity without the cap, a removal that
// failed for anything else, and a subvolume still read after it are each refused, never
// reported removed.
func TestAHomeIsRemovedOnlyOnProofItIsGone(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	h := newTestHomes(t, f)
	name := h.Name(homeOwner)
	rm := "fs subvolume rm homes " + name + " --group_name billet"

	if err := h.Remove(t.Context(), homeOwner, HomeState{Incarnation: homeIncarnation}, testRemoval, readyNow); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	cmds := f.commands()
	if i := slices.Index(cmds, rm); i < 0 || !slices.Contains(cmds[i:], "fs subvolume info homes "+name+
		" --group_name billet") {
		t.Fatalf("Remove ran %v; want %q, then the subvolume read absent", cmds, rm)
	}

	// GONE BETWEEN ITS READ AND ITS MARK, which answers ENOENT, IS REMOVED on the same proof, and nothing destructive
	// is asked of whatever is under the name now (#2244).
	gone := newHomesFake()
	gone.answer[rm] = reply{err: cacheExitError{code: exitENOENT, message: "Error ENOENT"}}

	if err := newTestHomes(t, gone).Remove(t.Context(), homeOwner, HomeState{Incarnation: homeIncarnation}, testRemoval,
		func(ctx context.Context) (context.Context, context.CancelFunc, error) {
			gone.mu.Lock()
			gone.removed[name] = true
			gone.mu.Unlock()

			return ctx, func() {}, nil
		}); err != nil || slices.Contains(gone.commands(), rm) {
		t.Fatalf("a home gone before its mark was set answered %v after %v; want it proved gone, no rm sent",
			err, gone.commands())
	}

	// AND ONE GONE THEN, ITS RM ANSWERING ENOENT, THAT IS READ THERE AFTER IT, IS NOT PROVED GONE.
	back := newHomesFake()
	back.answer[rm] = reply{err: cacheExitError{code: exitENOENT, message: "Error ENOENT"}}

	if err := newTestHomes(t, back).Remove(t.Context(), homeOwner, HomeState{Incarnation: homeIncarnation}, testRemoval, readyNow); err == nil {
		t.Fatal("a removal answered ENOENT, the home read there after it, was reported removed")
	}

	for what, setup := range map[string]func(*homesFake){
		"no cap": func(f *homesFake) {
			f.answer[rm] = reply{err: cacheExitError{code: exitEACCES, message: "Error EACCES"}}
		},
		"a failed removal": func(f *homesFake) {
			f.answer[rm] = reply{err: errors.New("signal: killed")}
		},
		"still read after it": func(f *homesFake) {
			f.answer[rm] = reply{}
		},
		"snapshots": func(f *homesFake) {
			f.answer[rm] = reply{err: cacheExitError{code: exitENOTEMPTY, message: "Error ENOTEMPTY"}}
		},
	} {
		f := newHomesFake()
		setup(f)

		err := newTestHomes(t, f).Remove(t.Context(), homeOwner, HomeState{Incarnation: homeIncarnation}, testRemoval, readyNow)
		if err == nil {
			t.Errorf("%s: reported the home removed", what)
		}

		if (what == "no cap") != errors.Is(err, ErrRemovalUnavailable) {
			t.Errorf("%s: answered %v", what, err)
		}
	}

	if err := h.Remove(t.Context(), agentauth.Owner{}, HomeState{Incarnation: homeIncarnation}, testRemoval, readyNow); err == nil {
		t.Error("an owner who is not GitHub's ids was removed")
	}
}

// A HOME'S INCARNATION IS THE UUID ITS PATH ENDS WITH (#2278), read from a group that is there: none on proof it
// is absent, and could-not-tell for a group unread, an info that failed, or a path that is not its group's, its
// name's and one uuid's.
func TestAHomesIncarnationIsTheUUIDItsPathEndsWith(t *testing.T) {
	t.Parallel()

	const since = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"

	f := newHomesFake()
	h := newTestHomes(t, f)
	name := h.Name(homeOwner)
	info := "fs subvolume info homes " + name + " --group_name billet"

	if got, err := h.Incarnation(t.Context(), homeOwner); err != nil || got != homeIncarnation {
		t.Fatalf("Incarnation = %q, %v; want %s", got, err, homeIncarnation)
	}

	absent := newHomesFake()
	absent.removed[name] = true

	if got, err := newTestHomes(t, absent).Incarnation(t.Context(), homeOwner); err != nil || got != "" {
		t.Fatalf("an absent home's incarnation = %q, %v; want none", got, err)
	}

	path := func(p string) reply {
		return reply{out: []byte(`{"path": "` + p + `", "state": "complete", "type": "subvolume"}`)}
	}

	for what, setup := range map[string]func(*homesFake){
		"the group unread": func(f *homesFake) {
			f.answer["fs subvolumegroup getpath homes billet"] = reply{err: cacheExitError{code: exitENOENT,
				message: "Error ENOENT"}}
		},
		// THE GROUP ANSWERED WITH ANYTHING BUT ITS OWN PATH IS NO GROUP THERE, the home's ENOENT after it no absence.
		"the group answered empty": func(f *homesFake) {
			f.answer["fs subvolumegroup getpath homes billet"] = reply{}
			f.removed[name] = true
		},
		"the group answered malformed": func(f *homesFake) {
			f.answer["fs subvolumegroup getpath homes billet"] = reply{out: []byte("{\"path\": \"/volumes/billet\"}")}
			f.removed[name] = true
		},
		"the group's path without its newlines": func(f *homesFake) {
			f.answer["fs subvolumegroup getpath homes billet"] = reply{out: []byte("/volumes/billet")}
			f.removed[name] = true
		},
		"the group's path as printed without --format json": func(f *homesFake) {
			f.answer["fs subvolumegroup getpath homes billet"] = reply{out: []byte("/volumes/billet\n")}
			f.removed[name] = true
		},
		"the group's path between extra newlines": func(f *homesFake) {
			f.answer["fs subvolumegroup getpath homes billet"] = reply{out: []byte("\n\n/volumes/billet\n\n")}
			f.removed[name] = true
		},
		"the group answered as another's": func(f *homesFake) {
			f.answer["fs subvolumegroup getpath homes billet"] = reply{out: []byte("\n/volumes/other\n")}
			f.removed[name] = true
		},
		"an info that failed":  func(f *homesFake) { f.answer[info] = reply{err: errors.New("signal: killed")} },
		"an info not JSON":     func(f *homesFake) { f.answer[info] = reply{out: []byte("{")} },
		"another group's path": func(f *homesFake) { f.answer[info] = path("/volumes/other/" + name + "/" + homeIncarnation) },
		"another name's path":  func(f *homesFake) { f.answer[info] = path("/volumes/billet/hx/" + homeIncarnation) },
		"no uuid":              func(f *homesFake) { f.answer[info] = path("/volumes/billet/" + name + "/") },
		"an upper-case uuid": func(f *homesFake) {
			f.answer[info] = path("/volumes/billet/" + name + "/630ACF60-1373-4B66-97EA-36306F84BB09")
		},
		"an element past the uuid": func(f *homesFake) {
			f.answer[info] = path("/volumes/billet/" + name + "/" + homeIncarnation + "/x")
		},
		"a path walking out": func(f *homesFake) {
			f.answer[info] = path("/volumes/billet/" + name + "/../" + name + "/" + homeIncarnation)
		},
		"two paths": func(f *homesFake) {
			f.answer[info] = reply{out: []byte(`{"path": "/volumes/billet/` + name + `/` + since + `", "path": "` +
				`/volumes/billet/` + name + `/` + homeIncarnation + `"}`)}
		},
		"another spelling of path": func(f *homesFake) {
			f.answer[info] = reply{out: []byte(`{"path": "/volumes/billet/` + name + `/` + since + `", "Path": "` +
				`/volumes/billet/` + name + `/` + homeIncarnation + `"}`)}
		},
		"a path then null": func(f *homesFake) {
			f.answer[info] = reply{out: []byte(`{"path": "/volumes/billet/` + name + `/` + homeIncarnation +
				`", "path": null}`)}
		},
		"a path that is no string": func(f *homesFake) { f.answer[info] = reply{out: []byte(`{"path": 7}`)} },
		"a malformed byte beside its path": func(f *homesFake) {
			f.answer[info] = reply{out: []byte(`{"path": "/volumes/billet/` + name + `/` + homeIncarnation +
				`", "state": "` + "\xff" + `"}`)}
		},
		"no path": func(f *homesFake) { f.answer[info] = reply{out: []byte(`{"state": "complete"}`)} },
		"something after it": func(f *homesFake) {
			f.answer[info] = reply{out: []byte(`{"path": "/volumes/billet/` + name + `/` + homeIncarnation + `"} {}`)}
		},
	} {
		f := newHomesFake()
		setup(f)

		if got, err := newTestHomes(t, f).Incarnation(t.Context(), homeOwner); err == nil || got != "" {
			t.Errorf("%s: Incarnation = %q, %v; want could-not-tell", what, got, err)
		}
	}
}

// A REMOVAL IS ASKED ONLY OF THE INCARNATION IT NAMES (#2278): a home made again under the name is a home given
// since, a home there for a removal that names none is not one it can say it was asked for, and a home absent is
// proved gone; none of these asks the cluster to remove anything.
func TestARemovalIsAskedOnlyOfTheIncarnationItNames(t *testing.T) {
	t.Parallel()

	const since = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"

	name := newTestHomes(t, newHomesFake()).Name(homeOwner)
	rm := "fs subvolume rm homes " + name + " --group_name billet"

	for what, c := range map[string]struct {
		incarnation string
		absent      bool
		want        error
	}{
		"a home given since":           {incarnation: since, want: ErrHomeGivenSince},
		"a home there, bound to none":  {incarnation: "", want: ErrRemovalUnbound},
		"a home absent, bound to none": {incarnation: "", absent: true},
		"a home absent":                {incarnation: homeIncarnation, absent: true},
	} {
		f := newHomesFake()
		f.removed[name] = c.absent

		err := newTestHomes(t, f).Remove(t.Context(), homeOwner, HomeState{Incarnation: c.incarnation}, testRemoval, readyNow)

		switch {
		case c.want == nil && err != nil:
			t.Errorf("%s: Remove = %v; want the home proved gone", what, err)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%s: Remove = %v; want %v", what, err, c.want)
		}

		if slices.Contains(f.commands(), rm) {
			t.Errorf("%s: the cluster was asked to remove the home: %v", what, f.commands())
		}
	}

	// A WORD THAT IS NO INCARNATION ASKS NOTHING AT ALL.
	f := newHomesFake()
	if err := newTestHomes(t, f).Remove(t.Context(), homeOwner, HomeState{Incarnation: "fsap-0123456789abcdef0"}, testRemoval, readyNow); err == nil ||
		len(f.commands()) != 0 {
		t.Errorf("a removal naming no incarnation's spelling answered %v after %v", err, f.commands())
	}
}

// READY IS ASKED LAST (#2278): after the home's incarnation is read and matched, before `rm` is sent, and a ready
// that refuses sends nothing.
func TestARemovalAsksReadyAfterItsReadAndBeforeItsRemoval(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	h := newTestHomes(t, f)
	name := h.Name(homeOwner)
	info := "fs subvolume info homes " + name + " --group_name billet"
	rm := "fs subvolume rm homes " + name + " --group_name billet"

	var before []string

	refused := errors.New("the run no longer holds the removal")

	err := h.Remove(t.Context(), homeOwner, HomeState{Incarnation: homeIncarnation}, testRemoval,
		func(context.Context) (context.Context, context.CancelFunc, error) {
			before = f.commands()

			return nil, nil, refused
		})
	if !errors.Is(err, refused) || slices.Contains(f.commands(), rm) {
		t.Fatalf("a removal ready refused: %v after %v; want the refusal, nothing removed", err, f.commands())
	}

	if !slices.Contains(before, info) {
		t.Fatalf("ready was asked after %v; want it after the home's info", before)
	}

	// A HOME READ ABSENT IS ANSWERED ABSENT ONLY ON READY'S WORD TOO.
	absent := newHomesFake()
	absent.removed[name] = true

	if err := newTestHomes(t, absent).Remove(t.Context(), homeOwner, HomeState{Incarnation: homeIncarnation}, testRemoval,
		func(context.Context) (context.Context, context.CancelFunc, error) {
			return nil, nil, refused
		}); !errors.Is(err, refused) {
		t.Fatalf("an absent home whose ready refused answered %v; want the refusal", err)
	}

	// AND A READY THAT LETS IT GO HAS IT SENT UNDER THE CONTEXT IT ANSWERS.
	type key struct{}

	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()

	sent := &ctxRecorder{homesFake: f}

	h, err = NewHomes(homesConfig(), homesDeployment, withHomesRunner(sent.run))
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Remove(t.Context(), homeOwner, HomeState{Incarnation: homeIncarnation}, testRemoval,
		func(ctx context.Context) (context.Context, context.CancelFunc, error) {
			return context.WithValue(ctx, key{}, "ready"), func() {}, nil
		}); err != nil {
		t.Fatalf("a removal ready let go: %v", err)
	}

	if sent.rmCtx == nil || sent.rmCtx.Value(key{}) != "ready" {
		t.Fatal("the removal was not sent under the context ready answered")
	}
}

// ctxRecorder is a homes fake that keeps the context `rm` was sent under.
type ctxRecorder struct {
	*homesFake
	rmCtx context.Context
}

func (r *ctxRecorder) run(ctx context.Context, name string, args []string) ([]byte, error) {
	if slices.Contains(args, "rm") {
		r.rmCtx = ctx
	}

	return r.homesFake.run(ctx, name, args)
}

// A REMOVAL WHOSE READ COULD NOT BE TOLD ASKS NOTHING (#2278): a group or a home unread, or an answer that is not a
// home's, is could-not-tell at the removal too, never the home's absence nor either refusal of an incarnation, and
// neither ready nor the cluster's removal is asked.
func TestARemovalWhoseReadCouldNotBeToldAsksNothing(t *testing.T) {
	t.Parallel()

	name := newTestHomes(t, newHomesFake()).Name(homeOwner)
	info := "fs subvolume info homes " + name + " --group_name billet"
	rm := "fs subvolume rm homes " + name + " --group_name billet"

	for what, setup := range map[string]func(*homesFake){
		"the group unread": func(f *homesFake) {
			f.answer["fs subvolumegroup getpath homes billet"] = reply{err: errors.New("signal: killed")}
		},
		"the group answered as another's": func(f *homesFake) {
			f.answer["fs subvolumegroup getpath homes billet"] = reply{out: []byte("\n/volumes/other\n")}
		},
		"the home unread":     func(f *homesFake) { f.answer[info] = reply{err: errors.New("signal: killed")} },
		"an answer not JSON":  func(f *homesFake) { f.answer[info] = reply{out: []byte("{")} },
		"a path not a home's": func(f *homesFake) { f.answer[info] = reply{out: []byte(`{"path": "/volumes/x"}`)} },
	} {
		f := newHomesFake()
		setup(f)

		readies := 0

		err := newTestHomes(t, f).Remove(t.Context(), homeOwner, HomeState{Incarnation: homeIncarnation}, testRemoval,
			func(ctx context.Context) (context.Context, context.CancelFunc, error) {
				readies++

				return ctx, func() {}, nil
			})

		if err == nil || errors.Is(err, ErrHomeGivenSince) || errors.Is(err, ErrRemovalUnbound) || readies != 0 ||
			slices.Contains(f.commands(), rm) {
			t.Errorf("%s: Remove = %v after %d readies and %v; want could-not-tell, nothing asked", what, err, readies,
				f.commands())
		}
	}
}

// A HOME MADE AGAIN BETWEEN ITS READ AND ITS REMOVAL IS READ AGAIN, NEVER REMEMBERED (#2278): incarnation A read,
// the home then the cluster's B, a removal of A refuses as a home given since, asking neither ready nor the
// cluster's removal, and B is read there after it.
func TestARemovalReadsTheHomeAgainNeverRemembersIt(t *testing.T) {
	t.Parallel()

	const since = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"

	f := newHomesFake()
	h := newTestHomes(t, f)
	rm := "fs subvolume rm homes " + h.Name(homeOwner) + " --group_name billet"

	first, err := h.Incarnation(t.Context(), homeOwner)
	if err != nil || first != homeIncarnation {
		t.Fatalf("the first read: %q, %v", first, err)
	}

	f.mu.Lock()
	f.incarnation = since
	f.mu.Unlock()

	readies := 0

	err = h.Remove(t.Context(), homeOwner, HomeState{Incarnation: first}, testRemoval, func(ctx context.Context) (context.Context, context.CancelFunc, error) {
		readies++

		return ctx, func() {}, nil
	})
	if !errors.Is(err, ErrHomeGivenSince) || readies != 0 || slices.Contains(f.commands(), rm) {
		t.Fatalf("a removal of the incarnation read before: %v after %d readies and %v; want a home given since, "+
			"nothing asked", err, readies, f.commands())
	}

	if now, err := h.Incarnation(t.Context(), homeOwner); err != nil || now != since {
		t.Fatalf("after the refused removal the home reads %q, %v; want %s", now, err, since)
	}
}

// A REMOVAL'S PROOF READS THE GROUP AGAIN (#2278): after `rm`, the home's absence is proved only from a group read
// there again; one that answers another group's path then proves nothing, whatever the home's info answers.
func TestARemovalsProofReadsTheGroupAgain(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	h := newTestHomes(t, f)
	name := h.Name(homeOwner)
	rm := "fs subvolume rm homes " + name + " --group_name billet"
	getpath := "fs subvolumegroup getpath homes billet"

	readies := 0

	// AT THE SECOND READY, just before `rm`, so the group's answer changes only for the proof after it.
	err := h.Remove(t.Context(), homeOwner, HomeState{Incarnation: homeIncarnation}, testRemoval,
		func(ctx context.Context) (context.Context, context.CancelFunc, error) {
			readies++

			if readies == 2 {
				f.mu.Lock()
				f.answer[getpath] = reply{out: []byte("\n/volumes/other\n")}
				f.mu.Unlock()
			}

			return ctx, func() {}, nil
		})

	cmds := f.commands()
	i := slices.Index(cmds, rm)

	if err == nil || i < 0 || !slices.Contains(cmds[i:], getpath) {
		t.Fatalf("a removal whose group answered another's path after it: %v after %v; want its rm sent, the group "+
			"read again, and its absence not proved", err, cmds)
	}
}

// removeAsked runs h's removal of f's guarded home, admitted as it reads now, and answers the commands it asked
// and its error.
func removeAsked(t *testing.T, f *homesFake, h *Homes) ([]string, error) {
	t.Helper()

	admitted, err := h.State(t.Context(), homeOwner)
	if err != nil {
		t.Fatal(err)
	}

	before := len(f.commands())
	err = h.Remove(t.Context(), homeOwner, admitted, testRemoval, readyNow)

	return f.commands()[before:], err
}

// A HOME THE CLUSTER LISTS A KEY OF IS NEVER REMOVED: `rm` would leave the key's entity, holding its namespace's
// objects once a home is made again under the name. Its keys are read once it is marked, so no start authorizes one
// after, and before its guard goes, so the home a refusal leaves is guarded as it was.
func TestAHomeTheClusterListsAKeyOfIsNotRemoved(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)
	entity := h.Entity(name, "0123456789abcdef0123456789abcdef")
	f.keys[name] = []string{entity}

	commands, err := removeAsked(t, f, h)

	mark := indexOf(commands, "fs subvolume metadata set homes "+name+" billet-removing-")
	listed := slices.Index(commands, "fs subvolume authorized_list homes "+name+" --group_name billet")

	switch {
	case !errors.Is(err, ErrHomeHoldsKeys) || !strings.Contains(err.Error(), "client."+entity):
		t.Errorf("Remove = %v; want ErrHomeHoldsKeys naming client.%s", err, entity)
	case mark < 0 || listed <= mark:
		t.Errorf("the keys were listed at %d, the mark at %d; want them listed after it:\n%s", listed, mark,
			strings.Join(commands, "\n"))
	case indexOf(commands, "fs subvolume snapshot rm") >= 0 || indexOf(commands, "fs subvolume rm") >= 0:
		t.Errorf("something was deleted beside a key:\n%s", strings.Join(commands, "\n"))
	case f.isRemoved(name) || !slices.Contains(f.snapshots[name], guardName(homeIncarnation)):
		t.Error("the home or its guard is gone")
	}

	// AND ONCE THE KEY IS REVOKED, the same removal goes on.
	f.keys[name] = nil

	if _, err := removeAsked(t, f, h); err != nil || !f.isRemoved(name) {
		t.Errorf("once its key was revoked: %v, removed %v; want it removed", err, f.isRemoved(name))
	}
}

// A HOME'S KEYS ARE READ STRICTLY: an answer that is not one list of objects of one auth id each is could-not-tell,
// never none, and an identity refused the listing is told its removal is unavailable; either way nothing is deleted.
func TestAHomesKeysAreReadStrictly(t *testing.T) {
	t.Parallel()

	const (
		failed  = "could not tell whether the home"
		garbled = "were not listed as `authorized_list` lists them"
	)

	for what, a := range map[string]struct {
		r    reply
		want string
	}{
		"refused by the caps": {r: reply{err: cacheExitError{code: exitEACCES, message: "exit status 13"}},
			want: "`fs subvolume authorized_list` is refused"},
		"a failure":            {r: reply{err: cacheExitError{code: 110, message: "exit status 110"}}, want: failed},
		"a subvolume gone":     {r: reply{err: cacheExitError{code: exitENOENT, message: "exit status 2"}}, want: failed},
		"null":                 {r: reply{out: []byte("\nnull\n")}, want: garbled},
		"an object":            {r: reply{out: []byte("\n{}\n")}, want: garbled},
		"nothing":              {r: reply{out: []byte("")}, want: garbled},
		"an entry of two":      {r: reply{out: []byte(`[{"a": "rw", "b": "r"}]`)}, want: garbled},
		"an entry of none":     {r: reply{out: []byte(`[{}]`)}, want: garbled},
		"two lists":            {r: reply{out: []byte("[]\n[]")}, want: garbled},
		"a level that is null": {r: reply{out: []byte(`[{"a": null}]`)}, want: garbled},
		"an id named twice":    {r: reply{out: []byte(`[{"a": "rw", "a": "r"}]`)}, want: garbled},
		"a list in an entry":   {r: reply{out: []byte(`[["a", "rw"]]`)}, want: garbled},
		"a byte no character":  {r: reply{out: []byte("[{\"a\": \"r\xffw\"}]")}, want: garbled},
		"a number past float":  {r: reply{out: []byte(`[{"a": 1e999}]`)}, want: garbled},
		"a long entry":         {r: reply{out: []byte(`[{"a": [0, 0, 0, 0, 0, 0]}]`)}, want: garbled},
		"a level not a word":   {r: reply{out: []byte(`[{"a": 1}]`)}, want: garbled},
	} {
		f, h, name := guardedHome(t)
		f.answer["fs subvolume authorized_list homes "+name] = a.r

		commands, err := removeAsked(t, f, h)

		switch {
		case indexOf(commands, "fs subvolume authorized_list homes "+name) < 0:
			t.Errorf("%s: the keys were never listed:\n%s", what, strings.Join(commands, "\n"))
		case err == nil || !strings.Contains(err.Error(), a.want) || errors.Is(err, ErrHomeHoldsKeys):
			t.Errorf("%s: Remove = %v; want it refused saying %q, and not as keys it read", what, err, a.want)
		case (what == "refused by the caps") != errors.Is(err, ErrRemovalUnavailable):
			t.Errorf("%s: Remove = %v; only a refusal of the caps is ErrRemovalUnavailable", what, err)
		case indexOf(commands, "fs subvolume snapshot rm") >= 0 || indexOf(commands, "fs subvolume rm") >= 0:
			t.Errorf("%s: something was deleted:\n%s", what, strings.Join(commands, "\n"))
		}
	}
}

// A REFUSAL NAMES AT MOST maxListedKeys OF A HOME'S KEYS, AND NONE BILLET DOES NOT SPELL: the listing is the cluster's,
// and an id an administrator made may hold anything.
func TestARefusalNamesAHomesKeysBounded(t *testing.T) {
	t.Parallel()

	f, h, name := guardedHome(t)
	for i := range 11 {
		f.keys[name] = append(f.keys[name], fmt.Sprintf("billet-home-homes-billet-%s-%032x", name, i))
	}

	// SORTED FIRST, these are what the refusal names: a valid start with a newline after it, the longest name it
	// spells, one past it, and an empty one, beside a name it spells.
	longest := "a" + strings.Repeat("b", 127)
	f.keys[name] = append(f.keys[name][:7], "", "a\nb", longest, longest+"b")
	slices.Sort(f.keys[name])

	_, err := removeAsked(t, f, h)
	if !errors.Is(err, ErrHomeHoldsKeys) {
		t.Fatalf("Remove = %v; want ErrHomeHoldsKeys", err)
	}

	msg := err.Error()
	if strings.Contains(msg, "a\nb") || !strings.Contains(msg, "client."+longest+",") ||
		strings.Contains(msg, longest+"b") || strings.Count(msg, "a name billet does not make") != 3 ||
		!strings.Contains(msg, "and 3 more") || !strings.Contains(msg, "has 11") || strings.Count(msg, "client.") != 8 {
		t.Errorf("a refusal of 11 keys reads %q; want 8 named, the three it does not spell replaced, and 3 more", msg)
	}
}

// EVERY HOME IS REFUSED BESIDE A KEY, guarded or not: a home made before guards, and a guarded home whose run resumes
// with its guard deleted under its own mark, each listed after the mark, nothing deleted.
func TestEveryHomeIsRefusedBesideAKey(t *testing.T) {
	t.Parallel()

	for what, setup := range map[string]func(t *testing.T) (*homesFake, *Homes, string){
		"a home made before guards": func(t *testing.T) (*homesFake, *Homes, string) {
			t.Helper()

			f := newHomesFake()
			h := newTestHomes(t, f)
			name := h.Name(homeOwner)

			return f, h, name
		},
		"a guarded home resumed, its guard gone under its mark": func(t *testing.T) (*homesFake, *Homes, string) {
			t.Helper()

			f, h, name := guardedHome(t)
			admitted := mustState(t, h)
			f.mark(name, homeIncarnation, testRemoval, admitted.Generation)
			f.snapshots[name] = nil

			return f, h, name
		},
	} {
		f, h, name := setup(t)
		admitted := mustState(t, h)

		if what == "a guarded home resumed, its guard gone under its mark" {
			admitted.Guarded = true
		}

		f.keys[name] = []string{h.Entity(name, "0123456789abcdef0123456789abcdef")}
		before := len(f.commands())
		err := h.Remove(t.Context(), homeOwner, admitted, testRemoval, readyNow)
		commands := f.commands()[before:]

		mark := indexOf(commands, "fs subvolume metadata set homes "+name+" billet-removing-")
		listed := slices.Index(commands, "fs subvolume authorized_list homes "+name+" --group_name billet")

		switch {
		case !errors.Is(err, ErrHomeHoldsKeys):
			t.Errorf("%s: Remove = %v; want ErrHomeHoldsKeys", what, err)
		case mark < 0 || listed <= mark:
			t.Errorf("%s: listed at %d, marked at %d:\n%s", what, listed, mark, strings.Join(commands, "\n"))
		case indexOf(commands, "fs subvolume snapshot rm") >= 0 || indexOf(commands, "fs subvolume rm") >= 0:
			t.Errorf("%s: something was deleted:\n%s", what, strings.Join(commands, "\n"))
		}
	}
}

// A PROBE'S LISTING IS ITS GROUP'S: the removal probe asks `authorized_list` of a name no home has in the homes'
// own group, and of nothing else.
func TestTheRemovalProbeListsKeysInItsGroup(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	f.group = "billety"

	cfg := homesConfig()
	cfg.Group = "billety"

	h, err := NewHomes(cfg, homesDeployment, withHomesRunner(f.run))
	if err != nil {
		t.Fatalf("NewHomes: %v", err)
	}

	if err := h.RemovalAvailable(t.Context()); err != nil {
		t.Fatalf("RemovalAvailable: %v", err)
	}

	var listings []string

	for _, c := range f.commands() {
		if strings.HasPrefix(c, "fs subvolume authorized_list ") {
			listings = append(listings, c)
		}
	}

	if want := "fs subvolume authorized_list homes " + removalProbeName + " --group_name billety"; len(listings) != 1 ||
		listings[0] != want {
		t.Errorf("the probe listed %v; want exactly %q", listings, want)
	}
}

// A HOME'S NAMESPACE IS ITS GROUP'S AND ITS NAME'S, the one Ensure holds a home's info to, which every incarnation of
// the home shares (measured on 20.2.3, 2026-12-20).
func TestAHomesNamespaceIsItsGroupsAndItsNames(t *testing.T) {
	t.Parallel()

	h := newTestHomes(t, newHomesFake())
	if got, want := h.Namespace(homeOwner), "fsvolumens__billet_"+h.Name(homeOwner); got != want {
		t.Errorf("Namespace = %q; want %q", got, want)
	}
}

// A HOME'S KEYS ARE LISTED IN ITS OWN GROUP: a deployment whose homes are in another group than the default lists
// that group's home, and the keys it holds refuse.
func TestAHomesKeysAreListedInItsGroup(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	f.group = "billety"

	cfg := homesConfig()
	cfg.Group = "billety"

	h, err := NewHomes(cfg, homesDeployment, withHomesRunner(f.run))
	if err != nil {
		t.Fatalf("NewHomes: %v", err)
	}

	name := h.Name(homeOwner)
	f.keys[name] = []string{"billet-home-homes-billety-" + name + "-" + homeCompute}

	if err := h.holdsNoKey(t.Context(), name); !errors.Is(err, ErrHomeHoldsKeys) {
		t.Errorf("a home of group billety holding a key: %v; want ErrHomeHoldsKeys", err)
	}

	f.keys[name] = nil

	if err := h.holdsNoKey(t.Context(), name); err != nil {
		t.Errorf("a home of group billety holding none: %v", err)
	}
}
