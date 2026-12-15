package node

import (
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// A SESSION'S SPEC CARRIES ITS START'S PROBE TO ITS BACKEND (#1565), and none for a start with none.
func TestASessionsSpecCarriesItsStartsProbe(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.WorkspaceCommand{Browser: &nodeapi.BrowserStart{Session: "s1", EgressProbe: &nodeapi.EgressProbe{
		URL: "https://edge.example/browser/egress-probe", Probe: nodeapi.NewCredential("the-probe")}},
		Network: &nodeapi.WorkspaceNetwork{Public: true}}

	spec, err := browserSpec("i1", cmd)
	if err != nil {
		t.Fatal(err)
	}

	if p := spec.Browser.EgressProbe; p == nil || p.URL != "https://edge.example/browser/egress-probe" ||
		p.Probe == nil || p.Probe.Reveal() != "the-probe" {
		t.Errorf("the spec carried %+v", p)
	}

	cmd.Browser.EgressProbe = nil

	if spec, err = browserSpec("i1", cmd); err != nil || spec.Browser.EgressProbe != nil {
		t.Errorf("a start with no probe carried %+v, %v", spec.Browser.EgressProbe, err)
	}
}

// A START'S PROBE REACHES ITS BACKEND ONLY AS AN HTTPS URL WITH NOTHING OF A CREDENTIAL IN IT
// (#1565): anything else measures nothing, and never refuses the start.
func TestAStartsProbeReachesItsBackendOnlyWhenUsable(t *testing.T) {
	t.Parallel()

	probe := nodeapi.NewCredential("the-probe")

	got := egressProbeOf(&nodeapi.BrowserStart{EgressProbe: &nodeapi.EgressProbe{
		URL: "https://edge.example/browser/egress-probe", Probe: probe}})
	if got == nil || got.URL != "https://edge.example/browser/egress-probe" || got.Probe == nil ||
		got.Probe.Reveal() != "the-probe" {
		t.Fatalf("a usable probe reached the backend as %+v", got)
	}

	for name, p := range map[string]*nodeapi.EgressProbe{
		"none":        nil,
		"no probe":    {URL: "https://edge.example/x"},
		"empty probe": {URL: "https://edge.example/x", Probe: nodeapi.NewCredential("")},
		"plain http":  {URL: "http://edge.example/x", Probe: probe},
		"a user":      {URL: "https://u:p@edge.example/x", Probe: probe},
		"a query":     {URL: "https://edge.example/x?a=b", Probe: probe},
		"a fragment":  {URL: "https://edge.example/x#f", Probe: probe},
		"no host":     {URL: "https:///x", Probe: probe},
		"not a URL":   {URL: "://", Probe: probe},
	} {
		if got := egressProbeOf(&nodeapi.BrowserStart{EgressProbe: p}); got != nil {
			t.Errorf("%s reached the backend as %+v", name, got)
		}
	}
}
