package host

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/deploy"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/lifeops"
)

// THE TIMERS ARE DECIDED UNDER THE LOCK (#2222): a configuration pinned after up first loaded it,
// while its check runs under the lifecycle lock, is the one the update timers are held by.
func TestUpDecidesTheUpdateTimersFromTheConfigurationUnderTheLock(t *testing.T) {
	asLinux(t)

	cfg := refreshConfig(t)

	f := stageUp(t, &fakeConverger{plan: bothUnits(), enabled: map[string]string{deploy.UpgradeTimerName: "enabled"}},
		githubVerified)

	staged := check
	check = func(ctx context.Context, env cli.Env, opts checkOptions) (checkReport, error) {
		pinned(t, cfg)

		return staged(ctx, env, opts)
	}

	capture(t, func() {
		if err := runLocalUp(t.Context(), processEnv(), upOptions{configPath: cfg, servicePath: cfg}); err != nil {
			t.Fatalf("up: %v", err)
		}
	})

	trace := strings.Join(f.trace, " → ")

	if strings.Contains(trace, "start-timer "+deploy.UpgradeTimerName) ||
		!strings.Contains(trace, "disable "+deploy.UpgradeTimerName+" → stop-timer "+deploy.UpgradeTimerName) {
		t.Errorf("up decided the upgrade timer from the configuration it read before the lock:\n  %s", trace)
	}
}

// A SERVER THAT RUNS NO IMAGE REFRESH HOLDS IT ALL THE SAME (#2222): a pinned control plane whose
// node takes up no image still has the refresh timer held, since the package may have enabled it.
func TestUpHoldsTheRefreshTimerOnAServerThatRunsNone(t *testing.T) {
	path := serviceConfig(t)
	pinned(t, path)

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	f := &fakeConverger{enabled: map[string]string{deploy.ImagesRefreshTimerName: "enabled"}}

	enableTimers(t.Context(), processEnv(), f, cfg, lifeops.UpRequest{WantServer: true}, true)

	trace := strings.Join(f.trace, " → ")

	if !strings.Contains(trace, "disable "+deploy.ImagesRefreshTimerName+" → stop-timer "+deploy.ImagesRefreshTimerName) ||
		!strings.Contains(trace, "enable "+deploy.BackupTimerName+" → start-timer "+deploy.BackupTimerName) {
		t.Errorf("a pinned server did not hold the refresh timer and arm its backup:\n  %s", trace)
	}
}

// A CONFIGURATION THAT CANNOT BE READ AGAIN DEFERS THE UPDATE TIMERS ALONE (#2222): the backup
// timer is armed as on any control plane, and neither update timer is enabled or held.
func TestUpArmsTheBackupWhenTheUpdatePolicyIsUnknown(t *testing.T) {
	f := &fakeConverger{enabled: map[string]string{deploy.UpgradeTimerName: "enabled"}}

	enableTimers(t.Context(), processEnv(), f, heldConfig(t), lifeops.UpRequest{WantServer: true}, false)

	trace := strings.Join(f.trace, " → ")

	if trace != "enable "+deploy.BackupTimerName+" → start-timer "+deploy.BackupTimerName {
		t.Errorf("up did %q with the update policy unknown, want the backup timer alone", trace)
	}
}

// A DISABLE THAT FAILED IS READ ALL THE SAME (#2222): `systemctl disable` can remove a timer's
// links and still exit non-zero, so a timer that reads disabled after it is stopped and said, and
// one that still reads enabled is said with the command, never as disabled.
func TestUpReadsAHeldTimersDisableWhateverItAnswered(t *testing.T) {
	for _, partly := range []bool{true, false} {
		f := &fakeConverger{
			enabled:       map[string]string{deploy.UpgradeTimerName: "enabled"},
			disableEr:     map[string]error{deploy.UpgradeTimerName: errors.New("exit status 1")},
			disablePartly: map[string]bool{deploy.UpgradeTimerName: partly},
		}

		var out bytes.Buffer

		holdTimer(t.Context(), cli.Env{Stdout: &out}, f, deploy.UpgradeTimerName)

		stopped := strings.Contains(strings.Join(f.trace, " "), "stop-timer "+deploy.UpgradeTimerName)

		if partly != stopped || partly != strings.Contains(out.String(), "disabled and stopped") {
			t.Errorf("a disable that failed having removed its links %t: stopped %t, said %q", partly, stopped, out.String())
		}
	}
}

// THE OTHER HELD TIMER IS NEVER ADVISED BACK (#2222): a disable that took the image refresh along
// says so, without the command that would enable what the pin holds off.
func TestUpDoesNotAdviseRestoringAHeldTimer(t *testing.T) {
	f := &fakeConverger{
		enabled: map[string]string{
			deploy.UpgradeTimerName: "enabled", deploy.ImagesRefreshTimerName: "enabled",
		},
		alsoEnables: map[string]string{deploy.UpgradeTimerName: deploy.ImagesRefreshTimerName},
	}

	var out bytes.Buffer

	holdTimer(t.Context(), cli.Env{Stdout: &out}, f, deploy.UpgradeTimerName)

	if strings.Contains(out.String(), "systemctl enable "+deploy.ImagesRefreshTimerName) ||
		!strings.Contains(out.String(), "which release.automatic: false holds off too") {
		t.Errorf("the refresh timer's going was said wrongly: %q", out.String())
	}
}

// A TIMER SYSTEMD NAMES NO UNIT-FILE STATE FOR IS LEFT AND SAID (#2222): an empty state is not
// proof of absence, so up neither acts on it nor says it schedules nothing.
func TestUpLeavesAHeldTimerWithNoUnitFileState(t *testing.T) {
	f := &fakeConverger{enabled: map[string]string{deploy.ImagesRefreshTimerName: ""}}

	var out bytes.Buffer

	holdTimer(t.Context(), cli.Env{Stdout: &out}, f, deploy.ImagesRefreshTimerName)

	if len(f.trace) != 0 || !strings.Contains(out.String(), `systemd says ""`) ||
		strings.Contains(out.String(), "schedules nothing") {
		t.Errorf("a timer with no unit-file state was acted on or said wrongly: %v %q", f.trace, out.String())
	}
}

// THE REFRESH TIMER'S LINE FOLLOWS THE PIN (#2222): held off is right under it, and a host that
// updates itself is told an off timer leaves its images to age out.
func TestCheckHoldsAPinnedHostsRefreshTimerOff(t *testing.T) {
	realState, realEnabled := timerState, timerEnabled
	t.Cleanup(func() { timerState, timerEnabled = realState, realEnabled })

	timerState = func(context.Context, string) (string, string, string, error) {
		return "loaded", "disabled", "inactive", nil
	}
	timerEnabled = func(context.Context, string) (bool, error) { return false, nil }

	var held, automatic bytes.Buffer

	reportRefreshTimer(t.Context(), cli.Env{Stdout: &held}, heldConfig(t))

	free, err := config.Load(refreshConfig(t))
	if err != nil {
		t.Fatal(err)
	}

	reportRefreshTimer(t.Context(), cli.Env{Stdout: &automatic}, free)

	if !strings.Contains(held.String(), deploy.ImagesRefreshTimerName+" is off, as release.automatic: false asks") {
		t.Errorf("a pinned host's refresh timer was not said off: %q", held.String())
	}

	if !strings.Contains(automatic.String(), "is NOT enabled") {
		t.Errorf("a host that updates itself was not told its refresh timer is off: %q", automatic.String())
	}
}

// A CONFIGURATION BROKEN UNDER THE LOCK STILL ARMS THE BACKUP (#2222): up, finding it cannot read
// the configuration again, says the update timers were left, and arms the backup timer as on any
// control plane, enabling and holding neither update timer.
func TestUpArmsTheBackupWhenTheConfigurationBreaksUnderTheLock(t *testing.T) {
	asLinux(t)

	cfg := refreshConfig(t)

	f := stageUp(t, &fakeConverger{plan: bothUnits(), enabled: map[string]string{deploy.UpgradeTimerName: "enabled"}},
		githubVerified)

	staged := check
	check = func(ctx context.Context, env cli.Env, opts checkOptions) (checkReport, error) {
		report, err := staged(ctx, env, opts)
		appendToConfig(t, cfg, "this is not yaml: [\n")

		return report, err
	}

	out := capture(t, func() {
		// WHAT UP ANSWERS IS NOT THIS TEST'S: a configuration broken under the lock may fail a later
		// step; what it did with the timers before that is.
		if err := runLocalUp(t.Context(), processEnv(), upOptions{configPath: cfg, servicePath: cfg}); err != nil {
			t.Logf("up answered %v", err)
		}
	})

	trace := strings.Join(f.trace, " → ")

	if !strings.Contains(trace, "enable "+deploy.BackupTimerName+" → start-timer "+deploy.BackupTimerName) {
		t.Errorf("up did not arm the backup with its configuration broken under the lock:\n  %s", trace)
	}

	for _, timer := range []string{deploy.UpgradeTimerName, deploy.ImagesRefreshTimerName} {
		if strings.Contains(trace, timer) {
			t.Errorf("up acted on %s without the configuration's word:\n  %s", timer, trace)
		}
	}

	if !strings.Contains(out, "the update timers were left as they are") {
		t.Errorf("up did not say it left the update timers:\n%s", out)
	}
}
