package guest

import (
	"log/slog"
	"path/filepath"

	"github.com/billet-dev/billet/internal/guesthold"
)

// chromeAtHold is what a browser golden's build found of Chrome's directory at its hold (#1109):
// what its hold answers when asked, and whether it makes the guest unfit.
type chromeAtHold struct {
	word   string
	digest string
	unfit  bool
}

// isChromeDigest reports whether s is version 1 of a digest of Chrome's directory.
func isChromeDigest(s string) bool {
	if len(s) != 64 {
		return false
	}

	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// checkChromeAtHold takes Chrome's path and digests its directory, once, before the hold answers
// anything (#1109), comparing the digest with expected, the one the node gave from what the
// image's completion said.
//
// ANYTHING BUT A MATCH IS UNFIT WHERE A DIGEST WAS GIVEN: a mismatch, a path that could not be
// taken, a digest that could not be made (which whoever could write Chrome's directory could
// cause), and a digest the node's metadata gave that could not be read. Only a build given none,
// one whose image's completion said nothing, holds as UNVERIFIED, takes nothing and compares
// nothing, as every browser golden's build did before. Nothing the check met is said to the node.
func checkChromeAtHold(
	expected string, unread bool, chrome string, harden func(string) error, digest func(string) (string, error),
	log *slog.Logger,
) chromeAtHold {
	unfit := chromeAtHold{word: guesthold.ChromeUnverified, unfit: true}

	switch {
	case unread:
		log.Warn("the digest of Chrome's directory its image's completion said could not be read, so this " +
			"browser golden's build is unfit")

		return unfit
	case expected == "":
		log.Info("no digest of Chrome's directory was given, so this browser golden's build compares none and " +
			"holds unverified")

		return chromeAtHold{word: guesthold.ChromeUnverified}
	case !isChromeDigest(expected):
		log.Warn("the digest of Chrome's directory given is not one, so this browser golden's build is unfit")

		return unfit
	}

	// ITS PATH TAKEN FIRST, so no account but root may change what is digested between the
	// digest and the capture.
	if err := harden(chrome); err != nil {
		log.Warn("Chrome's path could not be taken, so this browser golden's build is unfit", "error", err)

		return unfit
	}

	got, err := digest(filepath.Dir(chrome))
	if err != nil {
		log.Warn("Chrome's directory could not be digested, so this browser golden's build is unfit", "error", err)

		return unfit
	}

	if got != expected {
		log.Warn("Chrome's directory is not the one its image's completion said, so this browser golden's build "+
			"is unfit", "digest", got, "expected", expected)

		return unfit
	}

	return chromeAtHold{word: guesthold.ChromeVerified, digest: got}
}
