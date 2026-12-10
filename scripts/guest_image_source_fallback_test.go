package scripts_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The paths the hello fixture's files are served at, by Launchpad and by the archive's pool.
const (
	helloLaunchpad = "/ubuntu/+archive/primary/+sourcefiles/hello/2.10-3/"
	helloOrig      = "hello_2.10.orig.tar.gz"
)

// A FILE LAUNCHPAD DOES NOT ANSWER IS FETCHED FROM THE ARCHIVE'S POOL, AS THE BYTES THE .dsc
// NAMES (2026-12-10: Launchpad's +sourcefiles answered 503s and timeouts for about forty
// minutes and failed both legs of the guest build). Launchpad answers 503 to every attempt
// at hello's tarball, which the pool holds under universe, after a component that has it
// not: the run succeeds, the file is the .dsc's, and the pool was asked for it. A pool copy
// of other bytes fails the run by its digest, as Launchpad's would; and a file Launchpad says
// is not there is never asked of the pool.
func TestAFileLaunchpadDoesNotAnswerIsTheArchivesSameBytes(t *testing.T) {
	t.Parallel()

	main := "/pool/main/h/hello/" + helloOrig
	universe := "/pool/universe/h/hello/" + helloOrig

	t.Run("the same bytes", func(t *testing.T) {
		t.Parallel()

		fx := newSourceFixture(t)
		fx.srv.answerTimes(helloLaunchpad+helloOrig, 503, "", 100)
		fx.srv.serve(universe, "hello upstream")

		out, output, ok := fx.run(t, "6.1.155")
		if !ok {
			t.Fatalf("a file the pool holds failed the run:\n%s", output)
		}

		got, err := os.ReadFile(filepath.Join(out, "hello_2.10-3", helloOrig))
		if err != nil || string(got) != "hello upstream" {
			t.Fatalf("hello's tarball is %q (%v), want the .dsc's bytes", got, err)
		}

		if !fx.srv.requested(main) || !fx.srv.requested(universe) {
			t.Errorf("the pool was not asked under main and then universe")
		}
	})

	t.Run("other bytes", func(t *testing.T) {
		t.Parallel()

		fx := newSourceFixture(t)
		fx.srv.answerTimes(helloLaunchpad+helloOrig, 503, "", 100)
		// AS LONG AS THE ONE IT STANDS FOR, so its digest, not its length, refuses it.
		fx.srv.serve(main, "tampered upstr")

		out, output, ok := fx.run(t, "6.1.155")
		if ok || !strings.Contains(output, "hello 2.10-3: "+helloOrig+": sha256") {
			t.Fatalf("a pool copy of other bytes did not fail the run by its digest:\n%s", output)
		}

		if _, err := os.Stat(filepath.Join(out, "hello_2.10-3", helloOrig)); err == nil {
			t.Error("the pool's copy of other bytes was kept")
		}
	})

	t.Run("not there", func(t *testing.T) {
		t.Parallel()

		fx := newSourceFixture(t)
		fx.srv.forget(helloLaunchpad + helloOrig)
		fx.srv.serve(main, "hello upstream")

		_, output, ok := fx.run(t, "6.1.155")
		if ok || !strings.Contains(output, "HTTP 404") {
			t.Fatalf("a file Launchpad says is not there did not fail the run:\n%s", output)
		}

		if fx.srv.requested("/pool/main/h/hello/") {
			t.Error("a file Launchpad says is not there was asked of the pool")
		}
	})
}

// A SOURCE THAT DID NOT ANSWER IS ASKED FOR AGAIN IN A FINAL PASS: hello's .dsc, which only
// Launchpad serves, answers 503 to every attempt of the first pass, and then answers; the
// run succeeds, having asked once more than the first pass's five attempts. One that never
// answers fails the run naming hello after the final pass's six attempts; and with the final
// pass's wait past the deadline's room, none is made.
func TestASourceThatDidNotAnswerIsAskedAgainInAFinalPass(t *testing.T) {
	t.Parallel()

	dsc := helloLaunchpad + "hello_2.10-3.dsc"

	t.Run("asked again", func(t *testing.T) {
		t.Parallel()

		fx := newSourceFixture(t)
		fx.srv.answerTimes(dsc, 503, "", 5)

		_, output, ok := fx.run(t, "6.1.155")
		if !ok {
			t.Fatalf("a .dsc that answered in the final pass failed the run:\n%s", output)
		}

		if n := fx.srv.timesAsked(dsc); n != 6 {
			t.Errorf("hello's .dsc was asked %d times, want the first pass's 5 and the final pass's 1", n)
		}

		if !strings.Contains(output, "did not answer; asking them again") {
			t.Errorf("the run did not say it asked again:\n%s", output)
		}
	})

	t.Run("still not answering", func(t *testing.T) {
		t.Parallel()

		fx := newSourceFixture(t)
		fx.srv.answerTimes(dsc, 503, "", 100)

		_, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"),
			"BILLET_SOURCES_FINAL_DELAY=0")
		if ok || !strings.Contains(output, "hello 2.10-3: ") || !strings.Contains(output, "HTTP 503") {
			t.Fatalf("a .dsc that never answered did not fail the run naming hello:\n%s", output)
		}

		if n := fx.srv.timesAsked(dsc); n != 11 {
			t.Errorf("hello's .dsc was asked %d times, want the first pass's 5 and the final pass's 6", n)
		}
	})

	t.Run("no room before the deadline", func(t *testing.T) {
		t.Parallel()

		fx := newSourceFixture(t)
		fx.srv.answerTimes(dsc, 503, "", 100)

		_, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"),
			"BILLET_SOURCES_FINAL_WAIT=100000")
		if ok || !strings.Contains(output, "hello 2.10-3: ") {
			t.Fatalf("a .dsc that never answered did not fail the run naming hello:\n%s", output)
		}

		if n := fx.srv.timesAsked(dsc); n != 5 || strings.Contains(output, "asking them again") {
			t.Errorf("hello's .dsc was asked %d times with no room for a final pass, want the first pass's 5 "+
				"and no final pass:\n%s", n, output)
		}
	})
}
