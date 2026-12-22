package scripts_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
		fx.srv.answerTimes(helloLaunchpad+helloOrig, 503, 100)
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
		fx.srv.answerTimes(helloLaunchpad+helloOrig, 503, 100)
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
		fx.srv.answerTimes(dsc, 503, 5)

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
		fx.srv.answerTimes(dsc, 503, 100)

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
		fx.srv.answerTimes(dsc, 503, 100)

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

// A FILE LAUNCHPAD SENDS TOO SLOWLY TO FINISH WITHIN ITS BUDGET IS TAKEN FROM THE POOL (#1490):
// on 2026-12-04 mysql-8.0's orig tarball, at about 170 KB/s, was still coming when the
// deadline failed the build. Launchpad sends hello's tarball a byte every 100 ms, which at
// that rate would take longer than its budget once the grace has run; a byte a second where
// nothing waits for it to finish, so a client held up while bytes arrive still sees it slow. Each case checks
// the file is the .dsc's bytes:
//   - the pool holds it: taken from there, Launchpad asked once and never again;
//   - the pool has it under no component: Launchpad asked again, with no budget, and it
//     finishes;
//   - within its budget: Launchpad's slow transfer finishes, and the pool is never asked.
func TestAFileLaunchpadSendsTooSlowlyIsTheArchivesSameBytes(t *testing.T) {
	t.Parallel()

	launchpad := helloLaunchpad + helloOrig
	universe := "/pool/universe/h/hello/" + helloOrig

	for _, c := range []struct {
		name          string
		pool          bool
		budget        string
		every         time.Duration
		launchpadAsks int
		poolAsked     bool
	}{
		{name: "the pool holds it", pool: true, budget: "0.4", every: time.Second, launchpadAsks: 1, poolAsked: true},
		{name: "the pool has it not", budget: "0.4", every: 100 * time.Millisecond, launchpadAsks: 2, poolAsked: true},
		{name: "within its budget", pool: true, budget: "60", every: 100 * time.Millisecond, launchpadAsks: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			fx := newSourceFixture(t)
			fx.srv.dripping(launchpad, c.every)

			if c.pool {
				fx.srv.serve(universe, "hello upstream")
			}

			out := filepath.Join(t.TempDir(), "sources")

			_, output, ok := fx.runInto(t, "6.1.155", out, "BILLET_SOURCES_SLOW_GRACE=0.3",
				"BILLET_SOURCES_SLOW_BUDGET="+c.budget)
			if !ok {
				t.Fatalf("the run failed:\n%s", output)
			}

			got, err := os.ReadFile(filepath.Join(out, "hello_2.10-3", helloOrig))
			if err != nil || string(got) != "hello upstream" {
				t.Fatalf("hello's tarball is %q (%v), want the .dsc's bytes", got, err)
			}

			if n := fx.srv.timesAsked(launchpad); n != c.launchpadAsks {
				t.Errorf("Launchpad was asked for hello's tarball %d times, want %d", n, c.launchpadAsks)
			}

			if asked := fx.srv.requested("/pool/main/h/hello/" + helloOrig); asked != c.poolAsked {
				t.Errorf("the pool was asked: %v, want %v", asked, c.poolAsked)
			}

			if said := strings.Contains(output, "asking the archive's pool for "+helloOrig); said != c.poolAsked {
				t.Errorf("the run said it asked the pool: %v, want %v:\n%s", said, c.poolAsked, output)
			}
		})
	}
}

// WHAT A RUN QUEUED TO SAY IS SAID BEFORE IT ENDS (#2403): why a file came from the archive's
// pool is written by a thread the run's exit ends, so a run that ended at once lost it.
// Here that thread takes each line half a second late, long after the last fetch: a run that
// succeeds and one whose pool copy fails its digest each still say it.
func TestARunSaysWhyItAskedThePoolBeforeItEnds(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name, body string
		ok         bool
	}{
		{name: "a run that succeeds", body: "hello upstream", ok: true},
		{name: "a run that fails", body: "tampered upstr"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			late := t.TempDir()
			if err := os.WriteFile(filepath.Join(late, "sitecustomize.py"), []byte(`import os, queue, time
get = queue.Queue.get
def late(self, *a, **k):
    item = get(self, *a, **k)
    time.sleep(0.5)
    open(os.path.join(os.path.dirname(__file__), "late"), "w").close()
    return item
queue.Queue.get = late
`), 0o600); err != nil {
				t.Fatal(err)
			}

			fx := newSourceFixture(t)
			fx.srv.dripping(helloLaunchpad+helloOrig, time.Second)
			fx.srv.serve("/pool/universe/h/hello/"+helloOrig, c.body)

			_, output, ok := fx.runInto(t, "6.1.155", filepath.Join(t.TempDir(), "sources"),
				"BILLET_SOURCES_SLOW_GRACE=0.3", "BILLET_SOURCES_SLOW_BUDGET=0.4", "PYTHONPATH="+late)
			if ok != c.ok {
				t.Fatalf("the run succeeded: %v, want %v:\n%s", ok, c.ok, output)
			}

			if _, err := os.Stat(filepath.Join(late, "late")); err != nil {
				t.Errorf("the thread that says progress was not held up: %v", err)
			}

			if !strings.Contains(output, "asking the archive's pool for "+helloOrig) {
				t.Errorf("the run did not say it asked the pool:\n%s", output)
			}
		})
	}
}

// AND WAITS FOR IT ONLY SO LONG: a run that failed says so on its error output and ends as a
// failure, though its progress went to an output nobody drains, whose write never ends.
func TestAFailedRunEndsThoughNobodyReadsItsProgress(t *testing.T) {
	t.Parallel()

	fx := newSourceFixture(t)
	fx.srv.dripping(helloLaunchpad+helloOrig, time.Second)
	fx.srv.serve("/pool/universe/h/hello/"+helloOrig, "tampered upstr")

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	var said strings.Builder

	cmd := exec.CommandContext(ctx, "python3", "fetch-image-sources.py", fx.manifest, "6.1.155", fx.config,
		filepath.Join(t.TempDir(), "sources"))
	cmd.Env = append(os.Environ(), "BILLET_SOURCES_LAUNCHPAD="+fx.srv.URL, "BILLET_SOURCES_ARCHIVE="+fx.srv.URL,
		"BILLET_SOURCES_PGDG="+fx.srv.URL, "BILLET_SOURCES_ADOPTIUM="+fx.srv.URL, "BILLET_SOURCES_KERNEL="+fx.srv.URL,
		"BILLET_SOURCES_PIN="+fx.pin, "BILLET_SOURCES_REVIEWED="+fx.reviewed, "BILLET_SOURCES_SLOW_GRACE=0.3",
		"BILLET_SOURCES_SLOW_BUDGET=0.4")
	cmd.Stdout, cmd.Stderr = heldOutput(t), &said

	began := time.Now()

	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("a failed run was still waiting to say its progress a minute in:\n%s", said.String())
	}

	exit := (*exec.ExitError)(nil)
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("the run ended %v, want its failure's status 1", err)
	}

	// ITS WAIT, WHICH ONLY A HELD OUTPUT TAKES WHOLE.
	if took := time.Since(began); took < 5*time.Second {
		t.Errorf("the run ended after %v, so its output was not held", took)
	}

	if !strings.Contains(said.String(), helloOrig+": sha256") {
		t.Errorf("the run did not say what failed:\n%s", said.String())
	}
}
