package main

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// NOTHING IS SAID WHEN WORKSPACES HOLD NOTHING, and otherwise every state and every
// host's charge is, golden builds named.
func TestStatusSaysWhatWorkspacesHold(t *testing.T) {
	t.Parallel()

	if got := workspaceStatusLines(nil, nil); len(got) != 0 {
		t.Fatalf("with no workspace the status printed %q", got)
	}

	open := []workspace.Workspace{{State: workspace.StateRunning}, {State: workspace.StateRunning},
		{State: workspace.StateSuspended}}
	computes := []workspace.Compute{
		{Node: "b-host", Kind: workspace.KindWorkspace, VCPU: 2, Memory: 4 * config.GiB},
		{Node: "a-host", Kind: workspace.KindWorkspace, VCPU: 4, Memory: 8 * config.GiB},
		{Node: "a-host", Kind: workspace.KindGoldenBuild, VCPU: 2, Memory: 4 * config.GiB},
	}

	got := workspaceStatusLines(open, computes)
	if len(got) != 3 {
		t.Fatalf("the status printed %d lines, want a summary and one per host: %q", len(got), got)
	}

	if !strings.Contains(got[0], "2 running") || !strings.Contains(got[0], "1 suspended") {
		t.Errorf("the summary %q does not count each state", got[0])
	}

	if !strings.Contains(got[1], "a-host") || !strings.Contains(got[1], "2 compute(s) charged, 6 vCPU, 12GiB") ||
		!strings.Contains(got[1], "1 golden build") {
		t.Errorf("a-host's line %q does not say what it is charged", got[1])
	}

	if !strings.Contains(got[2], "b-host") || !strings.Contains(got[2], "1 compute(s) charged, 2 vCPU, 4GiB") {
		t.Errorf("b-host's line %q does not say what it is charged", got[2])
	}
}

// STATUS SAYS WHICH WORKSPACE HOSTS REFUSE THEIR OWN ADDRESS (#1437): nothing while none does and
// none is required, and otherwise a count, and each host that does not with why, which under
// require_own_address is a host placed no workspace.
func TestStatusSaysWhichWorkspaceHostsRefuseTheirOwnAddress(t *testing.T) {
	t.Parallel()

	if got := ownAddressLines(map[string]string{"a-host": "no", "b-host": ""}, false); got != nil {
		t.Fatalf("with none refusing and nothing required status said %q", got)
	}

	hosts := map[string]string{"a-host": "yes", "b-host": "no", "c-host": "could-not-tell", "d-host": ""}

	got := ownAddressLines(hosts, true)
	want := []string{
		"own addr  1 of 4 host(s) of workspaces, browser sessions or golden builds refuse their own public " +
			"address; require_own_address places none of them on any other",
		"          b-host                   learns none (no node.egress.own_address)",
		"          c-host                   learns one and has learned none yet; placed no workspace or browser " +
			"session until it does",
		"          d-host                   too old to say",
	}

	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("status said\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	if got := ownAddressLines(map[string]string{"a-host": "yes"}, false); len(got) != 1 ||
		strings.Contains(got[0], "require_own_address") {
		t.Fatalf("with one refusing and nothing required status said %q", got)
	}

	// A HOST STILL LEARNING ONE IS NAMED WITH NOTHING REQUIRED (#1511): it is placed nothing.
	if got := ownAddressLines(map[string]string{"c-host": "could-not-tell", "b-host": "no"}, false); len(got) != 2 ||
		!strings.Contains(got[1], "c-host") || !strings.Contains(got[1], "placed no workspace or browser session") {
		t.Fatalf("with a host still learning and nothing required status said %q, want it alone named", got)
	}
}

// STATUS NAMES EVERY HOST PLACED NO WORK FOR AN IMAGE IT HAS NOT SAID IT HOLDS (#1544): nothing
// while none is, and otherwise a count, and each host with the images it lacks and whether it
// has said what it holds.
func TestStatusNamesTheHostsWaitingForAGuestImage(t *testing.T) {
	t.Parallel()

	if got := imagesWaitedLines(nil); got != nil {
		t.Fatalf("with no host waiting status said %q", got)
	}

	got := imagesWaitedLines([]alloc.ImagesWaited{
		{Node: "pool-o-1", Lacking: []string{"ubuntu-2404-x64"}, Unsaid: true},
		{Node: "pool-o-2", Lacking: []string{"browser-base", "ubuntu-2404-x64"}},
	})
	want := []string{
		"images    2 host(s) placed no work for a tier's @verified image they have not said they hold",
		"          pool-o-1                 has not said which images it holds yet (ubuntu-2404-x64)",
		"          pool-o-2                 holds no generation of browser-base, ubuntu-2404-x64 verified for its " +
			"guest contract (importing, or none passed)",
	}

	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("status said\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
