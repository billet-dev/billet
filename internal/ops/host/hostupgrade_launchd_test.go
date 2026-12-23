package host

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/deploy"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/hostupgrade"
	"github.com/billet-dev/billet/internal/lifeops"
	"github.com/billet-dev/billet/internal/provenance"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// fakeAgents records what the launchd host asked of launchd, in order.
type fakeAgents struct {
	asked     []string
	agentsDir string
	// unproved makes every stop come back not proved gone.
	unproved bool
}

func (f *fakeAgents) Services() (string, string) {
	return deploy.ServerAgentLabel, deploy.NodeAgentLabel
}

func (f *fakeAgents) AgentPath(label string) string {
	return filepath.Join(f.agentsDir, label+".plist")
}

func (f *fakeAgents) StopAndProve(_ context.Context, label string) (lifeops.StopResult, error) {
	f.asked = append(f.asked, "stop "+label)

	if f.unproved {
		return lifeops.StopResult{Gone: lifeops.Unknown, How: "is still draining"}, nil
	}

	return lifeops.StopResult{Gone: lifeops.Yes, How: "is out of its domain"}, nil
}

func (f *fakeAgents) StartAndProve(_ context.Context, label string) (string, error) {
	f.asked = append(f.asked, "start "+label)

	return "the same pid survived", nil
}

func (f *fakeAgents) ProveStable(_ context.Context, label string) error {
	f.asked = append(f.asked, "prove "+label)

	return nil
}

func macHost(t *testing.T, cfg *config.Config) (*launchdHost, *fakeAgents) {
	t.Helper()

	agents := &fakeAgents{agentsDir: t.TempDir()}

	h := &launchdHost{
		ledgerHost: newLedgerHost(processEnv(), cfg, "/usr/local/etc/billet/billet.yaml", nil),
		staged:     filepath.Join(t.TempDir(), "billet"),
		agents:     agents,
		tartImages: func(context.Context) error { return errors.New("tart was reached") },
	}

	return h, agents
}

// THE NODE IS BOOTED OUT BEFORE THE SERVER AND BOOTSTRAPPED AFTER IT, on the
// labels billet ships, and only the labels the config wants. The same order the
// systemd host keeps, for the same reason: compute drains while the control
// plane is still there to record it, and registers against a control plane that
// is already up.
func TestTheLaunchdHostStopsAndStartsTheAgentsInOrder(t *testing.T) {
	t.Parallel()

	both := &config.Config{Server: &config.ServerConfig{}, Node: &config.NodeConfig{}}

	h, agents := macHost(t, both)

	for _, step := range []func(context.Context) error{
		h.StopNode, h.StopServer, h.StartServices,
	} {
		if err := step(t.Context()); err != nil {
			t.Fatalf("step: %v", err)
		}
	}

	want := []string{
		"stop " + deploy.NodeAgentLabel,
		"stop " + deploy.ServerAgentLabel,
		"start " + deploy.ServerAgentLabel,
		"start " + deploy.NodeAgentLabel,
	}

	if !slices.Equal(agents.asked, want) {
		t.Errorf("launchd was asked\n  %v\nwant\n  %v", agents.asked, want)
	}

	// A NODE-ONLY MAC NEVER TOUCHES THE SERVER AGENT, and fences and snapshots
	// no ledger, because it has none.
	nodeOnly := &config.Config{Node: &config.NodeConfig{}}

	h, agents = macHost(t, nodeOnly)

	for _, step := range []func(context.Context) error{
		h.StopNode, h.StopServer, h.StartServices,
		func(ctx context.Context) error { return h.Fence(ctx, "test") },
		func(ctx context.Context) error { return h.SnapshotLedger(ctx, "/nowhere") },
		func(ctx context.Context) error { return h.RestoreLedger(ctx, "/nowhere") },
	} {
		if err := step(t.Context()); err != nil {
			t.Fatalf("node-only step: %v", err)
		}
	}

	if want := []string{"stop " + deploy.NodeAgentLabel, "start " + deploy.NodeAgentLabel}; !slices.Equal(
		agents.asked, want) {
		t.Errorf("a node-only Mac asked launchd\n  %v\nwant\n  %v", agents.asked, want)
	}
}

// THE LEDGER IS READ WHILE THE CONTROL PLANE STILL SERVES (#2514), or its reads are downtime: the last thing before
// the stop, and never of a ledger this host does not hold.
func TestTheLedgerIsReadAheadBeforeTheServerStops(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ledgertest.Seed(t, dir)

	for name, tc := range map[string]struct {
		server *config.ServerConfig
		read   bool
	}{
		"a ledger on this host": {server: &config.ServerConfig{IdentityDir: dir}, read: true},
		"no control plane":      {},
		"a PostgreSQL ledger": {server: &config.ServerConfig{IdentityDir: dir,
			State: &config.StateConfig{Backend: config.StatePostgres}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _ := macHost(t, &config.Config{Server: tc.server})
			var said bytes.Buffer
			h.env.Stdout = &said

			if err := h.StopServer(t.Context()); err != nil {
				t.Fatal(err)
			}

			read := strings.Index(said.String(), "the ledger, before the control plane stops")
			stopped := strings.Index(said.String(), "stopped "+deploy.ServerAgentLabel)
			if (stopped >= 0) != (tc.server != nil) || (read >= 0) != tc.read || read > stopped {
				t.Errorf("the ledger read at %d and the server stopped at %d of %q, want read=%v and first",
					read, stopped, said.String(), tc.read)
			}
			if strings.Contains(said.String(), "could not be read") {
				t.Errorf("the ledger in the configuration's own directory was not reached: %q", said.String())
			}
		})
	}
}

// AND ON SYSTEMD, over a systemctl that answers as a server's would.
func TestTheSystemdHostReadsTheLedgerAheadBeforeTheServerStops(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ledgertest.Seed(t, dir)

	h := newStopProofHost(t, cleanAfter)
	h.host.cfg = &config.Config{Server: &config.ServerConfig{IdentityDir: dir}}
	said := &stopWatcher{t: t, h: h}
	h.host.env.Stdout = said

	if err := h.host.StopServer(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !said.read || strings.Contains(said.String(), "could not be read") {
		t.Errorf("the ledger was not read before the stop: %q", said.String())
	}
	if got := h.verbs(t); got != "stop" {
		t.Errorf("systemctl was asked %q, want one stop", got)
	}
}

// stopWatcher is a host's output that looks, as the ledger's line is written, at whether the server was stopped yet.
type stopWatcher struct {
	bytes.Buffer

	t    *testing.T
	h    *stopProofHost
	read bool
}

func (w *stopWatcher) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "the ledger, before the control plane stops") {
		w.read = w.h.verbs(w.t) == ""
	}

	return w.Buffer.Write(p)
}

// A STOP THAT IS NOT PROVED IS NOT A STOP. A bootout returns while the process is
// still draining; installing over a node whose guests may still be running is
// the failure the transaction exists to refuse.
func TestTheLaunchdHostRefusesAnUnprovedStop(t *testing.T) {
	t.Parallel()

	h, agents := macHost(t, &config.Config{Node: &config.NodeConfig{}})
	agents.unproved = true

	err := h.StopNode(t.Context())
	if err == nil || !strings.Contains(err.Error(), "not proved stopped") {
		t.Fatalf("an unproved stop was accepted: %v", err)
	}
}

// WHAT A ROLLBACK PUTS BACK ON A MAC: the binary the agents run, both plists
// from the directory launchd scans, the config and the provenance record. One
// list for both halves, read from the converger's own idea of where an agent
// lives rather than from $HOME.
func TestTheLaunchdHostPreservesTheMacsPaths(t *testing.T) {
	t.Parallel()

	h, agents := macHost(t, &config.Config{Server: &config.ServerConfig{}, Node: &config.NodeConfig{}})

	got := h.preservedPaths()

	want := []string{
		installedBinary,
		filepath.Join(agents.agentsDir, deploy.ServerAgentLabel+".plist"),
		filepath.Join(agents.agentsDir, deploy.NodeAgentLabel+".plist"),
		"/usr/local/etc/billet/billet.yaml",
		provenance.Path,
	}

	if !slices.Equal(got, want) {
		t.Errorf("the launchd host preserves\n  %v\nwant\n  %v", got, want)
	}
}

// A TART NODE PULLS WHAT IS ABSENT; ANY OTHER MAC PULLS NOTHING.
func TestTheLaunchdHostRefreshesImagesOnlyForTart(t *testing.T) {
	t.Parallel()

	tart := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderTart}}

	h, _ := macHost(t, tart)
	if err := h.PrepareImages(t.Context()); err == nil ||
		!strings.Contains(err.Error(), "tart was reached") {
		t.Errorf("a tart node did not reach the pull: %v", err)
	}

	docker := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}}

	h, _ = macHost(t, docker)
	if err := h.PrepareImages(t.Context()); err != nil {
		t.Errorf("a docker node reached the tart pull: %v", err)
	}
}

// THE PLATFORM SWITCH PICKS THE MAC'S HOST ON darwin AND REFUSES ANYTHING ELSE
// BEFORE A CLAIM. A dispatching node then reports the refusal, and the rollout
// backs off rather than cordoning a machine nothing could move.
func TestNewHostForPicksTheServiceManagerByPlatform(t *testing.T) {
	restore := cli.HostOS
	t.Cleanup(func() { cli.HostOS = restore })

	cfg := &config.Config{Node: &config.NodeConfig{}}
	journal := &hostupgrade.Journal{ToVersion: "v0.5.0"}

	cli.HostOS = "darwin"

	if h, err := newHostFor(processEnv(), cfg, "", "/staged", journal); err != nil {
		t.Fatalf("darwin: %v", err)
	} else if _, ok := h.(*launchdHost); !ok {
		t.Fatalf("darwin built %T, want the launchd host", h)
	}

	cli.HostOS = "linux"

	if h, err := newHostFor(processEnv(), cfg, "", "/staged", journal); err != nil {
		t.Fatalf("linux: %v", err)
	} else if _, ok := h.(*systemdHost); !ok {
		t.Fatalf("linux built %T, want the systemd host", h)
	}

	cli.HostOS = "freebsd"

	if _, err := newHostFor(processEnv(), cfg, "", "/staged", journal); err == nil {
		t.Fatal("a platform with no host implementation was accepted")
	}
}
