package nodeplane

import (
	"context"
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/upgradeclaim"
)

var (
	claimNone = upgradeclaim.Claim{State: upgradeclaim.StateNone}
	claimHeld = upgradeclaim.Claim{
		State: upgradeclaim.StateHeld, Kind: "host-upgrade", Dir: "/var/lib/billet/upgrades/u", Step: "rolled_back",
	}
	claimUnreadable = upgradeclaim.Claim{State: upgradeclaim.StateUnreadable, Reason: "permission denied"}
)

// claimHost is a plane holding "host", process-a on a wire that carries a question.
type claimHost struct {
	t     *testing.T
	p     *Plane
	clock *testClock
}

func newClaimHost(t *testing.T) claimHost {
	t.Helper()

	clock := newTestClock()
	p := testPlane(t, WithClock(clock.now), WithRegistrar(newLedger()))
	register(t, p, "host", config.ProviderDocker)

	h := claimHost{t: t, p: p, clock: clock}
	h.set(func(n *node) { n.incarnation, n.wireVersion = "process-a", nodeapi.Version })

	return h
}

func (h claimHost) set(change func(n *node)) {
	h.p.mu.Lock()
	defer h.p.mu.Unlock()

	change(h.p.nodes["host"])
}

func (h claimHost) epoch() int64 {
	h.p.mu.Lock()
	defer h.p.mu.Unlock()

	return h.p.nodes["host"].ledgerEpoch
}

// ask asks for stop, and requires a question.
func (h claimHost) ask(stop string) string {
	h.t.Helper()

	q, ok := h.p.AskClaim("host", stop, h.epoch())
	if !ok || q == "" {
		h.t.Fatalf("AskClaim for %s = %q, %t; want a question", stop, q, ok)
	}

	return q
}

func (h claimHost) report(claim upgradeclaim.Claim, answers string) {
	h.t.Helper()

	if err := h.p.RecordUpgradeClaim(h.t.Context(), "host", "process-a", claim, answers); err != nil {
		h.t.Fatalf("RecordUpgradeClaim: %v", err)
	}
}

// want holds the plane's word: the question answered, and whether the stop was refused.
func (h claimHost) want(what, answered string, refused bool) {
	h.t.Helper()

	c, held := h.p.ContactOf("host")
	if !held || c.ClaimAnswered != answered || c.ClaimRefused != refused {
		h.t.Fatalf("%s: the plane says %+v; want %q answered, refused %t", what, c, answered, refused)
	}
}

// ONLY A CLAIM READ FOR THE NEWEST QUESTION ANSWERS IT (#2346): one that carries none was read before
// the node had it, however late it arrives, and so was one that carries an earlier question, or one the
// plane never asked.
func TestOnlyTheNewestQuestionIsAnswered(t *testing.T) {
	t.Parallel()

	h := newClaimHost(t)
	h.report(claimNone, "")

	first := h.ask("stop-1")
	h.want("before any answer", "", false)

	h.report(claimNone, "")
	h.want("a report read before the question", "", false)

	h.report(claimNone, "a question nobody asked")
	h.want("an answer to no question", "", false)

	h.report(claimNone, first)
	h.want("the answer", first, false)

	second := h.ask("stop-1")
	if second == first {
		t.Fatal("two proofs were given one question")
	}

	h.want("a new question", "", false)

	h.report(claimNone, first)
	h.want("an earlier question's answer arriving late", "", false)

	h.report(claimNone, second)
	h.want("its own answer", second, false)

	h.report(claimNone, "")
	h.want("an old report arriving after the answer", second, false)
}

// ANYTHING BUT NONE ENDS THE STOP FOR GOOD (#2346): held or unreadable, to any of its questions,
// whichever of two crossing reports arrives first, and nothing after it is asked or taken.
func TestARefusalEndsItsStopWhateverArrivesAfter(t *testing.T) {
	t.Parallel()

	for name, refusal := range map[string]upgradeclaim.Claim{"held": claimHeld, "unreadable": claimUnreadable} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newClaimHost(t)
			first := h.ask("stop-1")
			second := h.ask("stop-1")

			// THE EARLIER READ'S REFUSAL AFTER THE LATER READ'S NONE.
			h.report(claimNone, second)
			h.want("a none", second, false)
			h.report(refusal, first)
			h.want("the crossed refusal after it", "", true)

			h.report(claimNone, second)
			h.want("a none after a refusal", "", true)

			if q, ok := h.p.AskClaim("host", "stop-1", h.epoch()); ok {
				t.Errorf("a refused stop was given another question, %q", q)
			}

			// AND THE LATER READ'S REFUSAL BEFORE THE EARLIER READ'S NONE.
			third := h.ask("stop-2")
			h.want("another stop", "", false)
			h.report(refusal, third)
			h.report(claimNone, third)
			h.want("a none that crossed a refusal", "", true)
		})
	}

	// A REFUSAL THAT ANSWERS NOTHING IS NOT THIS STOP'S: the ledger keeps it, and the judge reads it there.
	h := newClaimHost(t)
	q := h.ask("stop-1")
	h.report(claimHeld, "")
	h.report(claimNone, q)
	h.want("a held read before the question", q, false)
}

// A REFUSAL COUNTS THOUGH ITS REQUEST ENDED, and a none whose request ended answers nothing.
func TestARequestThatEndedCanRefuseAndNeverAnswer(t *testing.T) {
	t.Parallel()

	h := newClaimHost(t)
	q := h.ask("stop-1")

	ended, cancel := context.WithCancel(t.Context())
	cancel()

	if err := h.p.RecordUpgradeClaim(ended, "host", "process-a", claimNone, q); !errors.Is(err, context.Canceled) {
		t.Fatalf("a none whose request ended: %v", err)
	}

	h.want("a none whose request ended", "", false)

	if err := h.p.RecordUpgradeClaim(ended, "host", "process-a", claimHeld, q); !errors.Is(err, context.Canceled) {
		t.Fatalf("a held whose request ended: %v", err)
	}

	h.want("a held whose request ended", "", true)
}

// A QUESTION IS ITS STOP'S, REGISTRATION'S AND PROCESS'S ALONE (#2346): a new stop or a new
// registration voids it, another process answers nothing, and a node on an older wire, at another
// registration, or not held is asked none.
func TestAQuestionIsBoundToItsStopAndRegistration(t *testing.T) {
	t.Parallel()

	h := newClaimHost(t)
	first := h.ask("stop-1")
	h.report(claimNone, first)
	h.ask("stop-2")
	h.want("another stop's question", "", false)
	h.report(claimNone, first)
	h.want("the last stop's answer", "", false)

	h.report(claimHeld, first)
	h.want("the last stop's refusal", "", false)

	q := h.ask("stop-2")
	h.p.claimKept(t.Context(), "host", "process-b", h.epoch(), q, true)
	h.want("another process's answer", "", false)
	h.p.claimKept(t.Context(), "host", "process-a", h.epoch()+1, q, true)
	h.want("another registration's answer", "", false)

	// THE SAME PROCESS REGISTERING AGAIN while a report of it waits.
	register(t, h.p, "host", config.ProviderDocker)
	h.set(func(n *node) { n.incarnation, n.wireVersion = "process-a", nodeapi.Version })
	h.report(claimNone, q)
	h.want("a report that waited over a new registration", "", false)

	if q, ok := h.p.AskClaim("host", "stop-3", h.epoch()+1); ok {
		t.Errorf("a node was asked %q at a registration it does not hold", q)
	}

	if q, ok := h.p.AskClaim("gone", "stop-3", h.epoch()); ok {
		t.Errorf("a node the plane does not hold was asked %q", q)
	}

	if c, _ := h.p.ContactOf("host"); !c.Asked {
		t.Error("a node on a wire that carries a question reads as one that cannot be asked")
	}

	h.set(func(n *node) { n.wireVersion = nodeapi.VersionClaimQuestion - 1 })

	if c, _ := h.p.ContactOf("host"); c.Asked {
		t.Error("a node on a wire that carries no question reads as one that can be asked")
	}

	if q, ok := h.p.AskClaim("host", "stop-3", h.epoch()); ok {
		t.Errorf("a node on a wire that carries no question was asked %q", q)
	}
}

// A REPORT IS ANSWERED WITH THE QUESTION WHILE IT IS ASKED (#2346), to its own process alone, and no
// longer once nobody has renewed it for ClaimQuestionFor, so the node's cadence is its own again.
func TestAQuestionIsAskedForItsTime(t *testing.T) {
	t.Parallel()

	h := newClaimHost(t)

	if q := h.p.questionFor("host", "process-a"); q != "" {
		t.Fatalf("a node nobody asks is asked %q", q)
	}

	q := h.ask("stop-1")
	h.report(claimNone, q)

	if got := h.p.questionFor("host", "process-a"); got != q {
		t.Fatalf("an asked node is asked %q, want %q, answered or not", got, q)
	}

	if got := h.p.questionFor("host", "process-b"); got != "" {
		t.Fatalf("another process is asked %q", got)
	}

	h.set(func(n *node) { n.question.asked = h.clock.now().Add(-nodeapi.ClaimQuestionFor) })

	if got := h.p.questionFor("host", "process-a"); got != "" {
		t.Fatalf("a question nobody renewed is still asked: %q", got)
	}
}

// A NONE WHOSE REQUEST ENDED AS IT WAS KEPT answers nothing: nobody is left to be asked again.
func TestAnEndedRequestIsNoAnswer(t *testing.T) {
	t.Parallel()

	h := newClaimHost(t)
	q := h.ask("stop-1")

	ended, cancel := context.WithCancel(t.Context())
	cancel()

	h.p.claimKept(ended, "host", "process-a", h.epoch(), q, true)
	h.want("a none whose request ended as it was kept", "", false)
}
