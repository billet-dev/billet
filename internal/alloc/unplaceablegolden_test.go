package alloc

import (
	"testing"

	"github.com/junioryono/billet/internal/workspace"
)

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

// A GOLDEN OF AN ALIAS IS JUDGED BY ITS OWN KEY (#1781): its host's fingerprint recorded under the
// alias names none of it, and one under its key matches it.
func TestAnAliasGoldenIsJudgedByItsOwnKey(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGoldenOf(t, a, epoch, "golden-image@verified")

	registerFingerprinted(t, a, wsHost, g.Image, wsFingerprint, WorkspaceWireVersion, 8)

	if got, err := a.UnplaceableGoldens(t.Context()); err != nil || len(got) != 1 || got[0].Golden.ID != g.ID {
		t.Fatalf("with its host's fingerprint under the alias, the golden of an alias is named %+v (%v)", got, err)
	}

	registerFingerprinted(t, a, wsHost, g.FingerprintKey(), wsFingerprint, WorkspaceWireVersion, 8)

	if got, err := a.UnplaceableGoldens(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("with its host's fingerprint under its key, the golden of an alias is named %+v (%v)", got, err)
	}
}

// A REMOVED GOLDEN OF AN ALIAS TAKES ITS HOSTS' FINGERPRINTS WITH IT, AND A PINNED ONE LEAVES ITS
// IMAGE'S (#1781): the alias golden's are keyed by it alone, the pinned image's are every golden's
// of it.
func TestARemovedAliasGoldenTakesItsFingerprints(t *testing.T) {
	t.Parallel()

	for name, image := range map[string]string{"an alias": "golden-image@verified", "pinned": wsImage} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, epoch := newWorkspaceAllocator(t)
			g := publishedGoldenOf(t, a, epoch, image)

			// OTHERS BESIDE IT, whose fingerprints are theirs: another of the same alias, and one
			// of another pinned image.
			sibling := publishedGoldenOf(t, a, epoch, "golden-image@verified")
			pinned := publishedGoldenOf(t, a, epoch, "another-image@g1")

			removeGolden(t, a, g)

			known, err := a.NodeFingerprints(t.Context(), g.FingerprintKey())
			if err != nil || (len(known) == 0) != !g.PinnedImage() {
				t.Errorf("after its removal the golden's key holds %v (%v); want none for an alias, its own for a "+
					"pinned image", known, err)
			}

			for _, other := range []workspace.Golden{sibling, pinned} {
				if kept, err := a.NodeFingerprints(t.Context(), other.FingerprintKey()); err != nil || len(kept) != 1 {
					t.Errorf("another golden's key %s holds %v (%v) after a removal; want its own", other.FingerprintKey(),
						kept, err)
				}
			}
		})
	}
}

// removeGolden takes a published golden with nothing restored from it through its removal.
func removeGolden(t *testing.T, a *Allocator, g workspace.Golden) {
	t.Helper()

	if err := a.RetireGolden(t.Context(), g.ID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	if err := a.BeginGoldenRemoval(t.Context(), g.ID); err != nil {
		t.Fatalf("BeginGoldenRemoval: %v", err)
	}

	// ITS COPY GONE FROM ITS HOST, as the node answers a removal.
	if err := a.MarkGoldenCopy(t.Context(), g.ID, wsHost, workspace.CopyRemoved); err != nil {
		t.Fatalf("MarkGoldenCopy: %v", err)
	}

	if err := a.FinishGoldenRemoval(t.Context(), g.ID); err != nil {
		t.Fatalf("FinishGoldenRemoval: %v", err)
	}
}
