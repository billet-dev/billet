package host

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/hostupgrade"
	"github.com/billet-dev/billet/internal/lifeops"
	"github.com/billet-dev/billet/internal/nodeending"
)

// provedNodeEndings proves every stop and admits every start: TestMain's
// default, for the tests that are not about the node's ending.
type provedNodeEndings struct{}

func (provedNodeEndings) InvocationBeforeStop(context.Context) (string, error) {
	return "inv-test", nil
}

func (provedNodeEndings) JudgeStop(context.Context, *config.Config, string, bool) nodeending.Judgement {
	return nodeending.Judgement{Verdict: nodeending.Proved, Answer: "proved", Proof: nodeending.ProofRecord}
}

func (provedNodeEndings) AdmitStart(context.Context, *config.Config) error { return nil }

// stopProofHost is a systemd host whose node unit is a state file a fake
// systemctl answers from: `stop` replaces it with the state the test names
// for after the stop, as systemd would after the process ended its own way.
type stopProofHost struct {
	host     *systemdHost
	state    string
	after    string
	stateDir string
}

const runningUnit = "ActiveState=active\nSubState=running\nResult=success\nMainPID=5\nJob=\nInvocationID=inv-1\n"

func newStopProofHost(t *testing.T, after string) *stopProofHost {
	t.Helper()

	dir := t.TempDir()
	h := &stopProofHost{state: filepath.Join(dir, "state"), after: filepath.Join(dir, "after"),
		stateDir: filepath.Join(dir, "node")}

	if err := os.MkdirAll(h.stateDir, 0o750); err != nil {
		t.Fatal(err)
	}

	systemctl := filepath.Join(dir, "systemctl")
	writeFile(t, systemctl, `#!/bin/sh
case "$1" in
show) for a in "$@"; do case "$a" in --property=*) grep "^${a#--property=}=" "`+h.state+`";; esac; done ;;
stop) echo stop >>"`+h.state+`.log"; cp "`+h.after+`" "`+h.state+`" ;;
start) echo start >>"`+h.state+`.log"; exit 1 ;;
*) exit 0 ;;
esac
`, 0o755)

	writeFile(t, h.state, runningUnit, 0o644)
	writeFile(t, h.after, after, 0o644)

	// ITS OWN DRAIN REQUEST: every `local down` test before it leaves one in the test binary's.
	prev := nodeDrainRequestFile
	nodeDrainRequestFile = filepath.Join(dir, "billet-node-drain")

	t.Cleanup(func() { nodeDrainRequestFile = prev })

	insp := lifeops.NewInspector(lifeops.WithSystemctl(systemctl))
	cfg := &config.Config{Node: &config.NodeConfig{StateDir: h.stateDir, Provider: config.ProviderDocker}}
	h.host = &systemdHost{ledgerHost: ledgerHost{env: processEnv(), cfg: cfg}, inspect: insp,
		converge: lifeops.NewConverger(insp)}

	return h
}

func (h *stopProofHost) record(t *testing.T, ending nodeending.Ending) {
	t.Helper()

	e, err := nodeending.Begin(h.stateDir, nodeending.Entry{InvocationID: "inv-1", PID: 5, Role: nodeending.RoleNode},
		nil)
	if err != nil {
		t.Fatal(err)
	}

	if ending != nodeending.Running {
		if err := e.End(ending, false); err != nil {
			t.Fatal(err)
		}
	}
}

func (h *stopProofHost) verbs(t *testing.T) string {
	t.Helper()

	body, err := os.ReadFile(h.state + ".log")
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	return strings.TrimSpace(string(body))
}

const (
	cleanAfter    = "ActiveState=inactive\nSubState=dead\nResult=success\nMainPID=0\nJob=\nInvocationID=\n"
	timedOutAfter = "ActiveState=failed\nSubState=failed\nResult=timeout\nMainPID=0\nJob=\nInvocationID=inv-1\n"
)

// THE UPGRADE'S NODE STOP IS PROVED BY THE STOPPED INVOCATION'S ENDING: a
// drain passes; a node killed at TimeoutStopSec fails the step even though
// `systemctl stop` exited 0, and so does one reset-failed made look clean,
// each naming the acknowledgement; a handoff passes unless an operation asked
// for a drain.
func TestTheUpgradesNodeStopIsProvedByItsEnding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ending  nodeending.Ending
		after   string
		drain   bool
		wantErr string
	}{
		{"a drain", nodeending.Drained, cleanAfter, false, ""},
		{"killed at the timeout", nodeending.Running, timedOutAfter, false, "acknowledge --invocation inv-1"},
		{"killed, then reset-failed", nodeending.Running, cleanAfter, false, "killed or crashed"},
		{"a handoff", nodeending.HandedOff, cleanAfter, false, ""},
		{"a handoff where a drain was asked", nodeending.HandedOff, cleanAfter, true, "required a drain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newStopProofHost(t, tc.after)
			h.record(t, tc.ending)

			prev := nodeDrainRequestFile
			nodeDrainRequestFile = filepath.Join(t.TempDir(), "drain")

			t.Cleanup(func() { nodeDrainRequestFile = prev })

			if tc.drain {
				writeFile(t, nodeDrainRequestFile, "drain\n", 0o644)
			}

			err := h.host.StopNode(t.Context(), false)

			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("StopNode = %v, want a proved stop", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("StopNode = %v, want a refusal saying %q", err, tc.wantErr)
			}

			if h.verbs(t) != "stop" {
				t.Errorf("systemctl was asked %q, want the one stop", h.verbs(t))
			}
		})
	}
}

// THE UPGRADE STARTS THE NODE ONLY OVER A PROVED ENDING: a node whose last
// process was killed is not started, and the start is not even asked for; a
// drained one is.
func TestTheUpgradeStartsTheNodeOnlyOverAProvedEnding(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ending    nodeending.Ending
		wantStart bool
	}{
		{"killed", nodeending.Running, false},
		{"drained", nodeending.Drained, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newStopProofHost(t, cleanAfter)
			writeFile(t, h.state, cleanAfter, 0o644)
			h.record(t, tc.ending)

			err := h.host.StartServices(t.Context())

			started := h.verbs(t) == "start"
			if started != tc.wantStart {
				t.Fatalf("StartServices = %v and systemctl was asked %q; want a start asked %v", err, h.verbs(t),
					tc.wantStart)
			}

			if !tc.wantStart && (err == nil || !strings.Contains(err.Error(), "is not started")) {
				t.Errorf("StartServices over a killed node = %v, want the gate's refusal", err)
			}
		})
	}
}

// ASKED TO DRAIN, THE UPGRADE WRITES THE REQUEST THE NODE READS AS IT STOPS (#2644), requires the
// drain, and withdraws the request however the stop ends; one another operation wrote stays. A
// request a run that died left is its successor's to withdraw.
func TestTheUpgradeAsksTheNodeToDrainAndWithdrawsIt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ending   nodeending.Ending
		leftover string // whose request is there before the stop: "", "another's" or "ours"
		wantErr  string
	}{
		{"it drains", nodeending.Drained, "", ""},
		{"it hands over all the same", nodeending.HandedOff, "", "required a drain"},
		{"another operation asked too", nodeending.Drained, "another's", ""},
		{"a run that died asked", nodeending.Drained, "ours", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newStopProofHost(t, cleanAfter)
			h.record(t, tc.ending)

			dir := t.TempDir()
			prev := nodeDrainRequestFile
			nodeDrainRequestFile = filepath.Join(dir, "drain")
			t.Cleanup(func() { nodeDrainRequestFile = prev })

			// What the node finds as it is stopped.
			systemctl := filepath.Join(filepath.Dir(h.state), "systemctl")
			body, err := os.ReadFile(systemctl)
			if err != nil {
				t.Fatal(err)
			}
			seen := filepath.Join(dir, "seen")
			writeFile(t, systemctl, strings.Replace(string(body), "stop) ",
				`stop) [ -e "`+nodeDrainRequestFile+`" ] && : >"`+seen+`"; `, 1), 0o755)

			h.host.journal = &hostupgrade.Journal{Dir: t.TempDir(), Step: hostupgrade.StepStaged}
			h.host.cfg.Node.Provider, h.host.cfg.Node.Ceph = config.ProviderFirecracker, &config.CephConfig{}

			switch tc.leftover {
			case "another's":
				writeFile(t, nodeDrainRequestFile, "drain\n", 0o644)
			case "ours":
				writeFile(t, nodeDrainRequestFile, h.host.drainRequest(), 0o644)
			}

			err = h.host.StopNode(t.Context(), true)
			if (tc.wantErr == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("StopNode = %v, want %q", err, tc.wantErr)
			}
			if _, err := os.Stat(seen); err != nil {
				t.Errorf("the node was stopped with no request to drain: %v", err)
			}

			_, err = os.Stat(nodeDrainRequestFile)
			if kept := err == nil; kept != (tc.leftover == "another's") {
				t.Errorf("after the stop the request is there: %v (%v)", kept, err)
			}
		})
	}
}

// A REQUEST ANOTHER OPERATION WROTE OVER THE UPGRADE'S IS NOT THE UPGRADE'S TO WITHDRAW, whichever
// of the two came first.
func TestTheUpgradeWithdrawsOnlyItsOwnDrainRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drain")

	if err := requestNodeDrainAs(path, "ours\n"); err != nil {
		t.Fatal(err)
	}
	if err := requestNodeDrain(path); err != nil {
		t.Fatal(err)
	}
	if err := requestNodeDrainAs(path, "ours\n"); err != nil {
		t.Fatal(err)
	}
	if err := withdrawNodeDrain(path, "ours\n"); err != nil {
		t.Fatal(err)
	}

	if body, err := os.ReadFile(path); err != nil || string(body) != "drain\n" {
		t.Errorf("the other operation's request is %q, %v, want it kept", body, err)
	}
}

// A REQUEST IS THERE WHOLE OR NOT AT ALL, and only a small regular file is read back as one.
func TestADrainRequestIsPublishedWholeAndReadBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drain")
	full := errors.New("no space left on device")
	disk := durablefile.Installer{SyncFile: func(*os.File) error {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the request is there before the disk has it: %v", err)
		}

		return full
	}}

	if err := publishNodeDrain(disk, path, "ours\n"); !errors.Is(err, full) {
		t.Errorf("publishNodeDrain = %v, want the disk's refusal", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a request that was never whole is there: %v", err)
	}

	large := strings.Repeat("x", maxNodeDrainRequest+1)
	writeFile(t, path, large, 0o644)
	if err := withdrawNodeDrain(path, large); err == nil || !strings.Contains(err.Error(), "read whose request") {
		t.Errorf("withdrawNodeDrain = %v, want a request larger than any refused", err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("a request nobody could read was removed: %v", err)
	}

	link := filepath.Join(t.TempDir(), "drain")
	writeFile(t, path, "ours\n", 0o644)
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := withdrawNodeDrain(link, "ours\n"); err == nil || !strings.Contains(err.Error(), "read whose request") {
		t.Errorf("withdrawNodeDrain = %v, want a link refused", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Errorf("a link nobody read was removed: %v", err)
	}
}

// THE BINARY IS HIDDEN ONLY ONCE THE DISK HAS IT SO, whether it is there or gone already.
func TestTheBinaryIsHiddenOnTheDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "billet")
	writeFile(t, path, "a billet", 0o755)

	var synced []string
	fail := errors.New("input/output error")
	disk := durablefile.Installer{SyncDir: func(dir string) error {
		synced = append(synced, dir)

		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the directory is flushed with the binary still in it: %v", err)
		}

		return fail
	}}

	for range 2 {
		if err := hideBinary(disk, path); !errors.Is(err, fail) {
			t.Errorf("hideBinary = %v, want the disk's refusal", err)
		}
	}

	if want := []string{filepath.Dir(path), filepath.Dir(path)}; !slices.Equal(synced, want) {
		t.Errorf("it flushed %v, want %v", synced, want)
	}
}

// A BINARY NOBODY COULD LOOK UP IS NOT ONE THAT IS THERE, nor one that is gone.
func TestABinaryThatCannotBeLookedUpIsNeitherThereNorGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "billet")

	if gone, err := binaryGone(path); !gone || err != nil {
		t.Errorf("an absent binary is %v, %v, want gone", gone, err)
	}

	writeFile(t, path, "a billet", 0o755)
	if gone, err := binaryGone(path); gone || err != nil {
		t.Errorf("a present binary is %v, %v, want there", gone, err)
	}
	if gone, err := binaryGone(filepath.Join(path, "under")); gone || err == nil {
		t.Errorf("a binary under a file is %v, %v, want an error", gone, err)
	}
}

// A HOST THAT BOOTS NO GUEST IMAGES IS NOT DRAINED FOR ONE: a run that carries on a journal from
// before the question was asked still lets a node with remote compute hand over.
func TestAnUpgradeDrainsNoNodeWithoutGuestImages(t *testing.T) {
	h := newStopProofHost(t, cleanAfter)
	h.record(t, nodeending.HandedOff)
	h.host.cfg.Node.Provider = config.ProviderEC2

	if err := h.host.StopNode(t.Context(), true); err != nil {
		t.Errorf("StopNode = %v, want the handoff to pass", err)
	}
	if err := h.host.ProveDrained(t.Context(), true); err != nil {
		t.Errorf("ProveDrained = %v, want nothing asked", err)
	}
}

// WHAT A GUEST IMAGE MAY BE BOOTED OVER (#2644): a drain the node recorded; systemd's word alone
// only for the run that judged the stop itself; never a handoff, and never a node that runs.
func TestAGuestImageIsBootedOnlyOverAProvedDrain(t *testing.T) {
	for _, tc := range []struct {
		name     string
		unit     string
		ending   nodeending.Ending // empty for a node that recorded none
		byRecord bool
		wantErr  string
	}{
		{"it drained", cleanAfter, nodeending.Drained, true, ""},
		{"it handed over", cleanAfter, nodeending.HandedOff, false, "never adopted it"},
		{"no ending, one run", cleanAfter, "", false, ""},
		{"no ending, carried on", cleanAfter, "", true, "only systemd speaks"},
		{"it runs again", runningUnit, nodeending.Drained, false, "not proved gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newStopProofHost(t, cleanAfter)
			h.host.cfg.Node.Provider, h.host.cfg.Node.Ceph = config.ProviderFirecracker, &config.CephConfig{}
			writeFile(t, h.state, tc.unit, 0o644)
			if tc.ending != "" {
				h.record(t, tc.ending)
			}

			err := h.host.ProveDrained(t.Context(), tc.byRecord)
			if (tc.wantErr == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("ProveDrained = %v, want %q", err, tc.wantErr)
			}
			if h.verbs(t) != "" {
				t.Errorf("proving the drain asked systemctl for %q", h.verbs(t))
			}
		})
	}
}

// A DRAIN WAITS FOR ITS CONTROL PLANE, so a run that finds the node started again beside the server
// the run before it stopped refuses, stopping nothing, rather than waiting on itself.
func TestACarriedOnUpgradeAsksForNoDrainWithItsServerStopped(t *testing.T) {
	for name, tc := range map[string]struct {
		server   string
		anothers bool // another operation asked for the drain, and this upgrade needs none
		wantErr  bool
	}{
		"the server is stopped":           {cleanAfter, false, true},
		"the server runs":                 {runningUnit, false, false},
		"another's drain, server stopped": {cleanAfter, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newStopProofHost(t, cleanAfter)
			h.record(t, nodeending.Drained)
			h.host.cfg.Node.Provider, h.host.cfg.Node.Ceph = config.ProviderFirecracker, &config.CephConfig{}
			h.host.cfg.Server = &config.ServerConfig{}
			h.host.journal = &hostupgrade.Journal{Dir: t.TempDir(), Resumed: true}

			dir := t.TempDir()
			prev := nodeDrainRequestFile
			nodeDrainRequestFile = filepath.Join(dir, "drain")
			t.Cleanup(func() { nodeDrainRequestFile = prev })

			if tc.anothers {
				writeFile(t, nodeDrainRequestFile, "drain\n", 0o644)
			}

			// systemctl answers the server from a file of its own.
			server := filepath.Join(dir, "server")
			writeFile(t, server, tc.server, 0o644)
			systemctl := filepath.Join(filepath.Dir(h.state), "systemctl")
			body, err := os.ReadFile(systemctl)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, systemctl, strings.Replace(string(body), `case "$1" in`+"\nshow) ",
				`case "$1 $*" in "show "*`+serverUnit+`*) cat "`+server+`"; exit ;; esac`+"\n"+`case "$1" in`+"\nshow) ", 1), 0o755)

			err = h.host.StopNode(t.Context(), !tc.anothers)
			if tc.wantErr != (err != nil) || err != nil && !strings.Contains(err.Error(), "could not finish the drain") {
				t.Errorf("StopNode = %v, want a refusal: %v", err, tc.wantErr)
			}
			if stopped := h.verbs(t) != ""; stopped == tc.wantErr {
				t.Errorf("systemctl was asked %q", h.verbs(t))
			}
			body, err = os.ReadFile(nodeDrainRequestFile)
			if tc.anothers && (err != nil || string(body) != "drain\n") {
				t.Errorf("another operation's request is %q, %v, want it kept", body, err)
			}
			if !tc.anothers && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a drain request was left: %q, %v", body, err)
			}
		})
	}
}

// A NODE ALREADY STOPPED IS JUDGED BY WHAT ITS LAST PROCESS LEFT: a retried
// upgrade over a node an earlier attempt stopped unproved is refused again,
// with nothing stopped; one that drained passes.
func TestTheUpgradeJudgesANodeThatWasAlreadyStopped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ending  nodeending.Ending
		wantErr string
	}{
		{"killed", nodeending.Running, "acknowledge --invocation inv-1"},
		{"drained", nodeending.Drained, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newStopProofHost(t, cleanAfter)
			writeFile(t, h.state, timedOutAfter, 0o644)
			h.record(t, tc.ending)

			err := h.host.StopNode(t.Context(), false)

			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("StopNode = %v, want what the drained node left proved", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("StopNode = %v, want a refusal saying %q", err, tc.wantErr)
			}

			if h.verbs(t) != "" {
				t.Errorf("systemctl was asked %q of a node with no process, want nothing", h.verbs(t))
			}
		})
	}
}

// A JOB SYSTEMD DID NOT ANSWER IS NOT NO JOB: an inactive node whose pending
// job is unknown may have a start queued, so nothing is stopped or judged.
func TestAnUnansweredJobIsNotNoJob(t *testing.T) {
	h := newStopProofHost(t, cleanAfter)
	writeFile(t, h.state, "ActiveState=inactive\nSubState=dead\nResult=success\nMainPID=0\nInvocationID=\n", 0o644)
	h.record(t, nodeending.Drained)

	if err := h.host.StopNode(t.Context(), false); err == nil || !strings.Contains(err.Error(), "did not answer Job") {
		t.Fatalf("StopNode with Job unanswered = %v, want could-not-tell", err)
	}
}

// A NODE ALREADY RUNNING IS NOT STARTED, SO THERE IS NOTHING TO ADMIT: a
// resumed upgrade whose services came up before it was interrupted is not
// refused by the gate.
func TestARunningNodeIsNotAdmittedAgain(t *testing.T) {
	h := newStopProofHost(t, cleanAfter)
	h.record(t, nodeending.Running)

	// The fake's start fails, so the error is the start's own, after the gate.
	err := h.host.StartServices(t.Context())
	if err == nil || !strings.Contains(err.Error(), "starting "+nodeUnit) {
		t.Fatalf("StartServices over a running node = %v, want past the gate to the start", err)
	}

	if h.verbs(t) != "start" {
		t.Errorf("systemctl was asked %q, want the start that proves the running node", h.verbs(t))
	}
}

// A RUNNING NODE IS ADMITTED WITHOUT THE RECORD'S LOCK: a state directory it
// cannot write (a read-only remount) does not refuse a start that starts
// nothing.
func TestARunningNodeNeedsNoLock(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}

	h := newStopProofHost(t, cleanAfter)

	if err := os.Chmod(h.stateDir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(h.stateDir, 0o700); err != nil {
			t.Error(err)
		}
	})

	if err := admitNodeStart(t.Context(), h.host.inspect, h.host.cfg); err != nil {
		t.Fatalf("admitNodeStart over a running node with an unwritable state directory = %v", err)
	}

	writeFile(t, h.state, cleanAfter, 0o644)

	if err := admitNodeStart(t.Context(), h.host.inspect, h.host.cfg); err == nil ||
		!strings.Contains(err.Error(), "is not started") {
		t.Fatalf("admitNodeStart over a stopped node whose record's lock cannot be taken = %v, want refused",
			err)
	}
}

// A NODE THAT CAME UP BETWEEN THE FIRST LOOK AND THE LOCKED ONE IS RUNNING: the
// gate admits it on the sample its judgement rests on, since a start of it
// starts nothing.
func TestANodeThatCameUpMeanwhileIsAdmitted(t *testing.T) {
	inactive := nodeending.Unit{ActiveState: "inactive", SubState: "dead", Result: "success", MainPID: "0",
		JobAnswered: true}
	active := nodeending.Unit{ActiveState: "active", SubState: "running", Result: "success", MainPID: "5",
		JobAnswered: true}

	dir := t.TempDir()
	if _, err := nodeending.Begin(dir, nodeending.Entry{InvocationID: "inv-1", PID: 5, Role: nodeending.RoleNode},
		nil); err != nil {
		t.Fatal(err)
	}

	calls := 0

	j := admitStart(dir, func() nodeending.Unit {
		calls++
		if calls == 1 {
			return inactive
		}

		return active
	})

	if j.Verdict != nodeending.Proved || !strings.Contains(j.Why, "starts nothing") || calls != 2 {
		t.Fatalf("the gate over a node that came up meanwhile = %s (%s) after %d looks, want admitted as "+
			"running after two", j.Answer, j.Why, calls)
	}
}

// A RUNNING SAMPLE THE VERDICT DOES NOT REST ON ADMITS NOTHING: the gate looks
// first (inactive), the unlocked judgement then sees the node running as its
// state directory appears, and the lock there is refused. The answer is the
// refusal, not an admission on the discarded sample.
func TestADiscardedRunningSampleAdmitsNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}

	inactive := nodeending.Unit{ActiveState: "inactive", SubState: "dead", Result: "success", MainPID: "0",
		JobAnswered: true}
	active := nodeending.Unit{ActiveState: "active", SubState: "running", Result: "success", MainPID: "5",
		JobAnswered: true}

	dir := filepath.Join(t.TempDir(), "made-meanwhile")

	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil && !os.IsNotExist(err) {
			t.Error(err)
		}
	})

	calls := 0

	j := admitStart(dir, func() nodeending.Unit {
		calls++
		if calls == 1 {
			return inactive
		}

		if err := os.Mkdir(dir, 0o500); err != nil {
			t.Fatal(err)
		}

		return active
	})

	if j.Verdict != nodeending.Unknown || !strings.Contains(j.Why, "as root") ||
		j.Sampled != (nodeending.Unit{}) {
		t.Fatalf("the gate over a discarded running sample = %s on %+v (%s), want could-not-tell on none",
			j.Answer, j.Sampled, j.Why)
	}
}

// THE HOST'S START GATE AND ITS JUDGEMENT OF A NODE ALREADY STOPPED TAKE THE
// RECORD'S LOCK: with a lock this user cannot create, both answer that the
// record is root's, which only the locked judgement says.
func TestTheHostsJudgementsTakeTheRecordsLock(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}

	h := newStopProofHost(t, cleanAfter)
	writeFile(t, h.state, cleanAfter, 0o644)

	if err := os.Chmod(h.stateDir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(h.stateDir, 0o700); err != nil {
			t.Error(err)
		}
	})

	checks := systemdNodeEndings{insp: h.host.inspect}

	if err := checks.AdmitStart(t.Context(), h.host.cfg); err == nil || !strings.Contains(err.Error(), "as root") {
		t.Errorf("the start gate = %v, want the locked judgement's refusal", err)
	}

	if j := checks.JudgeStop(t.Context(), h.host.cfg, "", true); !strings.Contains(j.Why, "as root") {
		t.Errorf("the judgement of a node already stopped = %s (%s), want the locked judgement's refusal",
			j.Answer, j.Why)
	}
}

// THE CHECKS `local up` AND `local down` USE ASK THE UNIT AND THE RECORD: the
// adapter behind the seam TestMain replaces, driven through a systemctl.
func TestTheSystemdChecksAskTheUnitAndTheRecord(t *testing.T) {
	h := newStopProofHost(t, cleanAfter)
	writeFile(t, h.state, timedOutAfter, 0o644)
	h.record(t, nodeending.Running)

	checks := systemdNodeEndings{insp: h.host.inspect}
	cfg := h.host.cfg

	if inv, err := checks.InvocationBeforeStop(t.Context()); err != nil || inv != "" {
		t.Fatalf("InvocationBeforeStop of a stopped node = %q, %v; want none", inv, err)
	}

	if err := checks.AdmitStart(t.Context(), cfg); err == nil ||
		!strings.Contains(err.Error(), "acknowledge --invocation inv-1") {
		t.Fatalf("AdmitStart over a killed node = %v, want the refusal naming the acknowledgement", err)
	}

	if j := checks.JudgeStop(t.Context(), cfg, "", true); j.Verdict != nodeending.Unproved {
		t.Fatalf("JudgeStop of a node already stopped killed = %s (%s), want unproved", j.Answer, j.Why)
	}

	writeFile(t, h.state, runningUnit, 0o644)

	if inv, err := checks.InvocationBeforeStop(t.Context()); err != nil || inv != "inv-1" {
		t.Fatalf("InvocationBeforeStop of a running node = %q, %v; want inv-1", inv, err)
	}
}
