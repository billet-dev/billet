package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// THE SHARED TEST CEPH CLUSTER'S SCRIPTS PARSE (#1701), each executable but the names they
// source; they run only on a host with Docker and root, by hand.
func TestTheTestCephScriptsParse(t *testing.T) {
	t.Parallel()

	scripts, err := filepath.Glob(filepath.Join("testceph", "*.sh"))
	if err != nil || len(scripts) == 0 {
		t.Fatalf("no scripts under testceph: %v", err)
	}

	for _, s := range scripts {
		if out, err := exec.CommandContext(t.Context(), "bash", "-n", s).CombinedOutput(); err != nil {
			t.Errorf("%s: %v: %s", s, err, out)
		}

		info, err := os.Stat(s)
		if err != nil {
			t.Fatal(err)
		}

		sourced := filepath.Base(s) == "testceph-env.sh"
		if executable := info.Mode()&0o111 != 0; executable == sourced {
			t.Errorf("%s: executable %t; only the names it sources are not", s, executable)
		}
	}
}

// THE CLUSTER'S HOMES IDENTITY HOLDS EXACTLY BILLET'S CAPS, by billet's name for it, and its
// pools are none of production's (#1701): what the scripts grant is what
// internal/store/ceph's ProvisioningCaps says a deployment's provisioning identity holds,
// never a hand copy that drifts from it.
func TestTheTestCephClusterGrantsBilletsCaps(t *testing.T) {
	t.Parallel()

	out, err := exec.CommandContext(t.Context(), "bash", "-c",
		`. testceph/testceph-env.sh && printf '%s\n' "$TC_FS" "$TC_GROUP" "$TC_HOMES_USER" "$TC_HOMES_MON" `+
			`"$TC_HOMES_MGR" "$TC_IMAGES" "$TC_CACHE"`).Output()
	if err != nil {
		t.Fatalf("source testceph-env.sh: %v", err)
	}

	got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(got) != 7 {
		t.Fatalf("testceph-env.sh's names: %q", got)
	}

	fs, group := got[0], got[1]
	mon, mgr := ceph.ProvisioningCaps(fs, group)

	if want := config.DefaultHomesUser(fs, group); got[2] != want {
		t.Errorf("the homes identity is %q, billet's name for it %q", got[2], want)
	}

	if got[3] != mon {
		t.Errorf("its mon caps:\n%s\nbillet's:\n%s", got[3], mon)
	}

	if got[4] != mgr {
		t.Errorf("its mgr caps:\n%s\nbillet's:\n%s", got[4], mgr)
	}

	for _, pool := range got[5:] {
		if pool == "" || slices.Contains(realsandbox.ProductionPools(), pool) {
			t.Errorf("the pool %q is no throwaway cluster's own", pool)
		}
	}
}

// WHAT testceph-up.sh GRANTS AND MAKES IS WHAT THE NAMES SAY (#1701): the homes identity is
// made once, with the caps testceph-env.sh holds to billet's and nothing more, no other auth
// command names it, and the RBD pools it makes are the names', never a literal.
func TestTheTestCephClusterIsMadeFromItsNames(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("testceph", "testceph-up.sh"))
	if err != nil {
		t.Fatal(err)
	}

	var grants, pools []string

	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)

		switch {
		case strings.HasPrefix(line, "#"):
		case strings.Contains(line, " auth ") && strings.Contains(line, "TC_HOMES_USER"):
			grants = append(grants, line)
		case strings.HasPrefix(line, "for pool in "):
			pools = append(pools, line)
		}
	}

	wantGrant := `tc_ceph auth get-or-create "client.$TC_HOMES_USER" mon "$TC_HOMES_MON" mgr "$TC_HOMES_MGR" >/dev/null`
	wantGet := `tc_ceph auth get "client.$TC_HOMES_USER" -o "/etc/ceph/ceph.client.$TC_HOMES_USER.keyring" >/dev/null`

	if !slices.Equal(grants, []string{wantGrant, wantGet}) {
		t.Errorf("testceph-up.sh's auth commands naming the homes identity:\n%s\nwant only:\n%s\n%s",
			strings.Join(grants, "\n"), wantGrant, wantGet)
	}

	if !slices.Contains(pools, `for pool in "$TC_IMAGES" "$TC_CACHE"; do`) {
		t.Errorf("testceph-up.sh does not make the pools its names give: %q", pools)
	}
}

// THE BRIDGE COMES BACK AT BOOT (#1922): the unit testceph-env.sh renders makes the cluster's own
// bridge and address, by the names it is given and no other, ordered before docker and wanted by
// it, so docker's restart policy brings the daemons back into a bridge they can bind; and
// testceph-up.sh installs it once the bridge is made, testceph-down.sh removes it with its
// cluster. rehearse.sh proves on a host that it remakes a deleted bridge.
func TestTheTestCephBridgeIsMadeAgainAtBoot(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		env                  []string
		unit, bridge, prefix string
	}{
		{nil, "billet-testceph-bridge.service", "btestceph0", "10.253.40.1/24"},
		{[]string{"TC_NAME=billet-testceph-rehearse", "TC_ROOT=/var/tmp/billet-testceph-rehearse", "TC_BRIDGE=btestcephr",
			"TC_NET=10.253.41.0/24", "TC_ADDR=10.253.41.1"}, "billet-testceph-rehearse-bridge.service", "btestcephr", "10.253.41.1/24"},
	} {
		cmd := exec.CommandContext(t.Context(), "bash", "-c", `. testceph/testceph-env.sh && echo "$TC_UNIT" && tc_unit`)
		cmd.Env = append(os.Environ(), c.env...)

		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("render the unit for %v: %v", c.env, err)
		}

		name, unit, _ := strings.Cut(string(out), "\n")
		if name != c.unit {
			t.Errorf("the unit for %v is %q, want %q", c.env, name, c.unit)
		}

		for _, want := range []string{
			"\nBefore=docker.service\n",
			"\nType=oneshot\n",
			"\nRemainAfterExit=yes\n",
			"\nExecStart=/bin/sh -c 'ip link show " + c.bridge + " >/dev/null 2>&1 || ip link add " + c.bridge + " type bridge'\n",
			"\nExecStart=/bin/sh -c 'ip -4 addr show dev " + c.bridge + ` | grep -q "inet ` + strings.TrimSuffix(c.prefix, "/24") +
				`/" || ip addr add ` + c.prefix + " dev " + c.bridge + "'\n",
			"\nExecStart=/bin/sh -c 'ip link set " + c.bridge + " up'\n",
			"\nWantedBy=multi-user.target docker.service\n",
		} {
			if !strings.Contains(unit, want) {
				t.Errorf("the unit for %v lacks %q:\n%s", c.env, want, unit)
			}
		}
	}

	up, err := os.ReadFile(filepath.Join("testceph", "testceph-up.sh"))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(up), "tc_bridge\nbash \"$(dirname \"$0\")/testceph-boot.sh\" install\n") {
		t.Error("testceph-up.sh does not install the boot unit once it has made the bridge")
	}

	down, err := os.ReadFile(filepath.Join("testceph", "testceph-down.sh"))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(down), "bash \"$(dirname \"$0\")/testceph-boot.sh\" remove\n") {
		t.Error("testceph-down.sh does not remove the boot unit with its cluster")
	}
}

// THE CLUSTER'S IMAGE IS PINNED BY ITS DIGEST, never a tag a recreate would follow to another
// release: testceph-env.sh names quay.io/ceph/ceph by sha256, the image the reference host's test
// cluster ran when it was read (Ceph 20.2.3, 2026-12-12).
func TestTheTestCephImageIsPinnedByDigest(t *testing.T) {
	t.Parallel()

	out, err := exec.CommandContext(t.Context(), "bash", "-c", `. testceph/testceph-env.sh && printf '%s' "$TC_IMAGE"`).Output()
	if err != nil {
		t.Fatalf("source testceph-env.sh: %v", err)
	}

	const want = "quay.io/ceph/ceph@sha256:d195020de02512030118e772cef7859e92904e91eb4cb21acb503f8b94118137"
	if string(out) != want {
		t.Fatalf("the test cluster's image is %q, want %s", out, want)
	}
}
