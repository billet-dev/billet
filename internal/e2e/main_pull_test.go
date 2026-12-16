package e2e

import "testing"

// A RUN OF REAL FIRECRACKER TESTS ALONE PULLS NOTHING into the host's Docker, and any run that
// could select another test still does.
func TestOnlyARealFirecrackerRunSkipsThePull(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"-test.run=^TestRealFirecrackerSuspendCrashMatrix$", "-test.v"}, true},
		{[]string{"-test.v", "-test.run", "^TestRealFirecrackerWorkspace$"}, true},
		{[]string{"-test.run=^TestRealFirecrackerA$|^TestLifecycle$"}, false},
		{[]string{"-test.run=TestRealFirecracker"}, false},
		{[]string{"-test.run=^TestLifecycle$"}, false},
		{[]string{"-test.v"}, false},
		{nil, false},
	} {
		if got := realFirecrackerOnly(c.args); got != c.want {
			t.Errorf("realFirecrackerOnly(%q) = %v, want %v", c.args, got, c.want)
		}
	}
}
