package host

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/provider/firecracker"
)

const (
	heldWorkspace  = "0123456789abcdef0123456789abcdef"
	heldGeneration = "5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a"
)

// writeHeldGeneration writes a generation's record under stateDir as a suspension under the build
// whose digest is vmm leaves it.
func writeHeldGeneration(t *testing.T, stateDir, vmm string) {
	t.Helper()

	dir := filepath.Join(stateDir, "generations", heldWorkspace, heldGeneration)
	mustOK(t, os.MkdirAll(dir, 0o700))
	mustOK(t, os.WriteFile(filepath.Join(dir, "record.json"), []byte(`{"format":1,"workspace":"`+heldWorkspace+
		`","generation":"`+heldGeneration+`","host":{"vmm":"`+vmm+`"}}`), 0o600))
}

// runSuspensions runs `billet node suspensions` and returns the bytes it printed and its answer.
func runSuspensions(t *testing.T, args ...string) (suspensionsAnswer, string) {
	t.Helper()

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: &out, Getenv: os.Getenv}
	if err := NodeSuspensions(t.Context(), env, append(args, "--json")); err != nil {
		t.Fatalf("suspensions: %v\n%s", err, out.String())
	}

	var answer suspensionsAnswer
	if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
		t.Fatalf("the answer is not JSON: %v\n%s", err, out.String())
	}

	if answer.Schema != suspensionsSchema {
		t.Errorf("schema %d, want %d", answer.Schema, suspensionsSchema)
	}

	return answer, out.String()
}

// suspensionsOutputs is what the command prints for a node holding nothing, one holding a suspension
// under the new build, one under another, and one whose records cannot be read: the fixtures the
// role's scenario answers from.
func suspensionsOutputs(t *testing.T) map[string]string {
	t.Helper()

	out := map[string]string{}

	for name, held := range map[string]string{"none": "", "clear": "new", "stranded": "old", "unknown": "unread"} {
		dir := t.TempDir()
		cfg := filepath.Join(dir, "billet.yaml")
		mustOK(t, os.WriteFile(cfg, []byte(changeTestConfig(dir)), 0o600))

		vmm := filepath.Join(dir, "firecracker-v1.16.2")
		mustOK(t, os.WriteFile(vmm, []byte("the new build"), 0o600))

		sum := sha256.Sum256([]byte("the new build"))

		switch held {
		case "new":
			writeHeldGeneration(t, filepath.Join(dir, "node"), "sha256:"+hex.EncodeToString(sum[:]))
		case "old":
			writeHeldGeneration(t, filepath.Join(dir, "node"), "sha256:old")
		case "unread":
			writeHeldGeneration(t, filepath.Join(dir, "node"), "sha256:old")
			mustOK(t, os.WriteFile(filepath.Join(dir, "node", "generations", heldWorkspace, heldGeneration,
				"record.json"), []byte(`{"format":1,"unknown":true}`), 0o600))
		}

		_, printed := runSuspensions(t, "--config", cfg, "--firecracker", vmm)
		// THE TEMPORARY DIRECTORY IS NOT THE FIXTURE'S: a stranded answer names the binary's path.
		out[name] = strings.ReplaceAll(printed, dir, "/var/lib/billet")
	}

	return out
}

// A NODE'S SUSPENSIONS ARE CLEAR ONLY ON PROOF (#514 (e)): none held, or every one held captured under
// the build about to be the node's; one under another is stranded and named; anything unread, a
// configuration that does not load included, is unknown, never clear.
//
// Mutations: answering clear on a read error turns unknown into clear; dropping the digest comparison
// turns stranded into clear.
func TestNodeSuspensionsIsClearOnlyOnProof(t *testing.T) {
	t.Parallel()

	outputs := suspensionsOutputs(t)

	for name, want := range map[string]struct {
		verdict  string
		held     int
		stranded bool
	}{
		"none": {suspensionsClear, 0, false}, "clear": {suspensionsClear, 1, false},
		"stranded": {suspensionsStranded, 1, true}, "unknown": {suspensionsUnknown, 0, false},
	} {
		var got suspensionsAnswer
		mustOK(t, json.Unmarshal([]byte(outputs[name]), &got))

		if got.Verdict != want.verdict || got.Held != want.held || (len(got.Stranded) > 0) != want.stranded {
			t.Errorf("%s: answered %+v, want %s with %d held", name, got, want.verdict, want.held)
		}

		if want.stranded && (got.Stranded[0].Workspace != heldWorkspace || got.Stranded[0].Generation != heldGeneration ||
			!strings.Contains(got.Stranded[0].Why, "sha256:old")) {
			t.Errorf("%s: stranded %+v, want the workspace, its generation and its build named", name, got.Stranded)
		}

		if name == "unknown" && got.Why == "" {
			t.Errorf("unknown says no why")
		}
	}

	dir := t.TempDir()
	answer, _ := runSuspensions(t, "--config", filepath.Join(dir, "absent.yaml"), "--firecracker", "/bin/true")

	if answer.Verdict != suspensionsUnknown || !strings.Contains(answer.Why, "the configuration") {
		t.Errorf("a configuration that cannot be read answered %+v, want unknown naming it", answer)
	}
}

// THE FIXTURES THE ROLE'S SCENARIO ANSWERS FROM, the bytes the command itself printed
// (BILLET_UPDATE_FIXTURES=1 rewrites them).
func TestNodeSuspensionsFixtures(t *testing.T) {
	for name, stdout := range suspensionsOutputs(t) {
		compareFixture(t, "node-suspensions", name, stdout)
	}
}

// THE ROLE GOES ON ONLY ON BILLET'S EXACT CLEAR: it reads the schema and the closed set of verdicts, and
// this fails first if any is renamed.
func TestTheRoleGoesOnOnlyOnBilletsClear(t *testing.T) {
	raw, err := os.ReadFile("../../../ansible_collections/billet_dev/billet/roles/host/tasks/firecracker-suspensions.yml")
	mustOK(t, err)

	for _, want := range []string{"get('schema') == " + "1", "get('verdict') == '" + suspensionsClear + "')",
		"in ['" + suspensionsClear + "', '" + suspensionsStranded + "', '" + suspensionsUnknown + "']",
		"'unexpected argument \"suspensions\"'"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the role does not read %s", want)
		}
	}

	if suspensionsSchema != 1 {
		t.Errorf("the schema moved to %d; the role reads 1", suspensionsSchema)
	}

	// THE ROLE SPELLS THE NODE'S GENERATIONS DIRECTORY ITSELF, and a spelling apart from the node's
	// would find no records and go on.
	if !strings.Contains(string(raw), "~ '/"+filepath.Base(firecracker.GenerationsDir("/x"))+"' }}") {
		t.Errorf("the role does not look in the node's generations directory, %s", firecracker.GenerationsDir("<state_dir>"))
	}
}

// THE HOLD RUNS BEFORE THE RELINK IT HOLDS: once the link is in place the role sees no change and
// never asks, so the import must come before "Link the selected Firecracker version onto PATH".
func TestTheRoleAsksBeforeItLinksAnotherFirecracker(t *testing.T) {
	raw, err := os.ReadFile("../../../ansible_collections/billet_dev/billet/roles/host/tasks/firecracker.yml")
	mustOK(t, err)

	hold := bytes.Index(raw, []byte("import_tasks: firecracker-suspensions.yml"))
	link := bytes.Index(raw, []byte("- name: Link the selected Firecracker version onto PATH"))

	if hold < 0 || link < 0 || hold > link {
		t.Errorf("firecracker.yml imports the hold at %d and links at %d, want the hold first", hold, link)
	}
}

// AN OLDER BILLET REFUSES THE VERB AS AN ARGUMENT, never starting a node: the words the role reads as
// "this release cannot tell" are cli.Parse's own.
func TestAnOlderBilletRefusesTheVerbInTheWordsTheRoleReads(t *testing.T) {
	flags := cli.NewFlagSet("billet node", &bytes.Buffer{})

	err := cli.Parse(flags, []string{"suspensions", "--json"})
	if err == nil || !strings.Contains(err.Error(), `unexpected argument "suspensions"`) {
		t.Errorf("a node's flags given the verb = %v, want the words the role reads", err)
	}
}

// BILLET CHECK SAYS WHAT A NODE'S SUSPENSIONS SAY OF ITS HOST, AND COULD-NOT-TELL AS SUCH (#514 (e)):
// none, held and resumable here, or each stranded one named with the field it differs in; an unread
// record is a warning that it could not be told, never none.
func TestBilletCheckSaysWhichSuspensionsCannotResumeHere(t *testing.T) {
	t.Parallel()

	held := []firecracker.HeldGeneration{{Workspace: heldWorkspace, Generation: heldGeneration}}

	for name, tc := range map[string]struct {
		drift firecracker.HeldDrift
		err   error
		want  []string
	}{
		"none":      {want: []string{"none held here"}},
		"resumable": {drift: firecracker.HeldDrift{Held: held}, want: []string{"1 held here, each captured under"}},
		"stranded": {drift: firecracker.HeldDrift{Held: held, Stranded: held, Why: []string{"the host kernel: x"}},
			want: []string{"WARNING", "1 of them", "workspace " + heldWorkspace + " (the host kernel: x)"}},
		"unread": {err: errors.New("the record is not one billet writes"),
			want: []string{"WARNING", "could not be told", "not one billet writes"}},
	} {
		got := heldSummary(tc.drift, tc.err)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q does not say %q", name, got, w)
			}
		}

		if name != "stranded" && name != "unread" && strings.Contains(got, "WARNING") {
			t.Errorf("%s: %q warns", name, got)
		}
	}
}

// THE VERB READS ITS NODE'S JAILS WHERE ITS CONFIGURATION PUTS THEM (#514 (e)): a Firecracker node whose
// chroot base holds a jail recording a suspension still being captured, its generation's directory
// still empty, is unknown, never clear.
func TestNodeSuspensionsReadsTheJailsUnderItsChrootBase(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	base := filepath.Join(dir, "jailer")
	body := strings.Replace(changeTestConfig(dir), "  provider: docker\n", "  provider: firecracker\n  firecracker:\n"+
		"    kernel_image: /var/lib/billet/vmlinux\n    bridge: br0\n    chroot_base: "+base+"\n  ceph:\n"+
		"    image_pool: billet-images\n    cache_pool: billet-cache\n", 1)
	body = strings.Replace(body, "    provider: docker\n", "    provider: firecracker\n", 1)
	body = strings.Replace(body, "    image: ubuntu:24.04\n", "    image: ubuntu-2404-x64@verified\n", 1)

	cfg := filepath.Join(dir, "billet.yaml")
	mustOK(t, os.WriteFile(cfg, []byte(body), 0o600))

	vmm := filepath.Join(dir, "firecracker-v1.16.2")
	mustOK(t, os.WriteFile(vmm, []byte("the new build"), 0o600))
	mustOK(t, os.MkdirAll(filepath.Join(dir, "node", "generations", heldWorkspace, heldGeneration), 0o700))

	jail := filepath.Join(base, "firecracker-v1.16.1", "billet-"+heldWorkspace)
	mustOK(t, os.MkdirAll(jail, 0o700))
	mustOK(t, os.WriteFile(filepath.Join(jail, "billet-resources"), []byte(`{"suspend":{"workspace":"`+
		heldWorkspace+`","generation":"`+heldGeneration+`","phase":"begun","generations":""}}`), 0o600))

	answer, printed := runSuspensions(t, "--config", cfg, "--firecracker", vmm)
	if answer.Verdict != suspensionsUnknown || !strings.Contains(answer.Why, "is being captured") {
		t.Errorf("a capture its jail records answered %s", printed)
	}
}

// A MICROVM WITHOUT ITS JAIL IS NAMED BY ITS CGROUP (#1212), and could-not-tell is never none.
func TestTheCheckNamesAVMMWithoutItsJail(t *testing.T) {
	t.Parallel()

	const cgroup = "/sys/fs/cgroup/firecracker-v1.16.2/billet-x"

	for name, tc := range map[string]struct {
		cgroups []string
		err     error
		want    []string
	}{
		"none": {want: []string{"microVMs without a jail: none"}},
		"one": {cgroups: []string{cgroup}, want: []string{"WARNING", "1 still run", cgroup, "cgroup.kill",
			"A VMM whose jail is gone"}},
		"unread": {err: errors.New("no hierarchy"), want: []string{"WARNING", "could not be told", "no hierarchy"}},
	} {
		got := withoutJailSummary(tc.cgroups, tc.err)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q does not say %q", name, got, w)
			}
		}

		if name == "none" && strings.Contains(got, "WARNING") {
			t.Errorf("none: %q warns", got)
		}
	}
}
