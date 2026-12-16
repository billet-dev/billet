package firecracker

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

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

// A BROWSER GOLDEN'S BUILD IS GIVEN THE DIGEST ITS GENERATION'S COMPLETION SAID (#1109), read for the
// exact generation its root is cloned from and recorded in its jail before its guest starts; one
// whose generation said none is told it is a browser golden's and given none; and a build that is no
// browser golden's is told neither.
func TestABrowserGoldensBuildIsGivenItsGenerationsDigest(t *testing.T) {
	t.Parallel()

	base := map[string]any{"contract": GuestContract, "runner-name": aGoldenBuild().Name, "hold-for-capture": "1"}

	for name, c := range map[string]struct {
		spec   provider.Spec
		chrome string
		want   map[string]any
		record *browserBuildRecord
	}{
		"a digest said": {spec: aBrowserGoldenBuild(), chrome: browserDigest,
			want:   map[string]any{"golden-browser": "1", "golden-chrome": browserDigest},
			record: &browserBuildRecord{Chrome: browserDigest}},
		"none said": {spec: aBrowserGoldenBuild(), want: map[string]any{"golden-browser": "1"},
			record: &browserBuildRecord{}},
		"no browser golden's": {spec: aGoldenBuild(), chrome: browserDigest, want: map[string]any{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.disk.mu.Lock()
			h.disk.chrome = c.chrome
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

			if c.record != nil && !slices.Equal(asked, []string{c.spec.Image}) {
				t.Errorf("the build asked its generation's digest of %v, want of %s alone", asked, c.spec.Image)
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

	if err := checkGoldenBuild(app); err == nil || !strings.Contains(err.Error(), "one or the other") {
		t.Errorf("an application's build of a browser golden answered %v, want it refused", err)
	}
}

// WHAT A CAPTURE RECORDS OF CHROME'S DIRECTORY (#1109): verified only where its build was given a
// digest and its guest said it matched that one; unverified only where it was given none and its
// guest said it compared none; nothing for anything else, its guest's silence among it.
func TestACaptureJudgesWhatItsGuestSaidOfChrome(t *testing.T) {
	t.Parallel()

	given := &browserBuildRecord{Chrome: browserDigest}
	none := &browserBuildRecord{}

	for name, c := range map[string]struct {
		build        *browserBuildRecord
		word, digest string
		want         string
	}{
		"matched what it was given":      {given, guesthold.ChromeVerified, browserDigest, provider.ChromeVerified},
		"matched another":                {given, guesthold.ChromeVerified, strings.Repeat("e", 64), ""},
		"verified given none":            {none, guesthold.ChromeVerified, browserDigest, ""},
		"compared none given none":       {none, guesthold.ChromeUnverified, "", provider.ChromeUnverified},
		"compared none given one":        {given, guesthold.ChromeUnverified, "", ""},
		"said nothing":                   {given, "", "", ""},
		"said it is no browser golden's": {given, guesthold.ChromeNone, "", ""},
		"no browser golden's build":      {nil, guesthold.ChromeVerified, browserDigest, ""},
	} {
		if got := judgeChrome(c.build, c.word, c.digest); got != c.want {
			t.Errorf("%s: judged %q, want %q", name, got, c.want)
		}
	}
}

// A CAPTURE ASKS A BROWSER GOLDEN'S BUILD WHAT IT FOUND OF CHROME'S DIRECTORY, BEFORE THE PAUSE, AND
// SAYS IT ON THE EVIDENCE (#1109); a capture asked again after it published answers the same.
func TestACaptureOfABrowserGoldenSaysWhatItsGuestFoundOfChrome(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.mu.Lock()
	h.disk.chrome = browserDigest
	h.disk.mu.Unlock()

	_, vmm := h.launchSpec(t, aBrowserGoldenBuild())

	var stateAtChrome string

	h.hold.mu.Lock()
	h.hold.chrome = guesthold.Chrome + " " + guesthold.ChromeVerified + " " + browserDigest
	h.hold.beforeHeld = func(string) {
		if stateAtChrome == "" {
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

	if !slices.Contains(h.hold.events(), "chrome "+theInstance) {
		t.Errorf("the capture asked the hold %v, want what it found of Chrome asked", h.hold.events())
	}

	again, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
	if err != nil || again.Chrome != provider.ChromeVerified {
		t.Errorf("a capture asked again said %q, %v, want %q", again.Chrome, err, provider.ChromeVerified)
	}
}
