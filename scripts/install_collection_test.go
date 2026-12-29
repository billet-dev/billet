package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// collectionTool stands in for git, ansible-galaxy and sleep. It records each call. git fails its
// first COLLECTION_FAILS fetches, checks out only the commit it fetched, and what it checked out
// is of the release COLLECTION_HOLDS, which the build names its archive for, as ansible-galaxy does.
const collectionTool = `#!/bin/sh
tool=${0##*/}
echo "$tool $*" >>"$COLLECTION_CALLS"
for last; do :; done
case "$tool $*" in
"git "*" init "*) mkdir "$last" ;;
"git "*" fetch "*)
	[ "$(grep -c '^git .* fetch ' "$COLLECTION_CALLS")" -gt "${COLLECTION_FAILS:-0}" ] || { echo "answered 503" >&2; exit 1; }
	echo "$last" >"$2/fetched" ;;
"git rev-parse --local-env-vars") echo GIT_DIR ;;
"git "*" rev-parse HEAD") echo "${COLLECTION_HEAD:-$(cat "$2/fetched")}" ;;
"git "*" checkout "*) shift 4; [ "$(cat "$2/fetched")" = "$last" ] && : >"$2/galaxy.yml" ;;
"ansible-galaxy collection build "*) [ -f "$last/galaxy.yml" ] && mkdir -p "$4" && : >"$4/ansible-posix-$COLLECTION_HOLDS.tar.gz" ;;
"ansible-galaxy collection install "*) [ -f "$last" ] && [ -z "$COLLECTION_BROKEN" ] || exit 1 ;;
esac
`

// A COLLECTION IS INSTALLED FROM THE WHOLE COMMIT ITS PIN NAMES, AND NEVER FROM GALAXY (#2646):
// Galaxy is asked for nothing, a fetch that fails is tried five times, and a commit that holds
// another release than its pin says is not installed. The install stays offline and does not
// skip dependencies, which is what refuses a collection that came to need another one.
func TestACollectionIsInstalledFromItsPinnedCommit(t *testing.T) {
	t.Parallel()

	const (
		commit = "e98d9a0756458be1ac710988498000973889075c"
		good   = "# a comment\nansible.posix 2.2.2 " + commit + "\namazon.aws 12.2.0 f0a5a5eb42e381cf1783d93ebc819cd385c82ee7\n"
	)

	for name, c := range map[string]struct {
		pins, holds, fails, head, broken string
		fetches, installs                int
		says                             string
	}{
		"served at once":              {fetches: 1, installs: 1, says: "ansible.posix 2.2.2 was installed from"},
		"served on the last try":      {fails: "4", fetches: 5, installs: 1, says: "was installed from"},
		"never served":                {fails: "9", fetches: 5, says: "did not serve " + commit},
		"another release's commit":    {holds: "2.2.1", fetches: 1, says: commit + " is not ansible.posix 2.2.2: it built ansible-posix-2.2.1.tar.gz"},
		"an annotated tag's own hash": {head: "f0a5a5eb42e381cf1783d93ebc819cd385c82ee7", fetches: 1, says: commit + " is not a commit of "},
		"the install fails":           {broken: "yes", fetches: 1, installs: 1},
		"a tag for the commit":        {pins: "ansible.posix 2.2.2 2.2.2\n", says: "does not name one release and its whole commit"},
		"a short commit":              {pins: "ansible.posix 2.2.2 e98d9a0\n", says: "does not name one release and its whole commit"},
		"no commit":                   {pins: "ansible.posix 2.2.2\n", says: "does not name one release and its whole commit"},
		"something after it":          {pins: "ansible.posix 2.2.2 " + commit + " x\n", says: "does not name one release and its whole commit"},
		"pinned twice":                {pins: good + "ansible.posix 2.2.1 " + commit + "\n", says: "does not name one release and its whole commit"},
		"a collection nobody pins":    {pins: "amazon.aws 12.2.0 " + commit + "\n", says: "does not name one release and its whole commit"},
		"no newline ends the pins":    {pins: "amazon.aws 12.2.0 " + commit + "\nansible.posix 2.2.2 " + commit, fetches: 1, installs: 1, says: "was installed from"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			if err := os.Mkdir(bin, 0o750); err != nil {
				t.Fatal(err)
			}
			for _, tool := range []string{"git", "ansible-galaxy", "sleep"} {
				if err := forkSafeWriteFile(filepath.Join(bin, tool), []byte(collectionTool), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			body, err := os.ReadFile("../ansible_collections/billet_dev/billet/tests/install-collection.sh")
			if err != nil {
				t.Fatal(err)
			}
			script := filepath.Join(root, "install-collection.sh")
			if err := forkSafeWriteFile(script, body, 0o700); err != nil {
				t.Fatal(err)
			}
			if c.pins == "" {
				c.pins = good
			}
			if err := os.WriteFile(filepath.Join(root, "collections.pins"), []byte(c.pins), 0o600); err != nil {
				t.Fatal(err)
			}
			if c.holds == "" {
				c.holds = "2.2.2"
			}

			into, record := filepath.Join(root, "into"), filepath.Join(root, "calls")
			cmd := exec.CommandContext(t.Context(), "bash", script, "ansible.posix", into)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "COLLECTION_CALLS="+record,
				"COLLECTION_HOLDS="+c.holds, "COLLECTION_FAILS="+c.fails,
				"COLLECTION_HEAD="+c.head, "COLLECTION_BROKEN="+c.broken)
			out, err := cmd.CombinedOutput()
			if (err == nil) != (c.installs == 1 && c.broken == "") || !strings.Contains(string(out), c.says) {
				t.Errorf("it ended %v and said:\n%s\nwant %d installs, saying %q", err, out, c.installs, c.says)
			}

			calls, err := os.ReadFile(record)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			fetches, installs := 0, 0
			for line := range strings.Lines(string(calls)) {
				switch words := strings.Fields(line); {
				case slices.Contains(words, "fetch"):
					fetches++
					if !strings.HasSuffix(line, " https://github.com/ansible-collections/ansible.posix.git "+commit+"\n") {
						t.Errorf("the repository was asked %q, want the pinned commit", line)
					}
				case strings.HasPrefix(line, "ansible-galaxy collection install "):
					installs++
					if !slices.Contains(words, "--force") || !slices.Contains(words, "--offline") || slices.Contains(words, "--no-deps") ||
						!strings.Contains(line, " --collections-path "+into+" ") ||
						!strings.HasSuffix(line, "/built/ansible-posix-2.2.2.tar.gz\n") {
						t.Errorf("the install was %q, want the archive built from the commit, offline, its dependencies looked at", line)
					}
				}
			}
			if fetches != c.fetches || installs != c.installs {
				t.Errorf("%d fetches and %d installs, want %d and %d:\n%s", fetches, installs, c.fetches, c.installs, calls)
			}
		})
	}
}
