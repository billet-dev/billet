package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// posixTool stands in for ansible-galaxy, git, timeout and sleep. It records each call, serves
// from the source POSIX_SERVES names, and installs the version that source holds.
const posixTool = `#!/bin/sh
tool=${0##*/}
if [ "$tool" = timeout ]; then
	[ "$1 $2" = "-k 10" ] || { echo "timeout $*" >&2; exit 125; }
	shift 3
	exec "$@"
fi
echo "$tool $*" >>"$POSIX_CALLS"
serves() { case " $POSIX_SERVES " in *" $1="*) v=${POSIX_SERVES#*"$1="}; version=${v%% *} ;; *) echo "$1 answered 503" >&2; exit 1 ;; esac; }
case "$tool $*" in
"git init "*) mkdir "$3" ;;
"git "*" fetch "*) serves repository; for last; do :; done; echo "$last" >"$2/fetched" ;;
"git "*" checkout "*) for last; do :; done; [ "$(cat "$2/fetched")" = "$last" ] && : >"$2/galaxy.yml" ;;
"ansible-galaxy collection build "*) [ -f "$5/galaxy.yml" ] && mkdir -p "$4" && : >"$4/ansible-posix-2.2.2.tar.gz" ;;
"ansible-galaxy collection install "*) case "$*" in *" --offline "*) for last; do :; done; [ -f "$last" ] || exit 1; serves repository ;; *) serves galaxy ;; esac
	force=no at=
	while [ $# -gt 0 ]; do case "$1" in --force) force=yes ;; -p) at=$2/ansible_collections/ansible/posix ;; esac; shift; done
	[ "$force" = yes ] || [ ! -e "$at" ] || exit 0
	mkdir -p "$at" && printf '{"collection_info":{"version":"%s"}}' "$version" >"$at/MANIFEST.json" ;;
esac
`

// GALAXY FIRST, AND ITS OUTAGE COSTS TWO ATTEMPTS: then the pinned release's commit is fetched
// from its repository, and built and installed without asking Galaxy. What is judged is the
// version installed over the one that was there, whichever route it came by, and neither route serving it is a failure.
func TestAnsiblePosixIsInstalledWithoutGalaxy(t *testing.T) {
	t.Parallel()

	const commit = "e98d9a0756458be1ac710988498000973889075c"

	for name, c := range map[string]struct {
		serves, pinned  string
		galaxy, fetches int
		says            string
		fails           bool
	}{
		"Galaxy serves it":            {serves: "galaxy=2.2.2", galaxy: 1, says: "installed from Galaxy"},
		"Galaxy is down":              {serves: "repository=2.2.2", galaxy: 2, fetches: 1, says: ".git at " + commit},
		"both are down":               {galaxy: 2, fetches: 3, says: "neither Galaxy nor", fails: true},
		"Galaxy serves another":       {serves: "galaxy=2.2.1", galaxy: 1, says: "2.2.1 was installed from Galaxy, and the pin is 2.2.2", fails: true},
		"the commit is another's":     {serves: "repository=2.2.1", galaxy: 2, fetches: 1, says: "and the pin is 2.2.2", fails: true},
		"the commit is of an old pin": {serves: "galaxy=2.2.2", pinned: "2.2.1 " + commit, says: "is no commit of the pinned", fails: true},
		"a tag is no commit":          {serves: "galaxy=2.2.2", pinned: "2.2.2 2.2.2", says: "is no commit of the pinned", fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			pins := filepath.Join(root, "ansible_collections", "billet_dev", "billet", "tests")
			bin := filepath.Join(root, "bin")
			stale := filepath.Join(root, "home", ".ansible", "collections", "ansible_collections", "ansible", "posix")
			for _, dir := range []string{pins, bin, filepath.Join(root, "scripts"), stale} {
				if err := os.MkdirAll(dir, 0o750); err != nil {
					t.Fatal(err)
				}
			}

			body, err := os.ReadFile("install-ansible-posix.sh")
			if err != nil {
				t.Fatal(err)
			}
			script := filepath.Join(root, "scripts", "install-ansible-posix.sh")
			pinned := c.pinned
			if pinned == "" {
				pinned = "2.2.2 " + commit
			}
			for path, content := range map[string]string{
				filepath.Join(pins, "ansible-posix-version"): "2.2.2\n",
				filepath.Join(pins, "ansible-posix-commit"):  pinned, // no newline, as an editor may leave it
				filepath.Join(stale, "MANIFEST.json"):        `{"collection_info":{"version":"1.0.0"}}`,
			} {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := forkSafeWriteFile(script, body, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, tool := range []string{"ansible-galaxy", "git", "timeout", "sleep"} {
				if err := forkSafeWriteFile(filepath.Join(bin, tool), []byte(posixTool), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			record := filepath.Join(root, "calls")
			cmd := exec.CommandContext(t.Context(), "bash", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "HOME="+filepath.Join(root, "home"),
				"POSIX_CALLS="+record, "POSIX_SERVES="+c.serves)
			out, err := cmd.CombinedOutput()
			if (err != nil) != c.fails || !strings.Contains(string(out), c.says) {
				t.Errorf("it ended %v and said:\n%s\nwant failure %v saying %q", err, out, c.fails, c.says)
			}

			calls, err := os.ReadFile(record)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			galaxy, fetches := 0, 0
			for line := range strings.Lines(string(calls)) {
				switch {
				case strings.HasPrefix(line, "ansible-galaxy collection install") && !strings.Contains(line, " --offline "):
					galaxy++
					if !strings.HasSuffix(line, " ansible.posix:2.2.2\n") {
						t.Errorf("Galaxy was asked %q, want the pin", line)
					}
				case strings.Contains(line, " fetch "):
					fetches++
					if !strings.HasSuffix(line, " https://github.com/ansible-collections/ansible.posix.git "+commit+"\n") {
						t.Errorf("the repository was asked %q, want the pinned commit", line)
					}
				}
			}
			if galaxy != c.galaxy || fetches != c.fetches {
				t.Errorf("Galaxy was asked %d times and the repository %d, want %d and %d:\n%s",
					galaxy, fetches, c.galaxy, c.fetches, calls)
			}
		})
	}
}
