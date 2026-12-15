package workspacectl

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/workspace"
)

// A SUSPEND'S PACE DOUBLES FROM ITS FIRST WAIT TO ITS CAP, AND A NEW GENERATION STARTS IT AGAIN (#2071).
func TestASuspendsPaceDoublesToItsCapAndStartsAgainForANewGeneration(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 20, 30, 0, 0, time.UTC)
	c := &Controller{now: func() time.Time { return now }}

	var waits []time.Duration

	for range 9 {
		waits = append(waits, c.paceSuspend("ws", "gen-1").Sub(now))
	}

	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	for i := range want {
		if waits[i] != want[i] {
			t.Fatalf("the waits were %v, want %v", waits, want)
		}
	}

	if got := c.paceSuspend("ws", "gen-2").Sub(now); got != suspendRetryFirst {
		t.Fatalf("a new generation's first wait was %s, want %s", got, suspendRetryFirst)
	}
}

// A SUSPEND'S PACE IS FORGOTTEN ONCE ITS WORKSPACE IS NO LONGER SUSPENDING (#2071), and only its.
func TestASuspendsPaceIsForgottenWithItsWorkspace(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 20, 30, 0, 0, time.UTC)
	c := &Controller{now: func() time.Time { return now }}

	c.paceSuspend("kept", "gen-1")
	c.paceSuspend("removed", "gen-2")

	c.pruneSuspendPaces([]workspace.Workspace{{ID: "kept", State: workspace.StateSuspending}})

	if _, ok := c.suspendPaces["kept"]; !ok {
		t.Error("the pace of a workspace still suspending was forgotten")
	}

	if _, ok := c.suspendPaces["removed"]; ok {
		t.Error("the pace of a workspace no longer open was kept")
	}
}
