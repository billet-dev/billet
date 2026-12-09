package alloc

import "testing"

// A GOLDEN NO HOST'S FINGERPRINT MATCHES IS NAMED (#1781): none while a host of its own fingerprint
// stands; once its hosts say another, it is named with how many; once no host has said one under
// its current registration, it is named with none.
func TestAGoldenNoHostsFingerprintMatchesIsNamed(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	unplaceable := func() []GoldenUnplaceable {
		t.Helper()

		got, err := a.UnplaceableGoldens(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	if got := unplaceable(); len(got) != 0 {
		t.Fatalf("a golden its host's fingerprint matches is named: %+v", got)
	}

	// ITS HOST SAYS ANOTHER NOW, as after a converge to another Firecracker.
	registerFingerprinted(t, a, wsHost, g.FingerprintKey(), "sha256:another", WorkspaceWireVersion, 8)

	if got := unplaceable(); len(got) != 1 || got[0].Golden.ID != g.ID || got[0].Other != 1 {
		t.Fatalf("a golden its host's fingerprint no longer matches is named %+v; want it, with one other", got)
	}

	// REGISTERED AGAIN AND NOT ASKED YET, which a golden of an alias image never was before #1781.
	registerFingerprinted(t, a, wsHost, g.FingerprintKey(), "", WorkspaceWireVersion, 8)

	if got := unplaceable(); len(got) != 1 || got[0].Golden.ID != g.ID || got[0].Other != 0 {
		t.Errorf("a golden no host has said a fingerprint for is named %+v; want it, with none other", got)
	}
}
