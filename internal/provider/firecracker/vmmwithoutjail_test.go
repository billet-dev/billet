package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/provider"
)

// cgroupSaying makes dir a cgroup whose cgroup.events reads events, none written where it is empty.
func cgroupSaying(t *testing.T, dir, events string) {
	t.Helper()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if events == "" {
		return
	}

	if err := os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte(events), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A MISSING JAIL IS NO MISSING VMM (#1212): a find and a destroy of a name with no jail answer it gone
// only where no cgroup of exactly that name, under any executable's directory, holds a process; a
// hierarchy that cannot say is could-not-tell.
func TestAMissingJailIsAVMMGoneOnlyOnItsCgroupsWord(t *testing.T) {
	t.Parallel()

	const populated, empty = "populated 1\nfrozen 0\n", "populated 0\nfrozen 0\n"

	cases := map[string]struct {
		// stage makes the hierarchy at root.
		stage func(t *testing.T, h *harness, root string)
		// says is what the refusal says; empty is gone.
		says    string
		without bool
	}{
		// AFTER A BOOT the hierarchy is there and holds nothing of any VMM.
		"nothing by any name": {},
		"an emptied cgroup": {stage: func(t *testing.T, h *harness, root string) {
			t.Helper()
			cgroupSaying(t, filepath.Join(root, h.p.execName, theInstance), empty)
		}},
		"a longer name that begins as it does": {stage: func(t *testing.T, h *harness, root string) {
			t.Helper()
			cgroupSaying(t, filepath.Join(root, h.p.execName, theInstance+"0"), populated)
		}},
		"its name under something that is no jailer's": {stage: func(t *testing.T, _ *harness, root string) {
			t.Helper()
			cgroupSaying(t, filepath.Join(root, "system.slice", theInstance), populated)
		}},
		"a process": {without: true, says: "still holds a process", stage: func(t *testing.T, h *harness, root string) {
			t.Helper()
			cgroupSaying(t, filepath.Join(root, h.p.execName, theInstance), populated)
		}},
		// THE CHROOT BASE IS GONE WITH IT, so only the hierarchy still names an older binary.
		"a process under an older binary's directory": {without: true, says: "still holds a process",
			stage: func(t *testing.T, h *harness, root string) {
				t.Helper()
				cgroupSaying(t, filepath.Join(root, h.p.execName, theInstance), empty)
				cgroupSaying(t, filepath.Join(root, "firecracker-v0.0.1", theInstance), populated)

				if err := os.RemoveAll(h.p.cfg.ChrootBase); err != nil {
					t.Fatal(err)
				}
			}},
		"a cgroup with no events": {says: "could not be told", stage: func(t *testing.T, h *harness, root string) {
			t.Helper()
			cgroupSaying(t, filepath.Join(root, h.p.execName, theInstance), "")
		}},
		"events that say nothing": {says: "could not be told", stage: func(t *testing.T, h *harness, root string) {
			t.Helper()
			cgroupSaying(t, filepath.Join(root, h.p.execName, theInstance), "frozen 0\n")
		}},
		"no cgroup v2 hierarchy": {says: "could not be told", stage: func(t *testing.T, h *harness, _ string) {
			t.Helper()

			if err := os.WriteFile(h.p.procMountInfoPath, []byte("30 23 0:26 / /sys/fs/cgroup rw - cgroup cgroup rw,cpu\n"),
				0o600); err != nil {
				t.Fatal(err)
			}
		}},
		"a hierarchy that is not there": {says: "could not be told", stage: func(t *testing.T, _ *harness, root string) {
			t.Helper()

			if err := os.RemoveAll(root); err != nil {
				t.Fatal(err)
			}
		}},
		"another namespace's hierarchy": {says: "could not be told", stage: func(t *testing.T, h *harness, _ string) {
			t.Helper()
			h.p.cgroupNS = func(string) (string, error) { return "cgroup:[4026532000]", nil }
		}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.p.cgroupStateFn = h.p.cgroupStateOf

			if tc.stage != nil {
				tc.stage(t, h, cgroupBaseOf(t, h))
			}

			inst, found, err := h.p.Find(t.Context(), theInstance)
			judge := func(what string, err error) {
				t.Helper()

				switch {
				case tc.says == "" && err != nil:
					t.Errorf("%s = %v, want it gone", what, err)
				case tc.says != "" && (err == nil || !strings.Contains(err.Error(), tc.says)):
					t.Errorf("%s = %v, want an error saying %q", what, err, tc.says)
				case errors.Is(err, ErrVMMWithoutJail) != tc.without || errors.Is(err, provider.ErrMayRun) != tc.without:
					t.Errorf("%s = %v, a VMM without its jail: want %t", what, err, tc.without)
				}
			}

			judge("Find", err)

			if found || inst != nil {
				t.Errorf("Find found %+v, %t, with no jail", inst, found)
			}

			teardown, err := h.p.Destroy(t.Context(), theInstance)
			judge("Destroy", err)

			if want := tc.says == ""; (teardown == provider.TeardownStopped) != want {
				t.Errorf("Destroy answered %v, want stopped: %t", teardown, want)
			}
		})
	}
}

// THE CHECK LISTS EXACTLY THE VMMS THAT RUN WITHOUT A JAIL: not one with its jail, one whose cgroup is
// emptied, or a cgroup that is no instance's; and a cgroup it cannot read is no short list.
func TestVMMsWithoutAJailAreListed(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.cgroupStateFn = h.p.cgroupStateOf
	root := cgroupBaseOf(t, h)

	at := func(exec, id string) string { return filepath.Join(root, exec, id) }
	jailed, emptied, stray, old := provider.InstanceName(strings.Repeat("a", 32)),
		provider.InstanceName(strings.Repeat("b", 32)), provider.InstanceName(strings.Repeat("c", 32)),
		provider.InstanceName(strings.Repeat("d", 32))

	if got, err := h.p.VMMsWithoutJail(); err != nil || len(got) != 0 {
		t.Fatalf("a host that ran none = %v, %v", got, err)
	}

	cgroupSaying(t, at(h.p.execName, jailed), "populated 1\n")
	cgroupSaying(t, at(h.p.execName, emptied), "populated 0\n")
	cgroupSaying(t, at(h.p.execName, stray), "populated 1\n")
	cgroupSaying(t, at("firecracker-v0.0.1", old), "populated 1\n")
	cgroupSaying(t, at(h.p.execName, "somebody-elses"), "populated 1\n")

	if err := os.MkdirAll(h.p.jailFor(jailed).dir(), 0o700); err != nil {
		t.Fatal(err)
	}

	got, err := h.p.VMMsWithoutJail()
	slices.Sort(got)

	want := []string{at(h.p.execName, stray), at("firecracker-v0.0.1", old)}
	slices.Sort(want)

	if err != nil || !slices.Equal(got, want) {
		t.Errorf("VMMsWithoutJail = %v, %v; want %v", got, err, want)
	}

	if err := os.Remove(filepath.Join(at(h.p.execName, emptied), "cgroup.events")); err != nil {
		t.Fatal(err)
	}

	if got, err := h.p.VMMsWithoutJail(); err == nil {
		t.Errorf("a cgroup that could not be read was listed %v", got)
	}
}

// A LAUNCH OR A TEARDOWN UNDER WAY IS NO VMM WITHOUT ITS JAIL: a cgroup that fills or empties around the
// look for its jail is not listed.
func TestAVMMStartingOrEndingIsNotListedWithoutItsJail(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		states   []cgroupState
		makeJail bool
	}{
		// EMPTY, THEN ITS VMM: its jail was made between, after the look for it.
		"starting": {states: []cgroupState{cgroupEmpty, cgroupPopulated}},
		// ITS JAIL MADE by the time its cgroup is seen to hold it.
		"started": {states: []cgroupState{cgroupPopulated, cgroupPopulated}, makeJail: true},
		"ending":  {states: []cgroupState{cgroupPopulated, cgroupEmpty}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			cgroupSaying(t, filepath.Join(cgroupBaseOf(t, h), h.p.execName, theInstance), "")

			reads := 0
			h.p.cgroupStateFn = func(j jail) (cgroupState, error) {
				state := c.states[min(reads, 1)]
				reads++

				if c.makeJail {
					return state, os.MkdirAll(j.dir(), 0o700)
				}

				return state, nil
			}

			if got, err := h.p.VMMsWithoutJail(); err != nil || len(got) != 0 || reads == 0 {
				t.Errorf("VMMsWithoutJail = %v, %v after %d reads, want none", got, err, reads)
			}
		})
	}
}

// ONE VMM WITH NO JAIL FAILS NO LIST (#2574): the rest of the host is listed beside it, nothing it holds is
// cleaned up while its process is not proved ended, and a later List cleans it up once it is.
func TestAVMMWithoutItsJailLeavesTheListWhole(t *testing.T) {
	t.Parallel()

	for name, events := range map[string]string{
		"its process runs":          "populated 1\nfrozen 0\n",
		"its cgroup cannot be told": "frozen 0\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// theInstance RUNS WITH ITS JAIL, and gone is one whose jail was taken from under it.
			const gone = "billet-ffffffffffffffffffffffffffffffff"

			h := newHarness(t)
			h.launch(t)

			before := len(h.disk.discards())
			h.p.cgroupStateFn = func(j jail) (cgroupState, error) {
				if j.id == gone {
					return h.p.cgroupStateOf(j)
				}

				return h.cgroupState(j)
			}

			if err := h.p.writeLifecycleOwner(gone); err != nil {
				t.Fatalf("stage lifecycle authority: %v", err)
			}

			cgroup := filepath.Join(cgroupBaseOf(t, h), h.p.execName, gone)
			cgroupSaying(t, cgroup, events)

			var removed []string
			h.p.removeCgroupFn = func(j jail) error {
				removed = append(removed, j.id)

				return nil
			}

			instances, err := h.p.List(t.Context())
			if len(instances) != 1 || instances[0].Name != theInstance {
				t.Fatalf("List = %v, %v, want the host's other microVM", instances, err)
			}

			// AND SAID, in an error a caller that does not ask for it reads as a failed List.
			unproved, failed := provider.SplitUnproved(err)
			if err == nil || failed != nil || len(unproved) != 1 || unproved[gone] == nil ||
				strings.HasPrefix(events, "populated 1") && !strings.Contains(err.Error(), filepath.Join(cgroup, "cgroup.kill")) {
				t.Fatalf("List answers %v, want %s said not proved ended", err, gone)
			}

			if len(removed) != 0 || len(h.disk.discards()) != before {
				t.Errorf("a List cleaned up %v and discarded %v of a VMM not proved ended", removed, h.disk.discards())
			}

			if _, err := os.Stat(h.p.lifecycleFile(gone)); err != nil {
				t.Errorf("its lifecycle record went with its VMM not proved ended: %v", err)
			}

			cgroupSaying(t, cgroup, "populated 0\nfrozen 0\n")

			if instances, err := h.p.List(t.Context()); err != nil || len(instances) != 1 {
				t.Fatalf("List once it ended = %v, %v", instances, err)
			}

			if _, err := os.Stat(h.p.lifecycleFile(gone)); !errors.Is(err, os.ErrNotExist) || len(removed) != 1 {
				t.Errorf("once it ended its record reads %v and %v were cleaned up, want both done", err, removed)
			}
		})
	}
}
