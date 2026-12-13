package browsergateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// refusalHelperEnv carries, as JSON, the targets a helper process proves from inside whatever unit
// it was started in, printing its verdicts as JSON.
const refusalHelperEnv = "BILLET_TEST_GATEWAY_REFUSAL_HELPER"

// refusalHelperTargets is what the helper is handed.
type refusalHelperTargets struct {
	Dial string `json:"dial"`
	Path string `json:"path"`
}

func proveRefusalsHelper(targets string) int {
	var t refusalHelperTargets
	if err := json.Unmarshal([]byte(targets), &t); err != nil {
		fmt.Println("targets:", err)

		return 2
	}

	got := ProveRefusals(context.Background(), RefusalTargets{
		Dials: []RefusalDial{{What: "dial", Addr: netip.MustParseAddrPort(t.Dial)}}, Paths: []string{t.Path},
	}, 2*time.Second)

	out, err := json.Marshal(got)
	if err != nil {
		return 2
	}

	fmt.Println(string(out))

	return 0
}

// THE UNIT'S OWN DENIALS ARE WHAT THE PROOF READS AS HELD: as root, a process started by systemd as
// an account of its own with no capabilities, as the gateway runs, in a unit denying an address
// (IPAddressDeny) and making a path inaccessible (InaccessiblePaths), as the gateway's own unit does,
// reads the address unanswered and the path refused, where the same process as the same account in
// a unit without them reaches both, so the unit alone tells them apart. What the proof reads is the
// kernel's under systemd, never a constructed error.
func TestAUnitsOwnDenialsAreWhatTheProofReadsAsRefused(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which starts a transient unit")
	}

	if _, err := exec.LookPath("systemd-run"); err != nil {
		t.Skip("no systemd-run on this host")
	}

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			_ = c.Close()
		}
	}()

	// A DIRECTORY NOBODY MAY READ BUT FOR THE UNIT, under one nobody may search, and a copy of this
	// binary nobody may run: the runner's own temporary directory may sit under a home it cannot.
	shared, err := os.MkdirTemp("", "gwr") //nolint:usetesting // root's own, which nobody may search
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(shared) })

	if shared, err = filepath.EvalSymlinks(shared); err != nil || os.Chmod(shared, 0o755) != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(shared, "state")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(shared, "prover")
	if err := forkSafeWriteFile(bin, data, 0o755); err != nil {
		t.Fatal(err)
	}

	targets, err := json.Marshal(refusalHelperTargets{Dial: l.Addr().String(), Path: dir})
	if err != nil {
		t.Fatal(err)
	}

	run := func(t *testing.T, inUnit bool) []Refusal {
		t.Helper()

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		// THE SAME ACCOUNT EITHER WAY, so the unit's properties are all that differs.
		args := []string{"--quiet", "--wait", "--pipe", "--collect", "--property=User=nobody",
			"--property=CapabilityBoundingSet="}
		if inUnit {
			args = append(args, "--property=IPAddressDeny=127.0.0.1/32", "--property=InaccessiblePaths="+dir)
		}

		args = append(args, "--setenv="+refusalHelperEnv+"="+string(targets), bin)
		cmd := exec.CommandContext(ctx, "systemd-run", args...)

		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("the helper (in a unit %v): %v\n%s", inUnit, err, out)
		}

		var got []Refusal
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("the helper said %q: %v", out, err)
		}

		return got
	}

	verdicts := func(rs []Refusal) []string {
		out := make([]string, 0, len(rs))
		for _, r := range rs {
			out = append(out, r.Verdict)
		}

		return out
	}

	if got := verdicts(run(t, false)); !slices.Equal(got, []string{RefusalOpen, RefusalOpen}) {
		t.Errorf("in a unit without them: %v, want both open", got)
	}

	if got := verdicts(run(t, true)); !slices.Equal(got, []string{RefusalNoAnswer, RefusalRefused}) {
		t.Errorf("in a unit denying both: %v, want the address unanswered and the path refused", got)
	}
}
