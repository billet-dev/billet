package guest

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestgolden"
)

// funcSource is the source of the function named name in file, as the file holds it.
func funcSource(t *testing.T, file, name string) string {
	t.Helper()

	src, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	fset := token.NewFileSet()

	f, err := parser.ParseFile(fset, file, src, 0)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == name {
			return string(src[fset.Position(fn.Pos()).Offset:fset.Position(fn.End()).Offset])
		}
	}

	t.Fatalf("%s holds no func %s", file, name)

	return ""
}

// inOrder fails unless every one of want is in body, each after the one before it.
func inOrder(t *testing.T, what, body string, want ...string) {
	t.Helper()

	at := 0

	for _, w := range want {
		i := strings.Index(body[at:], w)
		if i < 0 {
			t.Errorf("%s does not say %q after %q", what, w, body[:at][max(0, at-60):])

			return
		}

		at += i + len(w)
	}
}

// A BUILD'S TRANSCRIPT IS THE ONE ITS STEPS WRITE TO, AND ONLY A FAILED BUILD'S IS KEPT: goldenBuild
// removes an earlier transcript and puts this one on the build's context before the build runs,
// defaults its path to guestgolden.TranscriptPath, and keeps it before the outcome it writes, so a
// hold answering unfit finds it; but a built record replaced for its bound is replaced first, so
// no moment holds a built record beside a transcript.
func TestABuildsTranscriptIsWiredIntoItsBuild(t *testing.T) {
	t.Parallel()

	body := funcSource(t, "golden.go", "goldenBuild")

	inOrder(t, "goldenBuild", body,
		`fs.String("transcript", guestgolden.TranscriptPath,`,
		`os.Remove(*transcriptPath)`,
		`ctx = guestgolden.WithTranscript(ctx, transcript)`,
		`guestgolden.Build(ctx, req, checkout, steps)`,
		`keepTranscript(*transcriptPath, transcript, result, log)`,
		`guestgolden.WriteOutcome(*outcome, result)`,
		`result = timedOut(result)`,
		`guestgolden.WriteOutcome(*outcome, result)`,
		`keepTranscript(*transcriptPath, transcript, result, log)`,
		`keepTranscript(*transcriptPath, transcript, result, log)`,
		`guestgolden.WriteOutcome(*outcome, result)`,
	)

	if n := strings.Count(body, "guestgolden.WriteOutcome("); n != 3 {
		t.Errorf("goldenBuild writes its outcome %d times, and each is to follow its transcript", n)
	}
}

// AN APPLICATION'S HOLD ANSWERS ITS FAILED BUILD'S TRANSCRIPT, and no other hold answers any:
// fork.Output is set from the transcript's path inside the application's branch alone.
func TestAnApplicationsHoldAnswersItsTranscript(t *testing.T) {
	t.Parallel()

	body := funcSource(t, "guest.go", "hold")

	inOrder(t, "hold", body, `if *application {`, `fork.Output = transcriptOutput(guestgolden.TranscriptPath, log)`,
		`asApplicationBuild(fork,`)

	if strings.Count(body, "fork.Output") != 1 {
		t.Error("hold sets fork.Output somewhere other than an application's build")
	}
}

// A BUILD'S STACK IS DIAGNOSED BY diagnoseStack, which asks compose what it holds on a bound of
// its own: a build past its timeout, whose context has ended, still has what its containers last
// wrote in its transcript.
func TestAFailedStackIsDiagnosedWhateverEndedItsBuild(t *testing.T) {
	t.Parallel()

	if got, want := reflect.ValueOf(stackSteps("acme/web", strings.Repeat("a", 40)).Diagnose).Pointer(),
		reflect.ValueOf(diagnoseStack).Pointer(); got != want {
		t.Fatal("a build's stack steps diagnose its stack with something other than diagnoseStack")
	}

	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")

	// A DOCKER THAT ANSWERS EACH COMPOSE QUESTION BY ITS LAST WORDS, as compose would answer them.
	script := "#!/bin/sh\ncase \"$*\" in\n*' ps --all') echo 'app-db-1  exited (1)' ;;\n" +
		"*' logs --no-color --timestamps --tail 15') echo 'db-1 | FATAL: password authentication failed' ;;\n" +
		"*) echo \"asked $*\" >&2; exit 2 ;;\nesac\n"
	if err := forkSafeWriteFile(docker, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	var transcript guestgolden.Transcript

	ended, cancel := context.WithCancel(guestgolden.WithTranscript(t.Context(), &transcript))
	cancel()

	diagnoseWith(ended, docker, goldenspec.Compose{Project: "app", Files: []string{"compose.yaml"}}, dir)

	// THE CONTAINERS' STATE LAST, after their lines (#1866's follow-up): what the hold answers is
	// the transcript's last bytes, so their exit codes stay in it.
	got := string(transcript.Bytes())
	if want := "== docker compose logs --no-color --timestamps --tail 15\ndb-1 | FATAL: password authentication " +
		"failed\n== docker compose ps --all\napp-db-1  exited (1)\n"; got != want {
		t.Errorf("the transcript says\n%s\nwant\n%s", got, want)
	}
}
