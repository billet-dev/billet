package egress_test

import (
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

	// THE ONE THAT RUNS BESIDE A NODE ON PURPOSE (#1300): it proves the exclusion in the namespace a
	// production node owns, builds nothing unless that node holds it, and refuses every takeover, so
	// it can write nothing there whatever it meets.
	missing = slices.DeleteFunc(missing, func(finding string) bool {
		name, _, _ := strings.Cut(finding, ":")

		return name == "TestRealEgressExclusionRefusesBesideTheNode"
	})

	if len(missing) > 0 {
		t.Fatalf("these real tests could run beside a production node:\n%s", strings.Join(missing, "\n"))
	}
}
