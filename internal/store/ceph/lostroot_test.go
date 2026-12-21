package ceph

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

const testLostCompute = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// lostRoot puts a lost compute's root in the fake's pool, holding snaps and stamped with meta.
func (f *suspendFake) lostRoot(meta map[string]string, snaps ...string) string {
	name := "billet-" + testLostCompute
	if meta == nil {
		meta = map[string]string{}
	}

	f.images[name] = &suspendImage{name: name, id: "lost", meta: meta, snaps: snaps,
		parent: "billet-cache/" + testGoldenDisk + "@g20261201000000"}

	return name
}

// changed is the calls that change the pool: a refusal is before the first.
func (f *suspendFake) changed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []string

	for _, args := range f.calls {
		words, _ := fakeArgs(args)
		if line := strings.Join(words, " "); strings.HasPrefix(line, "snap rm") || strings.HasPrefix(line, "trash mv") ||
			strings.HasPrefix(line, "image-meta remove") {
			out = append(out, line)
		}
	}

	return out
}

// A LOST ROOT GOES, ITS FINISHED SUSPENSION FIRST, AND IS PROVED GONE (#2336); one already gone is success, so an ask
// whose answer was lost is asked again.
func TestALostRootIsDiscardedWithTheSuspensionsNamed(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	name := f.lostRoot(map[string]string{suspendedDeploymentKey: testDeployment, suspendedGenerationKey: testSuspension,
		suspendedWorkspaceKey: testWorkspaceID}, testSuspension)

	// WHAT IT ENDS: the suspension could not be discarded while this root carried it.
	if err := c.DiscardSuspended(t.Context(), testSuspension, testDeployment, testWorkspaceID); err == nil ||
		!strings.Contains(err.Error(), "is carried by "+name) {
		t.Fatalf("the suspension's discard beside the lost root = %v, want it carried", err)
	}

	for range 2 {
		if err := c.DiscardLostRoot(t.Context(), testLostCompute, testDeployment, []string{testSuspension}); err != nil {
			t.Fatalf("DiscardLostRoot: %v", err)
		}
	}

	if f.images[name] != nil || len(f.trash) != 1 {
		t.Fatalf("the pool holds %v and the trash %v, want the root in the trash", f.images[name], f.trash)
	}

	for _, e := range f.trash {
		if len(e.snaps) != 0 {
			t.Errorf("the trash holds the root with the snapshots %v, which it would keep for ever", e.snaps)
		}
	}

	if err := c.DiscardSuspended(t.Context(), testSuspension, testDeployment, testWorkspaceID); err != nil {
		t.Errorf("the suspension's discard once the root is gone = %v, want it done", err)
	}
}

// EVERY REFUSAL IS BEFORE THE FIRST REMOVAL, AND WHAT CANNOT BE READ REFUSES (#2336).
func TestALostRootStillWantedIsLeftWhole(t *testing.T) {
	t.Parallel()

	const other = "cccccccccccccccccccccccccccccccc"

	unread := errors.New("rbd: the command timed out")

	for _, tc := range []struct {
		name  string
		set   func(*suspendFake, string)
		snaps []string
		meta  map[string]string
		want  string
	}{
		{name: "a watcher", set: func(f *suspendFake, n string) { f.watched[n] = true }, want: "is open by"},
		{name: "watchers unread", set: func(f *suspendFake, _ string) { f.failAlways = map[string]error{"status": unread} },
			want: "could not tell whether anything has"},
		{name: "a clone", set: func(f *suspendFake, n string) {
			f.images["billet-child"] = &suspendImage{name: "billet-child", id: "ch", meta: map[string]string{},
				parent: "billet-cache/" + n + "@" + testSuspension}
		}, snaps: []string{testSuspension}, want: `is read by its clones "billet-cache/billet-child"`},
		{name: "a clone in the trash", set: func(f *suspendFake, n string) {
			f.trash["ch"] = &suspendImage{name: "billet-child", id: "ch", meta: map[string]string{},
				parent: "billet-cache/" + n + "@" + testSuspension}
		}, snaps: []string{testSuspension}, want: `is read by its clones "billet-cache/billet-child"`},
		{name: "clones unread", set: func(f *suspendFake, _ string) { f.failAlways = map[string]error{"children": unread} },
			want: "could not tell whether anything was cloned"},
		{name: "a snapshot nobody named", snaps: []string{testSuspension, "g20261220000000"},
			want: `holds the snapshot(s) "g20261220000000"`},
		{name: "snapshots unread", set: func(f *suspendFake, _ string) { f.failAlways = map[string]error{"snap ls": unread} },
			want: "list the snapshots of the lost root"},
		{name: "another deployment's stamp", meta: map[string]string{suspendedDeploymentKey: "dep-b"},
			want: `carries a suspension of deployment "dep-b"`},
		{name: "a stamp of a suspension nobody named", meta: map[string]string{suspendedGenerationKey: other},
			want: `carries the suspension "` + other},
		{name: "its stamp unread", set: func(f *suspendFake, _ string) {
			f.failAlways = map[string]error{"image-meta list": unread}
		}, want: "read what suspension the lost root"},
		{name: "the pool unread", set: func(f *suspendFake, _ string) { f.failAlways = map[string]error{"ls": unread} },
			want: "could not tell whether the lost root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newSuspendFake(t)
			c := suspendClient(t, f)
			name := f.lostRoot(tc.meta, tc.snaps...)

			if tc.set != nil {
				tc.set(f, name)
			}

			err := c.DiscardLostRoot(t.Context(), testLostCompute, testDeployment, []string{testSuspension})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("DiscardLostRoot = %v, want a refusal saying %q", err, tc.want)
			}

			if img := f.images[name]; img == nil || !slices.Equal(img.snaps, tc.snaps) || len(f.changed()) != 0 {
				t.Errorf("the refused root is %+v after %v, want nothing changed", img, f.changed())
			}
		})
	}
}

// A WATCHER THAT CAME WHILE ITS SNAPSHOTS WERE REMOVED KEEPS THE DISK (#2336), since the move to the trash ignores one;
// and a move that said it was done and left the disk listed proves nothing.
func TestALostRootIsJudgedAgainBeforeItsMove(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	name := f.lostRoot(nil)
	inner := c.run
	statuses := 0

	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if words, _ := fakeArgs(args); words[0] == "status" {
			statuses++

			if statuses == 2 {
				f.mu.Lock()
				f.watched[name] = true
				f.mu.Unlock()
			}
		}

		return inner(ctx, bin, args)
	}

	if err := c.DiscardLostRoot(t.Context(), testLostCompute, testDeployment, nil); err == nil ||
		!errors.Is(err, ErrWorkspaceVolumeInUse) || f.images[name] == nil {
		t.Errorf("a root opened before its move = %v, want it kept", err)
	}

	for _, bad := range []struct{ compute, deployment, generation string }{
		{"../x", testDeployment, testSuspension}, {testLostCompute, " ", testSuspension}, {testLostCompute, testDeployment, "g@1"},
	} {
		if err := c.DiscardLostRoot(t.Context(), bad.compute, bad.deployment, []string{bad.generation}); err == nil {
			t.Errorf("a discard of %+v was carried out", bad)
		}
	}
}

// A GOLDEN'S OWN DISK IS NEVER TAKEN FOR ITS BUILDER'S LOST ROOT (#2336): renamed at its capture, it is under another
// name, so the builder's root is already gone and the golden is as it was; and a builder lost with its snapshot taken
// and its rename not made keeps the disk, since nobody can name that snapshot.
func TestAGoldensDiskIsNeverItsBuildersLostRoot(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	golden := GoldenPrefix + testLostCompute
	f.images[golden] = &suspendImage{name: golden, id: "g", meta: map[string]string{}, snaps: []string{"g20261221000000"}}

	if err := c.DiscardLostRoot(t.Context(), testLostCompute, testDeployment, nil); err != nil {
		t.Fatalf("the lost root of a builder whose disk became its golden = %v, want it already gone", err)
	}

	if img := f.images[golden]; img == nil || len(img.snaps) != 1 || len(f.changed()) != 0 {
		t.Errorf("the golden is %+v after %v, want it untouched", img, f.changed())
	}
}
