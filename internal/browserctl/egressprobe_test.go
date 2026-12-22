package browserctl

import (
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

const probeURL = "https://edge.example/browser/egress-probe"

// A SESSION'S START CARRIES ITS EGRESS PROBE WHERE ONE IS MEASURED (#1565): the edge's URL and the
// session's own probe, the one the ledger made, to a node at VersionBrowserEgressProbe; none to an
// older node, which would ignore it, and none where the deployment measures nothing. A start is
// never held for want of one.
func TestASessionsStartCarriesItsEgressProbeWhereOneIsMeasured(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.c.egressProbe = probeURL

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	launch, _, asked := h.wire.lastOf(nodeapi.CommandBrowserLaunch)
	if !asked || launch.Browser == nil || launch.Browser.EgressProbe == nil {
		t.Fatalf("the start carried no probe: %+v", launch.Browser)
	}

	// AND THE STORE ITS GOLDEN IS IN, which its node restores it from or refuses (#2397).
	if g, err := h.a.Golden(t.Context(), s.GoldenID); err != nil || g.StoreID == "" || launch.Store != g.StoreID {
		t.Errorf("the start named store %q, want its golden's %q (%v)", launch.Store, g.StoreID, err)
	}

	want, err := h.a.SessionEgressProbe(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}

	if p := launch.Browser.EgressProbe; p.URL != probeURL || p.Probe == nil || p.Probe.Reveal() != want {
		t.Errorf("the start carried probe at %q, want the session's own at %q", p.URL, probeURL)
	}

	older := newHarness(t)
	older.c.egressProbe = probeURL
	older.wire.wire = nodeapi.VersionBrowserEgressProbe - 1

	if _, err := older.c.Start(t.Context(), StartRequest{ApplicationID: older.app.ID}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	older.pass(t)

	if launch, _, asked := older.wire.lastOf(nodeapi.CommandBrowserLaunch); !asked || launch.Browser.EgressProbe != nil {
		t.Errorf("a start on a node below %d carried %+v, want no probe and the start asked all the same",
			nodeapi.VersionBrowserEgressProbe, launch.Browser)
	}

	none := newHarness(t)

	if _, err := none.c.Start(t.Context(), StartRequest{ApplicationID: none.app.ID}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	none.pass(t)

	if launch, _, asked := none.wire.lastOf(nodeapi.CommandBrowserLaunch); !asked || launch.Browser.EgressProbe != nil {
		t.Errorf("a deployment measuring nothing sent %+v", launch.Browser.EgressProbe)
	}
}
