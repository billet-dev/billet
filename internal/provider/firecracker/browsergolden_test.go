package firecracker

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/provider"
)

// browserDigest is the digest of Chrome's directory a fake generation's completion said (#1109).
var browserDigest = strings.Repeat("d", 64)

// aBrowserGoldenBuild is a browser golden's build (#1109).
func aBrowserGoldenBuild() provider.Spec {
	spec := aGoldenBuild()
	spec.GoldenBrowser = true

	return spec
}

// buildMetadata is the billet metadata a launch put for its guest.
func buildMetadata(t *testing.T, vmm *fakeVMM) []map[string]any {
	t.Helper()

	vmm.mu.Lock()
	defer vmm.mu.Unlock()

	var named []map[string]any

	for _, p := range vmm.puts {
		if p.path == "/mmds" {
			named = append(named, billetMetadata(t, p.body))
		}
	}

	return named
}

// resolvedGeneration is the generation a browser golden's build's alias resolves to.
const resolvedGeneration = "ubuntu-2404-x64@g20261021000000"

// A BROWSER GOLDEN'S BUILD IS GIVEN THE DIGEST ITS GENERATION'S COMPLETION SAID (#1109), read for the
// exact generation its root is cloned from, which an alias resolves to only at the clone, and
// recorded in its jail with that generation before its guest starts; one whose generation said none
// is told it is a browser golden's and given none; and a build that is no browser golden's is told
// neither and asks nothing.
func TestABrowserGoldensBuildIsGivenItsGenerationsDigest(t *testing.T) {
	t.Parallel()

	base := map[string]any{"contract": GuestContract, "runner-name": aGoldenBuild().Name, "hold-for-capture": "1"}

	aliased := aBrowserGoldenBuild()
	aliased.Image = "ubuntu-2404-x64@verified"

	for name, c := range map[string]struct {
		spec   provider.Spec
		chrome string
		want   map[string]any
		record *browserBuildRecord
	}{
		"a digest said": {spec: aliased, chrome: browserDigest,
			want:   map[string]any{"golden-browser": "1", "golden-chrome": browserDigest},
			record: &browserBuildRecord{Generation: resolvedGeneration, Chrome: browserDigest}},
		"none said": {spec: aliased, want: map[string]any{"golden-browser": "1"},
			record: &browserBuildRecord{Generation: resolvedGeneration}},
		"no browser golden's": {spec: aGoldenBuild(), chrome: browserDigest, want: map[string]any{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.disk.mu.Lock()
			h.disk.chrome = c.chrome
			h.disk.resolved = resolvedGeneration
			h.disk.mu.Unlock()

			_, vmm := h.launchSpec(t, c.spec)

			want := maps.Clone(base)
			maps.Copy(want, c.want)

			if named := buildMetadata(t, vmm); len(named) != 1 || !maps.Equal(named[0], want) {
				t.Errorf("the build's metadata is %v, want exactly %v", named, want)
			}

			j, found, err := h.p.findJail(theInstance)
			if err != nil || !found {
				t.Fatalf("findJail: %v, %v", found, err)
			}

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			switch {
			case c.record == nil && res.BrowserBuild != nil:
				t.Errorf("a build that is no browser golden's recorded %+v", res.BrowserBuild)
			case c.record != nil && (res.BrowserBuild == nil || *res.BrowserBuild != *c.record):
				t.Errorf("the build recorded %+v, want %+v", res.BrowserBuild, c.record)
			}

			h.disk.mu.Lock()
			asked := slices.Clone(h.disk.chromeAsked)
			h.disk.mu.Unlock()

			var wantAsked []string
			if c.record != nil {
				wantAsked = []string{resolvedGeneration}
			}

			if !slices.Equal(asked, wantAsked) {
				t.Errorf("the build asked its generation's digest of %v, want of %v alone, the generation its "+
					"alias took", asked, wantAsked)
			}
		})
	}
}

// A BROWSER GOLDEN'S BUILD WHOSE GENERATION'S DIGEST COULD NOT BE READ IS NOT LAUNCHED, never launched
// unverified: could-not-tell is never none said.
func TestABrowserGoldensBuildWhoseDigestCouldNotBeReadIsRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.mu.Lock()
	h.disk.chromeErr = errors.New("rbd: timed out")
	h.disk.mu.Unlock()

	_, err := h.p.Launch(t.Context(), aBrowserGoldenBuild())
	if err == nil || !strings.Contains(err.Error(), "what its generation's completion said of Chrome's directory "+
		"could not be read") {
		t.Fatalf("Launch answered %v, want it refused for its digest", err)
	}

	if _, found, err := h.p.findJail(theInstance); err != nil || found {
		t.Errorf("a refused build left its jail: found %v, %v", found, err)
	}

	// AND ITS ROOT, CLONED BEFORE THE DIGEST WAS READ, DISCARDED.
	h.disk.mu.Lock()
	discarded := slices.Clone(h.disk.discarded)
	h.disk.mu.Unlock()

	if !slices.Contains(discarded, theInstance) {
		t.Errorf("a refused build's root was not discarded: %v", discarded)
	}
}

// A BROWSER GOLDEN IS BUILT WITH THE MEMORY ITS LAUNCHES' LIMITS NEED (#2156): one below
// MinBrowserMemory is refused before anything is made, and one at it is built.
func TestABrowserGoldenIsBuiltWithTheMemoryItsLimitsNeed(t *testing.T) {
	t.Parallel()

	small := aGoldenBuild()
	small.GoldenBrowser = true
	small.Memory = MinBrowserMemory - config.MiB

	if err := checkSpec(small); err == nil || !strings.Contains(err.Error(), "a browser guest needs") {
		t.Errorf("a browser golden below the floor answered %v, want it refused", err)
	}

	enough := aGoldenBuild()
	enough.GoldenBrowser = true
	enough.Memory = MinBrowserMemory

	if err := checkSpec(enough); err != nil {
		t.Errorf("a browser golden at the floor answered %v, want it built", err)
	}

	// A WORKSPACE'S GOLDEN IS NOT A BROWSER'S, and keeps its own shape.
	plain := aGoldenBuild()
	plain.Memory = MinBrowserMemory - config.MiB

	if err := checkSpec(plain); err != nil {
		t.Errorf("a plain golden below the browser floor answered %v, want it built", err)
	}
}

// ONLY A GOLDEN BUILD BUILDS A BROWSER GOLDEN, and never an application's too.
func TestOnlyAPlainGoldenBuildSaysItBuildsABrowserGolden(t *testing.T) {
	t.Parallel()

	job := aSpec()
	job.GoldenBrowser = true

	if err := checkSpec(job); err == nil || !strings.Contains(err.Error(), "says it builds a browser golden") {
		t.Errorf("a job saying it builds a browser golden answered %v, want it refused", err)
	}

	app := anApplicationBuild()
	app.GoldenBrowser = true

	if err := checkSpec(app); err == nil || !strings.Contains(err.Error(), "one or the other") {
		t.Errorf("an application's build of a browser golden answered %v, want it refused", err)
	}
}

// WHAT A CAPTURE RECORDS OF CHROME'S DIRECTORY (#1109): verified only where its build was given a
// digest and its guest said it matched that one; unverified only where it was given none and its
// guest said it compared none; nothing for anything else, its guest's silence among it.
func TestACaptureJudgesWhatItsGuestSaidOfChrome(t *testing.T) {
	t.Parallel()

	const booted = resolvedGeneration

	given := &browserBuildRecord{Generation: booted, Chrome: browserDigest}
	none := &browserBuildRecord{Generation: booted}
	elsewhere := &browserBuildRecord{Generation: "ubuntu-2404-x64@g1", Chrome: browserDigest}

	for name, c := range map[string]struct {
		build        *browserBuildRecord
		word, digest string
		want         string
	}{
		"matched what it was given":      {given, guesthold.ChromeVerified, browserDigest, provider.ChromeVerified},
		"matched another":                {given, guesthold.ChromeVerified, strings.Repeat("e", 64), ""},
		"given another generation's":     {elsewhere, guesthold.ChromeVerified, browserDigest, ""},
		"verified given none":            {none, guesthold.ChromeVerified, browserDigest, ""},
		"compared none given none":       {none, guesthold.ChromeUnverified, "", provider.ChromeUnverified},
		"compared none given one":        {given, guesthold.ChromeUnverified, "", ""},
		"said nothing":                   {given, "", "", ""},
		"said it is no browser golden's": {given, guesthold.ChromeNone, "", ""},
		"no browser golden's build":      {nil, guesthold.ChromeVerified, browserDigest, ""},
	} {
		if got := judgeChrome(c.build, booted, c.word, c.digest); got != c.want {
			t.Errorf("%s: judged %q, want %q", name, got, c.want)
		}
	}
}

// A CAPTURE ASKS A BROWSER GOLDEN'S BUILD WHAT IT FOUND OF CHROME'S DIRECTORY, BEFORE THE LOCK AND
// THE PAUSE, AFTER ITS REVISION, AND SAYS IT ON THE EVIDENCE (#1109); a capture asked again after it
// published answers the same from its record, asking the guest nothing.
func TestACaptureOfABrowserGoldenSaysWhatItsGuestFoundOfChrome(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.mu.Lock()
	h.disk.chrome = browserDigest
	h.disk.mu.Unlock()

	_, vmm := h.launchSpec(t, aBrowserGoldenBuild())

	var (
		stateAtChrome string
		asked         int
	)

	h.hold.mu.Lock()
	h.hold.chrome = guesthold.Chrome + " " + guesthold.ChromeVerified + " " + browserDigest
	h.hold.beforeHeld = func(string) {
		asked++

		// THE THIRD CONNECTION IS CHROME'S: held, its revision, then what it found of Chrome.
		if asked == 3 {
			stateAtChrome = vmm.currentState()
		}
	}
	h.hold.mu.Unlock()

	ev, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	if ev.Chrome != provider.ChromeVerified {
		t.Errorf("the capture said %q of Chrome, want %q", ev.Chrome, provider.ChromeVerified)
	}

	if events := h.hold.events(); !slices.Equal(events, []string{"held " + theInstance, "held " + theInstance,
		"revision " + theInstance, "held " + theInstance, "chrome " + theInstance, "held " + theInstance}) {
		t.Errorf("the capture asked the hold %v, want held, its revision, what it found of Chrome, then held "+
			"again under the lock", events)
	}

	if stateAtChrome != stateRunning {
		t.Errorf("the guest was %q when what it found of Chrome was asked, want running", stateAtChrome)
	}

	again, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
	if err != nil || again.Chrome != provider.ChromeVerified {
		t.Errorf("a capture asked again said %q, %v, want %q", again.Chrome, err, provider.ChromeVerified)
	}

	var chromes int

	for _, e := range h.hold.events() {
		if e == "chrome "+theInstance {
			chromes++
		}
	}

	if chromes != 1 {
		t.Errorf("Chrome was asked %d times, want once: a capture asked again answers from its record", chromes)
	}
}

// AN ANSWER UNHEARD WHERE A DIGEST WAS GIVEN FAILS THE ATTEMPT, asked again, rather than a golden
// recorded unverified for good; a guest whose billet predates the question, or a build given no
// digest, is captured saying nothing.
func TestACaptureWhoseChromeAnswerWasNotHeard(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		given, answer string
		cut, fails    bool
	}{
		"cut short, given a digest": {given: browserDigest, answer: guesthold.Chrome + " verif", cut: true, fails: true},
		"cut short, given none":     {answer: guesthold.Chrome + " verif", cut: true},
		"not one, given a digest":   {given: browserDigest, answer: guesthold.Chrome + " maybe"},
		"an older guest":            {given: browserDigest},
		"not one, given none":       {answer: guesthold.Chrome + " maybe"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.disk.mu.Lock()
			h.disk.chrome = c.given
			h.disk.mu.Unlock()

			h.launchSpec(t, aBrowserGoldenBuild())

			h.hold.mu.Lock()
			h.hold.chrome, h.hold.chromeCut = c.answer, c.cut
			h.hold.mu.Unlock()

			ev, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)

			switch {
			case c.fails && (err == nil || !strings.Contains(err.Error(), "was not heard, so the capture is asked again")):
				t.Errorf("the capture answered %v, want it asked again", err)
			case c.fails:
				if _, statErr := os.Lstat(filepath.Join(h.p.snapshotsDir(), "gold-1")); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("a capture asked again published gold-1: %v", statErr)
				}
			case err != nil || ev.Chrome != "":
				t.Errorf("the capture answered %q, %v, want it captured saying nothing of Chrome", ev.Chrome, err)
			}
		})
	}
}

// A CAPTURE PUBLISHED AND NOT YET DURABLE SAYS WHAT ITS GUEST FOUND OF CHROME BESIDE ITS EVIDENCE: the
// plane records the word once, with that evidence.
func TestANotDurableCaptureSaysWhatItsGuestFoundOfChrome(t *testing.T) {
	t.Parallel()

	var h *harness

	failing := errors.New("input/output error")
	h = newHarness(t, withDurability(
		func(f *os.File) error { return f.Sync() },
		func(dir string) error {
			if store := h.p.snapshotsDir(); dir == store {
				if _, err := os.Lstat(filepath.Join(store, "gold-1")); err == nil {
					return failing
				}
			}

			return syncDirectory(dir)
		}))

	h.disk.mu.Lock()
	h.disk.chrome = browserDigest
	h.disk.mu.Unlock()

	h.launchSpec(t, aBrowserGoldenBuild())

	h.hold.mu.Lock()
	h.hold.chrome = guesthold.Chrome + " " + guesthold.ChromeVerified + " " + browserDigest
	h.hold.mu.Unlock()

	ev, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
	if !errors.Is(err, errPublishedNotDurable) {
		t.Fatalf("Capture = %v, want it not durable", err)
	}

	if ev.Chrome != provider.ChromeVerified {
		t.Errorf("a capture not yet durable said %q of Chrome, want %q", ev.Chrome, provider.ChromeVerified)
	}
}

// AN ALIAS THAT TAKES THE NEXT GENERATION AT ITS CLONE IS GIVEN THAT GENERATION'S DIGEST (#1109): the
// generation first resolved was gone when its root was cloned, and the digest is read only once the
// clone has settled which generation the build boots.
func TestABrowserGoldensBuildIsGivenTheDigestOfTheGenerationItsAliasTook(t *testing.T) {
	t.Parallel()

	const next = "ubuntu-2404-x64@g20261022000000"

	h := newHarness(t)
	h.disk.mu.Lock()
	h.disk.chrome = browserDigest
	h.disk.resolved, h.disk.cloneGone, h.disk.resolvedAfter = resolvedGeneration, 1, next
	h.disk.mu.Unlock()

	spec := aBrowserGoldenBuild()
	spec.Image = "ubuntu-2404-x64@verified"

	h.launchSpec(t, spec)

	j, found, err := h.p.findJail(theInstance)
	if err != nil || !found {
		t.Fatalf("findJail: %v, %v", found, err)
	}

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	if res.BrowserBuild == nil || res.BrowserBuild.Generation != next {
		t.Errorf("the build recorded %+v, want the generation its alias took at the clone, %s", res.BrowserBuild, next)
	}

	h.disk.mu.Lock()
	asked := slices.Clone(h.disk.chromeAsked)
	h.disk.mu.Unlock()

	if !slices.Equal(asked, []string{next}) {
		t.Errorf("the build asked its generation's digest of %v, want of %s alone", asked, next)
	}
}
