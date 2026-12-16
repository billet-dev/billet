package guesthold

import (
	"bufio"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// testChromeDigest is a digest of Chrome's directory as a browser golden's build says one (#1109).
var testChromeDigest = strings.Repeat("c", 64)

// A GOLDEN BUILD'S GUEST SAYS AT ITS HOLD WHAT IT FOUND OF CHROME'S DIRECTORY (#1109), each word of
// the closed set as its fork answers it, ChromeNone for a guest that says nothing of it or a word
// outside the set, and asking leaves it held.
func TestAGuestAtItsHoldSaysWhatItFoundOfChrome(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		chrome     func() (string, string)
		word, want string
	}{
		"verified":     {chrome: func() (string, string) { return ChromeVerified, testChromeDigest }, word: ChromeVerified, want: testChromeDigest},
		"unverified":   {chrome: func() (string, string) { return ChromeUnverified, "" }, word: ChromeUnverified},
		"no answerer":  {word: ChromeNone},
		"none":         {chrome: func() (string, string) { return ChromeNone, "" }, word: ChromeNone},
		"a bad digest": {chrome: func() (string, string) { return ChromeVerified, "sha256:" + testChromeDigest }, word: ChromeNone},
		"another word": {chrome: func() (string, string) { return "maybe", testChromeDigest }, word: ChromeNone},
	} {
		fork, _, _ := aFork(anIdentity)
		fork.Chrome = c.chrome

		node, released := answer(t, fork)

		word, digest, err := AskChrome(node)
		if err != nil || word != c.word || digest != c.want {
			t.Errorf("%s: AskChrome = %q, %q, %v, want %q, %q", name, word, digest, err, c.word, c.want)
		}

		_ = node.Close()

		if <-released {
			t.Errorf("%s: asking what the guest found of Chrome released it", name)
		}

		// STILL HELD.
		node, _ = answer(t, fork)
		if err := AwaitHeld(node); err != nil {
			t.Errorf("%s: after it was asked, the guest is not held: %v", name, err)
		}

		_ = node.Close()
	}
}

// A FORK SAYS NOTHING OF CHROME ONCE ITS BARRIER RAN: what its golden's build found was said at the
// golden's capture, and nothing a fork says after is its golden's.
func TestAProvedForkSaysNothingOfChrome(t *testing.T) {
	t.Parallel()

	fork, _, _ := aFork(anIdentity)
	fork.Chrome = func() (string, string) { return ChromeVerified, testChromeDigest }

	if _, refusal := fork.prove(time.Now(), time.Now()); refusal != "" {
		t.Fatalf("the fork did not prove itself: %s", refusal)
	}

	node, _ := answer(t, fork)
	t.Cleanup(func() { _ = node.Close() })

	if word, digest, err := AskChrome(node); err != nil || word != ChromeNone || digest != "" {
		t.Errorf("a proved fork answered %q, %q, %v, want %q", word, digest, err, ChromeNone)
	}
}

// A GUEST WHOSE BILLET PREDATES THE QUESTION answers nothing and ends the connection, which is
// ErrChromeUnanswered, could-not-tell; and an answer that is not one, or a refusal, is never read
// as one, nor quoted.
func TestWhatAGuestFoundOfChromeIsReadWholeOrNotAtAll(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		first, answer string
		want          error
	}{
		"an older guest":           {first: Held, want: ErrChromeUnanswered},
		"another word":             {first: Held, answer: Revision + " 13", want: ErrNotHeld},
		"no word":                  {first: Held, answer: Chrome, want: ErrNotHeld},
		"verified without digest":  {first: Held, answer: Chrome + " " + ChromeVerified, want: ErrNotHeld},
		"verified with a bad one":  {first: Held, answer: Chrome + " " + ChromeVerified + " " + strings.ToUpper(testChromeDigest), want: ErrNotHeld},
		"unverified with a digest": {first: Held, answer: Chrome + " " + ChromeUnverified + " " + testChromeDigest, want: ErrNotHeld},
		"a word of its own":        {first: Held, answer: Chrome + " fine", want: ErrNotHeld},
		"a refusal":                {first: Unfit + " " + RefusedChrome, want: ErrUnfit},
		"not held":                 {first: Released, want: ErrNotHeld},
	} {
		node, guest := net.Pipe()
		done := make(chan struct{})

		go func() {
			defer close(done)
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

		word, digest, err := AskChrome(node)
		if !errors.Is(err, c.want) || word != "" || digest != "" {
			t.Errorf("%s: AskChrome = %q, %q, %v, want %v", name, word, digest, err, c.want)
		}

		if err != nil && (strings.Contains(err.Error(), "fine") || strings.Contains(err.Error(), strings.ToUpper(testChromeDigest))) {
			t.Errorf("%s: the refusal quotes the guest: %v", name, err)
		}

		_ = node.Close()
		<-done
	}
}
