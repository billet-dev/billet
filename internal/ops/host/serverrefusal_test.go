package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/deploy"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/lifeops"
)

// refusingSystemctl is a host whose control plane exits with status at every start. The node
// comes up when nodeUp is set.
type refusingSystemctl struct {
	nodeUp   bool
	status   int
	unread   bool
	recovers bool

	started []string
	starts  int
}

func (s *refusingSystemctl) run(_ context.Context, _ string, args []string) ([]byte, error) {
	unit := args[len(args)-1]
	up := unit == nodeUnit && s.nodeUp || unit == serverUnit && s.recovers && slices.Contains(s.started, nodeUnit)

	switch args[0] {
	case "get-property":
		// busctl, asked for the unit's arrays: each one empty.
		var out []byte
		for _, property := range args[4:] {
			out = fmt.Appendf(out, "%s 0\n", retireFakeArraySignature(property))
		}

		return out, nil
	case "start":
		s.started = append(s.started, unit)
		if unit == serverUnit {
			s.starts++
		}

		if !up {
			return nil, errors.New("Job for " + unit + " failed")
		}
	case "show":
		if s.unread && slices.Contains(args, "--property=ExecMainStatus") {
			return nil, errors.New("systemd did not answer")
		}

		// THE NODE IS COMING UP until it fails, so its start is admitted and is what fails.
		active, sub, pid := "failed", "failed", 0
		if unit == nodeUnit {
			active, sub = "activating", "auto-restart"
		}

		if up {
			active, sub, pid = "active", "running", 41
		}

		return fmt.Appendf(nil, "LoadState=loaded\nUnitFileState=enabled\nActiveState=%s\nSubState=%s\nResult=success\n"+
			"MainPID=%d\nNRestarts=0\nExecMainStartTimestampMonotonic=%d\nExecMainCode=1\nExecMainStatus=%d\n",
			active, sub, pid, 100+s.starts, s.status), nil
	}

	return nil, nil
}

func refusalHost(t *testing.T, s *refusingSystemctl) *systemdHost {
	t.Helper()

	inspector, wait := newHostInspector, stabilityWait
	newHostInspector = func() *lifeops.Inspector {
		return lifeops.NewInspector(lifeops.WithCommandRunner(s.run))
	}
	stabilityWait = time.Millisecond

	t.Cleanup(func() { newHostInspector, stabilityWait = inspector, wait })

	h := newSystemdHost(cli.Env{Stdout: io.Discard, Stderr: io.Discard, Getenv: os.Getenv}, &config.Config{
		Server: &config.ServerConfig{}, Node: &config.NodeConfig{StateDir: t.TempDir()},
	}, filepath.Join(t.TempDir(), "billet.yaml"), "/tmp/staged", nil)
	h.converge = lifeops.NewConverger(h.inspect, lifeops.WithStabilityWait(time.Millisecond))

	return h
}

// THE SERVER'S OWN WORD EXCUSES IT AND NOTHING ELSE DOES (#2621): only in a rollback that
// allows it, only by its status, and never the node, which starts all the same.
func TestOnlyAServerThatSaysItsLedgerRefusesItIsPassedOver(t *testing.T) {
	for name, c := range map[string]struct {
		s       refusingSystemctl
		allowed bool
		fails   string
		refused bool
	}{
		"refused":                  {s: refusingSystemctl{nodeUp: true, status: 76}, allowed: true, refused: true},
		"refused, outside one":     {s: refusingSystemctl{nodeUp: true, status: 76}, fails: serverUnit},
		"broken":                   {s: refusingSystemctl{nodeUp: true, status: 1}, allowed: true, fails: serverUnit},
		"could not tell":           {s: refusingSystemctl{nodeUp: true, status: 76, unread: true}, allowed: true, fails: serverUnit},
		"refused, its node down":   {s: refusingSystemctl{status: 76}, allowed: true, fails: nodeUnit},
		"refused, then it came up": {s: refusingSystemctl{nodeUp: true, status: 76, recovers: true}, allowed: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := refusalHost(t, &c.s)
			if c.allowed {
				h.ExcuseRefusedServer()
			}

			err := h.StartServices(t.Context())
			if err == nil && c.fails == nodeUnit {
				t.Error("a node that did not start was passed over")
			}

			if err == nil {
				err = h.ProveStable(t.Context())
			}

			if c.fails == "" && err != nil || c.fails != "" && (err == nil || !strings.Contains(err.Error(), c.fails)) {
				t.Errorf("the services answered %v, want a failure naming %q", err, c.fails)
			}

			if c.fails == "" && h.ServerRefused() != c.refused {
				t.Errorf("the server was refused: %v, want %v", h.ServerRefused(), c.refused)
			}

			if !slices.Contains(c.s.started, serverUnit) {
				t.Error("the control plane was not started")
			}
		})
	}
}

// A HOST BEING STOPPED HAS PROVED NOTHING ABOUT ITS CONTROL PLANE.
func TestAnInterruptedRollbackPassesOverNothing(t *testing.T) {
	s := &refusingSystemctl{nodeUp: true, status: 76}
	h := refusalHost(t, s)
	h.ExcuseRefusedServer()

	ctx, cancel := context.WithCancel(t.Context())
	h.refusal.mark(ctx, h.converge, serverUnit)
	s.starts++

	if !h.refusal.excuses(ctx, h.converge, serverUnit) {
		t.Fatal("the refusal was not taken before the interruption, so this proves nothing")
	}

	h.refusal.found = false

	cancel()

	if h.refusal.excuses(ctx, h.converge, serverUnit) || h.ServerRefused() {
		t.Error("an interrupted rollback took its server for refused")
	}
}

// AND A MAC THE SAME, by its own service manager.
func TestAMacPassesOverOnlyARefusedServer(t *testing.T) {
	server, node := deploy.ServerAgentLabel, deploy.NodeAgentLabel

	for name, c := range map[string]struct {
		down   []string
		ended  int
		loaded string
		later  bool
		ok     bool
	}{
		"refused":                {down: []string{server}, ended: 76, ok: true},
		"refused, then up":       {down: []string{server}, ended: 76, later: true, ok: true},
		"broken":                 {down: []string{server}, ended: 1},
		"loaded already":         {down: []string{server}, ended: 76, loaded: "3"},
		"refused, its node down": {down: []string{server, node}, ended: 76},
	} {
		t.Run(name, func(t *testing.T) {
			wait := stabilityWait
			stabilityWait = time.Millisecond

			t.Cleanup(func() { stabilityWait = wait })

			h, agents := macHost(t, &config.Config{Server: &config.ServerConfig{}, Node: &config.NodeConfig{}})
			agents.ended, agents.loaded, agents.down = c.ended, c.loaded, map[string]bool{}

			for _, label := range c.down {
				agents.down[label] = true
			}

			h.ExcuseRefusedServer()

			err := h.StartServices(t.Context())
			if err == nil && agents.down[node] {
				t.Error("a node that did not start was passed over")
			}

			if c.later {
				agents.down[server] = false
			}

			if err == nil {
				err = h.ProveStable(t.Context())
			}

			if (err == nil) != c.ok || c.ok && h.ServerRefused() == c.later {
				t.Errorf("it answered %v, refused %v, want passed over: %v", err, h.ServerRefused(), c.ok)
			}
		})
	}
}
