package alloc

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// registerFingerprinted registers name on wsStore at wire with vcpu, running workspaces and browser
// sessions, its fingerprint for image recorded as fingerprint, or none when fingerprint is "", and
// answers the registration's epoch; its process's incarnation is "p-" and its name.
func registerFingerprinted(t *testing.T, a *Allocator, name, image, fingerprint string, wire, vcpu int) int64 {
	t.Helper()

	return registerFingerprintedOn(t, a, name, wsStore, image, fingerprint, wire, vcpu)
}

// registerFingerprintedOn is registerFingerprinted on store.
func registerFingerprintedOn(t *testing.T, a *Allocator, name, store, image, fingerprint string, wire, vcpu int,
) int64 {
	t.Helper()

	reg := testRegistration(name, config.ProviderFirecracker)
	reg.Incarnation = "p-" + name
	reg.VCPU, reg.Memory = vcpu, 16*config.GiB
	reg.WireMax, reg.WireVersion = wire, wire
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, true, store, true

	next, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if fingerprint == "" {
		return next
	}

	if err := a.RecordNodeFingerprint(t.Context(), name, next, image, fingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	return next
}

// A GOLDEN IS STALE ONLY WHERE A REBUILD IS WHAT PLACES IT (#1678): no host has its fingerprint and a
// host whose fingerprint, asked now, is another would have taken it, room and wire included. A host
// of its own fingerprint that is only full, one with another fingerprint but too small or below the
// wire, and one not asked its fingerprint yet, each leave it no room, never stale.
func TestAWorkspacesGoldenIsStaleOnlyWhereARebuildPlacesIt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		hosts func(t *testing.T, a *Allocator)
		stale bool
	}{
		{"another fingerprint with room", func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
		}, true},
		{"another fingerprint too small", func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 1)
		}, false},
		{"another fingerprint below the wire", func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion-1, 8)
		}, false},
		{"not asked yet", func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "", WorkspaceWireVersion, 8)
		}, false},
		{"its own fingerprint full beside another with room", func(t *testing.T, a *Allocator) {
			t.Helper()
			// THE HOST HOLDING THE GOLDEN'S COPY HAS ANOTHER FINGERPRINT AND ROOM; ONE OF ITS OWN IS FULL.
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
			registerFingerprinted(t, a, "ws-other", wsImage, wsFingerprint, WorkspaceWireVersion, 1)
		}, false},
		{"not asked yet beside another with room", func(t *testing.T, a *Allocator) {
			t.Helper()
			// THE HOST HOLDING THE GOLDEN'S COPY HAS ANOTHER FINGERPRINT AND ROOM; ONE NOT ASKED YET MAY HAVE ITS.
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
			registerFingerprinted(t, a, "ws-other", wsImage, "", WorkspaceWireVersion, 1)
		}, false},
		{"its own fingerprint below the wire beside another with room", func(t *testing.T, a *Allocator) {
			t.Helper()
			// A HOST OF ITS FINGERPRINT BELOW THE WIRE NOW IS ONE AN UPGRADE, NOT A REBUILD, PLACES IT ON.
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
			registerFingerprinted(t, a, "ws-other", wsImage, wsFingerprint, WorkspaceWireVersion-1, 8)
		}, false},
		{"its own fingerprint only on another store", func(t *testing.T, a *Allocator) {
			t.Helper()
			// A HOST OF ITS FINGERPRINT THAT COULD NEVER RUN IT LEAVES IT STALE.
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
			registerFingerprintedOn(t, a, "ws-other", "ceph:another/pool", wsImage, wsFingerprint, WorkspaceWireVersion, 8)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, epoch := newWorkspaceAllocator(t)
			g := publishedGolden(t, a, epoch)

			// SHARED THROUGH ITS STORE, so every host of its store could restore it but for its fingerprint.
			if err := a.MarkGoldenShared(t.Context(), g.ID); err != nil {
				t.Fatalf("MarkGoldenShared: %v", err)
			}

			tc.hosts(t, a)

			_, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
				Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
				Repository: "acme/test", Name: "stale", GoldenID: g.ID, CreatedBy: "test",
			})
			if !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrGoldenStale) != tc.stale {
				t.Errorf("a create = %v, want ErrNoCapacity, stale %t", err, tc.stale)
			}
		})
	}
}

// AND A BROWSER SESSION'S THE SAME, a listed one's said stale before it is said to want a host that
// enforces its list, since no host of its fingerprint could enforce it.
func TestABrowserGoldenIsStaleOnlyWhereARebuildPlacesIt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		listed bool
		hosts  func(t *testing.T, a *Allocator)
		stale  bool
	}{
		{"another fingerprint with room", false, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, browserImage, "sha256:another", BrowserPublicWireVersion, 8)
		}, true},
		{"listed, another fingerprint with room at the hosts' wire", true, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, browserImage, "sha256:another", BrowserHostsWireVersion, 8)
		}, true},
		{"another fingerprint too small", false, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, browserImage, "sha256:another", BrowserPublicWireVersion, 1)
		}, false},
		{"another fingerprint below the wire", false, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, browserImage, "sha256:another", BrowserPublicWireVersion-1, 8)
		}, false},
		{"not asked yet", false, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, browserImage, "", BrowserPublicWireVersion, 8)
		}, false},
		{"its own fingerprint full beside another with room", false, func(t *testing.T, a *Allocator) {
			t.Helper()
			// THE HOST HOLDING THE GOLDEN'S COPY HAS ANOTHER FINGERPRINT AND ROOM; ONE OF ITS OWN IS FULL.
			registerFingerprinted(t, a, wsHost, browserImage, "sha256:another", BrowserPublicWireVersion, 8)
			registerFingerprinted(t, a, "ws-other", browserImage, wsFingerprint, BrowserPublicWireVersion, 1)
		}, false},
		{"not asked yet beside another with room", false, func(t *testing.T, a *Allocator) {
			t.Helper()
			// THE HOST HOLDING THE GOLDEN'S COPY HAS ANOTHER FINGERPRINT AND ROOM; ONE NOT ASKED YET MAY HAVE ITS.
			registerFingerprinted(t, a, wsHost, browserImage, "sha256:another", BrowserPublicWireVersion, 8)
			registerFingerprinted(t, a, "ws-other", browserImage, "", BrowserPublicWireVersion, 1)
		}, false},
		{"its own fingerprint below the wire beside another with room", false, func(t *testing.T, a *Allocator) {
			t.Helper()
			// A HOST OF ITS FINGERPRINT BELOW THE WIRE NOW IS ONE AN UPGRADE, NOT A REBUILD, PLACES IT ON.
			registerFingerprinted(t, a, wsHost, browserImage, "sha256:another", BrowserPublicWireVersion, 8)
			registerFingerprinted(t, a, "ws-other", browserImage, wsFingerprint, BrowserPublicWireVersion-1, 8)
		}, false},
		{"its own fingerprint only on another store", false, func(t *testing.T, a *Allocator) {
			t.Helper()
			// A HOST OF ITS FINGERPRINT THAT COULD NEVER RUN IT LEAVES IT STALE.
			registerFingerprinted(t, a, wsHost, browserImage, "sha256:another", BrowserPublicWireVersion, 8)
			registerFingerprintedOn(t, a, "ws-other", "ceph:another/pool", browserImage, wsFingerprint, BrowserPublicWireVersion, 8)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, epoch := newBrowserAllocator(t, nil)
			g := publishedBrowserGolden(t, a, epoch)

			// SHARED THROUGH ITS STORE, so every host of its store could restore it but for its fingerprint.
			if err := a.MarkGoldenShared(t.Context(), g.ID); err != nil {
				t.Fatalf("MarkGoldenShared: %v", err)
			}

			app := newApp(t, a)
			tc.hosts(t, a)

			req := aSessionRequest(app, g)
			if tc.listed {
				req.AllowedHosts = []string{"www.amazon.com"}
			}

			_, _, err := a.CreateBrowserSession(t.Context(), req)
			if !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrGoldenStale) != tc.stale ||
				(tc.stale && errors.Is(err, ErrNoEnforcingHost)) {
				t.Errorf("a session = %v, want ErrNoCapacity, stale %t", err, tc.stale)
			}
		})
	}
}

// NO HOST RESTORES A GOLDEN ONLY ON PROOF (#1928): every host not decommissioned of its store that runs
// workspaces and holds it, in contact or not, draining or cordoned, said a fingerprint for it under its
// current registration, each another, and there is one. A host not asked yet, one of its own fingerprint
// that takes no work now, and a store no host holding it serves each keep it; an unshared golden is
// judged on the hosts holding a copy alone.
func TestNoHostRestoresAGoldenOnlyOnProof(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		shared bool
		hosts  func(t *testing.T, a *Allocator)
		lost   bool
	}{
		{"another fingerprint", true, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
		}, true},
		{"its own fingerprint", true, func(*testing.T, *Allocator) {}, false},
		{"not asked yet", true, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "", WorkspaceWireVersion, 8)
		}, false},
		{"another beside one not asked yet", true, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
			registerFingerprinted(t, a, "ws-other", wsImage, "", WorkspaceWireVersion, 8)
		}, false},
		{"another beside its own, cordoned", true, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
			registerFingerprinted(t, a, "ws-other", wsImage, wsFingerprint, WorkspaceWireVersion, 8)

			if err := a.CordonNode(t.Context(), "ws-other", "test"); err != nil {
				t.Fatalf("CordonNode: %v", err)
			}
		}, false},
		{"another, cordoned", true, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)

			if err := a.CordonNode(t.Context(), wsHost, "test"); err != nil {
				t.Fatalf("CordonNode: %v", err)
			}
		}, true},
		{"another beside its own, draining", true, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
			epoch := registerFingerprinted(t, a, "ws-other", wsImage, wsFingerprint, WorkspaceWireVersion, 8)

			if err := a.NodeDraining(t.Context(), "ws-other", epoch, "p-ws-other"); err != nil {
				t.Fatalf("NodeDraining: %v", err)
			}
		}, false},
		{"another beside its own, out of contact", true, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
			epoch := registerFingerprinted(t, a, "ws-other", wsImage, wsFingerprint, WorkspaceWireVersion, 8)

			if err := a.NodeGone(t.Context(), "ws-other", epoch); err != nil {
				t.Fatalf("NodeGone: %v", err)
			}
		}, false},
		{"another, its own only on another store", true, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
			registerFingerprintedOn(t, a, "ws-other", "ceph:another/pool", wsImage, wsFingerprint,
				WorkspaceWireVersion, 8)
		}, true},
		{"another only on another store", true, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprintedOn(t, a, wsHost, "ceph:another/pool", wsImage, "sha256:another",
				WorkspaceWireVersion, 8)
		}, false},
		{"unshared, another on its holder", false, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
		}, true},
		{"unshared, another on its holder, its own on a host without its copy", false, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
			registerFingerprinted(t, a, "ws-other", wsImage, wsFingerprint, WorkspaceWireVersion, 8)
		}, true},
		{"unshared, another only on a host without its copy", false, func(t *testing.T, a *Allocator) {
			t.Helper()
			registerFingerprinted(t, a, wsHost, wsImage, "", WorkspaceWireVersion, 8)
			registerFingerprinted(t, a, "ws-other", wsImage, "sha256:another", WorkspaceWireVersion, 8)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, epoch := newWorkspaceAllocator(t)
			g := publishedGolden(t, a, epoch)

			copies, err := a.GoldenCopies(t.Context(), g.ID)
			if err != nil || copies[wsHost] != workspace.CopyPresent {
				t.Fatalf("the golden's copies = %v, %v, want one present on %s", copies, err, wsHost)
			}

			if tc.shared {
				if err := a.MarkGoldenShared(t.Context(), g.ID); err != nil {
					t.Fatalf("MarkGoldenShared: %v", err)
				}

				if g, err = a.Golden(t.Context(), g.ID); err != nil {
					t.Fatalf("Golden: %v", err)
				}
			}

			tc.hosts(t, a)

			if lost, err := a.GoldenUnrestorable(t.Context(), g); err != nil || lost != tc.lost {
				t.Errorf("GoldenUnrestorable = %t, %v, want %t", lost, err, tc.lost)
			}
		})
	}
}
