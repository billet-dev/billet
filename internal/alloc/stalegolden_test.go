package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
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

// goAway puts the fingerprinted host ws-other out of placement as how says: out of contact, draining
// or cordoned.
func goAway(t *testing.T, a *Allocator, epoch int64, how string) {
	t.Helper()

	var err error

	switch how {
	case "out of contact":
		err = a.NodeGone(t.Context(), "ws-other", epoch)
	case "draining":
		err = a.NodeDraining(t.Context(), "ws-other", epoch, "p-ws-other")
	case "cordoned":
		err = a.CordonNode(t.Context(), "ws-other", "test")
	case "decommissioned":
		if err = a.NodeGone(t.Context(), "ws-other", epoch); err == nil {
			_, err = a.Decommission(t.Context(), DecommissionRequest{Node: "ws-other", Actor: "test", Force: true})
		}
	default:
		t.Fatalf("no way to be %s", how)
	}

	if err != nil {
		t.Fatalf("ws-other %s: %v", how, err)
	}
}

// awayCases are the hosts out of placement beside a live one of another fingerprint with room (#2531):
// one that may yet restore the golden leaves it no room, and one proved unable leaves it stale.
var awayCases = []struct {
	name, how, store, fingerprint string
	stale                         bool
}{
	{"its own fingerprint out of contact", "out of contact", wsStore, wsFingerprint, false},
	{"its own fingerprint draining", "draining", wsStore, wsFingerprint, false},
	{"its own fingerprint cordoned", "cordoned", wsStore, wsFingerprint, false},
	{"not asked yet, out of contact", "out of contact", wsStore, "", false},
	{"another fingerprint out of contact", "out of contact", wsStore, "sha256:a-third", true},
	{"its own fingerprint on another store, out of contact", "out of contact", "ceph:another/pool", wsFingerprint, true},
	{"its own fingerprint decommissioned", "decommissioned", wsStore, wsFingerprint, true},
}

func TestAHostOutOfPlacementKeepsAWorkspacesGoldenFromStale(t *testing.T) {
	t.Parallel()

	for _, tc := range awayCases {
		for _, shared := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, shared %t", tc.name, shared), func(t *testing.T) {
				t.Parallel()

				a, epoch := newWorkspaceAllocator(t)
				g := publishedGolden(t, a, epoch)

				if shared {
					if err := a.MarkGoldenShared(t.Context(), g.ID); err != nil {
						t.Fatalf("MarkGoldenShared: %v", err)
					}
				}

				registerFingerprinted(t, a, wsHost, wsImage, "sha256:another", WorkspaceWireVersion, 8)
				goAway(t, a, registerFingerprintedOn(t, a, "ws-other", tc.store, wsImage, tc.fingerprint,
					WorkspaceWireVersion, 8), tc.how)

				_, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
					Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
					Repository: "acme/test", Name: "stale", GoldenID: g.ID, CreatedBy: "test",
				})
				// AN UNSHARED GOLDEN IS ITS HOLDER'S ALONE, whatever a host without its copy last said.
				if want := tc.stale || !shared; !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrGoldenStale) != want {
					t.Errorf("a create = %v, want ErrNoCapacity, stale %t", err, want)
				}
			})
		}
	}
}

// AND A BROWSER SESSION'S, which a listed one is told as a host still to come back, never as final.
func TestAHostOutOfPlacementKeepsABrowserGoldenFromStale(t *testing.T) {
	t.Parallel()

	for _, tc := range awayCases {
		for _, listed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, listed %t", tc.name, listed), func(t *testing.T) {
				t.Parallel()

				a, epoch := newBrowserAllocator(t, nil)
				g := publishedBrowserGolden(t, a, epoch)

				if err := a.MarkGoldenShared(t.Context(), g.ID); err != nil {
					t.Fatalf("MarkGoldenShared: %v", err)
				}

				req := aSessionRequest(newApp(t, a), g)
				if listed {
					req.AllowedHosts = []string{"www.amazon.com"}
				}

				registerFingerprinted(t, a, wsHost, browserImage, "sha256:another", BrowserHostsWireVersion, 8)
				goAway(t, a, registerFingerprintedOn(t, a, "ws-other", tc.store, browserImage, tc.fingerprint,
					BrowserHostsWireVersion, 8), tc.how)

				_, _, err := a.CreateBrowserSession(t.Context(), req)
				if !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrGoldenStale) != tc.stale ||
					errors.Is(err, ErrNoEnforcingHost) || errors.Is(err, ErrBrowserHostStarting) != (listed && !tc.stale) {
					t.Errorf("a session = %v, want ErrNoCapacity, stale %t", err, tc.stale)
				}
			})
		}
	}
}

// EVERY WORD A HOST OUT OF PLACEMENT LAST SAID IS WHAT IT IS JUDGED ON, one that runs workspaces alone and
// one that runs browser sessions alone among them; one the deployment lets run no Linux guest is not
// asked about at all; and a read that fails is an error, never a verdict.
func TestAGoldenIsJudgedOnWhatHostsOutOfPlacementLastSaid(t *testing.T) {
	t.Parallel()

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB, Nodes: map[string]config.NodePolicy{
		"mac": {Name: "mac", GuestOS: []config.GuestOS{config.GuestMacOS}},
	}}, []config.Tier{tier("small", 2, 4*config.GiB)})

	for name, said := range map[string][3]bool{
		"workspaces": {true, false, false}, "browsers": {false, true, false}, "forks": {true, false, true},
		"mac": {true, true, true}, "neither": {}, "live": {true, true, false},
	} {
		reg := testRegistration(name, config.ProviderFirecracker)
		reg.VCPU, reg.Memory, reg.Site = 8, 16*config.GiB, "site-of-"+name
		reg.WireMax, reg.WireVersion = BrowserHostsWireVersion, BrowserHostsWireVersion
		reg.GoldenStore, reg.RunsWorkspaces, reg.RunsBrowsers, reg.ForksWorkspaces = wsStore, said[0], said[1], said[2]

		epoch, err := a.RegisterNode(t.Context(), reg)
		if err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		if name != "live" {
			if err := a.NodeGone(t.Context(), name, epoch); err != nil {
				t.Fatalf("NodeGone: %v", err)
			}
		}
	}

	golden := workspace.Golden{ID: "g", VCPU: 2, Memory: 4 * config.GiB, Provider: config.ProviderFirecracker}
	other := map[string]bool{"live": true}

	type said struct {
		provider               config.ProviderKind
		site, store            string
		wire                   int
		runs, browsers, forked bool
	}

	judged := map[string]said{}

	judge := func(ctx context.Context, places func(nodeRow, workspaceCaps) bool, admit string) (bool, error) {
		var stale bool

		err := a.db.View(t.Context(), func(tx querier) error {
			var err error

			stale, err = a.goldenStale(ctx, tx, golden, other, func(n nodeRow, c workspaceCaps) bool {
				judged[n.name] = said{n.provider, n.site, c.store, n.wire, c.runs, c.browsers, c.forks}

				return n.name == "live" || n.name == admit
			}, places)

			return err
		})

		return stale, err
	}

	always := func(nodeRow, workspaceCaps) bool { return true }

	if stale, err := judge(t.Context(), always, ""); err != nil || !stale {
		t.Errorf("with no other host able: stale %t, %v; want stale", stale, err)
	}

	of := func(name string, runs, browsers, forks bool) said {
		return said{config.ProviderFirecracker, "site-of-" + name, wsStore, BrowserHostsWireVersion, runs, browsers, forks}
	}

	want := map[string]said{
		"live": of("live", true, true, false), "workspaces": of("workspaces", true, false, false),
		"browsers": of("browsers", false, true, false), "forks": of("forks", true, false, true),
	}
	if !maps.Equal(judged, want) {
		t.Errorf("the hosts were judged on %+v, want %+v", judged, want)
	}

	for _, admit := range []string{"workspaces", "browsers", "forks"} {
		if stale, err := judge(t.Context(), always, admit); err != nil || stale {
			t.Errorf("with %s able and away: stale %t, %v; want not stale", admit, stale, err)
		}
	}

	// THE READ OF THE HOSTS OUT OF PLACEMENT FAILS, its context ended as the probe before it is judged.
	ctx, cancel := context.WithCancel(t.Context())
	if stale, err := judge(ctx, func(nodeRow, workspaceCaps) bool { cancel(); return true }, ""); !errors.Is(err, context.Canceled) || errors.Is(err, ErrNoCapacity) || stale {
		t.Errorf("a read that failed: stale %t, %v; want its error", stale, err)
	}

	if stale, err := judge(ctx, always, ""); !errors.Is(err, context.Canceled) || errors.Is(err, ErrNoCapacity) || stale {
		t.Errorf("a probe that failed: stale %t, %v; want its error", stale, err)
	}
}

// AND NEITHER CALLER TAKES THAT ERROR FOR NO ROOM, on which a recovery gives up what it holds (#2336).
func TestAFailedReadOfTheHostsAwayIsNeverNoRoom(t *testing.T) {
	t.Parallel()

	if os.Getenv(ledgerEnv) == "postgres" {
		t.Skip("the read is made to fail by a view only SQLite takes, whose integer column answers text")
	}

	// A HOST OUT OF CONTACT IS WHAT CANNOT BE READ, and nothing before the staleness read reads one.
	spoil := func(t *testing.T, a *Allocator, image string, wire int) {
		t.Helper()

		registerFingerprinted(t, a, wsHost, image, "sha256:another", wire, 8)
		goAway(t, a, registerFingerprinted(t, a, "ws-other", image, wsFingerprint, wire, 8), "out of contact")

		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			var columns string
			if err := tx.QueryRowContext(t.Context(), `SELECT group_concat(CASE name WHEN 'wire_version'
				THEN 'CASE live WHEN 0 THEN ''unreadable'' ELSE wire_version END AS wire_version' ELSE name END)
				FROM pragma_table_info('nodes')`).Scan(&columns); err != nil {
				return err
			}

			if _, err := tx.ExecContext(t.Context(), `ALTER TABLE nodes RENAME TO nodes_kept`); err != nil {
				return err
			}

			_, err := tx.ExecContext(t.Context(), `CREATE VIEW nodes AS SELECT `+columns+` FROM nodes_kept`)

			return err
		}); err != nil {
			t.Fatalf("spoil the row: %v", err)
		}
	}

	check := func(t *testing.T, err error) {
		t.Helper()

		if err == nil || errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), "take none now") {
			t.Errorf("with the hosts away unreadable: %v; want that read's own error, never no room", err)
		}
	}

	t.Run("a workspace", func(t *testing.T) {
		t.Parallel()

		a, epoch := newWorkspaceAllocator(t)
		g := publishedGolden(t, a, epoch)
		spoil(t, a, wsImage, WorkspaceWireVersion)

		_, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
			Repository: "acme/test", Name: "stale", GoldenID: g.ID, CreatedBy: "test",
		})
		check(t, err)
	})

	t.Run("a browser session", func(t *testing.T) {
		t.Parallel()

		a, epoch := newBrowserAllocator(t, nil)
		g := publishedBrowserGolden(t, a, epoch)
		app := newApp(t, a)
		spoil(t, a, browserImage, BrowserPublicWireVersion)

		_, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g))
		check(t, err)
	})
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
