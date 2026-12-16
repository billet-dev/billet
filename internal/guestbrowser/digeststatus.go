package guestbrowser

// THE DIGEST'S EXIT STATUSES (#2168), which a completion's guest reads from the image's own
// billet: what it says of Chrome's directory must be told apart from what a billet that has no
// digest says. A billet before the digest answers its usage error, 1, as every failure, so 1 is
// could-not-tell and never a refusal; these are kept clear of 1 (a sudo's own failure too) and 2,
// of 6 (a retiring host), of the 125 to 127 a chroot answers when it could not run billet at all,
// and of a signal's 128 and up.
const (
	// DigestExitRefused is a digest refused: a file held open for writing, a filesystem without
	// leases, a name that is no file, directory or link, a mount, a bound passed, or a read that
	// failed. Nothing of Chrome's directory is digested in part.
	DigestExitRefused = 3
	// DigestExitVersion is a digest version this billet does not take.
	DigestExitVersion = 4
)
