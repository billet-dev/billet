package egress_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// EVERY REAL TEST OF THE EGRESS HOST RUNS IN A SANDBOX OF ITS OWN (#1299): it drops and
// rewrites the tables of the namespace it runs in and makes namespaces under the host's
// /run/netns, so it never runs in one a node's guests depend on, nor shares a name with
// another run. Read from the source, since the tests skip everywhere but a prepared host.
// RealSandbox is the internal tests' way in (realsandbox_test.go).
func TestEveryRealEgressTestRunsInASandbox(t *testing.T) {
	t.Parallel()

	missing, err := realsandbox.Unsandboxed(".", "TestReal", "RealSandbox")
	if err != nil {
		t.Fatal(err)
	}

	// THE ONE THAT RUNS BESIDE A NODE ON PURPOSE (#1300), and only for that finding: it proves the
	// exclusion in the namespace a production node owns, builds nothing unless that node holds it,
	// and takes it only as a probe, which changes nothing whatever it meets.
	const beside = "TestRealEgressExclusionRefusesBesideTheNode"

	missing = slices.DeleteFunc(missing, func(finding string) bool {
		return finding == beside+": reaches no realsandbox.Enter"
	})

	if len(missing) > 0 {
		t.Fatalf("these real tests could run beside a production node:\n%s", strings.Join(missing, "\n"))
	}

	// AND ITS HOST IS A PROBE BEFORE IT IS PREPARED, the only thing that makes the exemption safe.
	src, err := os.ReadFile("realexclusion_node_linux_test.go")
	if err != nil {
		t.Fatal(err)
	}

	start := strings.Index(string(src), "func "+beside+"(")
	if start < 0 {
		t.Fatalf("%s is not in realexclusion_node_linux_test.go", beside)
	}

	body := string(src[start:])
	probe, prepare := strings.Index(body, "h.owner.probe = true"), strings.Index(body, "h.Prepare(")

	if probe < 0 || prepare < 0 || probe > prepare || strings.Count(body, "NewHost(") != 1 {
		t.Fatalf("%s must build one host and make its exclusion a probe before its Prepare", beside)
	}
}
