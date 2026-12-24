package hostupgrade

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// takes gives every part of a whole upgrade a time of its own, so a part left out or
// counted twice changes the sum.
var takes = map[string]time.Duration{
	"preserve": 1000 * time.Hour, "download-images": 200 * time.Hour, "stop-node": 100 * time.Hour, "read-ledger-ahead": 10 * time.Hour,
	"stop-server": time.Second, "hide-binary": 2 * time.Second, "prepare-images": 4 * time.Second,
	"fence": 8 * time.Second, "snapshot": 16 * time.Second, "install-candidate": 32 * time.Second,
	"migrate": 64 * time.Second, "probe": 128 * time.Second, "start-services": 256 * time.Second,
	"record-installed": 512 * time.Second, "clear-fence": 1024 * time.Second, "prove-stable": 1000 * time.Hour,
}

func TestAnUpgradeKeepsHowLongTheControlPlaneWasDown(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*Journal)
		want   time.Duration
		known  bool
	}{
		"a controller": {change: func(*Journal) {}, want: 2047 * time.Second, known: true},
		"an external ledger": {change: func(j *Journal) { j.Ledger = LedgerExternal },
			want: (2047 - 8 - 16 - 64 - 1024) * time.Second, known: true},
		"a host with no control plane": {change: func(j *Journal) { j.ControlPlane = false }},
		"one carried on by a resume":   {change: func(j *Journal) { j.Resumed = true }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				j := newJournal(t)
				j.ControlPlane = true
				tc.change(j)

				if err := run(t, j, &fakeHost{takes: takes}); err != nil {
					t.Fatal(err)
				}

				// FROM THE DISK, where the next upgrade reads it.
				kept, err := ReadJournal(j.Dir)
				if err != nil {
					t.Fatal(err)
				}
				if got, known := kept.StopToStart(); got != tc.want || known != tc.known {
					t.Errorf("took %s, known %v; want %s, %v (%v)", got, known, tc.want, tc.known, kept.Took)
				}

				// EVERY PART BY NAME, the three before the stop among them, as a later release reads them.
				if want := []PartTime{{"downloaded", 720000}, {"drained", 360000}, {"read_ahead", 36000}, {"stopped", 3}, {"imaged", 4},
					{"fenced", 8}, {"snapshotted", 16}, {"installed", 32}, {"migrated", 64}, {"probed", 128},
					{"started", 1792}}; name == "a controller" && !slices.Equal(kept.Took, want) {
					t.Errorf("kept %v, want %v", kept.Took, want)
				}
			})
		})
	}
}

// NOTHING IS SAID OF AN UPGRADE THAT DID NOT WHOLLY HAPPEN.
func TestAnUpgradeThatDidNotFinishKnowsNoDowntime(t *testing.T) {
	t.Parallel()

	whole := make([]PartTime, 0, len(stoppedParts))
	for _, part := range stoppedParts {
		whole = append(whole, PartTime{Part: part, Seconds: 1})
	}

	for name, j := range map[string]Journal{
		"rolled back":     {Step: StepRolledBack, ControlPlane: true, Took: whole},
		"still probing":   {Step: StepProbed, ControlPlane: true, Took: whole},
		"never started":   {Step: StepCommitted, ControlPlane: true, Took: whole[:len(whole)-1]},
		"a clock moved":   {Step: StepCommitted, ControlPlane: true, Took: append(slices.Clone(whole), PartTime{PartStarted, -1})},
		"an older billet": {Step: StepCommitted, ControlPlane: true},
	} {
		if down, known := j.StopToStart(); known {
			t.Errorf("%s: said %s", name, down)
		}
	}
}

// A RESUME MAY FIND THE SERVICES STOPPED, where reading or downloading ahead only adds to the
// downtime.
func TestAResumedUpgradeDoesNothingAhead(t *testing.T) {
	t.Parallel()

	j := newJournal(t)
	j.Resumed = true
	h := &fakeHost{}

	if err := run(t, j, h); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(h.did, "read-ledger-ahead") || slices.Contains(h.did, "download-images") || !slices.Contains(h.did, "stop-server") {
		t.Errorf("a resumed upgrade did %v", h.did)
	}
}

// heedful is a host whose services start only for a caller still waiting, as systemctl
// under a context does.
type heedful struct{ *fakeHost }

func (h heedful) StartServices(ctx context.Context) error {
	return errors.Join(h.fakeHost.StartServices(ctx), ctx.Err())
}

// ENDED AS IT DOWNLOADED, AN UPGRADE STOPS NOTHING AND CORDONS NOTHING (#2558): both
// services still run, so it is a rollback, not a host nobody can speak for.
func TestAnUpgradeEndedWhileItDownloadedIsRolledBack(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	j := newJournal(t)
	h := &fakeHost{onDownload: cancel}

	err := Run(ctx, Request{Journal: j, Host: heedful{h}, Log: quiet()})
	if !errors.Is(err, ErrRolledBack) || errors.Is(err, ErrCordoned) || !errors.Is(err, context.Canceled) {
		t.Errorf("the ended upgrade answered %v, want it rolled back", err)
	}
	if slices.Contains(h.did, "stop-node") || slices.Contains(h.did, "stop-server") {
		t.Errorf("it stopped something after it was ended: %v", h.did)
	}
}

// fullDisk is a host whose disk fills as its services start, after the commit.
type fullDisk struct {
	*fakeHost

	dir string
}

func (h fullDisk) StartServices(ctx context.Context) error {
	return errors.Join(h.fakeHost.StartServices(ctx), os.Mkdir(filepath.Join(h.dir, JournalName+".new"), 0o700))
}

// A TIME THAT CANNOT BE KEPT CHANGES NOTHING about an upgrade that committed.
func TestAnUpgradeWhoseTimesCannotBeKeptIsStillCommitted(t *testing.T) {
	t.Parallel()

	j := newJournal(t)
	h := &fakeHost{}

	if err := Run(t.Context(), Request{Journal: j, Host: fullDisk{h, j.Dir}, Log: quiet()}); err != nil {
		t.Fatalf("a committed upgrade failed over its times: %v", err)
	}
	if !slices.Contains(h.did, "prove-stable") {
		t.Errorf("the services were not proved stable: %v", h.did)
	}

	kept, err := ReadJournal(j.Dir)
	if err != nil || kept.Step != StepCommitted {
		t.Errorf("the journal holds %+v (%v), want it committed", kept, err)
	}
}
