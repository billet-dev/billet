package host

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/thinpool"
)

// NOTHING IS RUN UNTIL THE DRIVE IS NAMED TWICE AND THE NAMES AGREE: a missing flag,
// an unknown subcommand, a path that is no block device, or a confirmation naming
// another drive each refuse before any command reaches the host.
func TestThinPoolInitRunsNothingUntilTheDriveIsConfirmed(t *testing.T) {
	t.Parallel()

	notADevice := filepath.Join(t.TempDir(), "nvme1n1")
	if err := os.WriteFile(notADevice, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cases := map[string][]string{
		"no disk":            {"--erase", "nvme1n1"},
		"no confirmation":    {"--disk", notADevice},
		"not a block device": {"--disk", notADevice, "--erase", "nvme1n1"},
		"a character device": {"--disk", "/dev/null", "--erase", "null"},
	}

	// A REAL BLOCK DEVICE CONFIRMED UNDER ANOTHER NAME, where the host has one.
	if _, err := os.Stat("/sys/class/block/loop0"); err == nil {
		cases["another drive"] = []string{"--disk", "/dev/loop0", "--erase", "nvme1n1"}
	}

	for name, args := range cases {
		ran := false
		run := func(context.Context, string, ...string) ([]byte, error) {
			ran = true

			return nil, nil
		}

		var out bytes.Buffer
		if err := nodeThinPoolInit(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, args, run); err == nil {
			t.Errorf("%s: init answered", name)
		}

		if ran {
			t.Errorf("%s: init ran a command", name)
		}
	}

	if err := NodeThinPool(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, []string{"format"}); err == nil ||
		!strings.Contains(err.Error(), "init, inspect or recorded") {
		t.Errorf("an unknown subcommand answered %v", err)
	}
}

// RECORDED COUNTS WHAT A NODE'S POOL REGISTRY HOLDS, AND NEVER CALLS AN UNREADABLE ONE
// EMPTY (#707): the host role refuses to take a node's pool away while it records any
// volume, so its answer, and the fixtures the role is tested against, are the command's
// own over a real registry.
func TestThinPoolRecordedCountsTheRegistry(t *testing.T) {
	t.Parallel()

	recorded := func(t *testing.T, dir string) (string, error) {
		t.Helper()

		var out bytes.Buffer
		err := NodeThinPool(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{"recorded", "--state-dir", dir})

		return out.String(), err
	}

	none := t.TempDir()

	out, err := recorded(t, none)
	if err != nil {
		t.Fatalf("recorded over no registry = %v", err)
	}

	compareFixture(t, "node-thin-pool-recorded", "none", out)

	some := t.TempDir()

	reg, err := thinpool.OpenRegistry(some)
	if err != nil {
		t.Fatal(err)
	}

	mustOK(t, reg.RecordOrigin("billet-origin-a-g1", "ubuntu@g1"))

	for _, name := range []string{"billet-0123456789abcdef0123456789abcdef", "billet-fedcba9876543210fedcba9876543210"} {
		if _, err := reg.Reserve(name, "billet-origin-a-g1"); err != nil {
			t.Fatal(err)
		}
	}

	mustOK(t, reg.MarkDiscarded("billet-fedcba9876543210fedcba9876543210"))

	out, err = recorded(t, some)
	if err != nil {
		t.Fatalf("recorded over a registry of two volumes = %v", err)
	}

	if out != `{"volumes":2,"discarded":1}`+"\n" {
		t.Errorf("recorded over two volumes, one discarded = %q", out)
	}

	compareFixture(t, "node-thin-pool-recorded", "some", out)
	fixtureSetIs(t, "node-thin-pool-recorded", []string{"none", "some"})

	broken := t.TempDir()
	mustOK(t, os.WriteFile(filepath.Join(broken, "thin-volumes.json"), []byte("{not json"), 0o600))

	if out, err := recorded(t, broken); err == nil {
		t.Errorf("recorded over an unreadable registry answered %q, want could-not-tell", out)
	}

	if _, err := recorded(t, ""); err == nil {
		t.Error("recorded with no --state-dir answered")
	}
}

// INSPECT'S ANSWER IS ONE LINE OF JSON IN EACH STATE (#707), and the fixtures the host
// role is tested against are the command's own encoding of each; what each state is
// proved from is thinpool's (TestADriveIsInspectedAsBlankAsThePoolOrRefused). A drive it
// cannot read is an error and prints nothing.
func TestThinPoolInspectAnswersEachStateAsJSON(t *testing.T) {
	t.Parallel()

	for name, got := range map[string]thinpool.Inspection{
		"blank":   {Drive: "nvme2n1", State: thinpool.DriveBlank},
		"pool":    {Drive: "nvme2n1", State: thinpool.DrivePool},
		"refused": {Drive: "nvme2n1", State: thinpool.DriveRefused, Reason: "thinpool: nvme2n1 holds ceph_bluestore, so the drive is not billet's alone"},
	} {
		var out bytes.Buffer
		mustOK(t, writeJSONLine(cli.Env{Stdout: &out}, got))
		compareFixture(t, "node-thin-pool-inspect", name, out.String())
	}

	fixtureSetIs(t, "node-thin-pool-inspect", []string{"blank", "pool", "refused"})

	notADevice := filepath.Join(t.TempDir(), "nvme1n1")
	mustOK(t, os.WriteFile(notADevice, nil, 0o600))

	var out bytes.Buffer
	if err := nodeThinPoolInspect(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{"--disk", notADevice, "--json"},
		func(context.Context, string, ...string) ([]byte, error) { return nil, nil }); err == nil || out.Len() != 0 {
		t.Errorf("inspect of a path that is no block device = %v and printed %q, want an error alone", err, out.String())
	}
}
