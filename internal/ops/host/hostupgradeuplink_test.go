package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/deploy"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/lifeops"
)

// uplinkSystemctl stands in for systemctl, answering `show` about the shaper's
// unit, or the browser gateway's, with the given states and refusing a restart,
// and records each call with the deadline it ran under.
type uplinkSystemctl struct {
	enabled, active string
	// main is the unit's main process, when it holds one.
	main      int
	calls     [][]string
	deadlines map[string]time.Time
}

func (s *uplinkSystemctl) run(ctx context.Context, _ string, args []string) ([]byte, error) {
	s.calls = append(s.calls, args)

	if d, ok := ctx.Deadline(); ok {
		s.deadlines[args[0]] = d
	}

	switch {
	case args[0] == "show" && (args[len(args)-1] == uplinkUnit || args[len(args)-1] == deploy.GatewayUnitName):
		return []byte("LoadState=loaded\nUnitFileState=" + s.enabled + "\nActiveState=" + s.active + "\n" +
			fmt.Sprintf("SubState=running\nResult=success\nMainPID=%d\nNRestarts=0\n"+
				"ExecMainStartTimestampMonotonic=1\n", s.main)), nil
	case args[0] == "restart":
		return nil, errors.New("Job for " + args[len(args)-1] + " failed")
	}

	return nil, errors.New("unexpected systemctl " + strings.Join(args, " "))
}

func uplinkHost(t *testing.T, s *uplinkSystemctl, out io.Writer) *systemdHost {
	t.Helper()

	s.deadlines = map[string]time.Time{}

	prev := newHostInspector
	newHostInspector = func() *lifeops.Inspector {
		return lifeops.NewInspector(lifeops.WithCommandRunner(s.run))
	}

	t.Cleanup(func() { newHostInspector = prev })

	env := cli.Env{Stdout: out, Stderr: io.Discard, Getenv: os.Getenv}

	return newSystemdHost(env, &config.Config{Node: &config.NodeConfig{}}, "/etc/billet/billet.yaml", "/tmp/staged", nil)
}

// THE TRANSACTION RESTARTS billet-uplink.service, under a bound of its own, and
// says so when the restart fails. Asserted at the systemctl the host runs, so a
// host that restarted another unit, or none, fails here.
func TestTheTransactionRestartsTheUplinkShaperUnderABound(t *testing.T) {
	s := &uplinkSystemctl{enabled: "enabled", active: "active"}
	h := uplinkHost(t, s, io.Discard)

	err := h.RestartUplink(t.Context())
	if err == nil || !strings.Contains(err.Error(), uplinkUnit) {
		t.Fatalf("a refused restart of the shaper answered %v; want an error naming %s", err, uplinkUnit)
	}

	if !slices.ContainsFunc(s.calls, func(c []string) bool {
		return slices.Equal(c, []string{"restart", "--", uplinkUnit})
	}) {
		t.Fatalf("the host never asked systemd to restart %s: %v", uplinkUnit, s.calls)
	}

	d, ok := s.deadlines["restart"]
	if !ok {
		t.Fatal("the shaper's restart ran under no deadline")
	}

	if remaining := time.Until(d); remaining > uplinkRestartBound || remaining < uplinkRestartBound-time.Minute {
		t.Fatalf("the shaper's restart ran under a deadline %s away; want %s", remaining.Round(time.Second),
			uplinkRestartBound)
	}
}

// A SHAPER AN OPERATOR DISABLED IS LEFT ALONE, and the transaction says so.
func TestTheTransactionLeavesADisabledUplinkShaperAlone(t *testing.T) {
	s := &uplinkSystemctl{enabled: "disabled", active: "active"}

	var out bytes.Buffer

	h := uplinkHost(t, s, &out)

	if err := h.RestartUplink(t.Context()); err != nil {
		t.Fatalf("a disabled shaper answered %v; want it left alone", err)
	}

	if slices.ContainsFunc(s.calls, func(c []string) bool { return c[0] == "restart" }) {
		t.Fatalf("a disabled shaper was restarted: %v", s.calls)
	}

	if want := "left " + uplinkUnit + " alone: not enabled"; !strings.Contains(out.String(), want) {
		t.Fatalf("the transaction said %q, want it to say %q", out.String(), want)
	}
}

// ON A MAC THERE IS NO SHAPER, and the transaction's step is nothing.
func TestALaunchdHostHasNoShaperToRestart(t *testing.T) {
	t.Parallel()

	if err := (&launchdHost{}).RestartUplink(t.Context()); err != nil {
		t.Fatalf("a Mac's shaper restart answered %v", err)
	}
}

// THE TRANSACTION RESTARTS billet-gateway.service, and leaves a disabled one alone,
// asserted at the systemctl the host runs.
func TestTheTransactionRestartsTheBrowserGateway(t *testing.T) {
	s := &uplinkSystemctl{enabled: "enabled", active: "active"}
	h := uplinkHost(t, s, io.Discard)

	_ = h.RestartGateway(t.Context()) //nolint:errcheck // the fake's restart is refused; the call is what is asserted

	if !slices.ContainsFunc(s.calls, func(c []string) bool {
		return slices.Equal(c, []string{"restart", "--", deploy.GatewayUnitName})
	}) {
		t.Fatalf("the host never asked systemd to restart %s: %v", deploy.GatewayUnitName, s.calls)
	}

	if _, ok := s.deadlines["restart"]; !ok {
		t.Fatal("the gateway's restart ran under no deadline")
	}

	disabled := &uplinkSystemctl{enabled: "disabled", active: "active"}

	var out bytes.Buffer

	if err := uplinkHost(t, disabled, &out).RestartGateway(t.Context()); err != nil {
		t.Fatalf("a disabled gateway answered %v; want it left alone", err)
	}

	if slices.ContainsFunc(disabled.calls, func(c []string) bool { return c[0] == "restart" }) {
		t.Fatalf("a disabled gateway was restarted: %v", disabled.calls)
	}

	if want := "left " + deploy.GatewayUnitName + " alone: not enabled"; !strings.Contains(out.String(), want) {
		t.Fatalf("the transaction said %q, want it to say %q", out.String(), want)
	}
}

// THE TRANSACTION ASKS WHETHER THE SHAPER ALREADY BECAME THE INSTALLED BILLET before it
// restarts one, since a restart takes the shaping off the line (#2439).
func TestTheTransactionAsksWhetherTheUplinkShaperMovedBeforeRestartingIt(t *testing.T) {
	s := &uplinkSystemctl{enabled: "enabled", active: "active"}
	h := uplinkHost(t, s, io.Discard)

	if err := h.RestartUplink(t.Context()); err == nil {
		t.Fatal("a refused restart answered no error")
	}

	if uplinkMoveWait < 3*time.Second {
		t.Errorf("the transaction waits %s for a shaper that looks every second", uplinkMoveWait)
	}

	asked := slices.IndexFunc(s.calls, func(c []string) bool {
		return c[0] == "show" && c[len(c)-1] == uplinkUnit && strings.Contains(strings.Join(c, " "), "MainPID")
	})
	restarted := slices.IndexFunc(s.calls, func(c []string) bool { return c[0] == "restart" })

	if asked < 0 || restarted < asked {
		t.Fatalf("the transaction ran %v; want the shaper's main process asked about before a restart", s.calls)
	}
}

// A SHAPER THAT RUNS THE INSTALLED BINARY IS LEFT ALONE, this test's own process standing
// in for it.
func TestTheTransactionLeavesAnUplinkShaperThatMovedAlone(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("no /proc/self/exe on this platform")
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	previous := installedBinary
	installedBinary = self
	t.Cleanup(func() { installedBinary = previous })

	var out bytes.Buffer
	s := &uplinkSystemctl{enabled: "enabled", active: "active", main: os.Getpid()}

	if err := uplinkHost(t, s, &out).RestartUplink(t.Context()); err != nil {
		t.Fatal(err)
	}

	if slices.ContainsFunc(s.calls, func(c []string) bool { return c[0] == "restart" }) {
		t.Fatalf("a shaper that runs the installed binary was restarted: %v", s.calls)
	}
	if want := "left " + uplinkUnit + " alone: it runs the installed binary already"; !strings.Contains(out.String(), want) {
		t.Fatalf("the transaction said %q, want it to say %q", out.String(), want)
	}
}
