package node

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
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

// A STRICT START THAT CANNOT BE MEASURED IS REFUSED BEFORE ITS BACKEND IS ASKED (#1565), unmeasured,
// beside nothing started; one its backend refused for its egress says why beside nothing started;
// and a start that is not strict carries no refusal for having no probe.
func TestAStrictStartIsRefusedForItsEgress(t *testing.T) {
	t.Parallel()

	host := newBrowsingHost(t, &fakeEngine{})
	r, launch := profilingRunner(t, host)
	launch.Browser.StrictEgress = true
	launch.Browser.EgressProbe = &nodeapi.EgressProbe{URL: "http://edge.example/browser/egress-probe",
		Probe: nodeapi.NewCredential("the-probe")}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
	if res.OK || !res.Workspace.NothingStarted || res.Workspace.EgressRefused != provider.EgressUnmeasured {
		t.Fatalf("a strict start with no usable probe answered %+v (%s); want refused unmeasured, nothing started",
			res.Workspace, res.Error)
	}

	host.mu.Lock()
	asked := len(host.launched)
	host.launchErr = &provider.EgressRefusal{Reason: provider.EgressMismatch}
	host.mu.Unlock()

	if asked != 0 {
		t.Fatalf("the backend was asked %d launches of a strict start it could not measure", asked)
	}

	launch.Browser.EgressProbe.URL = "https://edge.example/browser/egress-probe"

	res = r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
	if res.OK || !res.Workspace.NothingStarted || res.Workspace.EgressRefused != provider.EgressMismatch {
		t.Errorf("a start its backend refused for a mismatch answered %+v (%s)", res.Workspace, res.Error)
	}

	host.mu.Lock()
	strict := len(host.launched) == 1 && host.launched[0].Browser.StrictEgress
	host.launchErr = errors.New("its restore failed")
	host.mu.Unlock()

	if !strict {
		t.Error("the backend was not told the start is strict")
	}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false); res.OK ||
		res.Workspace.EgressRefused != "" {
		t.Errorf("a start refused for another reason answered egress %q", res.Workspace.EgressRefused)
	}

	host.mu.Lock()
	host.launchErr = nil
	host.mu.Unlock()

	launch.Browser.StrictEgress, launch.Browser.EgressProbe = false, nil

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false); !res.OK {
		t.Errorf("a start that is not strict, with no probe, answered %+v (%s)", res.Workspace, res.Error)
	}
}
