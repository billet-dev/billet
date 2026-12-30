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
	// down is every agent that does not come up, and ended how the server's process does.
	down  map[string]bool
	ended int
	// loaded is what LastStart answers.
	loaded string
}

func (f *fakeAgents) LastStart(context.Context, string) (string, error) { return f.loaded, nil }

func (f *fakeAgents) EndedWith(_ context.Context, label, after string, status int) (bool, error) {
	if after != "" {
		return false, errors.New("it was loaded already")
	}

	return f.down[label] && f.ended == status, nil
}

func (f *fakeAgents) up(label string) error {
	if f.down[label] {
		return errors.New("no process")
	}

	return nil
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

	return "the same pid survived", f.up(label)
}

func (f *fakeAgents) ProveStable(_ context.Context, label string) error {
	f.asked = append(f.asked, "prove "+label)

	return f.up(label)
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
		func(ctx context.Context) error { return h.StopNode(ctx, false) }, h.StopServer, h.StartServices,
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
		func(ctx context.Context) error { return h.StopNode(ctx, false) }, h.StopServer, h.StartServices,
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

// THE LEDGER A HOST HOLDS IS READ AHEAD, and none it does not hold. Its place, before the stop, is the transaction's
// (hostupgrade's TestAHealthyUpgradeRunsInOrder).
func TestAHostReadsOnlyItsOwnLedgerAhead(t *testing.T) {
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

			h.ReadLedgerAhead(t.Context())

			if strings.Contains(said.String(), "the ledger, before the control plane stops") != tc.read ||
				strings.Contains(said.String(), "could not be read") {
				t.Errorf("said %q, want read=%v of the configuration's own directory", said.String(), tc.read)
			}
		})
	}
}

// A STOP THAT IS NOT PROVED IS NOT A STOP. A bootout returns while the process is
// still draining; installing over a node whose guests may still be running is
// the failure the transaction exists to refuse.
func TestTheLaunchdHostRefusesAnUnprovedStop(t *testing.T) {
	t.Parallel()

	h, agents := macHost(t, &config.Config{Node: &config.NodeConfig{}})
	agents.unproved = true

	err := h.StopNode(t.Context(), false)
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

	// AND BEFORE THE STOP, where a failure is only said (#2558).
	var out strings.Builder
	h.env.Stdout = &out
	h.DownloadImages(t.Context())
	if !strings.Contains(out.String(), "tart was reached") {
		t.Errorf("before the stop a tart node said %q, want the pull reached", out.String())
	}

	docker := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}}

	h, _ = macHost(t, docker)
	if err := h.PrepareImages(t.Context()); err != nil {
		t.Errorf("a docker node reached the tart pull: %v", err)
	}

	out.Reset()
	h.env.Stdout = &out
	if h.DownloadImages(t.Context()) {
		t.Error("a Mac settled its images before the stop, so nothing asks after a long drain")
	}
	if out.Len() != 0 {
		t.Errorf("a docker node said %q before the stop, want no pull", out.String())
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
