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
