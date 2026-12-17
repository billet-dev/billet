package guest

import (
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/guesthold"
)

// A BROWSER GOLDEN'S BUILD IS FIT ONLY WHERE CHROME'S DIRECTORY IS THE ONE ITS IMAGE'S COMPLETION
// SAID (#1109): taken first, then digested and compared; a mismatch, a path not taken, a digest
// not made, a digest given that is none, and one its metadata could not give are each unfit, since
// whoever could write the directory could cause any of them. Only a build given none holds, as
// unverified, and takes and digests nothing, as every build did before.
func TestABrowserGoldensBuildIsFitOnlyOnTheDigestItWasGiven(t *testing.T) {
	t.Parallel()

	const chrome = "/opt/google/chrome/chrome"

	want := strings.Repeat("a", 64)

	for name, c := range map[string]struct {
		expected  string
		unread    bool
		hardenErr error
		got       string
		digestErr error
		// word is what the hold says; fit whether it is fit; hardened and digested whether each ran.
		word               string
		fit                bool
		hardened, digested bool
	}{
		"a match":                               {expected: want, got: want, word: guesthold.ChromeVerified, fit: true, hardened: true, digested: true},
		"a mismatch":                            {expected: want, got: strings.Repeat("b", 64), word: guesthold.ChromeUnverified, hardened: true, digested: true},
		"a digest not made":                     {expected: want, digestErr: errors.New("a fifo"), word: guesthold.ChromeUnverified, hardened: true, digested: true},
		"a path not taken":                      {expected: want, hardenErr: errors.New("not root's"), word: guesthold.ChromeUnverified, hardened: true},
		"a digest given its length and not hex": {expected: strings.Repeat("g", 64), word: guesthold.ChromeUnverified},
		"a digest given that is none":           {expected: "sha256:" + want, word: guesthold.ChromeUnverified},
		"a digest unread":                       {unread: true, word: guesthold.ChromeUnverified},
		"none given":                            {word: guesthold.ChromeUnverified, fit: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var order []string

			harden := func(path string) error {
				if path != chrome {
					t.Errorf("took %s, want Chrome's own path", path)
				}

				order = append(order, "harden")

				return c.hardenErr
			}

			digest := func(dir string) (string, error) {
				if dir != "/opt/google/chrome" {
					t.Errorf("digested %s, want Chrome's directory", dir)
				}

				order = append(order, "digest")

				return c.got, c.digestErr
			}

			got := checkChromeAtHold(c.expected, c.unread, chrome, harden, digest, slog.New(slog.DiscardHandler))

			if got.word != c.word || got.unfit == c.fit {
				t.Errorf("the check answered %+v, want %q and fit %v", got, c.word, c.fit)
			}

			if got.word == guesthold.ChromeVerified && got.digest != want {
				t.Errorf("a match said the digest %q, want %q", got.digest, want)
			}

			var ran []string
			if c.hardened {
				ran = append(ran, "harden")
			}

			if c.digested {
				ran = append(ran, "digest")
			}

			if strings.Join(order, ",") != strings.Join(ran, ",") {
				t.Errorf("the check ran %v, want %v, its path taken before anything is digested", order, ran)
			}
		})
	}
}

// THE HOLD'S FLAGS SAY ONE KIND OF BUILD: a browser golden's or an application's, and a digest only
// for a browser golden's.
func TestTheHoldRefusesFlagsThatSayTwoBuilds(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"both kinds":                  {[]string{"--browser", "--application"}, "never both"},
		"a digest for no browser":     {[]string{"--chrome-digest", strings.Repeat("a", 64)}, "are given only with --browser"},
		"an unread digest for no one": {[]string{"--chrome-unread"}, "are given only with --browser"},
	} {
		env, _, _ := testEnv()

		// EACH REFUSED BY ITS OWN GUARD, before anything listens: a hold that carried on would fail
		// later, for another reason, saying something else.
		err := hold(t.Context(), env, c.args)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: the hold answered %v, want it refused saying %q", name, err, c.want)
		}
	}
}
