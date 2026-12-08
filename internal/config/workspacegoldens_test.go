package config

import (
	"strings"
	"testing"
	"time"
)

// A GOLDENS BLOCK IS READ FROM billet.yaml, AND ITS REFUSAL STOPS THE LOAD (#1588).
func TestAGoldensBlockLoadsFromTheFile(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, workspacesYAML(goodWorkspaces+"goldens:\n  rebuild: true\n  poll: 10m\n"+
		"  min_interval: 0s\n  max_concurrent_builds: 3\n")))
	if err != nil {
		t.Fatalf("a good goldens block was refused: %v", err)
	}

	want := GoldenSettings{Rebuild: true, Poll: 10 * time.Minute, MinInterval: 0, MaxConcurrentBuilds: 3}
	if got := cfg.Server.Workspaces.GoldenSettings(); got != want {
		t.Errorf("the block loaded as %+v, want %+v", got, want)
	}

	if _, err := Load(writeConfig(t, workspacesYAML(goodWorkspaces+"goldens:\n  poll: 30s\n"))); err == nil ||
		!strings.Contains(err.Error(), "goldens.poll") {
		t.Errorf("a file whose goldens' poll is 30s loaded (%v), want it refused naming the key", err)
	}
}

// GOLDENS' SETTINGS ARE THEIR DEFAULTS UNLESS CONFIGURED, rebuilds off; AND A VALUE THAT IS
// NOT ONE IS REFUSED, naming its key.
func TestGoldenSettingsAreTheirDefaultsUnlessConfigured(t *testing.T) {
	t.Parallel()

	want := GoldenSettings{Poll: 5 * time.Minute, MinInterval: time.Hour, MaxConcurrentBuilds: 1}

	for name, w := range map[string]*WorkspacesConfig{"no workspaces": nil, "no goldens": {},
		"an empty block": {Goldens: &WorkspaceGoldensConfig{}}} {
		if got := w.GoldenSettings(); got != want {
			t.Errorf("%s: settings are %+v, want %+v", name, got, want)
		}
	}

	for _, c := range []struct {
		g      WorkspaceGoldensConfig
		clause string
	}{
		{WorkspaceGoldensConfig{Poll: "soon"}, "goldens.poll \"soon\" is not a Go duration"},
		{WorkspaceGoldensConfig{Poll: "59s"}, "goldens.poll 59s is outside a minute to a day"},
		{WorkspaceGoldensConfig{Poll: "25h"}, "goldens.poll 25h0m0s is outside a minute to a day"},
		{WorkspaceGoldensConfig{MinInterval: "later"}, "goldens.min_interval \"later\" is not a Go duration"},
		{WorkspaceGoldensConfig{MinInterval: "-1m"}, "goldens.min_interval -1m0s is outside 0 to a week"},
		{WorkspaceGoldensConfig{MinInterval: "169h"}, "goldens.min_interval 169h0m0s is outside 0 to a week"},
		{WorkspaceGoldensConfig{MaxConcurrentBuilds: -1}, "max_concurrent_builds is 1 to 16, got -1"},
		{WorkspaceGoldensConfig{MaxConcurrentBuilds: 17}, "max_concurrent_builds is 1 to 16, got 17"},
	} {
		errs := validateWorkspaceGoldens(&WorkspacesConfig{Goldens: &c.g})
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), c.clause) {
			t.Errorf("%+v: refusals %v, want one saying %q", c.g, errs, c.clause)
		}
	}

	if errs := validateWorkspaceGoldens(&WorkspacesConfig{Goldens: &WorkspaceGoldensConfig{Rebuild: true,
		Poll: "1m", MinInterval: "168h", MaxConcurrentBuilds: 16}}); len(errs) != 0 {
		t.Errorf("the bounds themselves were refused: %v", errs)
	}
}

// A PRE-APPROVAL IS A REPOSITORY OR AN OWNER'S EVERY REPOSITORY, built with an image and a shape
// server.workspaces allows, each named once; an exact name wins over its owner's.
func TestAPreApprovalIsHeldToTheWorkspacesItBuilds(t *testing.T) {
	t.Parallel()

	w := &WorkspacesConfig{GoldenImages: []string{"img@verified"}, MaxVCPU: 4, MaxMemory: 8 * GiB,
		Goldens: &WorkspaceGoldensConfig{PreApproved: []GoldenPreApproval{
			{Repository: "acme/*", Image: "img@verified", VCPU: 2, Memory: 4 * GiB},
			{Repository: "acme/web", Image: "img@verified", VCPU: 4, Memory: 8 * GiB},
		}}}

	if errs := validateWorkspaceGoldens(w); len(errs) != 0 {
		t.Fatalf("good pre-approvals were refused: %v", errs)
	}

	for repository, want := range map[string]int{"acme/web": 4, "ACME/Web": 4, "acme/api": 2, "other/web": 0,
		"acme": 0} {
		got, ok := w.PreApprovalFor(repository)
		if (want != 0) != ok || got.VCPU != want {
			t.Errorf("PreApprovalFor(%q) = %+v, %v; want %d vCPU", repository, got, ok, want)
		}
	}

	for _, c := range []struct {
		e      GoldenPreApproval
		clause string
	}{
		{GoldenPreApproval{Repository: "acme", Image: "img@verified", VCPU: 1, Memory: GiB}, "owner/name"},
		{GoldenPreApproval{Repository: "*/*", Image: "img@verified", VCPU: 1, Memory: GiB}, "no other pattern"},
		{GoldenPreApproval{Repository: "acme/w*b", Image: "img@verified", VCPU: 1, Memory: GiB}, "no other pattern"},
		{GoldenPreApproval{Repository: "acme/web", Image: "other@verified", VCPU: 1, Memory: GiB}, "golden_images"},
		{GoldenPreApproval{Repository: "acme/web", Image: "img@verified", VCPU: 8, Memory: GiB}, "max_vcpu"},
		{GoldenPreApproval{Repository: "acme/web", Image: "img@verified"}, "must both be positive"},
	} {
		bad := &WorkspacesConfig{GoldenImages: w.GoldenImages, MaxVCPU: 4, MaxMemory: 8 * GiB,
			Goldens: &WorkspaceGoldensConfig{PreApproved: []GoldenPreApproval{c.e}}}

		errs := validateWorkspaceGoldens(bad)
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), c.clause) {
			t.Errorf("%+v: refusals %v, want one saying %q", c.e, errs, c.clause)
		}
	}

	twice := &WorkspacesConfig{GoldenImages: w.GoldenImages, Goldens: &WorkspaceGoldensConfig{
		PreApproved: []GoldenPreApproval{w.Goldens.PreApproved[1], {Repository: "ACME/web", Image: "img@verified",
			VCPU: 1, Memory: GiB}}}}

	if errs := validateWorkspaceGoldens(twice); len(errs) != 1 || !strings.Contains(errs[0].Error(),
		"which an earlier entry names") {
		t.Errorf("a repository named twice: %v", errs)
	}
}

// A PRE-APPROVAL IS READ FROM billet.yaml under its key.
func TestAPreApprovalLoadsFromTheFile(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, workspacesYAML(goodWorkspaces+"goldens:\n  pre_approved:\n"+
		"    - {repository: acme/*, image: acme-web@verified, vcpu: 2, memory: 4GiB}\n")))
	if err != nil {
		t.Fatalf("a good pre-approval was refused: %v", err)
	}

	got, ok := cfg.Server.Workspaces.PreApprovalFor("acme/web")
	if !ok || got.VCPU != 2 || got.Memory != 4*GiB {
		t.Fatalf("PreApprovalFor = %+v, %v", got, ok)
	}
}
