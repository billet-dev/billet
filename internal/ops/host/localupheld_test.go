package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/deploy"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/lifeops"
	"github.com/billet-dev/billet/internal/retirement"
)

// pinned appends `release: {automatic: false}` with a pinned version to the configuration at
// path, as a host its operator pins says it.
func pinned(t *testing.T, path string) {
	t.Helper()

	appendToConfig(t, path, "release:\n  version: v0.79.0\n  automatic: false\n")
}

func appendToConfig(t *testing.T, path, text string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// A PINNED HOST'S UPDATE TIMERS ARE HELD OFF BY UP (#2222): under `release.automatic: false`
// up enables and arms the backup timer as on any control plane, but disables the upgrade timer
// the package left enabled, reads that back, and stops it, and stops the image refresh it never
// enabled, enabling and arming neither, so a host pinned by its operator keeps nothing scheduled
// that could act on a release.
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

// heldConfig is a pinned configuration loaded, for enableTimers called alone.
func heldConfig(t *testing.T) *config.Config {
	t.Helper()

	path := refreshConfig(t)
	pinned(t, path)

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

// THE HOLD IS THE HOST'S, NOT ITS ROLES' (#2222): a pinned host up brings up without its server
// still has both update timers held, since the package may have enabled both before any
// configuration said otherwise.
func TestUpHoldsBothUpdateTimersWhateverTheHostRuns(t *testing.T) {
	f := &fakeConverger{enabled: map[string]string{
		deploy.UpgradeTimerName: "enabled", deploy.ImagesRefreshTimerName: "enabled",
	}}

	enableTimers(t.Context(), processEnv(), f, heldConfig(t), lifeops.UpRequest{}, true)

	trace := strings.Join(f.trace, " → ")

	for _, timer := range []string{deploy.UpgradeTimerName, deploy.ImagesRefreshTimerName} {
		if !strings.Contains(trace, "disable "+timer+" → stop-timer "+timer) {
			t.Errorf("a pinned host without its server kept %s:\n  %s", timer, trace)
		}
	}
}

// A STATE BILLET HAS NO RULE FOR IS SAID AND LEFT (#2222): a timer enabled at runtime, or one
// systemd names no state for, is neither disabled nor stopped nor reported off, and the word
// systemd gave is said.
func TestUpLeavesAHeldTimerItCannotClassify(t *testing.T) {
	f := &fakeConverger{enabled: map[string]string{deploy.UpgradeTimerName: "enabled-runtime"}}

	var out bytes.Buffer

	holdTimer(t.Context(), cli.Env{Stdout: &out}, f, deploy.UpgradeTimerName)

	if len(f.trace) != 0 {
		t.Errorf("a runtime-enabled timer was acted on: %v", f.trace)
	}

	if !strings.Contains(out.String(), `systemd says "enabled-runtime"`) || strings.Contains(out.String(), "disabled and stopped") {
		t.Errorf("up did not say it left the timer as it is: %q", out.String())
	}
}

// A DISABLE THAT TAKES ANOTHER UNIT ALONG IS SAID (#2222): `systemctl disable` follows an
// `[Install] Also=`, which billet cannot stop, so a held timer whose disable also disabled the
// backup timer names it and the command that restores it.
func TestUpNamesWhatAHeldTimersDisableTookAlong(t *testing.T) {
	f := &fakeConverger{
		enabled: map[string]string{
			deploy.UpgradeTimerName: "enabled", deploy.BackupTimerName: "enabled",
		},
		alsoEnables: map[string]string{deploy.UpgradeTimerName: deploy.BackupTimerName},
	}

	var out bytes.Buffer

	holdTimer(t.Context(), cli.Env{Stdout: &out}, f, deploy.UpgradeTimerName)

	if !strings.Contains(out.String(), "disabling "+deploy.UpgradeTimerName+" also changed "+deploy.BackupTimerName) ||
		!strings.Contains(out.String(), "systemctl enable "+deploy.BackupTimerName) {
		t.Errorf("the backup timer the disable took along was not named: %q", out.String())
	}
}

// WHAT THE PACKAGE IS TOLD (#2222), on the wire: local prepare's answer carries update_timers,
// "enable" for a host with no configuration yet and for one that updates itself, "disable" for one
// that says `release.automatic: false` (a pinned host not yet commissioned among them, whose App
// ids a full load refuses), and "leave" for one that cannot be parsed or whose release block is
// invalid, which says neither.
func TestPrepareSaysWhatTheConfigurationAsksOfTheUpdateTimers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	automatic := refreshConfig(t)

	held := refreshConfig(t)
	pinned(t, held)

	uncommissioned := filepath.Join(dir, "template.yaml")
	template, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "billet.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	// THE TEMPLATE'S OWN RELEASE BLOCK, pinned as an operator pins it.
	pin := strings.Replace(string(template), "release:\n  channel: stable", "release:\n  automatic: false", 1)
	if pin == string(template) {
		t.Fatal("the packaged template's release block moved; this case no longer pins it")
	}

	if err := os.WriteFile(uncommissioned, []byte(pin), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := config.Load(uncommissioned); err == nil {
		t.Fatal("the packaged template loads whole; this case no longer proves a refused file still says its pin")
	}

	unparsable := filepath.Join(dir, "broken.yaml")
	if err := os.WriteFile(unparsable, []byte("server: [this is not a server block\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	badRelease := refreshConfig(t)
	appendToConfig(t, badRelease, "release:\n  version: latest\n  automatic: false\n")

	for name, c := range map[string]struct {
		path string
		want string
	}{
		"absent":         {filepath.Join(dir, "absent.yaml"), `"update_timers":"enable"`},
		"automatic":      {automatic, `"update_timers":"enable"`},
		"pinned":         {held, `"update_timers":"disable"`},
		"uncommissioned": {uncommissioned, `"update_timers":"disable"`},
		"unparsable":     {unparsable, `"update_timers":"leave"`},
		"bad release":    {badRelease, `"update_timers":"leave"`},
	} {
		b, err := json.Marshal(newPrepareAnswer(retirement.BootstrapResult{}, "billet:billet", c.path))
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(string(b), c.want) {
			t.Errorf("%s: local prepare answered %s, want %s", name, b, c.want)
		}
	}
}

// BILLET CHECK ON A PINNED HOST (#2222), through the call runCheck makes: an upgrade timer that
// is disabled and inactive (or failed) is right and said so; one enabled, or disabled but still
// armed, is said with the command that ends it; one systemd names no state for is could-not-tell,
// never off; and a host that updates itself is judged as before.
func TestCheckHoldsAPinnedHostsUpgradeTimerOff(t *testing.T) {
	realState, realEnabled := timerState, timerEnabled
	t.Cleanup(func() { timerState, timerEnabled = realState, realEnabled })

	held := heldConfig(t)

	for _, c := range []struct {
		unitFile, active string
		err              error
		want             string
	}{
		{"disabled", "inactive", nil, " is off, as release.automatic: false asks"},
		{"disabled", "failed", nil, " is off, as release.automatic: false asks"},
		{"enabled", "active", nil, " is enabled, though release.automatic is false: its runs do nothing"},
		{"disabled", "active", nil, " is disabled but still active"},
		{"", "inactive", nil, " is not installed here, so it schedules nothing"},
		{"", "active", nil, "could not tell how"},
		{"linked", "inactive", nil, "could not tell how"},
		{"", "", errors.New("no systemd"), "could not tell how"},
	} {
		timerState = func(context.Context, string) (string, string, string, error) {
			load := "loaded"
			if c.unitFile == "" {
				load = "not-found"
			}

			return load, c.unitFile, c.active, c.err
		}

		var out bytes.Buffer

		reportUpgradeTimer(t.Context(), cli.Env{Stdout: &out}, held)

		if !strings.Contains(out.String(), c.want) {
			t.Errorf("%s/%s: check said %q, want %q", c.unitFile, c.active, out.String(), c.want)
		}
	}

	automatic, err := config.Load(refreshConfig(t))
	if err != nil {
		t.Fatal(err)
	}

	timerEnabled = func(context.Context, string) (bool, error) { return false, nil }

	var out bytes.Buffer

	reportUpgradeTimer(t.Context(), cli.Env{Stdout: &out}, automatic)

	if !strings.Contains(out.String(), "is NOT enabled") {
		t.Errorf("a host that updates itself was not told its timer is off: %q", out.String())
	}
}
