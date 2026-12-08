package app

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/config"
)

// A FIRECRACKER NODE SAYS AT ITS START, AT ERROR LEVEL, A RULE THAT LACKS A SHIPPED LINE,
// AND EXPORTS HOW MANY IT LACKS (#1719): 0 for the shipped rule, every line for none; a node
// that is not Firecracker's says and exports nothing; a rule that could not be read is a
// warning and a read that fails, never 0.
func TestANodeSaysAndExportsItsGuestDisksRule(t *testing.T) {
	t.Parallel()

	shipped := len(deploy.GuestDisksRuleLines(deploy.GuestDisksRules))
	dir := t.TempDir()
	whole := filepath.Join(dir, "whole")
	if err := os.WriteFile(whole, []byte(deploy.GuestDisksRules), 0o644); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(dir, "unreadable")
	if err := os.Mkdir(unreadable, 0o755); err != nil {
		t.Fatal(err)
	}
	firecracker := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}}
	docker := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}}

	for name, tc := range map[string]struct {
		cfg    *config.Config
		paths  []string
		value  float64
		none   bool
		failed bool
		log    string
	}{
		"the shipped rule":         {firecracker, []string{whole}, 0, false, false, ""},
		"no rule":                  {firecracker, []string{filepath.Join(dir, "missing")}, float64(shipped), false, false, "ERROR this host's udev reads"},
		"a rule unread":            {firecracker, []string{unreadable}, 0, true, true, "WARN could not tell"},
		"a node not Firecracker's": {docker, []string{filepath.Join(dir, "missing")}, 0, true, false, ""},
	} {
		snapshot, err := guestDisksSnapshot(tc.cfg, tc.paths)
		if (err != nil) != tc.failed {
			t.Errorf("%s: the read answered %v, want a failure: %v", name, err, tc.failed)
		}
		samples, ok := snapshot[familyNodeGuestDisksRuleMissing]
		switch {
		case tc.none && ok:
			t.Errorf("%s: exported %v, want nothing", name, samples)
		case !tc.none && (len(samples) != 1 || samples[0].Value != tc.value):
			t.Errorf("%s: exported %v, want one sample of %v", name, samples, tc.value)
		}

		logs := &logLines{}
		logGuestDisksRule(tc.cfg, slog.New(logs), tc.paths)
		switch {
		case tc.log == "" && len(logs.lines) != 0:
			t.Errorf("%s: logged %v, want nothing", name, logs.lines)
		case tc.log != "" && !strings.Contains(logs.find(tc.log), "rule="):
			t.Errorf("%s: logged %v, want %q naming the rule", name, logs.lines, tc.log)
		}
	}
}

// THE NODE SAYS IT AT THE START OF ITS RUN, before anything else touches the host.
func TestTheNodeSaysItsGuestDisksRuleAtItsStart(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("node.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	run := strings.Index(body, "func (n *Node) Run(")
	call := strings.Index(body, "logGuestDisksRule(cfg, slog.Default(), guestDisksRulePaths)")
	next := strings.Index(body, "handOver, err := cfg.Node.HandsOverOnStop()")
	if run < 0 || call < run || next < call {
		t.Fatalf("Node.Run does not say its guest-disks rule first (run %d, call %d, next %d)", run, call, next)
	}
}
