package guesthold

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// AN UNFIT BUILD SAYS WHAT IT SAID ON THE CONNECTION IT REFUSED ON: the node asks after the
// guest's "unfit", on the claim's own exchange, and reads the guest's last MaxOutput bytes, which
// the guest cuts to that bound; the refusal is answered as it always was.
func TestAnUnfitBuildSaysWhatItSaid(t *testing.T) {
	t.Parallel()

	for name, said := range map[string][]byte{
		"a short report":         []byte("== running the warm-up\nnpm ERR! missing script\n"),
		"one past its bound":     append([]byte("dropped"), bytes.Repeat([]byte("k"), MaxOutput)...),
		"nothing kept at all":    nil,
		"bytes that are no text": {0xff, 0x1b, '[', '2', 'J'},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			node, guest := net.Pipe()
			fork := &Fork{Unfit: func() string { return RefusedBuild }, Output: func() []byte { return said }}
			done := make(chan error, 1)

			go func() {
				defer guest.Close()

				_, err := Answer(guest, fork)
				done <- err
			}()

			commit, digest, claimed, output, err := AskClaimOrOutput(node)

			var refusal *RefusalError
			if !errors.As(err, &refusal) || !errors.Is(err, ErrUnfit) || refusal.Reason != RefusedBuild ||
				claimed || commit != "" || digest != "" {
				t.Fatalf("AskClaimOrOutput = %q, %q, %t, %v, want unfit for its build", commit, digest, claimed, err)
			}

			want := said
			if len(want) > MaxOutput {
				want = want[len(want)-MaxOutput:]
			}

			if !bytes.Equal(output, want) {
				t.Fatalf("the output read is %d bytes %q, want the guest's last %d", len(output), clip(output), len(want))
			}

			if err := <-done; err != nil {
				t.Fatalf("the guest's answer: %v", err)
			}
		})
	}
}

// A GUEST WHOSE BILLET PREDATES THE QUESTION ends the connection after its "unfit": no output,
// and the refusal answered whole.
func TestAnOlderGuestSaysNoOutput(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()

	go func() {
		defer guest.Close()

		_, _ = io.WriteString(guest, Unfit+" "+RefusedUnhealthy+"\n") //nolint:errcheck // the node reads the close
	}()

	_, _, _, output, err := AskClaimOrOutput(node)
	if !errors.Is(err, ErrUnfit) || output != nil {
		t.Fatalf("an older guest: output %q, %v, want none beside its refusal", output, err)
	}

	node2, guest2 := net.Pipe()

	go func() {
		defer guest2.Close()

		_, _ = io.WriteString(guest2, Unfit+" "+RefusedUnhealthy+"\n") //nolint:errcheck // the node reads the close
	}()

	if output, err := askOutput(node2); !errors.Is(err, ErrOutputUnanswered) || output != nil {
		t.Fatalf("an older guest asked for its output: %q, %v, want ErrOutputUnanswered", output, err)
	}
}

// AN ANSWER THAT IS NOT ONE IS NEVER READ: a length past MaxOutput, one that is no number or is
// written otherwise than a number writes it, or another word; its bytes never read.
func TestAnOutputThatIsNotOneIsRefused(t *testing.T) {
	t.Parallel()

	for name, header := range map[string]string{
		"past its bound":    Output + " 8193",
		"no number":         Output + " lots",
		"a signed number":   Output + " +5",
		"a padded number":   Output + " 05",
		"a negative number": Output + " -1",
		"another word":      "said 5",
	} {
		node, guest := net.Pipe()

		go func() {
			defer guest.Close()

			if _, err := io.WriteString(guest, Unfit+" "+RefusedBuild+"\n"); err != nil {
				return
			}

			if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil {
				return
			}

			_, _ = io.WriteString(guest, header+"\nhello") //nolint:errcheck // the node refuses what it reads
		}()

		if output, err := askOutput(node); !errors.Is(err, ErrNotHeld) || output != nil {
			t.Errorf("%s: askOutput = %q, %v, want it refused unread", name, output, err)
		}

		// AND ON THE CLAIM'S OWN CONNECTION, as a node asks it: no output, and the refusal whole.
		node2, guest2 := net.Pipe()

		go func() {
			defer guest2.Close()

			if _, err := io.WriteString(guest2, Unfit+" "+RefusedBuild+"\n"); err != nil {
				return
			}

			if _, err := bufio.NewReader(guest2).ReadString('\n'); err != nil {
				return
			}

			_, _ = io.WriteString(guest2, header+"\nhello") //nolint:errcheck // the node refuses what it reads
		}()

		_, _, _, output, err := AskClaimOrOutput(node2)

		var refusal *RefusalError
		if output != nil || !errors.As(err, &refusal) || refusal.Reason != RefusedBuild {
			t.Errorf("%s: AskClaimOrOutput = %q, %v, want the refusal whole and no output", name, output, err)
		}

		_ = node2.Close()
	}
}

// A GUEST THAT ANSWERED UNFIT WAITS FOR THE QUESTION NO LONGER THAN outputWait, and a node that
// asks nothing ends nothing it waits for: the guest answers nothing more, and returns.
func TestAnUnfitGuestWaitsForTheQuestionOnlyBriefly(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()
	defer node.Close()

	asked := false
	fork := &Fork{Unfit: func() string { return RefusedBuild }, Output: func() []byte { asked = true; return []byte("x") }}
	done := make(chan error, 1)

	go func() {
		_, err := Answer(guest, fork)
		done <- err
	}()

	if line, err := bufio.NewReader(node).ReadString('\n'); err != nil || line != Unfit+" "+RefusedBuild+"\n" {
		t.Fatalf("the guest said %q, %v, want unfit", line, err)
	}

	select {
	case err := <-done:
		if err != nil || asked {
			t.Fatalf("a guest asked nothing returned %v, its output read %t, want nothing read", err, asked)
		}
	case <-time.After(outputWait + 5*time.Second):
		t.Fatal("an unfit guest asked nothing waited past its bound")
	}
}

func clip(b []byte) string {
	s := string(b)
	if len(s) > 40 {
		return s[:20] + "..." + s[len(s)-20:]
	}

	return strings.ToValidUTF8(s, "?")
}
