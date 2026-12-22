package ceph

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/deploymentid"
	"github.com/billet-dev/billet/internal/realsandbox"
)

const otherDeployment = "fedcba9876543210fedcba9876543210"

// othersMarker is another deployment's marker, and strangersHome a home not proved whose.
const (
	othersMarker  = "billet-deployment-" + otherDeployment
	strangersHome = "h0123456789abcdef0123456789abcdef"
)

func none(string) bool { return false }

func (f *homesFake) lists(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Contains(f.listed, name)
}

// THE REAL TESTS' SANDBOX REMOVES THE MARKERS THIS PACKAGE MAKES, by the same name.
func TestTheSandboxKnowsADeploymentsMarker(t *testing.T) {
	t.Parallel()

	if realsandbox.HomesMarker != deploymentMarker {
		t.Errorf("the sandbox removes %q, and this package makes %q", realsandbox.HomesMarker, deploymentMarker)
	}
}

// A HOME'S FIRST GIVE MARKS ITS VOLUME (#2436), before the home is made, and the next finds it marked.
func TestTheFirstHomeMarksTheVolumeAsItsDeployments(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	f.listed = nil
	h := newTestHomes(t, f)

	for range 2 {
		if _, err := h.Ensure(t.Context(), homeOwner, homeCompute); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
	}

	create := "fs subvolume create homes billet-deployment-" + homesDeployment + " --group_name billet --mode 0000"

	var made []int

	for i, c := range f.commands() {
		if c == create {
			made = append(made, i)
		}
	}

	if len(made) != 1 || made[0] > indexOf(f.commands(), "fs subvolume create homes "+h.Name(homeOwner)) {
		t.Errorf("the marker was made at %v of:\n%s\nwant once, before the home", made, strings.Join(f.commands(), "\n"))
	}

	if ours, err := h.Claimed(t.Context()); err != nil || !ours {
		t.Errorf("Claimed = %v, %v, want this deployment's", ours, err)
	}
}

// NOTHING IS GIVEN, REMOVED OR MARKED WHERE ANOTHER DEPLOYMENT'S MARKER IS (#2436), whether or not this one's is there
// too, and the refusal names the other and how its marker goes; while this deployment's own key is still revoked.
func TestAnotherDeploymentsVolumeIsRefused(t *testing.T) {
	t.Parallel()

	for _, listed := range [][]string{{othersMarker}, {deploymentMarker + homesDeployment, othersMarker}} {
		f := newHomesFake()
		f.listed = listed
		h := newTestHomes(t, f)

		_, ensured := h.Ensure(t.Context(), homeOwner, homeCompute)
		_, stated := h.State(t.Context(), homeOwner)
		removed := h.Remove(t.Context(), homeOwner, HomeState{Incarnation: homeIncarnation}, strings.Repeat("a", 32),
			func(ctx context.Context) (context.Context, context.CancelFunc, error) { return ctx, func() {}, nil })
		claimed := h.Claim(t.Context(), func(string) bool { return true }, func(context.Context) error { return nil })
		_, asked := h.Claimed(t.Context())

		for what, err := range map[string]error{"Ensure": ensured, "State": stated, "Remove": removed, "Claim": claimed,
			"Claimed": asked} {
			if !errors.Is(err, ErrAnotherDeployment) || !strings.Contains(err.Error(), otherDeployment) ||
				!strings.Contains(err.Error(), "ceph fs subvolume rm homes "+othersMarker+" --group_name billet") {
				t.Errorf("%v: %s: %v, want another deployment's refusal, its id and its marker's removal", listed, what, err)
			}
		}

		for _, c := range f.commands() {
			if c != "mon dump" && !strings.HasPrefix(c, "fs subvolume ls ") {
				t.Errorf("%v: %q was asked in another deployment's volume", listed, c)
			}
		}

		if err := h.Revoke(t.Context(), homeOwner, homeCompute); err != nil {
			t.Errorf("%v: this deployment's own key: %v, want it revoked still", listed, err)
		}
	}
}

// TWO THAT START AT ONCE ARE BOTH REFUSED: this one found no marker, and the other's is there by the time it lists
// again; its own is left, so the other finds it.
func TestTwoDeploymentsThatMarkAVolumeAtOnceAreBothRefused(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	f.listed = nil
	f.before = func(key string) {
		if strings.HasPrefix(key, "fs subvolume create homes "+deploymentMarker+homesDeployment) {
			f.mu.Lock()
			f.listed = append(f.listed, othersMarker)
			f.mu.Unlock()
		}
	}

	_, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute)
	if !errors.Is(err, ErrAnotherDeployment) || !f.lists(deploymentMarker+homesDeployment) {
		t.Errorf("Ensure: %v, own marker there %v, want the refusal and the marker kept", err,
			f.lists(deploymentMarker+homesDeployment))
	}

	other, err := NewHomes(homesConfig(), otherDeployment, withHomesRunner(f.run))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := other.Claimed(t.Context()); !errors.Is(err, ErrAnotherDeployment) {
		t.Errorf("the other deployment: %v, want it refused too", err)
	}
}

// A MARKER MADE WHILE A HOME IS GIVEN KEEPS ITS KEY FROM BEING HANDED OUT.
func TestAMarkerMadeDuringAGiveKeepsTheKeyBack(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	f.before = func(key string) {
		if strings.HasPrefix(key, "fs subvolume authorize homes ") {
			f.mu.Lock()
			f.listed = append(f.listed, othersMarker)
			f.mu.Unlock()
		}
	}

	home, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute)
	if !errors.Is(err, ErrAnotherDeployment) || home.Key.Reveal() != "" {
		t.Errorf("Ensure: %v, want the refusal and no key", err)
	}
}

// A GROUP THAT HOLDS A HOME NOT PROVED THIS DEPLOYMENT'S IS LEFT UNMARKED, and one whose every home is proved is
// marked, which is what marks a volume from before there were markers.
func TestAVolumeIsMarkedOnlyWhileEveryHomeInItIsProvedOurs(t *testing.T) {
	t.Parallel()

	never := func(context.Context) error { return nil }

	f := newHomesFake()
	f.listed = []string{generationsMarker, strangersHome}
	h := newTestHomes(t, f)

	if err := h.Claim(t.Context(), none, never); err != nil || f.lists(deploymentMarker+homesDeployment) {
		t.Errorf("Claim: %v, want no error and no marker beside a home not proved ours", err)
	}

	if ours, err := h.Claimed(t.Context()); err != nil || ours {
		t.Errorf("Claimed = %v, %v, want unmarked", ours, err)
	}

	proved := func(home string) bool { return home == strangersHome }
	if err := h.Claim(t.Context(), proved, never); err != nil || !f.lists(deploymentMarker+homesDeployment) {
		t.Errorf("Claim: %v, want the marker once every home is proved ours", err)
	}
}

// THE MARKER IS MADE ONLY ON READY'S WORD, by a client that names a deployment, and believed only once listed; a
// group whose listing could not be read, or that holds a marker naming no deployment, is could-not-tell.
func TestAVolumesMarkerIsNeverGuessed(t *testing.T) {
	t.Parallel()

	never := func(context.Context) error { return nil }
	lost := errors.New("the claim is lost")

	f := newHomesFake()
	f.listed = nil

	if err := newTestHomes(t, f).Claim(t.Context(), none, func(context.Context) error { return lost }); !errors.Is(err,
		lost) || len(f.listed) != 0 {
		t.Errorf("a refused fence: %v, listed %v, want its refusal and nothing made", err, f.listed)
	}

	preflight, err := NewHomes(homesConfig(), deploymentid.Preflight, withHomesRunner(f.run))
	if err != nil {
		t.Fatal(err)
	}

	if err := preflight.Claim(t.Context(), none, never); err == nil || len(f.listed) != 0 {
		t.Errorf("a client that names no deployment: %v, listed %v, want an error and nothing made", err, f.listed)
	}

	for name, answer := range map[string]reply{
		"unread":            {err: errors.New("timed out")},
		"names no one":      {out: []byte(`[{"name":"billet-deployment-x"}]`)},
		"never lists it":    {out: []byte(`[]`)},
		"not what it lists": {out: []byte(`null`)},
	} {
		f := newHomesFake()
		f.answer["fs subvolume ls homes --group_name billet"] = answer

		if err := newTestHomes(t, f).Claim(t.Context(), none, never); err == nil || errors.Is(err, ErrAnotherDeployment) {
			t.Errorf("%s: Claim = %v, want could not tell", name, err)
		}
	}

	f = newHomesFake()
	f.listed = nil
	f.answer["fs subvolume create homes "+deploymentMarker] = reply{err: errors.New("refused")}

	if _, err := newTestHomes(t, f).Ensure(t.Context(), homeOwner, homeCompute); err == nil ||
		indexOf(f.commands(), "fs subvolume authorize") >= 0 {
		t.Errorf("a marker that could not be made: %v, want no home given", err)
	}
}
