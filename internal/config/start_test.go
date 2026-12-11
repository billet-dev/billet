package config

import (
	"strings"
	"testing"
)

// withStart is validConfig with server.workspaces, when workspaces says so, and the 8 vCPU tier's
// lines block added after its label.
func withStart(t *testing.T, workspaces bool, block string) string {
	t.Helper()

	body := validConfig
	if workspaces {
		body = workspacesYAML(goodWorkspaces)
	}

	out := strings.Replace(body, "  - label: billet-8vcpu-ubuntu-2404\n",
		"  - label: billet-8vcpu-ubuntu-2404\n"+block, 1)
	if out == body && block != "" {
		t.Fatal("validConfig's 8 vCPU tier has changed, so this case adds nothing")
	}

	return out
}

// trusted is what a trusted tier needs besides its trust: a runner group and a workflow allowlist.
const trusted = "    trust: trusted\n    runner_group: trusted\n" +
	"    workflows: [acme/api/.github/workflows/ci.yml@refs/heads/main]\n"

// A TIER STARTS ITS RUNNERS FROM A SNAPSHOT ONLY WHERE THEY COULD EVER FORK (#939), and says why
// it cannot: never a tier that starts cold while its file says otherwise. Each refusal in both
// directions: the same tier without what refuses it loads.
func TestATierStartsFromASnapshotOnlyWhereItCanFork(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		workspaces bool
		block      string
		refused    string
		forks      bool
	}{
		"absent is cold":              {workspaces: true},
		"cold":                        {workspaces: true, block: "    start: cold\n"},
		"snapshot":                    {workspaces: true, block: "    start: snapshot\n", forks: true},
		"an unknown start":            {workspaces: true, block: "    start: warm\n", refused: `start "warm" is not`},
		"snapshot with no workspaces": {block: "    start: snapshot\n", refused: "start: snapshot needs server.workspaces"},
		"cold with no workspaces":     {block: "    start: cold\n"},
		"snapshot beside attach": {workspaces: true, block: "    start: snapshot\n" + trusted + "    debug: {attach: true}\n",
			refused: "start: snapshot cannot take debug.attach"},
		"cold beside attach": {workspaces: true, block: "    start: cold\n" + trusted + "    debug: {attach: true}\n"},
		// ITS GOLDEN IS BUILT AT ITS DISK (#1895), so a fork runs on its tier's.
		"snapshot with a disk": {workspaces: true, block: "    start: snapshot\n    disk: 80GiB\n", forks: true},
		"snapshot on another backend": {workspaces: true,
			block:   "    start: snapshot\n    providers: [firecracker, ec2]\n",
			refused: "start: snapshot needs a Linux Firecracker tier"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg, err := Load(writeConfig(t, withStart(t, tc.workspaces, tc.block)))

			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("Load = %v, want a refusal saying %q", err, tc.refused)
				}

				return
			}

			if err != nil {
				t.Fatalf("Load: %v", err)
			}

			tier, ok := cfg.TierByLabel("billet-8vcpu-ubuntu-2404")
			if !ok {
				t.Fatal("the tier is gone")
			}

			if tier.Forks() != tc.forks {
				t.Errorf("Forks = %t, want %t", tier.Forks(), tc.forks)
			}
		})
	}
}

// THE RULE IS THE EXPORTED ONE, judging a tier that never came through Load: a zero tier starts
// cold, and a snapshot tier with no backend is refused for it.
func TestStartErrorsJudgesATierThatNeverWentThroughLoad(t *testing.T) {
	t.Parallel()

	if errs := (Tier{}).StartErrors("tiers[0]"); len(errs) != 0 {
		t.Errorf("a zero tier's start was refused: %v", errs)
	}

	if errs := (Tier{Start: StartSnapshot}).StartErrors("tiers[0]"); len(errs) == 0 ||
		!strings.Contains(errs[0].Error(), "Linux Firecracker") {
		t.Errorf("a snapshot tier with no backend was answered %v", errs)
	}

	// A FIRECRACKER TIER THAT IS NOT LINUX, judged by the rule alone: Load refuses a Windows Firecracker
	// tier on its own, so only the rule's own clause holds this.
	windows := Tier{Start: StartSnapshot, Provider: ProviderFirecracker, GuestOS: GuestWindows}

	if errs := windows.StartErrors("tiers[0]"); len(errs) == 0 || !strings.Contains(errs[0].Error(), "Linux Firecracker") {
		t.Errorf("a Windows Firecracker tier's snapshot was answered %v", errs)
	}

	docker := windows
	docker.Provider, docker.GuestOS = ProviderDocker, GuestLinux

	if errs := docker.StartErrors("tiers[0]"); len(errs) == 0 || !strings.Contains(errs[0].Error(), "Linux Firecracker") {
		t.Errorf("a Docker tier's snapshot was answered %v", errs)
	}

	linux := windows
	linux.GuestOS = GuestLinux

	if errs := linux.StartErrors("tiers[0]"); len(errs) != 0 {
		t.Errorf("a Linux Firecracker tier's snapshot was refused: %v", errs)
	}
}
