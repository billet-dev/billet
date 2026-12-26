package ceph

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/billet-dev/billet/internal/regularfile"
)

// The statuses rbd ends with, beside notConnected, when it could not log in (#2616). Measured on Ceph 20.2.3,
// 2026-12-25 (#2455): a missing, an empty and a wrong key each answered 13 in 0.1 s and a keyring cut off
// partway 5, while a stopped monitor answered nothing in 45 s and a restarting or a busy one failed no client.
const (
	loginRefused  = 13
	keyUnreadable = 5
)

// notConnected is the line rbd says when it opened no connection, less its last mark. An operation a connected
// client may not do ends with status 13 too, and says something else.
const notConnected = "rbd: couldn't connect to the cluster"

// maxKeyring bounds the look at a keyring, which holds a few hundred bytes for each identity.
const maxKeyring = 64 << 10

// refusedLogin is what billet adds to an rbd that ended with code having said said, run as args: that Ceph
// refused its login and where that login's key is read from, or nothing for any other failure.
func refusedLogin(code int, said string, args []string) string {
	if code != loginRefused && code != keyUnreadable || !saysNotConnected(said) {
		return ""
	}

	id, keyring := loginOf(args)
	client := "client." + id

	if keyring == "" {
		return fmt.Sprintf(" (the login of %s failed, not the network: check its key in the keyring Ceph finds "+
			"for it, by default under /etc/ceph)", client)
	}

	return fmt.Sprintf(" (the login of %s failed, not the network: check its keyring %s, which %s)", client, keyring,
		keyringState(keyring, client))
}

// keyringState is what a look at the keyring says of client's key now, never what it holds. The look is after
// the login, so a file that was being replaced may read whole by then.
func keyringState(path, client string) string {
	body, err := regularfile.ReadFile(path, maxKeyring, regularfile.Options{})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "does not exist"
	case err != nil:
		return "billet could not read"
	case holdsKey(string(body), client):
		return "holds a key for it now: that key may be wrong, or the file was being replaced"
	default:
		return "holds no key for it"
	}
}

// holdsKey reports whether a keyring has a key under client's section.
func holdsKey(keyring, client string) bool {
	in := false

	for line := range strings.Lines(keyring) {
		line = strings.TrimSpace(line)

		if strings.HasPrefix(line, "[") {
			in = line == "["+client+"]"

			continue
		}

		name, value, found := strings.Cut(line, "=")
		if in && found && strings.TrimSpace(name) == "key" && strings.Trim(value, " \t\"") != "" {
			return true
		}
	}

	return false
}

// saysNotConnected reports whether one whole line of what rbd said is that it opened no connection: a pool or
// an image may be named anything.
func saysNotConnected(said string) bool {
	for line := range strings.Lines(said) {
		if strings.TrimRight(strings.TrimSpace(line), "!") == notConnected {
			return true
		}
	}

	return false
}

// loginOf is the identity and the keyring args name, "" for one they do not. READ IN PAIRS FROM THE FRONT, where
// identity and a pin put them, since an identity may be spelled as an option is.
func loginOf(args []string) (string, string) {
	var id, keyring string

	for i := 1; i+1 < len(args); i += 2 {
		switch args[i] {
		case "--id":
			id = args[i+1]
		case "--keyring":
			keyring = args[i+1]
		case "-m", "--conf":
		default:
			return id, keyring
		}
	}

	return id, keyring
}
