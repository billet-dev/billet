package hostupgrade

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// takes gives every part of a whole upgrade a time of its own, so a part left out or
// counted twice changes the sum.
var takes = map[string]time.Duration{
	"preserve": 1000 * time.Hour, "stop-node": 100 * time.Hour, "read-ledger-ahead": 10 * time.Hour,
	"stop-server": time.Second, "hide-binary": 2 * time.Second, "prepare-images": 4 * time.Second,
	"fence": 8 * time.Second, "snapshot": 16 * time.Second, "install-candidate": 32 * time.Second,
	"migrate": 64 * time.Second, "probe": 128 * time.Second, "start-services": 256 * time.Second,
	"prove-stable": 1000 * time.Hour,
}

func TestAnUpgradeKeepsHowLongTheControlPlaneWasDown(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*Journal)
		want   time.Duration
		known  bool
	}{
		"a controller": {change: func(*Journal) {}, want: 511 * time.Second, known: true},
		"an external ledger": {change: func(j *Journal) { j.Ledger = LedgerExternal },
			want: (511 - 8 - 16 - 64) * time.Second, known: true},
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
				if got, known := kept.ControlPlaneDown(); got != tc.want || known != tc.known {
					t.Errorf("down for %s, known %v; want %s, %v (%v)", got, known, tc.want, tc.known, kept.Took)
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
		"an older billet": {Step: StepCommitted},
	} {
		if down, known := j.ControlPlaneDown(); known {
			t.Errorf("%s: said %s", name, down)
		}
	}
}

// A RESUME MAY FIND THE CONTROL PLANE STOPPED, where reading ahead only adds to the downtime.
func TestAResumedUpgradeDoesNotReadAhead(t *testing.T) {
	t.Parallel()

	j := newJournal(t)
	j.Resumed = true
	h := &fakeHost{}

	if err := run(t, j, h); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(h.did, "read-ledger-ahead") || !slices.Contains(h.did, "stop-server") {
		t.Errorf("a resumed upgrade did %v", h.did)
	}
}
