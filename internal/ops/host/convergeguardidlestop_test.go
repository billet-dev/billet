package host

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/idlestopmark"
)

// The boots and the instance a record names, as the kernel and EC2 spell them.
const (
	thisBoot     = "8b1e2c4a-3f5d-4e6b-9a7c-0d1e2f3a4b5c"
	earlierBoot  = "8b1e2c4a-3f5d-4e6b-9a7c-0d1e2f3a4b5d"
	idleInstance = "i-0123456789abcdef0"
)

// recordIdleStop writes the server's record of an idle stop begun on boot into f's server
// directory, as the controller writes it.
func recordIdleStop(t *testing.T, f *guardFixture, boot string) {
	t.Helper()

	mustOK(t, idlestopmark.Write(f.server, idlestopmark.New(boot, idleInstance,
		time.Date(2026, 9, 9, 11, 59, 0, 0, time.UTC))))
}

// noGuard holds that no claim is left in f's upgrade root.
func noGuard(t *testing.T, f *guardFixture, what string) {
	t.Helper()

	if _, err := os.Lstat(f.active()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s left a claim at %s (%v)", what, f.active(), err)
	}
}

// NO CONVERGE BEGINS UNDER AN IDLE STOP (#2329): with the server's record of a stop, of this boot or
// an earlier one, a hold and a prepare each publish their claim, read the record, withdraw the claim
// and refuse, saying what to do and quoting nothing the record holds; one that cannot be read
// refuses as could-not-tell, the claim withdrawn too; no server directory is no stop.
func TestNoConvergeBeginsUnderAnIdleStop(t *testing.T) {
	for _, boot := range []string{thisBoot, earlierBoot} {
		t.Run("a hold, a stop of boot "+boot[len(boot)-1:], func(t *testing.T) {
			f := newGuardFixture(t)
			recordIdleStop(t, f, boot)

			err := guardRun(t, "hold", "--holder", "ci-1")
			if !errors.Is(err, errIdleStop) || !strings.Contains(err.Error(), idlestopmark.FileName) ||
				!strings.Contains(err.Error(), "no guard is held") {
				t.Fatalf("a hold under an idle stop: %v, want refused naming what to do", err)
			}

			if strings.Contains(err.Error(), idleInstance) || strings.Contains(err.Error(), "11:59") {
				t.Errorf("the refusal quotes the record: %v", err)
			}

			noGuard(t, f, "a hold refused under an idle stop")
		})

		t.Run("a prepare, a stop of boot "+boot[len(boot)-1:], func(t *testing.T) {
			f := newGuardFixture(t)
			managedScript(t, f, "v0.10.0")
			recordIdleStop(t, f, boot)

			o := runPrepare(t, "--holder", "ci-1", "--validate")
			mustOutcome(t, o, prepareRefused)

			if o.str("reason") != reasonIdleStop || o.code != 2 || !strings.Contains(o.str("next"), idlestopmark.FileName) {
				t.Errorf("a prepare under an idle stop answered reason %q, exit %d, next %q", o.str("reason"), o.code,
					o.str("next"))
			}

			noGuard(t, f, "a prepare refused under an idle stop")
		})
	}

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

	t.Run("no server directory", func(t *testing.T) {
		f := newGuardFixture(t)
		guardIdleStopDir = filepath.Join(f.parent, "no-server")

		mustHold(t, "ci-1")
	})

	t.Run("a record removed", func(t *testing.T) {
		f := newGuardFixture(t)
		recordIdleStop(t, f, thisBoot)
		mustOK(t, idlestopmark.Remove(f.server))

		mustHold(t, "ci-1")
	})
}

// The devices a staged host's directories are on: the root disk's and the ledger volume's.
const (
	rootDisk = iota + 1
	ledgerDisk
)

// upFor is a host the kernel says has been up for seconds.
func upFor(t *testing.T, seconds string) {
	t.Helper()

	guardUptimeFile = filepath.Join(t.TempDir(), "uptime")
	mustOK(t, os.WriteFile(guardUptimeFile, []byte(seconds+" 1.00\n"), 0o600))
}

// volumeHost is f's host, just booted, with the role's mount unit for a volume at the record's
// directory, the disk mounted there as mounted says at each stat.
func volumeHost(t *testing.T, f *guardFixture, mounted func() int) {
	t.Helper()

	mustOK(t, os.WriteFile(filepath.Join(guardIdleStopUnits, mountUnit(f.server)),
		[]byte("[Mount]\nWhere="+f.server+"\n"), 0o644))
	upFor(t, "42.17")

	guardIdleStopStat = func(path string, st *syscall.Stat_t) error {
		switch path {
		case f.server:
			st.Dev = stagedDev(mounted())
		case filepath.Dir(f.server):
			st.Dev = stagedDev(rootDisk)
		default:
			return syscall.ENOENT
		}

		return nil
	}
}

// NO RECORD IS PROVED ONLY ON A MOUNTED VOLUME (#2329): where the host role mounts a volume at
// the record's directory, finding none admits a converge only with something mounted there before the
// read and after it, since an empty mount point says nothing of the volume's record. No host without
// that mount unit is asked.
func TestNoRecordIsProvedOnlyOnAMountedVolume(t *testing.T) {
	refused := func(t *testing.T, f *guardFixture, names string) {
		t.Helper()

		o := runPrepare(t, "--holder", "ci-1", "--validate")
		mustOutcome(t, o, prepareUnknown)

		if o.code != 3 || !strings.Contains(o.str("why"), names) {
			t.Errorf("answered exit %d, why %q; want 3, naming %q", o.code, o.str("why"), names)
		}

		noGuard(t, f, "a prepare beside an unproved volume")
	}

	stage := func(t *testing.T) *guardFixture {
		t.Helper()

		f := newGuardFixture(t)
		managedScript(t, f, "v0.10.0")

		return f
	}

	t.Run("its volume", func(t *testing.T) {
		f := stage(t)
		volumeHost(t, f, func() int { return ledgerDisk })

		mustHold(t, "ci-1")
	})

	t.Run("nothing mounted", func(t *testing.T) {
		f := stage(t)
		volumeHost(t, f, func() int { return rootDisk })

		refused(t, f, "not mounted")
	})

	// AN ADOPTION WHOSE MOUNT FAILED LEAVES THE UNIT AND NO MOUNT, and the next converge is what mounts
	// it: once no stop asked before the boot can still land, the guard lets it.
	t.Run("nothing mounted, up past a landing", func(t *testing.T) {
		f := stage(t)
		volumeHost(t, f, func() int { return rootDisk })
		upFor(t, "179.99")
		refused(t, f, "not mounted")

		upFor(t, "180.00")
		mustHold(t, "ci-1")
	})

	t.Run("nothing mounted, up for who knows how long", func(t *testing.T) {
		for _, says := range []string{"5.0.0", "soon", "-5.00"} {
			f := stage(t)
			volumeHost(t, f, func() int { return rootDisk })
			upFor(t, says)
			refused(t, f, "how long this host has been up could not be read")
		}
	})

	t.Run("mounted as the record was read", func(t *testing.T) {
		f := stage(t)
		disk := rootDisk
		volumeHost(t, f, func() int { return disk })

		guardIdleStopRead = func(dir string) (idlestopmark.Mark, bool, error) {
			m, found, err := idlestopmark.Read(dir)
			disk = ledgerDisk

			return m, found, err
		}

		refused(t, f, "not mounted")
	})

	t.Run("unmounted as the record was read", func(t *testing.T) {
		f := stage(t)
		disk := ledgerDisk
		volumeHost(t, f, func() int { return disk })

		guardIdleStopRead = func(dir string) (idlestopmark.Mark, bool, error) {
			disk = rootDisk

			return idlestopmark.Read(dir)
		}

		refused(t, f, "not mounted")
	})

	t.Run("a record found beneath refuses as a record", func(t *testing.T) {
		f := stage(t)
		volumeHost(t, f, func() int { return rootDisk })
		recordIdleStop(t, f, thisBoot)

		o := runPrepare(t, "--holder", "ci-1", "--validate")
		mustOutcome(t, o, prepareRefused)
	})

	// WHAT THE ROLE LEAVES ON ORDINARY HOSTS IS NEVER REFUSED: a server unit that requires a mount
	// unit an interrupted adoption has not written yet, and a retired server's mask.
	t.Run("an adoption not finished", func(t *testing.T) {
		f := stage(t)
		mustOK(t, os.WriteFile(filepath.Join(guardIdleStopUnits, serverUnit),
			[]byte("[Unit]\nRequires="+mountUnit(f.server)+"\n"), 0o644))

		mustHold(t, "ci-1")
	})

	t.Run("a masked server", func(t *testing.T) {
		stage(t)
		mustOK(t, os.Symlink("/dev/null", filepath.Join(guardIdleStopUnits, serverUnit)))

		mustHold(t, "ci-1")
	})
}

// THE MOUNT UNIT IS NAMED AS THE HOST ROLE NAMES IT, so the guard finds the one the role wrote for
// the packaged directory.
func TestTheGuardNamesTheLedgerMountAsTheRoleDoes(t *testing.T) {
	t.Parallel()

	for dir, want := range map[string]string{
		"/var/lib/billet/server": "var-lib-billet-server.mount",
		"/srv/billet-a/server/":  `srv-billet\x2da-server.mount`,
	} {
		if got := mountUnit(dir); got != want {
			t.Errorf("mountUnit(%q) = %q, want %q", dir, got, want)
		}
	}
}

// THE RECORD IS READ ONCE THE CLAIM IS DURABLE (#2329): the stop writes its record and then reads
// the claim, so the guard must publish its claim, the root flushed last, and only then read the
// record, or both could pass.
func TestTheGuardReadsTheIdleStopOnceItsClaimIsDurable(t *testing.T) {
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

			var ops []guardOp

			guardHook = func(op guardOp) error {
				ops = append(ops, op)

				return nil
			}

			reads := 0

			guardIdleStopRead = func(dir string) (idlestopmark.Mark, bool, error) {
				reads++

				if len(ops) == 0 || ops[len(ops)-1].Kind != "fsync" ||
					filepath.Clean(ops[len(ops)-1].Path) != filepath.Clean(f.root) {
					t.Errorf("the idle stop's record was read before the root was flushed over the guard; last "+
						"operation %v", ops[max(0, len(ops)-1):])
				}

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

// AN ACQUISITION INTERRUPTED BETWEEN ITS PUBLICATION AND ITS CHECK leaves a guard its holder's retry
// takes up: the retry asks too, and refuses, keeping the guard, which a stop that finds it undoes
// itself for.
func TestAHoldersRetryIsAskedUnderAnIdleStop(t *testing.T) {
	for name, retry := range map[string]func(t *testing.T) error{
		"hold": func(t *testing.T) error {
			t.Helper()

			return guardRun(t, "hold", "--holder", "ci-1")
		},
		"prepare --no-change": func(t *testing.T) error {
			t.Helper()

			o := runPrepare(t, "--holder", "ci-1", "--no-change")
			if o.str("outcome") != prepareRefused || o.str("reason") != reasonIdleStop {
				t.Errorf("a prepare --no-change taking up a guard under an idle stop answered %q, %q", o.str("outcome"),
					o.str("reason"))
			}

			return o.err
		},
		"prepare": func(t *testing.T) error {
			t.Helper()

			o := runPrepare(t, "--holder", "ci-1", "--validate")
			if o.str("outcome") != prepareRefused || o.str("reason") != reasonIdleStop ||
				!strings.Contains(o.str("why"), "the guard is kept") {
				t.Errorf("a prepare taking up a guard under an idle stop answered %q, %q: %s", o.str("outcome"),
					o.str("reason"), o.str("why"))
			}

			return o.err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGuardFixture(t)
			managedScript(t, f, "v0.10.0")

			// THE INTERRUPTED ACQUISITION: a guard published before the stop's record was written.
			mustOutcome(t, runPrepare(t, "--holder", "ci-1", "--validate"), prepareAcquired)
			recordIdleStop(t, f, thisBoot)

			if err := retry(t); err == nil {
				t.Fatal("the holder's retry under an idle stop took the guard up")
			}

			if _, err := os.Stat(filepath.Join(f.active(), guardRecordName)); err != nil {
				t.Errorf("the refused retry withdrew the guard: %v", err)
			}
		})
	}
}

// WHAT IS UNDER WAY GOES ON UNDER AN IDLE STOP: a run naming the guard it took (--expect-id) is
// validated again, and the guard is released, since refusing either would strand it.
func TestAGuardTakenBeforeAnIdleStopIsStillItsRunsToRelease(t *testing.T) {
	f := newGuardFixture(t)
	managedScript(t, f, "v0.10.0")

	first := runPrepare(t, "--holder", "ci-1", "--validate")
	mustOutcome(t, first, prepareAcquired)

	recordIdleStop(t, f, thisBoot)

	mustOutcome(t, runPrepare(t, "--holder", "ci-1", "--validate", "--expect-id", first.str("id")), prepareValidated)
	mustOK(t, guardRun(t, "release", "--holder", "ci-1"))
	noGuard(t, f, "a release under an idle stop")
}
