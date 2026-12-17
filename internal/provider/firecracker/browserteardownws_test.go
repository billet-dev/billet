package firecracker

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/provider"
)

// A RECORD THAT IS A WORKSPACE'S, NAMING NO SESSION, IS NOT ONE THAT NAMES NOTHING (#1138): a
// session's teardown leaves it as it is.
func TestAWorkspacesRecordIsLeftByASessionsTeardown(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.Browser = ""
	res.Workspace.WorkspaceID = "0123456789abcdef0123456789abcdef"

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if teardown, err := h.p.DestroyBrowser(t.Context(), theInstance, theSession); !errors.Is(err, provider.ErrNotWorkspace) ||
		teardown != provider.TeardownRequested {
		t.Errorf("a session's teardown of a workspace's record answered %v, %v, want it refused", teardown, err)
	}

	if _, found, err := h.p.findJail(theInstance); err != nil || !found {
		t.Errorf("a session's teardown of a workspace's record left no jail: found %v, %v", found, err)
	}
}

// A RECORD THAT IS ANOTHER KIND'S, NAMING NO WORKSPACE AND NO SESSION, IS NOT ONE THAT NAMES NOTHING
// (#1138): a golden build's, or one whose guest booted a root, holds what no cut-off restore holds, and
// a session's teardown leaves it.
func TestAnotherKindsRecordIsLeftByASessionsTeardown(t *testing.T) {
	t.Parallel()

	for name, make := range map[string]func(res *resources){
		"a golden build's":      func(res *resources) { res.BrowserBuild = &browserBuildRecord{} },
		"a root a guest booted": func(res *resources) { res.RootStore = "ceph:fake/billet-cache" },
		"a root another lease released": func(res *resources) {
			res.RootDiscarded = "billet-00000000000000000000000000000000"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _ := checkoutHarness(t)
			want := publishWorkspaceGolden(t, h)

			if _, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil {
				t.Fatalf("LaunchBrowser: %v", err)
			}

			j := h.p.jailFor(theInstance)

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			kept := resources{UID: res.UID, GID: res.GID, Tap: res.Tap, CPUs: res.CPUs}
			make(&kept)

			if err := h.p.writeResources(j, kept); err != nil {
				t.Fatal(err)
			}

			if teardown, err := h.p.DestroyBrowser(t.Context(), theInstance, theSession); !errors.Is(err,
				provider.ErrNotWorkspace) || teardown != provider.TeardownRequested {
				t.Errorf("a session's teardown of %s record answered %v, %v, want it refused", name, teardown, err)
			}

			if _, found, err := h.p.findJail(theInstance); err != nil || !found {
				t.Errorf("a session's teardown of %s record left no jail: found %v, %v", name, found, err)
			}
		})
	}
}
