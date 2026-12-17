package guest

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/guestgolden"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/guestunique"
)

// A BUILD THAT FINISHED AND THAT ITS BARRIER REFUSED ANSWERS WHERE ITS BARRIER REFUSED AS ITS OUTPUT
// (#518): it kept no transcript, so without it its golden's owner read nothing; a build that
// failed still answers its transcript, and so does one asked again once its barrier passes.
func TestABuildItsBarrierRefusedSaysWhere(t *testing.T) {
	t.Parallel()

	no := func() (bool, error) { return false, nil }
	yes := func() (bool, error) { return true, nil }
	keep := func() error { return nil }

	path := filepath.Join(t.TempDir(), "golden-build.json")
	if err := guestgolden.WriteOutcome(path, guestgolden.Outcome{State: guestgolden.Built, Commit: builtCommit,
		Digest: builtDigest}); err != nil {
		t.Fatal(err)
	}

	barrier := guesthold.RefusedServices
	transcript := []byte("== the transcript\n")
	said := []byte("where the barrier refused\n")

	fork := &guesthold.Fork{Unfit: func() string { return barrier },
		Output: func() []byte { return transcript }}
	asApplicationBuild(fork, no, yes, path, false, keep, func() []byte { return said })

	if got := fork.Unfit(); got != guesthold.RefusedServices {
		t.Fatalf("built, the barrier refusing: Unfit = %q, want the barrier's", got)
	}

	if got := fork.Output(); !bytes.Equal(got, said) {
		t.Errorf("built, the barrier refusing: Output = %q, want where the barrier refused", got)
	}

	// THE BUILD'S OWN REFUSAL STRAIGHT AFTER, its receiver listening again: its own answer, never
	// the barrier's words it said a moment before.
	listening := true
	fork = &guesthold.Fork{Unfit: func() string { return barrier },
		Output: func() []byte { return transcript }}
	asApplicationBuild(fork, func() (bool, error) { return listening, nil }, yes, path, false, keep,
		func() []byte { return said })

	listening = false
	if got := fork.Unfit(); got != guesthold.RefusedServices || !bytes.Equal(fork.Output(), said) {
		t.Fatalf("built, the barrier refusing: Unfit = %q, Output = %q", got, fork.Output())
	}

	listening = true
	if got := fork.Unfit(); got != guesthold.RefusedToken {
		t.Fatalf("its receiver listening again: Unfit = %q, want its token's", got)
	}

	if got := fork.Output(); !bytes.Equal(got, transcript) {
		t.Errorf("its receiver listening again: Output = %q, want what the build kept", got)
	}

	listening = false

	// THE BARRIER PASSING when asked again: nothing of its earlier refusal is said.
	barrier = ""
	if got := fork.Unfit(); got != "" {
		t.Fatalf("built, the barrier passing: Unfit = %q", got)
	}

	if got := fork.Output(); !bytes.Equal(got, transcript) {
		t.Errorf("built, the barrier passing: Output = %q, want what the build kept", got)
	}

	// A BUILD THAT FAILED answers its transcript, whatever the barrier would say.
	if err := guestgolden.WriteOutcome(path, guestgolden.Outcome{State: guestgolden.Failed,
		Reason: guesthold.RefusedBuild}); err != nil {
		t.Fatal(err)
	}

	barrier = guesthold.RefusedServices
	if got := fork.Unfit(); got != guesthold.RefusedBuild {
		t.Fatalf("failed: Unfit = %q, want its build's", got)
	}

	if got := fork.Output(); !bytes.Equal(got, transcript) {
		t.Errorf("failed: Output = %q, want its transcript", got)
	}
}

// WHERE A BARRIER REFUSED IS SAID IN BILLET'S WORDS (#518): its refusal and its check, what each
// means for a warm-up, and a unit only in a unit's grammar; nothing where it did not refuse.
func TestWhereABarrierRefusedIsSaidInBilletsWords(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		why  guestunique.UnfitRefusal
		want []string
		not  []string
	}{
		{guestunique.UnfitRefusal{Word: guesthold.RefusedServices, Check: "unknown-unit", Unit: "warp-svc.service"},
			[]string{"(services, unknown-unit)", "a unit the barrier does not know", "systemctl disable --now",
				"the unit: warp-svc.service"}, nil},
		{guestunique.UnfitRefusal{Word: guesthold.RefusedServices, Check: "unknown-unit", Unit: "session-1.scope"},
			[]string{"a unit the barrier does not know", "the unit: session-1.scope"}, []string{"systemctl"}},
		{guestunique.UnfitRefusal{Word: guesthold.RefusedUnsettled, Check: guestunique.UnfitUnsettled},
			[]string{"(unsettled, unsettled)", "not proved finished"}, nil},
		{guestunique.UnfitRefusal{Word: guesthold.RefusedServices, Check: "unknown-unit", Unit: "a b\x1b.service"},
			[]string{"a unit the barrier does not know"}, []string{"the unit:", "\x1b"}},
		{guestunique.UnfitRefusal{Word: guesthold.RefusedServices, Check: "made-up"},
			[]string{"(services): it refused at a check of its own"}, []string{"made-up"}},
		{guestunique.UnfitRefusal{Word: guesthold.RefusedIdentity, Check: "device-key"},
			[]string{"(identity, device-key)", "snapd holds a key"}, nil},
	} {
		got := string(barrierOutput(tc.why))

		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("%+v was said %q, want it to say %q", tc.why, got, want)
			}
		}

		for _, not := range tc.not {
			if strings.Contains(got, not) {
				t.Errorf("%+v was said %q, which says %q", tc.why, got, not)
			}
		}

		if len(got) > guesthold.MaxOutput || !strings.HasPrefix(got, "its build finished") {
			t.Errorf("%+v was said %q", tc.why, got)
		}
	}

	if got := barrierOutput(guestunique.UnfitRefusal{}); got != nil {
		t.Errorf("a barrier that did not refuse was said %q, want nothing", got)
	}
}
