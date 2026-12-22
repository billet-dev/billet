package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provenance"
	"github.com/billet-dev/billet/internal/rollout"
	"github.com/billet-dev/billet/internal/state"
)

// waitingRollout records an open rollout on the fixture's ledger whose controller has not
// moved, and runs the clock the updater reads at the real time, after it was recorded.
func waitingRollout(t *testing.T, f *guardedFixture) *rollout.Rollout {
	t.Helper()

	var open *rollout.Rollout

	statusPlane(t, f.cfg.Server.IdentityDir, func(db *state.DB) {
		open = startStatusRollout(t, rollout.New(db), "v0.9.4", statusDigestC, "epyc-1")
	})

	runningAs(t, "v0.9.3")

	guardNow = time.Now

	return open
}

func statusText(t *testing.T, cfgPath string) string {
	t.Helper()

	var err error

	out := capture(t, func() { err = cmdRolloutStatus(t.Context(), processEnv(), []string{"--config", cfgPath}) })
	if err != nil {
		t.Fatalf("rollout status: %v", err)
	}

	return out
}

// `rollout status` SAYS WHY THE CONTROL PLANE'S OWN UPGRADE HAS NOT BEGUN, in both of its
// forms and through the command (#2441).
func TestRolloutStatusSaysWhyTheControllerWaits(t *testing.T) {
	for name, tc := range map[string]struct {
		stage  func(t *testing.T, f *guardedFixture)
		state  string
		says   string
		holder string
		since  string
	}{
		"nothing holds it": {
			stage: func(*testing.T, *guardedFixture) {},
			state: controllerDue, says: "recorded no failure since the rollout began",
		},
		"a converge guard": {
			stage: func(t *testing.T, _ *guardedFixture) {
				t.Helper()
				mustHold(t, "ci-1")
			},
			state: controllerGuarded, says: "held by ci-1 since ", holder: "ci-1",
		},
		"a guard whose record cannot be read": {
			stage: func(t *testing.T, f *guardedFixture) {
				t.Helper()
				mustHold(t, "ci-1")
				mustOK(t, os.WriteFile(f.active()+"/guard.json", []byte("{"), 0o600))
			},
			state: controllerGuarded, says: "its record cannot be read",
		},
		"a guard that was never published": {
			stage: func(t *testing.T, f *guardedFixture) {
				t.Helper()
				mustOK(t, os.MkdirAll(f.active(), 0o700))
			},
			state: controllerClaimed, says: "never returned from its publication",
		},
		"an upgrade root that cannot be read": {
			stage: func(t *testing.T, f *guardedFixture) {
				t.Helper()
				mustOK(t, os.RemoveAll(f.root))
				mustOK(t, os.WriteFile(f.root, nil, 0o600))
			},
			state: controllerUnknown, says: "could not tell whether anything holds its upgrade",
		},
		"a run that failed": {
			stage: func(t *testing.T, f *guardedFixture) {
				t.Helper()
				if err := hostUpgradeFromRollout(t.Context(), processEnv(), f.cfg, f.cfgPath, false); err == nil {
					t.Fatal("the updater's staged failure did not fail")
				}
			},
			state: controllerRefused, says: "the resolver was reached, staged stop",
		},
		"a run that failed before the rollout began": {
			stage: func(t *testing.T, _ *guardedFixture) {
				t.Helper()
				mustOK(t, os.MkdirAll(upgradeRoot, 0o700))
				guardNow = func() time.Time { return time.Now().Add(-time.Hour) }
				recordAttempt(processEnv(), errors.New("an older rollout's failure"))
			},
			state: controllerDue, says: "recorded no failure since the rollout began",
		},
		"a failure that cannot be read": {
			stage: func(t *testing.T, _ *guardedFixture) {
				t.Helper()
				mustOK(t, os.MkdirAll(upgradeRoot, 0o700))
				mustOK(t, os.WriteFile(attemptPath(), []byte("{"), 0o600))
			},
			state: controllerUnknown, says: "could not tell why its updater last failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGuardedFixture(t)
			waitingRollout(t, f)
			tc.stage(t, f)

			report, _, out := statusJSON(t, f.cfgPath)

			got := report.ControllerUpgrade
			if got == nil {
				t.Fatalf("the report says nothing of the controller's upgrade:\n%s", out)
			}

			if got.State != tc.state || !strings.Contains(got.Reason, tc.says) || got.Holder != tc.holder ||
				(got.Since != "") != (tc.holder != "") || got.Host != "control-01" {
				t.Errorf("the report says %+v, want %s holding %q, held by %q", *got, tc.state, tc.says, tc.holder)
			}

			text := statusText(t, f.cfgPath)
			if !strings.Contains(text, "controller pending\n           on control-01: ") || !strings.Contains(text, tc.says) {
				t.Errorf("the text does not say %q under the controller:\n%s", tc.says, text)
			}
		})
	}
}

// A ROLLOUT THAT WAITS FOR NO CONTROLLER SAYS NOTHING OF ONE, and a host already on the
// target is not said to be held.
func TestTheControllersUpgradeIsJudgedAgainstTheRollout(t *testing.T) {
	f := newGuardedFixture(t)
	open := waitingRollout(t, f)
	guarded := upgradeEvidence{controllerUpgrade: controllerUpgrade{Host: "h", State: controllerGuarded, Holder: "ci-1"}}

	if got := judgeControllerUpgrade(nil, guarded); got != nil {
		t.Errorf("with no rollout it says %+v", *got)
	}

	over, moved := *open, *open
	over.State, moved.ControllerPhase = rollout.StateAborted, rollout.PhaseCommitted

	for name, r := range map[string]*rollout.Rollout{"aborted": &over, "converged": &moved} {
		if got := judgeControllerUpgrade(r, guarded); got != nil {
			t.Errorf("an %s rollout says %+v", name, *got)
		}
	}

	runningAs(t, open.TargetVersion)

	if got := judgeControllerUpgrade(open, guarded); got.State != controllerOnTarget || got.Holder != "" {
		t.Errorf("a host on the target says %+v", *got)
	}

	// THE TARGET'S VERSION FROM ANOTHER MANIFEST IS NOT THE TARGET: the updater reinstalls it.
	sum, err := provenance.HashFile(testExecutable(t))
	mustOK(t, err)

	savedPath := provenance.Path
	provenance.Path = filepath.Join(t.TempDir(), "installed.json")
	t.Cleanup(func() { provenance.Path = savedPath })

	mustOK(t, provenance.Write(provenance.Record{
		Version: open.TargetVersion, ManifestDigest: statusDigestA, BinarySHA256: sum,
	}))

	if got := judgeControllerUpgrade(open, guarded); got.State != controllerGuarded {
		t.Errorf("a host on the target's version from another manifest says %+v", *got)
	}

	claimed := upgradeEvidence{controllerUpgrade: controllerUpgrade{State: controllerClaimed}}
	if got := judgeControllerUpgrade(open, claimed); got.State != controllerClaimed {
		t.Errorf("a transaction still proving the target says %+v", *got)
	}

	off := false
	f.cfg.Release = &config.ReleaseConfig{Automatic: &off}

	if got := gatherUpgradeEvidence(f.cfg); got.State != controllerManual {
		t.Errorf("a host with release.automatic false says %+v", got)
	}
}

func testExecutable(t *testing.T) string {
	t.Helper()

	exe, err := os.Executable()
	mustOK(t, err)

	return exe
}

// THE UPDATER'S LAST FAILURE GOES WHEN A RUN DOES NOT FAIL, or a report would name what no
// longer holds anything.
func TestTheUpdaterForgetsAFailureOnceARunDoesNot(t *testing.T) {
	f := newGuardedFixture(t)
	waitingRollout(t, f)

	run := func() error { return hostUpgradeFromRollout(t.Context(), processEnv(), f.cfg, f.cfgPath, false) }

	if err := run(); err == nil {
		t.Fatal("the staged failure did not fail")
	}

	if a, err := readAttempt(); err != nil || a == nil || !strings.Contains(a.Reason, "staged stop") {
		t.Fatalf("a failed run recorded %+v, %v", a, err)
	}

	mustHold(t, "ci-1")

	if err := run(); err != nil {
		t.Fatalf("a guarded run: %v", err)
	}

	if a, err := readAttempt(); err != nil || a != nil {
		t.Errorf("after a run that did not fail, %+v, %v is recorded", a, err)
	}
}

// A LONG FAILURE IS CUT AT A RUNE, and one that is not UTF-8 is still kept.
func TestTheUpdatersFailureIsBounded(t *testing.T) {
	withUpgradeRoot(t)

	recordAttempt(processEnv(), errors.New("\xff"+strings.Repeat("é", maxAttemptReason)))

	a, err := readAttempt()
	if err != nil || a == nil {
		t.Fatalf("read back %+v, %v", a, err)
	}

	if len(a.Reason) > maxAttemptReason+len(" [cut]") || !strings.HasSuffix(a.Reason, "é [cut]") {
		t.Errorf("kept %d bytes ending %q", len(a.Reason), a.Reason[len(a.Reason)-12:])
	}
}

// WHAT ROOT SAW REACHES THE REPORT IT RUNS AS THE LEDGER'S OWNER, which cannot read the
// upgrade root itself, on its standard input and in no argument.
func TestRootHandsTheReportWhatItSaw(t *testing.T) {
	f := newGuardedFixture(t)
	waitingRollout(t, f)
	mustHold(t, "ci-1")

	savedEUID, savedOwner, savedReexec := statusEUID, statusOwnerOf, statusReexec
	t.Cleanup(func() { statusEUID, statusOwnerOf, statusReexec = savedEUID, savedOwner, savedReexec })

	statusEUID = func() int { return 0 }
	statusOwnerOf = func(string) (uint32, uint32, error) { return 1001, 1001, nil }

	var childArgs []string

	statusReexec = func(ctx context.Context, env cli.Env, _, _ uint32, args []string) (int, error) {
		childArgs = args

		// THE CHILD IS THE OWNER, AND SEES NO GUARD OF ITS OWN: the root it would read is
		// gone, so only what it was handed can name one.
		statusEUID = func() int { return 1001 }
		upgradeRoot = t.TempDir()

		return 0, cmdRolloutStatus(ctx, env, args[2:])
	}

	report, _, out := statusJSON(t, f.cfgPath)

	if got := report.ControllerUpgrade; got == nil || got.State != controllerGuarded || got.Holder != "ci-1" {
		t.Errorf("the owner's report says %+v, want the guard root saw\n%s", got, out)
	}

	if joined := strings.Join(childArgs, " "); strings.Contains(joined, "ci-1") {
		t.Errorf("the guard's holder is in the child's arguments: %s", joined)
	}

	for name, handed := range map[string]io.Reader{"nothing": strings.NewReader(""), "not JSON": strings.NewReader("{")} {
		if got := readUpgradeEvidence(handed); got.State != controllerUnknown || got.Reason == "" {
			t.Errorf("handed %s, it says %+v, want could-not-tell", name, got)
		}
	}
}

// `rollout start` SAYS WHAT HOLDS THE CONTROLLER THEN, and nothing where nothing does.
func TestRolloutStartSaysWhatHoldsTheController(t *testing.T) {
	f := newGuardedFixture(t)
	open := waitingRollout(t, f)

	said := func() string {
		var out bytes.Buffer

		sayControllerWaits(cli.Env{Stdout: &out}, open, gatherUpgradeEvidence(f.cfg))

		return out.String()
	}

	if got := said(); got != "" {
		t.Errorf("with nothing holding it, it says %q", got)
	}

	mustHold(t, "ci-1")

	if got := said(); !strings.Contains(got, "has not begun") || !strings.Contains(got, "held by ci-1 since ") {
		t.Errorf("under a guard it says %q", got)
	}

	runningAs(t, open.TargetVersion)

	if got := said(); got != "" {
		t.Errorf("on the target already, it says %q", got)
	}
}
