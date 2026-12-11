package guest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/guestsetup"
)

// THE SERVICE'S SETUP ANSWER IS THE GUEST'S RECORD (#1588): none written is a setup never
// asked for, a written one is answered as written, and one that cannot be read (a link where
// the record is, or a line that is no record) is answered with nothing, which its asker reads
// as could-not-tell, never as not asked.
func TestTheServicesSetupAnswerIsTheGuestsRecord(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "setup.json")
	answer := setupAnswer(path)

	read := func() (guestsetup.Record, bool) {
		line := answer(t.Context())
		if line == nil {
			return guestsetup.Record{}, false
		}

		rec, err := guestsetup.ReadAnswer(bytes.NewReader(line))
		if err != nil {
			t.Fatalf("the service answered %q, which does not read: %v", line, err)
		}

		return rec, true
	}

	if rec, ok := read(); !ok || rec.State != guestsetup.StateNotAsked {
		t.Fatalf("with no record the service answered %+v (%t), want not asked", rec, ok)
	}

	want := guestsetup.Record{State: guestsetup.StateRan, Commit: strings.Repeat("d", 40), Seconds: 9}
	if err := guestsetup.WriteStatus(path, want); err != nil {
		t.Fatal(err)
	}

	if rec, ok := read(); !ok || rec != want {
		t.Fatalf("with a record the service answered %+v (%t), want %+v", rec, ok, want)
	}

	if err := os.WriteFile(path, []byte("not a record\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if line := answer(t.Context()); line != nil {
		t.Fatalf("a record that does not read was answered %q, want nothing", line)
	}

	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(filepath.Join(dir, "elsewhere.json"), link); err != nil {
		t.Fatal(err)
	}

	if line := setupAnswer(link)(t.Context()); line != nil {
		t.Fatalf("a link where the record is was answered %q, want nothing", line)
	}
}

// `billet guest setup asked` RECORDS A SETUP AS RUNNING, and with --not-started as failed for
// that reason: what the guest's start script writes before, or instead of, the setup's unit.
func TestASetupIsRecordedAsked(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		args []string
		want guestsetup.Record
	}{
		{nil, guestsetup.Record{State: guestsetup.StateRunning}},
		{[]string{"--not-started"},
			guestsetup.Record{State: guestsetup.StateFailed, Reason: guestsetup.ReasonNotStarted}},
	} {
		path := filepath.Join(t.TempDir(), "run", "setup.json")

		var out bytes.Buffer

		env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}
		if err := setup(t.Context(), env, append([]string{"asked", "--status", path}, tc.args...)); err != nil {
			t.Fatalf("setup asked %v: %v", tc.args, err)
		}

		got, err := guestsetup.ReadStatus(path)
		if err != nil || got != tc.want {
			t.Fatalf("setup asked %v recorded %+v (%v), want %+v", tc.args, got, err, tc.want)
		}

		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o644 {
			t.Fatalf("the record is %v (%v), want readable by everyone in the guest, 0644", info.Mode(), err)
		}
	}
}

// A GOLDEN OF COMMANDS ALONE CARRIES NO WARM STACK ACROSS A FORK (#1588): its build records
// none, so its hold's barrier is never told to carry one; a declaration naming a stack is
// carried, and one that cannot be read is carried too, so its barrier refuses.
func TestAGoldenOfCommandsAloneCarriesNoStack(t *testing.T) {
	t.Parallel()

	parse := func(declaration string) func() (goldenspec.Spec, error) {
		return func() (goldenspec.Spec, error) { return goldenspec.Parse([]byte(declaration)) }
	}

	commands := "version: 1\nbuild:\n  warm_up: [npm, ci]\nstart:\n  argv: [npm, run, dev]\n"
	stack := "version: 1\ncompose: {files: [compose.yaml], project: app}\nservices:\n" +
		"  db: {class: warm, health: compose}\n"

	if _, err := parse(commands)(); err != nil {
		t.Fatalf("the commands' declaration: %v", err)
	}

	if _, err := parse(stack)(); err != nil {
		t.Fatalf("the stack's declaration: %v", err)
	}

	for name, tc := range map[string]struct {
		read  func() (goldenspec.Spec, error)
		carry bool
	}{
		"commands alone": {parse(commands), false},
		"a stack":        {parse(stack), true},
		"no record":      {func() (goldenspec.Spec, error) { return goldenspec.Spec{}, os.ErrNotExist }, true},
	} {
		if got := carriesStack(tc.read); got != tc.carry {
			t.Errorf("a golden of %s carries a stack: %t, want %t", name, got, tc.carry)
		}
	}
}

// A SETUP'S DOCKERD IS THE WORKSPACE'S OWN (#1588): started as the image configures it,
// never configured for a fork nor restarted, as a golden's build's is.
func TestASetupsDockerdIsStartedPlain(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	compose := goldenspec.Compose{Files: []string{"compose.yaml"}, Project: "app"}

	d, ok := setupSteps(dir, dir).Docker(compose, dir).(*dockerCLI)
	if !ok || !d.startPlain || d.startUnit || d.daemonJSON != "" {
		t.Fatalf("a setup's dockerd is %+v, want started plain and never configured", d)
	}
}
