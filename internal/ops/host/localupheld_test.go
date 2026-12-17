package host

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/deploy"
	"github.com/billet-dev/billet/internal/cli"
)

// pinned appends `release: {automatic: false}` with a pinned version to the configuration at
// path, as a host its operator pins says it.
func pinned(t *testing.T, path string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.WriteString("release:\n  version: v0.79.0\n  automatic: false\n"); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// A PINNED HOST'S UPDATE TIMERS ARE HELD OFF BY UP (#2222): under `release.automatic: false`
// up enables and arms the backup timer as on any control plane, but disables the upgrade timer
// the package left enabled and stops it, and stops the image refresh it never enabled, enabling
// and arming neither, so a host pinned by its operator keeps nothing scheduled that could act
// on a release.
func TestUpHoldsTheUpdateTimersOffOnAPinnedHost(t *testing.T) {
	asLinux(t)

	cfg := refreshConfig(t)
	pinned(t, cfg)

	f := stageUp(t, &fakeConverger{plan: bothUnits(), enabled: map[string]string{deploy.UpgradeTimerName: "enabled"}},
		githubVerified)

	out := capture(t, func() {
		if err := runLocalUp(t.Context(), processEnv(), upOptions{configPath: cfg, servicePath: cfg}); err != nil {
			t.Fatalf("a pinned firecracker control-plane host was refused: %v", err)
		}
	})

	trace := strings.Join(f.trace, " → ")

	for _, want := range []string{
		"enable " + deploy.BackupTimerName + " → start-timer " + deploy.BackupTimerName,
		"disable " + deploy.UpgradeTimerName + " → stop-timer " + deploy.UpgradeTimerName,
		"stop-timer " + deploy.ImagesRefreshTimerName,
	} {
		if !strings.Contains(trace, want) {
			t.Errorf("up did not %q:\n  %s", want, trace)
		}
	}

	for _, refused := range []string{
		"enable " + deploy.UpgradeTimerName, "start-timer " + deploy.UpgradeTimerName,
		"enable " + deploy.ImagesRefreshTimerName, "start-timer " + deploy.ImagesRefreshTimerName,
		"disable " + deploy.ImagesRefreshTimerName,
	} {
		if strings.Contains(trace, refused) {
			t.Errorf("up asked %q of a pinned host:\n  %s", refused, trace)
		}
	}

	if !strings.Contains(out, deploy.UpgradeTimerName+" disabled and stopped: release.automatic is false") {
		t.Errorf("up did not say why it held the upgrade timer off:\n%s", out)
	}
}

// WHAT THE PACKAGE IS TOLD (#2222): local prepare's answer enables the update timers for a host
// with no configuration yet and for one that updates itself, disables them for one that says
// `release.automatic: false`, and leaves them for a configuration it could not read, which says
// neither.
func TestPrepareSaysWhatTheConfigurationAsksOfTheUpdateTimers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	automatic := refreshConfig(t)

	held := refreshConfig(t)
	pinned(t, held)

	unreadable := filepath.Join(dir, "broken.yaml")
	if err := os.WriteFile(unreadable, []byte("server: [this is not a server block\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		path string
		want string
	}{
		"absent":     {filepath.Join(dir, "absent.yaml"), updateTimersEnable},
		"automatic":  {automatic, updateTimersEnable},
		"pinned":     {held, updateTimersDisable},
		"unreadable": {unreadable, updateTimersLeave},
	} {
		if got := updateTimersFor(c.path); got != c.want {
			t.Errorf("%s: the timers were told %q, want %q", name, got, c.want)
		}
	}
}

// BILLET CHECK ON A PINNED HOST (#2222): an upgrade timer that is off is right and said so, and
// one that is on is said to do nothing, with the command that turns it off.
func TestCheckHoldsAPinnedHostsUpgradeTimerOff(t *testing.T) {
	real := timerEnabled
	t.Cleanup(func() { timerEnabled = real })

	for _, c := range []struct {
		enabled bool
		want    string
	}{
		{false, deploy.UpgradeTimerName + " is off, as release.automatic: false asks"},
		{true, deploy.UpgradeTimerName + " is enabled, though release.automatic is false: its runs do nothing"},
	} {
		timerEnabled = func(context.Context, string) (bool, error) { return c.enabled, nil }

		var out bytes.Buffer

		reportHeldTimer(t.Context(), cli.Env{Stdout: &out}, "updates", deploy.UpgradeTimerName)

		if !strings.Contains(out.String(), c.want) {
			t.Errorf("enabled %t: check said %q, want %q", c.enabled, out.String(), c.want)
		}
	}
}
