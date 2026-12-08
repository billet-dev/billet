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

// guestDisksFiles are both shipped rules, each searched at one path of dir.
func guestDisksFiles(dir string) []deploy.GuestDisksRuleFile {
	files := deploy.GuestDisksRuleFiles()
	for i := range files {
		files[i].Search = []string{filepath.Join(dir, files[i].Name)}
	}

	return files
}

// A FIRECRACKER NODE SAYS AT ITS START, AT ERROR LEVEL, A RULE THAT IS NOT THE SHIPPED ONE,
// AND EXPORTS HOW FAR BOTH RULES ARE FROM IT (#1719): 0 for the shipped rules; the 12 rule
// missing counts; a node that is not Firecracker's says and exports nothing; a rule that
// could not be read is a warning and a read that fails, never 0.
func TestANodeSaysAndExportsItsGuestDisksRules(t *testing.T) {
	t.Parallel()

	whole, dmMissing, unreadable := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{whole, dmMissing, unreadable} {
		if err := os.WriteFile(filepath.Join(dir, "59-billet-guest-disks.rules"), []byte(deploy.GuestDisksRules), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(whole, "12-billet-guest-disks-dm.rules"), []byte(deploy.GuestDisksDMRules), 0o644); err != nil {
		t.Fatal(err)
	}
	// UNREADABLE, NOT ABSENT: a file its mode keeps from this test's user.
	if err := os.WriteFile(filepath.Join(unreadable, "12-billet-guest-disks-dm.rules"), []byte(deploy.GuestDisksDMRules), 0o000); err != nil {
		t.Fatal(err)
	}
	dmLines := len(deploy.GuestDisksRuleLines(deploy.GuestDisksDMRules))
	firecracker := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}}
	docker := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}}

	root := os.Geteuid() == 0
	for name, tc := range map[string]struct {
		cfg    *config.Config
		dir    string
		value  float64
		none   bool
		failed bool
		log    string
	}{
		"the shipped rules":        {firecracker, whole, 0, false, false, ""},
		"the 12 rule missing":      {firecracker, dmMissing, float64(dmLines), false, false, "ERROR this host's udev may read"},
		"a rule unread":            {firecracker, unreadable, 0, true, true, "WARN could not tell"},
		"a rule unread, as root":   {firecracker, unreadable, 0, false, false, ""},
		"a node not Firecracker's": {docker, dmMissing, 0, true, false, ""},
	} {
		// ROOT READS A FILE WHATEVER ITS MODE, so the unreadable case is had only as another user.
		if (name == "a rule unread" && root) || (name == "a rule unread, as root" && !root) {
			continue
		}
		files := guestDisksFiles(tc.dir)
		snapshot, err := guestDisksSnapshot(tc.cfg, files)
		if (err != nil) != tc.failed {
			t.Errorf("%s: the read answered %v, want a failure: %v", name, err, tc.failed)
		}
		samples, ok := snapshot[familyNodeGuestDisksRuleDifferences]
		switch {
		case tc.none && ok:
			t.Errorf("%s: exported %v, want nothing", name, samples)
		case !tc.none && (len(samples) != 1 || samples[0].Value != tc.value):
			t.Errorf("%s: exported %v, want one sample of %v", name, samples, tc.value)
		}

		logs := &logLines{}
		logGuestDisksRules(tc.cfg, slog.New(logs), files)
		switch {
		case tc.log == "" && len(logs.lines) != 0:
			t.Errorf("%s: logged %v, want nothing", name, logs.lines)
		case tc.log != "" && !strings.Contains(logs.find(tc.log), "rule=12-billet-guest-disks-dm.rules"):
			t.Errorf("%s: logged %v, want %q naming the 12 rule", name, logs.lines, tc.log)
		}
	}
}

// THE NODE SAYS IT AT THE START OF ITS RUN, unconditionally, before anything else touches
// the host.
func TestTheNodeSaysItsGuestDisksRulesAtItsStart(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("node.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	run := strings.Index(body, "func (n *Node) Run(")
	call := strings.Index(body, "\n\tlogGuestDisksRules(cfg, slog.Default(), deploy.GuestDisksRuleFiles())\n")
	next := strings.Index(body, "handOver, err := cfg.Node.HandsOverOnStop()")
	if run < 0 || call < run || next < call {
		t.Fatalf("Node.Run does not say its guest-disks rules first, at its top level (run %d, call %d, next %d)",
			run, call, next)
	}
}

// DIRECT LOOPS ARE MADE ONLY ON PROOF OF THE RULES (#1719): both rules the shipped ones admit
// them; either missing, or one that could not be read, keeps the volumes, said at error level.
func TestDirectLoopsAreMadeOnlyOnProofOfTheRules(t *testing.T) {
	t.Parallel()

	whole, dmMissing := t.TempDir(), t.TempDir()
	for _, dir := range []string{whole, dmMissing} {
		if err := os.WriteFile(filepath.Join(dir, "59-billet-guest-disks.rules"), []byte(deploy.GuestDisksRules), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(whole, "12-billet-guest-disks-dm.rules"), []byte(deploy.GuestDisksDMRules), 0o644); err != nil {
		t.Fatal(err)
	}

	logs := &logLines{}
	if !directLoopsProved(slog.New(logs), guestDisksFiles(whole)) || len(logs.lines) != 0 {
		t.Fatalf("the shipped rules did not admit direct loops quietly: %v", logs.lines)
	}

	logs = &logLines{}
	if directLoopsProved(slog.New(logs), guestDisksFiles(dmMissing)) {
		t.Fatal("a host without the 12 rule was given direct loops")
	}
	if line := logs.find("ERROR node.firecracker.root_pool.direct_loops is set"); !strings.Contains(line, "rule=12-billet-guest-disks-dm.rules") {
		t.Fatalf("the refusal was not said, naming the rule: %v", logs.lines)
	}

	if os.Geteuid() != 0 {
		unreadable := t.TempDir()
		for name, body := range map[string]string{"59-billet-guest-disks.rules": deploy.GuestDisksRules,
			"12-billet-guest-disks-dm.rules": deploy.GuestDisksDMRules} {
			if err := os.WriteFile(filepath.Join(unreadable, name), []byte(body), 0o000); err != nil {
				t.Fatal(err)
			}
		}
		if directLoopsProved(slog.New(&logLines{}), guestDisksFiles(unreadable)) {
			t.Fatal("rules that could not be read admitted direct loops")
		}
	}
}
