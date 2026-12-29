package actions_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// collectionPins is the collection's own pins file, which the installers read.
var collectionPins = filepath.Join("..", "ansible_collections", "billet_dev", "billet", "tests", "collections.pins")

// pinnedCollection is the release and the commit collections.pins names for a collection.
func pinnedCollection(t *testing.T, name string) (version, commit string) {
	t.Helper()

	for line := range strings.Lines(string(readRecorded(t, collectionPins))) {
		if words := strings.Fields(line); len(words) == 3 && words[0] == name {
			return words[1], words[2]
		}
	}
	t.Fatalf("collections.pins names no %s", name)

	return "", ""
}

// fakeCollectionTools writes a git into bin that serves the commits collections.pins names, and
// answers the path of an ansible-galaxy that builds what that git checked out. Both record their
// calls in $BILLET_FAKE_CALLS.
func fakeCollectionTools(t *testing.T, bin string) string {
	t.Helper()

	pins, err := filepath.Abs(collectionPins)
	if err != nil {
		t.Fatal(err)
	}

	const record = "#!/bin/sh\necho \"${0##*/} $*\" >>\"$BILLET_FAKE_CALLS\"\nfor last; do :; done\ncase \"$*\" in\n"

	git := record + `*" init "*) mkdir -p "$last" ;;
*" rev-parse HEAD") cat "$2/commit" ;;
*" fetch "*) echo "$last" >"$2/commit"
	awk -v c="$last" '$3 == c { sub(/[.]/, "-", $1); print $1 "-" $2 }' '` + pins + `' >"$2/holds" ;;
esac
`
	galaxy := record + `"collection build "*) mkdir -p "$4" && : >"$4/$(cat "$last/holds").tar.gz" ;;
"collection install "*) [ -f "$last" ] ;;
esac
`
	at := filepath.Join(t.TempDir(), "ansible-galaxy")
	for path, body := range map[string]string{filepath.Join(bin, "git"): git, at: galaxy} {
		if err := forkSafeWriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	return at
}

// wantCollectionInstalled fails unless calls fetched the collection's pinned commit from its own
// repository and installed what was built of it into the collections directory, offline.
func wantCollectionInstalled(t *testing.T, calls, name, into string) {
	t.Helper()

	version, commit := pinnedCollection(t, name)
	fetched, installed := false, false
	for line := range strings.Lines(calls) {
		if strings.HasPrefix(line, "git ") &&
			strings.HasSuffix(line, " https://github.com/ansible-collections/"+name+".git "+commit+"\n") {
			fetched = true
		}
		if strings.HasPrefix(line, "ansible-galaxy collection install --offline ") &&
			strings.Contains(line, " --collections-path "+into+" ") &&
			strings.HasSuffix(line, "/"+strings.Replace(name, ".", "-", 1)+"-"+version+".tar.gz\n") {
			installed = true
		}
	}
	if !fetched || !installed {
		t.Errorf("%s: fetched at its pinned commit %v, installed from what that built %v:\n%s", name, fetched, installed, calls)
	}
}

// THE PINNED COMMITS ARE THE ONES THEIR RELEASES' TAGS NAMED when they were read. A file can say
// which release a commit is of and be wrong; this holds the pair to one read from the tag, so a
// release raised without its commit, or a commit changed alone, is refused. On a bump, read the
// new one as collections.pins says and change both.
func TestThePinnedCollectionsAreTheirReleasesCommits(t *testing.T) {
	t.Parallel()

	const read = "ansible.posix 2.2.2 e98d9a0756458be1ac710988498000973889075c\n" +
		"amazon.aws 12.2.0 f0a5a5eb42e381cf1783d93ebc819cd385c82ee7\n"

	var pinned strings.Builder
	for line := range strings.Lines(string(readRecorded(t, collectionPins))) {
		if !strings.HasPrefix(line, "#") {
			pinned.WriteString(line)
		}
	}
	if pinned.String() != read {
		t.Errorf("collections.pins names\n%s\nand the releases' tags were read as\n%s", pinned.String(), read)
	}
}

// A PRELUDE COPIED BEFORE v0.93 STILL FINDS ITS PIN (#2646): it reads ansible-posix-version
// from the collection it unpacked, and with the file gone it would ask Galaxy for whatever
// is newest. The file goes in the release after v0.93.
func TestAnOlderPreludesPinIsTheOneInstalled(t *testing.T) {
	t.Parallel()

	version, _ := pinnedCollection(t, "ansible.posix")
	old := readRecorded(t, filepath.Join(filepath.Dir(collectionPins), "ansible-posix-version"))
	if string(old) != version+"\n" {
		t.Errorf("ansible-posix-version says %q and collections.pins %s", old, version)
	}
}

// NOTHING THAT INSTALLS A COLLECTION ASKS GALAXY (#2646): each caller runs the one installer, and
// none names a release of its own.
func TestEveryCollectionIsInstalledByTheOneInstaller(t *testing.T) {
	t.Parallel()

	for path, want := range map[string]string{
		filepath.Join("converge-fleet", "install-ansible.sh"):                                                             "install-collection.sh\" ansible.posix ",
		filepath.Join("converge-fleet", "install-aws-ssm.sh"):                                                             "install-collection.sh\"    amazon.aws ",
		filepath.Join("..", ".github", "workflows", "ci.yml"):                                                             "billet/tests/install-collection.sh ansible.posix ",
		filepath.Join("..", "ansible_collections", "billet_dev", "billet", "examples", "pool-host-prelude", "prelude.sh"): "install-collection.sh\" ansible.posix ",
	} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		ran := false
		for line := range strings.Lines(strings.ReplaceAll(string(body), "\\\n", " ")) {
			ran = ran || (!strings.HasPrefix(strings.TrimSpace(line), "#") && strings.Contains(line, want))
		}
		if !ran {
			t.Errorf("%s does not install its collection by install-collection.sh", path)
		}
		for line := range strings.Lines(string(body)) {
			if strings.Contains(line, "collection install") && !strings.HasPrefix(strings.TrimSpace(line), "#") {
				t.Errorf("%s installs a collection by itself: %s", path, line)
			}
		}
	}
}

// WHAT A PERSON IS TOLD TO RUN ASKS GALAXY FOR NOTHING EITHER (#2646): the examples, the page and
// what `billet init hybrid` writes name the pinned commit, and every command is offline and replaces
// a copy already installed, which ansible-galaxy would keep wherever it came from.
func TestNoInstructionInstallsACollectionFromGalaxy(t *testing.T) {
	t.Parallel()

	version, commit := pinnedCollection(t, "ansible.posix")
	examples := filepath.Join("..", "ansible_collections", "billet_dev", "billet", "examples")

	for path, want := range map[string][]string{
		filepath.Join(examples, "firecracker-host", "requirements.yml"):   {"ansible.posix " + version, "version: " + commit},
		filepath.Join(examples, "single-host-docker", "requirements.yml"): {"ansible.posix " + version, "version: " + commit},
		filepath.Join(examples, "firecracker-host", "README.md"):          nil,
		filepath.Join(examples, "single-host-docker", "README.md"):        nil,
		filepath.Join("..", "docs", "deploying", "reaching-hosts.md"):     {"`ansible.posix` " + version, "ansible.posix.git," + commit},
		filepath.Join("..", "internal", "initconfig", "hybrid.go"):        {`= "` + version + `"`, `= "` + commit + `"`},
		filepath.Join("..", "internal", "ops", "setup", "inithybrid.go"):  nil,
	} {
		body := string(readRecorded(t, path))
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s does not name %q, as collections.pins does", path, w)
			}
		}
		if strings.Contains(body, "- name: ansible.posix") {
			t.Errorf("%s names ansible.posix by a name Galaxy is asked for", path)
		}

		installs := 0
		for line := range strings.Lines(body) {
			if strings.Contains(line, "ansible-galaxy collection install") {
				installs++
				if !strings.Contains(line, "ansible-galaxy collection install --offline --force ") {
					t.Errorf("%s may ask Galaxy, or keep what it served: %s", path, strings.TrimSpace(line))
				}
			}
		}
		if commands := !strings.HasSuffix(path, "requirements.yml") && !strings.HasSuffix(path, "hybrid.go") ||
			strings.HasSuffix(path, "inithybrid.go"); commands != (installs == 1) {
			t.Errorf("%s holds %d commands that install a collection", path, installs)
		}
	}
}
