package ceph

import (
	"errors"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/agentauth"
)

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

	if err := h.Remove(t.Context(), homeOwner); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	cmds := f.commands()
	if i := slices.Index(cmds, rm); i < 0 || !slices.Contains(cmds[i:], "fs subvolume info homes "+name+
		" --group_name billet") {
		t.Fatalf("Remove ran %v; want %q, then the subvolume read absent", cmds, rm)
	}

	// ALREADY GONE IS REMOVED, on the same proof.
	gone := newHomesFake()
	gone.answer[rm] = reply{err: cacheExitError{code: exitENOENT, message: "Error ENOENT"}}
	gone.removed[name] = true

	if err := newTestHomes(t, gone).Remove(t.Context(), homeOwner); err != nil {
		t.Fatalf("a home already gone answered %v", err)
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

		err := newTestHomes(t, f).Remove(t.Context(), homeOwner)
		if err == nil {
			t.Errorf("%s: reported the home removed", what)
		}

		if (what == "no cap") != errors.Is(err, ErrRemovalUnavailable) {
			t.Errorf("%s: answered %v", what, err)
		}
	}

	if err := h.Remove(t.Context(), agentauth.Owner{}); err == nil {
		t.Error("an owner who is not GitHub's ids was removed")
	}
}
