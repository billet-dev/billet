package config

import (
	"strings"
	"testing"
	"time"
)

// idleStopConfig is a browser deployment that runs no job, serves applications' keys alone,
// runs its sessions on a lambda-microvm node in the same file, and stops its host after the
// window idle names.
func idleStopConfig(t *testing.T, idle string) string {
	t.Helper()

	body := noGitHubConfig(t, keysOnlyEdge+"  browsers:\n    golden_images: [chrome@verified]\n"+
		"  idle_stop:\n    after: "+idle+"\n")

	swapped := strings.Replace(body, firecrackerNode, lambdaMicroVMNode, 1)
	if swapped == body {
		t.Fatal("the fixture's node block has changed, so no lambda-microvm node was put in it")
	}

	return swapped + "release:\n  automatic: false\n"
}

// AN IDLE STOP IS TAKEN FOR A BROWSER DEPLOYMENT ON ONE HOST, with its window read whole.
func TestAnIdleStopIsTakenForABrowserDeploymentOnOneHost(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, idleStopConfig(t, "15m")))
	if err != nil {
		t.Fatalf("a browser deployment with an idle stop was refused: %v", err)
	}

	if after, err := cfg.Server.IdleStop.AfterDuration(); err != nil || after != 15*time.Minute {
		t.Errorf("its window reads %s, %v; want 15m", after, err)
	}
}

// AN IDLE WINDOW OUTSIDE ITS BOUNDS, OR NONE, IS REFUSED.
func TestAnIdleWindowOutsideItsBoundsIsRefused(t *testing.T) {
	t.Parallel()

	for _, idle := range []string{"4m59s", "24h1s", "soon", `""`, "-15m"} {
		if _, err := Load(writeConfig(t, idleStopConfig(t, idle))); err == nil ||
			!strings.Contains(err.Error(), "server.idle_stop.after") {
			t.Errorf("a window of %s: %v, want refused naming server.idle_stop.after", idle, err)
		}
	}

	for _, idle := range []string{"5m", "24h"} {
		if _, err := Load(writeConfig(t, idleStopConfig(t, idle))); err != nil {
			t.Errorf("a window of %s, at its bound, was refused: %v", idle, err)
		}
	}
}

// AN IDLE STOP IS REFUSED WHEREVER ITS NODE, ITS LEDGER OR ITS WORK MIGHT NOT BE THIS HOST'S
// ALONE, each refusal naming what makes it so.
func TestAnIdleStopIsRefusedWhereItsHostIsNotAlone(t *testing.T) {
	t.Parallel()

	base := idleStopConfig(t, "15m")

	for name, tc := range map[string]struct {
		config, want string
	}{
		"jobs":       {strings.Replace(base, "  jobs: false\n", "  jobs: true\n", 1), "runs jobs"},
		"remote":     {strings.Replace(base, "listen: 127.0.0.1:7717", "listen: 0.0.0.0:7717", 1), "not a literal loopback"},
		"localhost":  {strings.Replace(base, "listen: 127.0.0.1:7717", "listen: localhost:7717", 1), "not a literal loopback"},
		"postgresql": {idleStopPostgres(t, base), "keeps its ledger on postgres"},
		"no browsers": {strings.Replace(base, "  browsers:\n    golden_images: [chrome@verified]\n", "", 1),
			"runs no browser sessions"},
		"no edge": {strings.Replace(base, keysOnlyEdge, "", 1), "serves no edge"},
		"a tls router": {strings.Replace(base, "  jobs: false\n", "  jobs: false\n  tls_router:\n"+
			"    node_addr: billet.example.com:443\n    enroll_addr: enroll.example.com:443\n", 1), "tls_router"},
		"a firecracker node": {strings.Replace(base, lambdaMicroVMNode, firecrackerNode, 1), "no lambda-microvm node"},
		"a remote gateway":   {strings.Replace(base, localNodeGateway, remoteNodeGateway, 1), "gateway.control"},
		"automatic releases": {strings.Replace(base, "release:\n  automatic: false\n", "", 1), "release.automatic"},
		"github":             {withGitHub(t, base), "serves GitHub"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, tc.config))
			if err == nil || !strings.Contains(err.Error(), "server.idle_stop") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: %v, want refused naming server.idle_stop and %q", name, err, tc.want)
			}
		})
	}
}

// idleStopPostgres is base with its ledger on PostgreSQL rather than a state directory.
func idleStopPostgres(t *testing.T, base string) string {
	t.Helper()

	const sqlite = "  state_dir: /var/lib/billet/server\n"
	if !strings.Contains(base, sqlite) {
		t.Fatal("the fixture has no state_dir to replace")
	}

	return strings.Replace(base, sqlite, "  identity_dir: /var/lib/billet/server\n  state:\n    backend: postgres\n"+
		"    postgres:\n      dsn_env: BILLET_STATE_DSN\n", 1)
}

// WORKSPACES AND A POOL ARE REFUSED BESIDE AN IDLE STOP, read by its own rule: a deployment
// that serves no GitHub refuses both already, for its own reason, so the rule is asked alone.
func TestAnIdleStopRefusesWorkspacesAndAPool(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, idleStopConfig(t, "15m")))
	if err != nil {
		t.Fatal(err)
	}

	if errs := cfg.validateIdleStop(); len(errs) != 0 {
		t.Fatalf("the base refused: %v", errs)
	}

	for name, change := range map[string]func(*ServerConfig){
		"server.workspaces": func(s *ServerConfig) { s.Workspaces = &WorkspacesConfig{} },
		"server.pool":       func(s *ServerConfig) { s.Pool = &PoolConfig{} },
	} {
		withIt := *cfg
		server := *cfg.Server
		change(&server)
		withIt.Server = &server

		errs := withIt.validateIdleStop()
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), name) {
			t.Errorf("%s beside an idle stop: %v, want one refusal naming it", name, errs)
		}
	}
}

// withGitHub is base with validConfig's github section put back before its node.
func withGitHub(t *testing.T, base string) string {
	t.Helper()

	_, after, found := strings.Cut(validConfig, "github:\n")
	if !found {
		t.Fatal("the fixture has no github section")
	}

	section, _, found := strings.Cut(after, "node:\n")
	if !found {
		t.Fatal("the fixture has no node section after github")
	}

	withIt := strings.Replace(base, "node:\n", "github:\n"+section+"node:\n", 1)
	if withIt == base {
		t.Fatal("the base has no node section to put github before")
	}

	return withIt
}
