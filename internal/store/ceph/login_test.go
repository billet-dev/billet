package ceph

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A LOGIN CEPH REFUSED SAYS SO, and names the identity and its keyring, never what is in it (#2616); the same
// status from a client that was connected, and the same words with another status, say nothing of a login.
func TestARefusedLoginNamesItsKeyringAndNeverItsKey(t *testing.T) {
	t.Parallel()

	const (
		secret  = "AQDSECRETSECRETSECRET=="
		connect = "rbd: couldn't connect to the cluster!"
		login   = "the login of client.billet failed, not the network"
	)

	dir := t.TempDir()
	keyring := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		return path
	}

	right := keyring("right", "[client.billet]\n\tkey = "+secret+"\n\tcaps mon = \"profile rbd\"\n")

	for name, tc := range map[string]struct {
		code    int
		stderr  string
		keyring string
		says    string
	}{
		"a wrong key":              {13, connect, right, "holds a key for it now: that key may be wrong, or the file was being replaced"},
		"an empty keyring":         {13, connect, keyring("empty", ""), "holds no key for it"},
		"a section with no key":    {13, connect, keyring("keyless", "[client.billet]\n\tkey =\n"), "holds no key for it"},
		"only another's key":       {13, connect, keyring("other", "[client.admin]\n\tkey = "+secret+"\n"), "holds no key for it"},
		"a keyring cut off":        {5, connect, keyring("cut", "[client.billet]\n\tkey = "+secret[:9]), "holds a key for it now"},
		"no keyring file":          {13, connect, filepath.Join(dir, "absent"), "does not exist"},
		"a keyring not a file":     {13, connect, dir, "billet could not read"},
		"no keyring named":         {13, connect, "", "in the keyring Ceph finds for it"},
		"words before the last":    {13, connect + "\n2026-12-25T00:00:00 -1 done", right, "holds a key for it now"},
		"a quoted nothing":         {13, connect, keyring("quoted", "[client.billet]\n\tkey = \"\"\n"), "holds no key for it"},
		"a pool named like it":     {13, "rbd: error opening pool 'x " + connect + "': (13) Permission denied", right, ""},
		"a connected client's 5":   {5, "rbd: read failed: (5) Input/output error", right, ""},
		"a connected client's 13":  {13, "rbd: listing images failed: (13) Permission denied", right, ""},
		"another status":           {1, connect, right, ""},
		"no such image, connected": {2, "rbd: error opening image x: (2) No such file or directory", right, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			script := filepath.Join(t.TempDir(), "rbd")
			body := fmt.Sprintf("#!/bin/sh\ncat >&2 <<'SAID'\n%s\nSAID\nexit %d\n", tc.stderr, tc.code)

			if err := forkSafeWriteFile(script, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}

			args := []string{"-m", "192.0.2.1", "--id", "billet"}
			if tc.keyring != "" {
				args = append(args, "--keyring", tc.keyring)
			}

			args = append(args, "ls")
			_, ran := execRunner(t.Context(), script, args)

			for how, err := range map[string]error{"run": ran, "stream": execStreamer(t.Context(), script, args, nil, nil)} {
				if !exitedWith(err, tc.code) {
					t.Fatalf("%s: %v does not keep exit status %d", how, err, tc.code)
				}

				said := err.Error()
				if first, _, _ := strings.Cut(tc.stderr, "\n"); first == tc.stderr && !strings.Contains(said, tc.stderr) {
					t.Errorf("%s: %q lost what rbd said: %q", how, said, tc.stderr)
				}

				if strings.Contains(said, secret[:9]) {
					t.Fatalf("%s: the error quotes the key: %s", how, said)
				}

				if tc.says == "" {
					if strings.Contains(said, "login") {
						t.Errorf("%s: %q calls it a login", how, said)
					}

					continue
				}

				if !strings.Contains(said, login) || !strings.Contains(said, tc.says) || !strings.Contains(said, tc.keyring) {
					t.Errorf("%s: %q, want it to say %q, %q and the keyring", how, said, login, tc.says)
				}
			}
		})
	}
}

// THE LOGIN IS READ WHERE BILLET PUTS IT, though an identity is spelled as an option is.
func TestTheLoginIsReadInPairsFromTheFront(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		args        []string
		id, keyring string
	}{
		"all of it": {[]string{"rbd", "-m", "192.0.2.1", "--id", "site", "--conf", "/c", "--keyring", "/k", "ls"}, "site", "/k"},
		"an identity spelled as an option": {[]string{"rbd", "--id", "--keyring", "--conf", "/c", "--keyring", "/k", "ls"},
			"--keyring", "/k"},
		"no keyring, and a command that spells one": {[]string{"rbd", "--id", "site", "ls", "--keyring", "/other"}, "site", ""},
	} {
		if id, keyring := loginOf(tc.args); id != tc.id || keyring != tc.keyring {
			t.Errorf("%s: loginOf = %q, %q, want %q, %q", name, id, keyring, tc.id, tc.keyring)
		}
	}
}
