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
		errs := validateWorkspaceGoldens(&c.g)
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), c.clause) {
			t.Errorf("%+v: refusals %v, want one saying %q", c.g, errs, c.clause)
		}
	}

	if errs := validateWorkspaceGoldens(&WorkspaceGoldensConfig{Rebuild: true, Poll: "1m", MinInterval: "168h",
		MaxConcurrentBuilds: 16}); len(errs) != 0 {
		t.Errorf("the bounds themselves were refused: %v", errs)
	}
}
