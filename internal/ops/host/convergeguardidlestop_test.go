package host

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/idlestopmark"
)

// recordIdleStop writes the server's record of an idle stop begun on boot into f's server
// directory, as the controller writes it.
func recordIdleStop(t *testing.T, f *guardFixture, boot string) {
	t.Helper()

	mustOK(t, idlestopmark.Write(f.server, idlestopmark.New(boot, "i-0123456789abcdef0",
		time.Date(2026, 9, 9, 11, 59, 0, 0, time.UTC))))
}

// noGuard holds that no claim is left in f's upgrade root.
func noGuard(t *testing.T, f *guardFixture, what string) {
	t.Helper()

	if _, err := os.Lstat(f.active()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s left a claim at %s (%v)", what, f.active(), err)
	}
}

// NO CONVERGE BEGINS UNDER AN IDLE STOP (#2329): with the server's record of a stop on this boot,
// a hold and a prepare each publish their claim, read the record, withdraw the claim and refuse,
// saying what to do; a record of another boot is a host since started again, and the guard is
// taken; one that cannot be read refuses as could-not-tell, the claim withdrawn too.
func TestNoConvergeBeginsUnderAnIdleStop(t *testing.T) {
	t.Run("a hold, this boot's stop", func(t *testing.T) {
		f := newGuardFixture(t)
		recordIdleStop(t, f, "boot-1")

		err := guardRun(t, "hold", "--holder", "ci-1")
		if !errors.Is(err, errIdleStop) || !strings.Contains(err.Error(), "began at 2026-09-09T11:59:00Z") ||
			!strings.Contains(err.Error(), idlestopmark.FileName) {
			t.Fatalf("a hold under this boot's idle stop: %v, want refused naming the stop and what to do", err)
		}

		noGuard(t, f, "a hold refused under an idle stop")
	})

	t.Run("a prepare, this boot's stop", func(t *testing.T) {
		f := newGuardFixture(t)
		managedScript(t, f, "v0.10.0")
		recordIdleStop(t, f, "boot-1")

		o := runPrepare(t, "--holder", "ci-1", "--validate")
		mustOutcome(t, o, prepareRefused)

		if o.str("reason") != reasonIdleStop || o.code != 2 || !strings.Contains(o.str("next"), idlestopmark.FileName) {
			t.Errorf("a prepare under this boot's idle stop answered reason %q, exit %d, next %q", o.str("reason"),
				o.code, o.str("next"))
		}

		noGuard(t, f, "a prepare refused under an idle stop")
	})

	t.Run("another boot's stop", func(t *testing.T) {
		f := newGuardFixture(t)
		managedScript(t, f, "v0.10.0")
		recordIdleStop(t, f, "boot-0")

		mustOutcome(t, runPrepare(t, "--holder", "ci-1", "--validate"), prepareAcquired)
		mustOK(t, guardRun(t, "release", "--holder", "ci-1"))
		mustHold(t, "ci-2")
	})

	t.Run("a record that cannot be read", func(t *testing.T) {
		f := newGuardFixture(t)
		managedScript(t, f, "v0.10.0")
		mustOK(t, os.WriteFile(filepath.Join(f.server, idlestopmark.FileName), []byte("{\"schema\":1}\n"), 0o600))

		o := runPrepare(t, "--holder", "ci-1", "--validate")
		mustOutcome(t, o, prepareUnknown)

		if o.code != 3 {
			t.Errorf("a prepare beside an unreadable record exited %d, want 3", o.code)
		}

		noGuard(t, f, "a prepare beside an unreadable record")

		if err := guardRun(t, "hold", "--holder", "ci-1"); err == nil || !strings.Contains(err.Error(), "could not tell") {
			t.Errorf("a hold beside an unreadable record: %v, want could-not-tell", err)
		}

		noGuard(t, f, "a hold beside an unreadable record")
	})

	t.Run("a boot that cannot be read", func(t *testing.T) {
		f := newGuardFixture(t)
		recordIdleStop(t, f, "boot-1")
		guardIdleStopBoot = func() (string, error) { return "", errors.New("no /proc") }

		if err := guardRun(t, "hold", "--holder", "ci-1"); err == nil || !strings.Contains(err.Error(), "could not tell") {
			t.Errorf("a hold whose boot cannot be read: %v, want could-not-tell", err)
		}

		noGuard(t, f, "a hold whose boot cannot be read")
	})

	t.Run("no server directory", func(t *testing.T) {
		f := newGuardFixture(t)
		guardIdleStopDir = filepath.Join(f.parent, "no-server")

		mustHold(t, "ci-1")
	})
}

// THE RECORD IS READ ONCE THE CLAIM IS PUBLISHED (#2329): the stop writes its record and then reads
// the claim, so the guard must publish its claim and then read the record, or both could pass.
func TestTheGuardReadsTheIdleStopOnceItsClaimIsPublished(t *testing.T) {
	for name, begin := range map[string]func(t *testing.T, f *guardFixture){
		"hold": func(t *testing.T, _ *guardFixture) {
			t.Helper()
			mustHold(t, "ci-1")
		},
		"prepare": func(t *testing.T, f *guardFixture) {
			t.Helper()
			managedScript(t, f, "v0.10.0")
			mustOutcome(t, runPrepare(t, "--holder", "ci-1", "--validate"), prepareAcquired)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGuardFixture(t)
			reads := 0

			guardIdleStopRead = func(dir string) (idlestopmark.Mark, bool, error) {
				reads++

				if _, err := os.Stat(filepath.Join(f.active(), guardRecordName)); err != nil {
					t.Errorf("the idle stop's record was read before the guard was published: %v", err)
				}

				return idlestopmark.Read(dir)
			}

			begin(t, f)

			if reads != 1 {
				t.Errorf("the idle stop's record was read %d times, want once", reads)
			}
		})
	}
}

// WHAT IS UNDER WAY GOES ON UNDER AN IDLE STOP: a guard taken before the stop is released, and
// validated again by its holder, since refusing either would strand it.
func TestAGuardTakenBeforeAnIdleStopIsStillItsHolders(t *testing.T) {
	f := newGuardFixture(t)
	managedScript(t, f, "v0.10.0")
	mustOutcome(t, runPrepare(t, "--holder", "ci-1", "--validate"), prepareAcquired)

	recordIdleStop(t, f, "boot-1")

	mustOutcome(t, runPrepare(t, "--holder", "ci-1", "--validate"), prepareValidated)
	mustOK(t, guardRun(t, "hold", "--holder", "ci-1"))
	mustOK(t, guardRun(t, "release", "--holder", "ci-1"))
	noGuard(t, f, "a release under an idle stop")
}
