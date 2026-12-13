package guesthold

import (
	"bufio"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

// refusingFork is a fork whose barrier refuses it as services, at the check why says, and whose
// guest would answer unfit to a golden's question.
func refusingFork(why RefusalCheck) *Fork {
	return &Fork{
		Prove: func(time.Time, time.Time) (Identity, string) { return Identity{}, RefusedServices },
		Unfit: func() string { return RefusedServices },
		Why:   func() RefusalCheck { return why },
	}
}

// A REFUSED FORK SAYS, AT ITS HOLD, WHICH CHECK REFUSED IT (#2065), held still, and asked again a
// connection later as a refused fork is: never as a golden that is unfit, whatever its Unfit says.
// Before its barrier ran it says nothing.
func TestARefusedForkSaysWhichCheckRefusedIt(t *testing.T) {
	t.Parallel()

	why := RefusalCheck{Step: "restart", Check: "inactive", Unit: "systemd-hostnamed.service"}
	fork := refusingFork(why)
	fork.Unfit = nil

	// NOT YET ASKED TO PROVE: nothing of where.
	node, released := answer(t, fork)

	if got, err := AskRefusal(node); err != nil || got != (RefusalCheck{}) {
		t.Fatalf("an unasked fork's refusal = %+v, %v, want none", got, err)
	}

	_ = node.Close()

	if <-released {
		t.Fatal("asking the refusal released the guest")
	}

	node, _ = answer(t, fork)

	if _, err := ProveUnique(node, time.Now); !errors.Is(err, ErrNotUnique) {
		t.Fatalf("ProveUnique = %v, want ErrNotUnique", err)
	}

	_ = node.Close()

	// A GUEST THAT WOULD ANSWER UNFIT is held once its barrier ran, and so can be asked.
	fork.Unfit = func() string { return RefusedServices }

	node, released = answer(t, fork)

	got, err := AskRefusal(node)
	if err != nil || got != why {
		t.Fatalf("the refused fork's refusal = %+v, %v, want %+v", got, err, why)
	}

	_ = node.Close()

	if <-released {
		t.Fatal("asking the refusal released the guest")
	}
}

// A PROVED FORK SAYS NOTHING OF A REFUSAL, and a refused fork names only what the closed sets hold: a
// step or a check outside them says nothing, and a unit outside the grammar is left off.
func TestARefusalNamesOnlyWhatItMay(t *testing.T) {
	t.Parallel()

	proved, _, _ := aFork(anIdentity)
	proved.Why = func() RefusalCheck { return RefusalCheck{Step: "restart", Check: "kill"} }

	node, _ := answer(t, proved)
	if _, err := ProveUnique(node, time.Now); err != nil {
		t.Fatalf("ProveUnique: %v", err)
	}

	_ = node.Close()

	for name, c := range map[string]struct {
		fork *Fork
		want string
	}{
		"a proved fork":            {proved, Refusal},
		"no Why":                   {&Fork{Prove: refusingFork(RefusalCheck{}).Prove}, Refusal},
		"a step outside the set":   {refusingFork(RefusalCheck{Step: "warm", Check: "kill"}), Refusal},
		"a check outside the set":  {refusingFork(RefusalCheck{Step: "restart", Check: "oops"}), Refusal},
		"no unit":                  {refusingFork(RefusalCheck{Step: "sweep", Check: "clock"}), Refusal + " sweep clock"},
		"a unit outside its words": {refusingFork(RefusalCheck{Step: "restart", Check: "kill", Unit: "a b"}), Refusal + " restart kill"},
		"a word that is no unit":   {refusingFork(RefusalCheck{Step: "restart", Check: "kill", Unit: "workers"}), Refusal + " restart kill"},
		"a unit": {refusingFork(RefusalCheck{Step: "restart", Check: "kill", Unit: "cron.service"}),
			Refusal + " restart kill cron.service"},
	} {
		if c.fork != proved {
			c.fork.prove(time.Now(), time.Now())
		}

		if got := encodeRefusal(c.fork); got != c.want {
			t.Errorf("%s: answered %q, want %q", name, got, c.want)
		}
	}
}

// A REFUSAL IS READ STRICTLY: its word alone, or a step, a check and at most a unit of the sets; any
// other answer is not one, never quoted.
func TestARefusalIsReadStrictly(t *testing.T) {
	t.Parallel()

	for _, ok := range []string{Refusal, Refusal + " sweep clock", Refusal + " restart inactive systemd-hostnamed.service"} {
		if _, err := parseRefusal(ok); err != nil {
			t.Errorf("parseRefusal(%q) = %v, want it read", ok, err)
		}
	}

	for _, bad := range []string{"", "refusals", Refusal + " ", Refusal + " sweep", Refusal + " warm clock",
		Refusal + " sweep oops", Refusal + " restart kill a/b", Refusal + " restart kill cron.service more",
		Refusal + " restart inactive workers", Refusal + " restart inactive .service"} {
		if _, err := parseRefusal(bad); !errors.Is(err, ErrNotHeld) {
			t.Errorf("parseRefusal(%q) = %v, want ErrNotHeld", bad, err)
		}
	}

	// THIS BILLET'S HOLD ANSWERS THE QUESTION: its revision is RefusalRevision or later.
	if BarrierRevision < RefusalRevision {
		t.Errorf("the barrier's revision %d is below the question's, %d", BarrierRevision, RefusalRevision)
	}

	// EVERY CHECK IS A WORD A LINE CARRIES WHOLE, and none is named twice.
	for i, c := range RefusalChecks {
		if !partName.MatchString(c) || slices.Contains(RefusalChecks[i+1:], c) {
			t.Errorf("the check %q is not one word of its own", c)
		}
	}
}

// A REFUSED FORK ANSWERS NO BUILD'S CLAIM (#2065): once its barrier ran it is no golden being built,
// and its claim is never asked of its guest.
func TestARefusedForkAnswersNoClaim(t *testing.T) {
	t.Parallel()

	claimed := false
	fork := refusingFork(RefusalCheck{Step: "restart", Check: "kill"})
	fork.Unfit = nil
	fork.Claim = func() (string, string) {
		claimed = true

		return strings.Repeat("a", 40), "sha256:" + strings.Repeat("b", 64)
	}

	fork.prove(time.Now(), time.Now())

	node, _ := answer(t, fork)

	r := bufio.NewReader(node)
	if first, err := ReadLine(r); err != nil || first != Held {
		t.Fatalf("the refused fork greeted %q, %v; want %q", first, err, Held)
	}

	if _, err := io.WriteString(node, Claim+"\n"); err != nil {
		t.Fatal(err)
	}

	if got, err := ReadLine(r); err != nil || got != Unclaimed {
		t.Errorf("the refused fork answered a claim %q, %v; want %q", got, err, Unclaimed)
	}

	_ = node.Close()

	if claimed {
		t.Error("a refused fork's guest was asked its build's claim")
	}
}
