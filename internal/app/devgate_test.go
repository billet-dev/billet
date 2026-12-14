package app

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

// THE DEV GATE KEEPS AN ADDRESS ONE SESSION'S AT A TIME (#1031): a container's address is admitted as
// its session's; another container at that address, or under its name, is refused, never
// overwritten; the container admitted again as itself, with its list changed, is admitted; a
// container is never admitted as another session, address or name; a forget by a prefix naming
// more than one container forgets nothing; and its forget, by its whole id or the short id `docker
// ps` prints, frees the address, the name and the session.
func TestTheDevGateKeepsAnAddressOneSessionsAtATime(t *testing.T) {
	t.Parallel()

	g := &devGate{reg: browsergateway.NewRegistry(), sources: browsergateway.NewSources(),
		admitted: map[string]devAdmission{}}
	a, b := netip.MustParseAddr("172.18.0.2"), netip.MustParseAddr("172.18.0.3")

	one, two, three := "aaaa1111"+strings.Repeat("0", 56), "bbbb2222"+strings.Repeat("0", 56),
		"aaaa3333"+strings.Repeat("0", 56)

	if err := g.Admit("billet-1", one, a, "session-1", []string{"example.com"}); err != nil {
		t.Fatalf("admit a free address: %v", err)
	}

	if got, at, ok := g.Admitted("billet-1"); !ok || got != one || at != a {
		t.Errorf("admitted under billet-1: %q at %s, %v; want %s at %s", got, at, ok, one, a)
	}

	if err := g.Admit("billet-2", two, a, "session-2", nil); !errors.Is(err, browsergateway.ErrSourceHeld) {
		t.Errorf("admit another container at a held address: %v, want ErrSourceHeld", err)
	}

	if err := g.Admit("billet-1", two, b, "session-1", nil); !errors.Is(err, browsergateway.ErrSourceHeld) {
		t.Errorf("admit another container under a held name: %v, want ErrSourceHeld", err)
	}

	if err := g.Admit("billet-1", one, a, "session-1", []string{"example.org"}); err != nil {
		t.Errorf("admit a container again as itself: %v", err)
	}

	for _, again := range []struct {
		name    string
		addr    netip.Addr
		session string
	}{{"billet-1", b, "session-1"}, {"billet-1", a, "session-3"}, {"billet-9", a, "session-1"}} {
		if err := g.Admit(again.name, one, again.addr, again.session, nil); !errors.Is(err, browsergateway.ErrSourceHeld) {
			t.Errorf("admit a container as %s at %s named %s: %v, want ErrSourceHeld", again.session, again.addr,
				again.name, err)
		}
	}

	if err := g.Admit("billet-3", three, b, "session-3", nil); err != nil {
		t.Fatalf("admit a third: %v", err)
	}

	for _, never := range []string{"", "never-admitted", "aaaa"} {
		g.Forget(never)

		if registered := g.reg.Registered(devGateRegistrant); len(registered) != 2 {
			t.Errorf("forgetting %q left %d sessions, want 2", never, len(registered))
		}
	}

	g.Forget(one[:12])

	if registered := g.reg.Registered(devGateRegistrant); len(registered) != 1 {
		t.Errorf("a container forgotten by its short id leaves %d sessions, want 1", len(registered))
	}

	if _, _, ok := g.Admitted("billet-1"); ok {
		t.Error("a forgotten container's name is still admitted")
	}

	if err := g.Admit("billet-2", two, a, "session-2", nil); err != nil {
		t.Errorf("admit another container at a freed address: %v", err)
	}

	g.Forget(three)

	if _, _, ok := g.Admitted("billet-3"); ok {
		t.Error("a container forgotten by its whole id is still admitted")
	}
}

// THE DEV GATE REFUSES WHAT IS ON THE HOST'S OWN NETWORKS, asked at every ask: an address one of its
// interfaces holds, or one inside such an address's prefix, is near, and one on none is not.
func TestTheDevGatewayRefusesWhatTheHostHolds(t *testing.T) {
	t.Parallel()

	if !hostNear(netip.MustParseAddr("127.0.0.1")) {
		t.Error("the host's loopback is not near")
	}

	// ANOTHER ADDRESS ON A NETWORK THE HOST IS ON: loopback's /8, as a LAN's other machines are.
	if !hostNear(netip.MustParseAddr("127.0.0.2")) {
		t.Error("another address on the host's loopback network is not near")
	}

	if hostNear(netip.MustParseAddr("192.0.2.77")) {
		t.Error("a documentation address on no network of the host's is near")
	}
}

// THE DEV GATE'S FAILED ADMISSION BINDS NOTHING, AND A SESSION'S TWO CONTAINERS ARE TWO (#1031): a list
// the registry refuses leaves the address free for another; refused for a container admitted before,
// it leaves that one's address held; Holder names who holds an address; and forgetting one of a
// session's two containers leaves the other registered.
func TestTheDevGatesFailedAdmissionBindsNothing(t *testing.T) {
	t.Parallel()

	g := &devGate{reg: browsergateway.NewRegistry(), sources: browsergateway.NewSources(),
		admitted: map[string]devAdmission{}}
	a, b := netip.MustParseAddr("172.18.0.2"), netip.MustParseAddr("172.18.0.3")
	one, two := "aaaa1111"+strings.Repeat("0", 56), "bbbb2222"+strings.Repeat("0", 56)

	if err := g.Admit("billet-1", one, a, "session-1", []string{"*.example.com"}); err == nil {
		t.Fatal("a list the registry refuses was admitted")
	}

	if _, ok := g.Holder(a); ok {
		t.Error("a refused admission holds its address")
	}

	if err := g.Admit("billet-2", two, a, "session-2", nil); err != nil {
		t.Errorf("admit at an address a refused admission left: %v", err)
	}

	if err := g.Admit("billet-2", two, a, "session-2", []string{"*.example.com"}); err == nil {
		t.Error("a refused list was admitted again")
	}

	if holder, ok := g.Holder(a); !ok || holder != two {
		t.Errorf("an admitted container's address after its refused list is held by %q, %v; want %s", holder, ok, two)
	}

	if err := g.Admit("billet-1", one, b, "session-2", nil); err != nil {
		t.Fatalf("admit a session's second container: %v", err)
	}

	g.Forget(one)

	if registered := g.reg.Registered(devGateRegistrant); len(registered) != 1 {
		t.Errorf("forgetting one of a session's two containers leaves %d registered, want 1", len(registered))
	}
}

// A DEV PLANE PLACES A LISTED SESSION ON ITS NODE ONLY WHERE ITS GATEWAY IS SERVED: unless it says so,
// its allocator is told the kind enforces none, and a plane that is not dev's is told nothing.
func TestADevPlanePlacesAListOnlyBehindItsGateway(t *testing.T) {
	t.Parallel()

	if got := devPlacement(ControlPlaneOptions{dev: true}); !slices.Equal(got, []config.ProviderKind{config.ProviderDevDocker}) {
		t.Errorf("a dev plane that does not say its gateway is served is told %v enforce none, want dev-docker", got)
	}

	if got := devPlacement(ControlPlaneOptions{dev: true, devGated: true}); len(got) != 0 {
		t.Errorf("a dev plane whose gateway is served is told %v enforce none, want none", got)
	}

	if got := devPlacement(ControlPlaneOptions{}); len(got) != 0 {
		t.Errorf("a deployment's plane is told %v enforce none, want none", got)
	}

	if got := unenforcedOptions([]config.ProviderKind{config.ProviderDevDocker}); len(got) != 1 {
		t.Errorf("one kind made %d allocator options, want 1", len(got))
	}
}

// devStore is a daemon as a dev golden is judged against it: it holds the image disk names alone,
// unless fetchErr says otherwise.
type devStore struct {
	id       string
	idErr    error
	disk     string
	fetchErr error
}

func (s devStore) FetchGolden(_ context.Context, _ string, want provider.SnapshotEvidence) error {
	switch {
	case s.fetchErr != nil:
		return s.fetchErr
	case want.Disk != s.disk:
		return provider.ErrGoldenAbsent
	}

	return nil
}

func (s devStore) StoreID(context.Context) (string, error) { return s.id, s.idErr }

// devFingerprints is the ledger's fingerprints of the golden key names, by node; any other key's,
// none.
type devFingerprints struct {
	key    string
	prints map[string]string
}

func (f devFingerprints) NodeFingerprints(_ context.Context, key string) (map[string]string, error) {
	if key != f.key {
		return map[string]string{}, nil
	}

	return f.prints, nil
}

// A PUBLISHED DEV GOLDEN IS JUDGED AGAINST THE DAEMON IT WOULD RUN ON (#1031): another daemon's, or one
// whose image is gone, is superseded on the daemon's word and built anew; one shared and
// fingerprinted by the node is usable; one not yet shared or fingerprinted is waited for; and a
// daemon that cannot say is an error, never superseded.
func TestAPublishedDevGoldenIsJudgedAgainstItsDaemon(t *testing.T) {
	t.Parallel()

	g := workspace.Golden{ID: "g", StoreID: "dev-docker:one", Shared: true,
		Evidence: workspace.GoldenEvidence{Disk: "sha256:aa", Fingerprint: "dev-docker/amd64"}}
	taken := devFingerprints{key: g.FingerprintKey(), prints: map[string]string{devNodeName: "dev-docker/amd64"}}
	unshared := g
	unshared.Shared = false
	unprinted := g
	unprinted.Evidence.Fingerprint = ""

	for _, c := range []struct {
		name   string
		store  devStore
		golden workspace.Golden
		prints devFingerprints
		want   devGoldenVerdict
		err    bool
	}{
		{"usable", devStore{id: "dev-docker:one", disk: "sha256:aa"}, g, taken, devGoldenUsable, false},
		{"another daemon's", devStore{id: "dev-docker:two", disk: "sha256:aa"}, g, taken, devGoldenElsewhere, false},
		{"its image gone", devStore{id: "dev-docker:one", disk: "sha256:bb"}, g, taken, devGoldenImageGone, false},
		{"its node with no word, and no fingerprint of its own", devStore{id: "dev-docker:one", disk: "sha256:aa"},
			unprinted, devFingerprints{key: unprinted.FingerprintKey(), prints: map[string]string{"another": "x"}},
			devGoldenWaiting, false},
		{"not yet shared", devStore{id: "dev-docker:one", disk: "sha256:aa"}, unshared, taken, devGoldenWaiting, false},
		{"not yet fingerprinted", devStore{id: "dev-docker:one", disk: "sha256:aa"}, g,
			devFingerprints{key: g.FingerprintKey()}, devGoldenWaiting, false},
		{"its image unreadable", devStore{id: "dev-docker:one", disk: "sha256:aa", fetchErr: errors.New("daemon down")}, g,
			taken, devGoldenWaiting, true},
		{"its daemon's id unreadable", devStore{idErr: errors.New("daemon down")}, g, taken, devGoldenWaiting, true},
	} {
		got, err := judgeDevGolden(t.Context(), c.prints, c.store, c.golden)
		if got != c.want || (err != nil) != c.err {
			t.Errorf("%s: judged %d, %v; want %d with error %v", c.name, got, err, c.want, c.err)
		}
	}
}

// devLedger is the ledger as the dev golden's wait reads it: its goldens, as a test lays them out
// pass by pass, the fingerprints of each, and what it was asked to retire.
type devLedger struct {
	mu      sync.Mutex
	goldens []workspace.Golden
	prints  map[string]string
	retired []string
	// passes counts the reads, listings and by id alike, and onPass changes the goldens at each.
	passes int
	onPass func(pass int, goldens []workspace.Golden) []workspace.Golden
}

// Goldens lists as ListGoldens does: a failed or removed golden only when asked for them.
func (l *devLedger) Goldens(_ context.Context, includeRemoved bool, _ int) ([]workspace.Golden, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.passes++
	if l.onPass != nil {
		l.goldens = l.onPass(l.passes, l.goldens)
	}

	var listed []workspace.Golden

	for i := range l.goldens {
		if g := &l.goldens[i]; includeRemoved || (g.State != workspace.GoldenFailed && g.State != workspace.GoldenRemoved) {
			listed = append(listed, *g)
		}
	}

	return listed, nil
}

// Golden reads one golden by its id, whatever its state.
func (l *devLedger) Golden(_ context.Context, id string) (workspace.Golden, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.passes++
	if l.onPass != nil {
		l.goldens = l.onPass(l.passes, l.goldens)
	}

	for i := range l.goldens {
		if l.goldens[i].ID == id {
			return l.goldens[i], nil
		}
	}

	return workspace.Golden{}, errors.New("no such golden")
}

// NodeFingerprints answers the node's fingerprint of key's golden where it gave one, and leaves it
// out where it gave none, as the ledger does.
func (l *devLedger) NodeFingerprints(_ context.Context, key string) (map[string]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if fp, ok := l.prints[key]; ok {
		return map[string]string{devNodeName: fp}, nil
	}

	return map[string]string{}, nil
}

func (l *devLedger) RetireGolden(_ context.Context, id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.retired = append(l.retired, id)

	return nil
}

// devBrowserGolden is a browser golden of the dev scope.
func devBrowserGolden(id string, state workspace.GoldenState, store, disk string) workspace.Golden {
	return workspace.Golden{ID: id, Kind: workspace.GoldenBrowser, Scope: workspace.BrowserScope(DevGoldenImage),
		State: state, StoreID: store, Shared: true, Image: DevGoldenImage, Snapshot: id,
		Evidence: workspace.GoldenEvidence{Disk: disk, Record: "record", Fingerprint: "dev-docker/amd64"}}
}

// THE DEV GOLDEN'S WAIT ENDS ON WHAT IT CAN PROVE (#1031): the build it asked for, read by its id (a
// listing leaves a failed one out), ends it once it fails, is retired by another, is published from
// another billet or on another daemon, or its node does not take it within its bound, after one
// build each; it is answered once taken, the others retired; and a golden an earlier start
// published that its node never takes, or that is another daemon's, is built anew once in its
// place, each given up once by its own bound.
func TestTheDevGoldensWaitEndsOnWhatItCanProve(t *testing.T) {
	t.Parallel()

	store := devStore{id: "dev-docker:here", disk: "sha256:new"}
	run := func(l *devLedger, build func(context.Context) (workspace.Golden, error)) (string, string, error) {
		var out strings.Builder

		r := devGoldenRun{ledger: l, build: build, store: store, record: "record", out: &out,
			pace: time.Millisecond, nodeWithin: 50 * time.Millisecond, buildWithin: 5 * time.Second}
		id, err := r.golden(t.Context())

		return id, out.String(), err
	}

	// asked builds "asked", building, which turns as then says at its third read.
	asked := func(l *devLedger, builds *int, then func(*workspace.Golden)) func(context.Context) (workspace.Golden, error) {
		return func(context.Context) (workspace.Golden, error) {
			*builds++

			l.mu.Lock()
			defer l.mu.Unlock()

			fresh := devBrowserGolden("asked", workspace.GoldenBuilding, "dev-docker:here", "sha256:new")
			l.goldens = append(l.goldens, fresh)
			reads := 0
			l.onPass = func(_ int, goldens []workspace.Golden) []workspace.Golden {
				reads++

				for i := range goldens {
					if goldens[i].ID == "asked" && reads == 3 {
						then(&goldens[i])
					}
				}

				return goldens
			}

			return fresh, nil
		}
	}

	for _, c := range []struct {
		name string
		then func(*workspace.Golden)
		// taken is the node's fingerprint of it, once published; empty, none.
		taken string
		want  string
	}{
		{"fails", func(g *workspace.Golden) { g.State, g.Detail = workspace.GoldenFailed, "no network" }, "",
			"asked failed: no network"},
		{"is retired by another", func(g *workspace.Golden) { g.State = workspace.GoldenRetired }, "",
			"was retired outside it"},
		{"is published from another billet", func(g *workspace.Golden) {
			g.State, g.Evidence.Record = workspace.GoldenPublished, "other"
		}, "dev-docker/amd64", "another billet"},
		{"is published on another daemon", func(g *workspace.Golden) {
			g.State, g.StoreID = workspace.GoldenPublished, "dev-docker:there"
		}, "dev-docker/amd64", "another Docker daemon"},
		{"is published with its image gone", func(g *workspace.Golden) {
			g.State, g.Evidence.Disk = workspace.GoldenPublished, "sha256:pruned"
		}, "dev-docker/amd64", "image no longer on the Docker daemon"},
		{"is never taken", func(g *workspace.Golden) { g.State = workspace.GoldenPublished }, "", "not shared and taken"},
		{"is taken", func(g *workspace.Golden) { g.State = workspace.GoldenPublished }, "dev-docker/amd64", ""},
	} {
		t.Run("the build it asked for "+c.name, func(t *testing.T) {
			t.Parallel()

			builds := 0
			l := &devLedger{prints: map[string]string{},
				goldens: []workspace.Golden{devBrowserGolden("stale", workspace.GoldenPublished, "dev-docker:there", "sha256:x")}}

			if c.taken != "" {
				key := devBrowserGolden("asked", "", "", "")
				l.prints[key.FingerprintKey()] = c.taken
			}

			id, out, err := run(l, asked(l, &builds, c.then))

			switch {
			case builds != 1:
				t.Errorf("asked %d builds, want one\n%s", builds, out)
			case c.want == "" && (err != nil || id != "asked" || !slices.Equal(l.retired, []string{"stale"})):
				t.Errorf("answered %q, %v, retired %v; want asked, stale retired\n%s", id, err, l.retired, out)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("answered %q, %v; want an error saying %q\n%s", id, err, c.want, out)
			}
		})
	}

	t.Run("an earlier start's never taken or elsewhere, each given up once", func(t *testing.T) {
		t.Parallel()

		builds := 0
		l := &devLedger{
			goldens: []workspace.Golden{
				devBrowserGolden("a", workspace.GoldenPublished, "dev-docker:here", "sha256:new"),
				devBrowserGolden("b", workspace.GoldenPublished, "dev-docker:here", "sha256:new"),
				devBrowserGolden("c", workspace.GoldenPublished, "dev-docker:there", "sha256:new"),
			},
			prints: map[string]string{},
		}

		_, out, err := run(l, func(context.Context) (workspace.Golden, error) {
			builds++

			return workspace.Golden{}, errors.New("stop here")
		})

		if err == nil || !strings.Contains(err.Error(), "stop here") || builds != 1 ||
			strings.Count(out, "Waiting for the node to take browser golden") != 2 ||
			strings.Count(out, "not shared and taken") != 2 || strings.Count(out, "another Docker daemon") != 1 {
			t.Errorf("earlier goldens never taken: %v after %d builds; want each given up once and one build\n%s",
				err, builds, out)
		}
	})
}
