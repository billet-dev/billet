package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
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
		"          c-host                   learns one and cannot vouch for refusing it now (none learned yet, its " +
			"probe silent for more than an hour, or its record unreadable: `billet check` on the node says which); " +
			"placed no workspace or browser session until it can",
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
			"guest contract with its kernel on the host (importing, or none passed)",
	}

	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("status said\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// `billet status` NAMES A HOST WAITING FOR ITS GUEST IMAGE (#1544), driven through cmdStatus
// against a ledger a Firecracker node registered in, so the line is proved printed by the
// command and not only rendered.
func TestStatusCommandNamesAHostWaitingForItsImage(t *testing.T) {
	stateDir := ledgertest.Dir(t)
	ctx := t.Context()

	path := filepath.Join(t.TempDir(), "billet.yaml")
	body := `
server:
  listen: 127.0.0.1:7717
  state_dir: ` + stateDir + `
  max_vcpu: 8
  max_memory: 32GiB
github:
  org: acme
  app_id: 1
  installation_id: 2
  private_key_path: /tmp/key.pem
tiers:
  - label: billet-fc-2
    provider: firecracker
    arch: x64
    vcpu: 2
    memory: 8GiB
    image: ubuntu-2404-x64@verified
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	db, err := state.Open(ctx, stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	tier := config.Tier{Label: "billet-fc-2", Provider: config.ProviderFirecracker, Arch: config.ArchX64,
		GuestOS: config.GuestLinux, VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64@verified"}
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}
	if _, err := a.RegisterNode(ctx, alloc.NodeRegistration{Name: "pool-o-1", Provider: config.ProviderFirecracker,
		VCPU: 8, Memory: 32 * config.GiB, Architectures: []config.Arch{config.ArchX64},
		WireMin: 12, WireMax: alloc.GuestImagesWireVersion, WireVersion: alloc.GuestImagesWireVersion}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	out := capture(t, func() {
		if err := cmdStatus(ctx, processEnv(), []string{"--config", path}); err != nil {
			t.Errorf("status: %v", err)
		}
	})

	if !strings.Contains(out, "images    1 host(s) placed no work") ||
		!strings.Contains(out, "pool-o-1                 has not said which images it holds yet (ubuntu-2404-x64)") {
		t.Fatalf("status does not name the host waiting for its image:\n%s", out)
	}
}

// STATUS NAMES EVERY PUBLISHED GOLDEN NO HOST'S FINGERPRINT MATCHES (#1781): nothing while none
// is, and otherwise a count, and each golden with why: no host has said one for it, or hosts said
// another, which the control plane's rebuild answers.
func TestStatusNamesTheGoldensNoHostsFingerprintMatches(t *testing.T) {
	t.Parallel()

	if got := unplaceableGoldenLines(nil); got != nil {
		t.Fatalf("with every golden placeable status said %q", got)
	}

	got := unplaceableGoldenLines([]alloc.GoldenUnplaceable{
		{Golden: workspace.Golden{ID: "aaaa", Image: "ubuntu-2404-x64@verified", Node: "fc-1"}},
		{Golden: workspace.Golden{ID: "bbbb", Image: "ubuntu-2404-x64@g1"}, Other: 2},
		{Golden: workspace.Golden{ID: "cccc", Image: "ubuntu-2404-x64@g1"}},
	})
	joined := strings.Join(got, "\n")

	for _, want := range []string{
		"goldens   3 published golden(s) no host's fingerprint matches, so none of their workspaces is placed",
		"aaaa                     no host has said its fingerprint for it under its current registration (its " +
			"image ubuntu-2404-x64@verified); only a host at wire",
		"or later is asked, and until it is shared only its own host, fc-1",
		"bbbb                     2 host(s) said another fingerprint",
		"the control plane rebuilds it",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("status said\n%s\nwithout %q", joined, want)
		}
	}

	// A PINNED IMAGE'S IS ASKED OF EVERY HOST, so nothing of a wire or a holder is said of it.
	if cccc := got[3]; strings.Contains(cccc, "wire") || strings.Contains(cccc, "own host") {
		t.Errorf("a pinned golden's line says %q", cccc)
	}
}

// STATUS SAYS WHAT BECAME OF A REBUILD THE CONTROL PLANE ASKED OF A GOLDEN NO HOST CAN RESTORE (#1928):
// none asked yet, one building, or one that failed with what its build said; a runner golden's is
// its own loop's, and is not said here.
func TestStatusSaysWhatBecameOfAnUnrestorableGoldensRebuild(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		golden  workspace.Golden
		rebuild *workspace.Golden
		want    string
	}{
		"none asked": {golden: workspace.Golden{ID: "aaaa", Kind: workspace.GoldenRepository},
			want: "a host not asked yet keeps it, and a rebuild refused is said in the control plane's log"},
		"building": {golden: workspace.Golden{ID: "aaaa", Kind: workspace.GoldenBase},
			rebuild: &workspace.Golden{ID: "bbbb", State: workspace.GoldenBuilding}, want: "its rebuild bbbb is building"},
		"failed": {golden: workspace.Golden{ID: "aaaa", Kind: workspace.GoldenRepository},
			rebuild: &workspace.Golden{ID: "bbbb", State: workspace.GoldenFailed, Detail: "the warm-up failed"},
			want:    "its rebuild bbbb failed (the warm-up failed); its scope is asked another 6h after it was"},
		"retired unpublished (#516)": {golden: workspace.Golden{ID: "aaaa", Kind: workspace.GoldenRepository},
			rebuild: &workspace.Golden{ID: "bbbb", State: workspace.GoldenRemoved, Detail: "its disk was not read"},
			want: "its rebuild bbbb is removed, never published (its disk was not read); its scope is asked another " +
				"6h after it was"},
		"removed once published": {golden: workspace.Golden{ID: "aaaa", Kind: workspace.GoldenRepository},
			rebuild: &workspace.Golden{ID: "bbbb", State: workspace.GoldenRemoved, PublishedAt: "2026-12-19T00:00:00Z",
				Detail: "retired"}, want: "its rebuild bbbb is removed"},
		"a runner's": {golden: workspace.Golden{ID: "aaaa", Kind: workspace.GoldenRunner}, want: "rebuild it"},
	} {
		got := strings.Join(unplaceableGoldenLines([]alloc.GoldenUnplaceable{
			{Golden: c.golden, Other: 1, Rebuild: c.rebuild},
		}), "\n")

		if !strings.Contains(got, "1 host(s) said another fingerprint") || !strings.HasSuffix(got, c.want) {
			t.Errorf("%s: status said\n%s\nwant it to end %q", name, got, c.want)
		}
	}
}
