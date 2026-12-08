package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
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
		if pool == "" || slices.Contains([]string{"billet-images", "billet-cache"}, pool) {
			t.Errorf("the pool %q is no throwaway cluster's own", pool)
		}
	}
}
