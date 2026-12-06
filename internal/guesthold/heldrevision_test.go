package guesthold

import (
	"bufio"
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
)

// A GOLDEN BUILD'S GUEST SAYS, AT ITS HOLD, THE REVISION ITS BILLET RUNS (#1321): what every fork
// of a golden captured from it proves, asked by a capture before the pause. Asking leaves the
// guest held, and it answers held again on the next connection.
func TestAGuestAtItsHoldSaysItsRevision(t *testing.T) {
	t.Parallel()

	fork, _, _ := aFork(anIdentity)

	node, released := answer(t, fork)

	if n, err := AskRevision(node); err != nil || n != BarrierRevision {
		t.Errorf("AskRevision = %d, %v, want this billet's revision %d", n, err, BarrierRevision)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if <-released {
		t.Error("asking the revision released the guest")
	}

	// STILL HELD: the next connection is answered held, and a proof still runs.
	node, _ = answer(t, fork)
	t.Cleanup(func() { _ = node.Close() })

	if err := AwaitHeld(node); err != nil {
		t.Errorf("after the revision was asked, the guest is not held: %v", err)
	}
}

// A GUEST WHOSE BILLET PREDATES THE QUESTION answers nothing and ends the connection, which is
// ErrRevisionUnanswered: could-not-tell, never a revision; and an answer that is not a revision,
// or a refusal, is never read as one.
func TestARevisionIsReadWholeOrNotAtAll(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		first, answer string
		want          error
	}{
		"an older guest":         {first: Held, want: ErrRevisionUnanswered},
		"another word":           {first: Held, answer: "barrier 13", want: ErrNotHeld},
		"no number":              {first: Held, answer: Revision, want: ErrNotHeld},
		"a number that is none":  {first: Held, answer: Revision + " thirteen", want: ErrNotHeld},
		"zero":                   {first: Held, answer: Revision + " 0", want: ErrNotHeld},
		"a leading zero":         {first: Held, answer: Revision + " 013", want: ErrNotHeld},
		"a sign":                 {first: Held, answer: Revision + " +13", want: ErrNotHeld},
		"past any revision":      {first: Held, answer: Revision + " " + strconv.Itoa(maxRevision+1), want: ErrNotHeld},
		"a refusal":              {first: Unfit + " " + RefusedServices, want: ErrUnfit},
		"not held":               {first: Released, want: ErrNotHeld},
		"a revision then a word": {first: Held, answer: Revision + " 13 more", want: ErrNotHeld},
	} {
		node, guest := net.Pipe()

		go func() {
			defer guest.Close()

			if _, err := io.WriteString(guest, c.first+"\n"); err != nil {
				return
			}

			if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil || c.answer == "" {
				return
			}

			if _, err := io.WriteString(guest, c.answer+"\n"); err != nil {
				return
			}
		}()

		if n, err := AskRevision(node); !errors.Is(err, c.want) || n != 0 {
			t.Errorf("%s: AskRevision = %d, %v, want %v", name, n, err, c.want)
		}

		_ = node.Close()
	}

	// THE LARGEST REVISION IT READS IS READ.
	node, guest := net.Pipe()
	t.Cleanup(func() { _ = node.Close() })

	go func() {
		defer guest.Close()

		if _, err := io.WriteString(guest, Held+"\n"); err != nil {
			return
		}

		if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil {
			return
		}

		if _, err := io.WriteString(guest, Revision+" "+strconv.Itoa(maxRevision)+"\n"); err != nil {
			return
		}
	}()

	if n, err := AskRevision(node); err != nil || n != maxRevision {
		t.Errorf("AskRevision = %d, %v, want %d", n, err, maxRevision)
	}
}
