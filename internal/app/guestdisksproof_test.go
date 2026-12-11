package app

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/deploy"
	"github.com/billet-dev/billet/internal/config"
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

// DIRECT LOOPS ARE MADE ONLY ON PROOF OF THE RULES, ASKED AGAIN AT EACH LOOP (#1719): both
// rules the shipped ones admit them; the 59 rule (whose loop line it is) or the 12 missing,
// a line added to the 59, or a rule that could not be read refuses them; each change of the
// answer is said once, at error level for a refusal.
func TestDirectLoopsAreMadeOnlyOnProofOfTheRules(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(name string) {
		t.Helper()
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	const r59, r12 = "59-billet-guest-disks.rules", "12-billet-guest-disks-dm.rules"
	write(r59, deploy.GuestDisksRules)
	write(r12, deploy.GuestDisksDMRules)

	logs := &logLines{}
	proved := newDirectLoopsGate(slog.New(logs), func() []deploy.GuestDisksRuleFile { return guestDisksFiles(dir) })

	expect := func(step string, want bool, errors int, rule string) {
		t.Helper()
		if got := proved(); got != want {
			t.Fatalf("%s: the gate answered %v, want %v", step, got, want)
		}
		said := 0
		for _, line := range logs.lines {
			if strings.HasPrefix(line, "ERROR node.firecracker.root_pool.direct_loops is set") {
				said++
			}
		}
		if said != errors {
			t.Fatalf("%s: %d refusals said, want %d: %v", step, said, errors, logs.lines)
		}
		if rule != "" && !strings.Contains(logs.lines[len(logs.lines)-1], "rule="+rule) {
			t.Fatalf("%s: the refusal does not name %s: %v", step, rule, logs.lines)
		}
	}

	expect("both shipped", true, 0, "")
	expect("asked again, still shipped", true, 0, "")

	remove(r59)
	expect("the 59 rule gone", false, 1, r59)
	expect("asked again, still gone", false, 1, "")

	write(r59, deploy.GuestDisksRules)
	expect("the 59 rule back", true, 1, "")

	write(r59, "KERNEL==\"loop*\", GOTO=\"billet_guest_disks_end\"\n"+deploy.GuestDisksRules)
	expect("a line added before the 59's", false, 2, r59)

	write(r59, deploy.GuestDisksRules)
	remove(r12)
	lines := len(logs.lines)
	expect("the 12 rule gone, the answer unchanged", false, 2, "")
	if len(logs.lines) != lines {
		t.Fatalf("an unchanged refusal was said again: %v", logs.lines[lines:])
	}

	if os.Geteuid() != 0 {
		unreadable := t.TempDir()
		for name, body := range map[string]string{r59: deploy.GuestDisksRules, r12: deploy.GuestDisksDMRules} {
			if err := os.WriteFile(filepath.Join(unreadable, name), []byte(body), 0o000); err != nil {
				t.Fatal(err)
			}
		}
		if judgeDirectLoops(guestDisksFiles(unreadable)).ok {
			t.Fatal("rules that could not be read admitted direct loops")
		}
	}
}
