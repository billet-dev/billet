package app

import (
	"strings"
	"testing"
)

// A NODE THAT DOES NOT RUN ON LINUX NEVER HANDS OVER (#1880): only a Linux host's `local down`
// and converges ask for the drain that makes a stop for good drain whatever node.stop says, so a
// Mac's would hand over a host leaving service. A drain is refused nowhere.
func TestANodeOffLinuxNeverHandsOver(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		goos     string
		handOver bool
		refused  bool
	}{
		{"linux", true, false},
		{"linux", false, false},
		{"darwin", true, true},
		{"darwin", false, false},
		{"windows", true, true},
	} {
		err := refuseHandOverOn(c.goos, c.handOver)
		if (err != nil) != c.refused || c.refused && !strings.Contains(err.Error(), "node.stop: handoff needs a Linux node") {
			t.Errorf("a %s node handing over %v: %v, want refused %v", c.goos, c.handOver, err, c.refused)
		}
	}
}
