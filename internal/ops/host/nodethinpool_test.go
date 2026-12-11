package host

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/thinpool"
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
		!strings.Contains(err.Error(), "init, inspect, recorded, abandon or forget-origin") {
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

	for _, name := range []string{"billet-0123456789abcdef0123456789abcdef", "billet-fedcba9876543210fedcba9876543210",
		"billet-00112233445566778899aabbccddeeff"} {
		if _, err := reg.Reserve(name, "billet-origin-a-g1"); err != nil {
			t.Fatal(err)
		}
	}

	mustOK(t, reg.MarkDiscarded("billet-fedcba9876543210fedcba9876543210"))

	out, err = recorded(t, some)
	if err != nil {
		t.Fatalf("recorded over a registry of two volumes = %v", err)
	}

	if out != `{"volumes":3,"discarded":1,"origins":1}`+"\n" {
		t.Errorf("recorded over three volumes, one discarded, on one origin = %q", out)
	}

	compareFixture(t, "node-thin-pool-recorded", "some", out)
	fixtureSetIs(t, "node-thin-pool-recorded", []string{"none", "some"})

	// AN ORIGIN KEPT FOR ANOTHER STORE (#1503) IS AMONG THE ORIGINS, though the registry no
	// longer names it: it pins its generation there, so the role keeps the pool; and a record
	// of them that cannot be read is could-not-tell.
	kept := t.TempDir()
	mustOK(t, os.WriteFile(filepath.Join(kept, "thin-origin-stores.json"), []byte(`{"origins":[{"name":`+
		`"billet-origin-a-g0","generation":"ubuntu@g0","store":"ceph:other/billet-cache"}]}`), 0o600))

	if out, err := recorded(t, kept); err != nil || out != `{"volumes":0,"discarded":0,"origins":1}`+"\n" {
		t.Errorf("recorded over one origin kept for another store = %q, %v", out, err)
	}

	mustOK(t, os.WriteFile(filepath.Join(kept, "thin-origin-stores.json"), []byte("{"), 0o600))

	if out, err := recorded(t, kept); err == nil || out != "" {
		t.Errorf("recorded over an unreadable record of origins' stores = %v and printed %q", err, out)
	}

	broken := t.TempDir()
	mustOK(t, os.WriteFile(filepath.Join(broken, "thin-volumes.json"), []byte("{not json"), 0o600))

	if out, err := recorded(t, broken); err == nil || out != "" {
		t.Errorf("recorded over an unreadable registry = %v and printed %q, want could-not-tell alone", err, out)
	}

	if out, err := recorded(t, ""); err == nil || out != "" {
		t.Errorf("recorded with no --state-dir = %v and printed %q", err, out)
	}
}

// INSPECT ANSWERS WHAT THE DRIVE WAS FOUND TO BE, ONE LINE OF JSON UNDER --json AND A
// SENTENCE WITHOUT (#707), and the fixtures the host role is tested against are its own
// stdout over each state; what each state is proved from is thinpool's
// (TestADriveIsInspectedAsBlankAsThePoolOrRefused). A drive it cannot read is an error and
// prints nothing.
func TestThinPoolInspectAnswersWhatTheDriveIs(t *testing.T) {
	t.Parallel()

	const disk = "/dev/disk/by-id/nvme-TEST_DRIVE_934450T"

	answers := map[string]thinpool.Inspection{
		"blank": {Drive: "nvme2n1", State: thinpool.DriveBlank},
		"pool":  {Drive: "nvme2n1", State: thinpool.DrivePool},
		"refused": {Drive: "nvme2n1", State: thinpool.DriveRefused,
			Reason: "it is not billet's pool (the pool's label billet-thin-metadata names no partition), and not " +
				"blank (thinpool: nvme2n1p1 holds ceph_bluestore, so the drive is not blank)"},
	}

	run := func(t *testing.T, answer thinpool.Inspection, err error, args ...string) (string, error) {
		t.Helper()

		var out bytes.Buffer
		asked := ""
		inspect := func(_ context.Context, d string) (thinpool.Inspection, error) {
			asked = d

			return answer, err
		}

		got := nodeThinPoolInspect(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, args, inspect)
		if asked != disk && got == nil {
			t.Errorf("inspect asked about %q, want %q", asked, disk)
		}

		return out.String(), got
	}

	for name, answer := range answers {
		out, err := run(t, answer, nil, "--disk", disk, "--json")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		compareFixture(t, "node-thin-pool-inspect", name, out)

		text, err := run(t, answer, nil, "--disk", disk)
		if err != nil || !strings.HasPrefix(text, "nvme2n1 is "+string(answer.State)) ||
			!strings.Contains(text, answer.Reason) {
			t.Errorf("%s: the sentence is %q, %v", name, text, err)
		}
	}

	fixtureSetIs(t, "node-thin-pool-inspect", []string{"blank", "pool", "refused"})

	if out, err := run(t, thinpool.Inspection{}, errors.New("the kernel lists no block device nvme9n1"), "--disk",
		disk, "--json"); err == nil || out != "" || !strings.Contains(err.Error(), "could not be told") {
		t.Errorf("inspect of a drive that cannot be read = %v and printed %q, want an error alone", err, out)
	}

	if out, err := run(t, answers["pool"], nil, "--json"); err == nil || out != "" {
		t.Errorf("inspect with no --disk = %v and printed %q", err, out)
	}

	// AND THE SUBCOMMAND IS ROUTED TO IT: a path that is no block device reaches the real
	// inspection, which refuses it as could-not-tell.
	notADevice := filepath.Join(t.TempDir(), "nvme1n1")
	mustOK(t, os.WriteFile(notADevice, nil, 0o600))

	var out bytes.Buffer
	if err := NodeThinPool(t.Context(), cli.Env{Stdout: &out, Stderr: &out},
		[]string{"inspect", "--disk", notADevice, "--json"}); err == nil ||
		!strings.Contains(err.Error(), "could not be told") || out.Len() != 0 {
		t.Errorf("billet node thin-pool inspect of a file = %v and printed %q", err, out.String())
	}
}
