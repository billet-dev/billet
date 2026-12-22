package scripts_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// aptRoot is a filesystem with apt's directories and a stock source.
func aptRoot(t *testing.T) string {
	t.Helper()

	root := t.TempDir()
	for _, dir := range []string{"etc/apt/sources.list.d", "etc/apt/apt.conf.d", "etc/cloud/templates"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(t, filepath.Join(root, "etc", "apt", "sources.list.d", "ubuntu.sources"),
		"Types: deb\nURIs: http://archive.ubuntu.com/ubuntu/\nSuites: noble\n", 0o644)

	return root
}

func aptMirrors(t *testing.T, args ...string) (string, error) {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "sh", append([]string{"apt-mirrors.sh"}, args...)...).CombinedOutput()

	return string(out), err
}

const (
	billetMirrors = "https://archive.ubuntu.com/ubuntu/\tpriority:1\nhttps://mirrors.edge.kernel.org/ubuntu/\tpriority:2\n"
	noDelay       = "Acquire::Retries::Delay \"false\";\n"
)

// ONE MIRROR FIRST, THE NEXT ONLY WHEN IT FAILS (#2423): one source naming the list, a
// priority a mirror, and the delay off that hangs a list whose first mirror is dead.
func TestTheAptSourceAsksOneMirrorFirst(t *testing.T) {
	t.Parallel()

	const theirs = "http://azure.archive.ubuntu.com/ubuntu/\tpriority:1\nhttps://archive.ubuntu.com/ubuntu/\tpriority:2\n"

	list := filepath.Join(t.TempDir(), "list")
	writeFile(t, list, theirs, 0o644)

	for name, c := range map[string]struct {
		args                []string
		uris, mirrors, conf string
	}{
		"amd64":                {[]string{"noble", "amd64"}, "mirror+file:/etc/apt/apt-mirrors.txt", billetMirrors, noDelay},
		"amd64, a host's list": {[]string{"noble", "amd64", list}, "mirror+file:/etc/apt/apt-mirrors.txt", theirs, noDelay},
		"arm64":                {[]string{"noble", "arm64"}, "https://ports.ubuntu.com/ubuntu-ports/", "", ""},
		"arm64, a host's list": {[]string{"noble", "arm64", list}, "https://ports.ubuntu.com/ubuntu-ports/", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := aptRoot(t)
			if out, err := aptMirrors(t, append([]string{root}, c.args...)...); err != nil {
				t.Fatalf("apt-mirrors.sh: %v\n%s", err, out)
			}

			for path, want := range map[string]string{
				"sources.list.d/ubuntu.sources": "Types: deb\nURIs: " + c.uris + "\nSuites: noble noble-updates noble-security\n" +
					"Components: main universe restricted multiverse\nSigned-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n",
				"apt-mirrors.txt": c.mirrors, "apt.conf.d/90billet-mirrors": c.conf,
			} {
				got, err := os.ReadFile(filepath.Join(root, "etc", "apt", path))
				if err != nil && (want != "" || !os.IsNotExist(err)) {
					t.Fatal(err)
				}

				if string(got) != want {
					t.Errorf("%s is:\n%s\nwant:\n%s", path, got, want)
				}
			}
		})
	}
}

func TestTheAptSourceIsRefusedWhereNoMirrorIsKnown(t *testing.T) {
	t.Parallel()

	empty := filepath.Join(t.TempDir(), "empty")
	writeFile(t, empty, "", 0o644)

	for want, args := range map[string][]string{
		"no Ubuntu source for architecture riscv64": {aptRoot(t), "noble", "riscv64"},
		"names no mirror":     {aptRoot(t), "noble", "amd64", empty},
		"usage:":              {aptRoot(t), "noble"},
		"No such file or dir": {aptRoot(t), "noble", "amd64", empty + ".gone"},
	} {
		if out, err := aptMirrors(t, args...); err == nil || !strings.Contains(out, want) {
			t.Errorf("%v answered %v, want a refusal saying %q:\n%s", args[1:], err, want, out)
		}
	}
}

// THE GATE TAKES WHAT THE BUILD WRITES AND NOTHING ELSE: a second Ubuntu source, however
// it is written, is what #2423 is about, and a retry delay some later file turns back on
// hangs a list whose first mirror is dead.
func TestTheGateHoldsTheImagesAptSourceToOneMirrorFirst(t *testing.T) {
	t.Parallel()

	// The image's apt, answering for a filesystem no chroot could run: the repositories of
	// its files, less what a case adds, and the settings of its fragments.
	const apt = `chroot() {
	[ "${APT_FAILS:-}" != "$2" ] || return 100
	case "${*:2}" in
	"apt-get -o quiet=0 update --print-uris")
		for suite in noble noble-updates noble-security; do
			sed -n "s,^URIs: \\(.*[^/]\\)/*$,'\\1/dists/$suite/InRelease' x 0,p" "$1/etc/apt/sources.list.d/ubuntu.sources"
		done
		echo "'https://packages.microsoft.com/ubuntu/24.04/prod/dists/noble/InRelease' x 0"
		cat "$1/asks"
		;;
	"apt-config dump") cat "$1"/etc/apt/apt.conf.d/* ;;
	*) return 100 ;;
	esac
}
`

	run := func(t *testing.T, root, arch string, env ...string) (string, error) {
		t.Helper()

		script := "set -euo pipefail\nGATE_DIR=$PWD\n" + apt + gateFunction(t, "apt_source_faults") +
			"\nif ! got=$(apt_source_faults \"$@\"); then exit 3; fi\nprintf %s \"$got\"\n"
		cmd := exec.CommandContext(t.Context(), "bash", "-c", script, "gate", root, arch)
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()

		return string(out), err
	}

	faults := func(t *testing.T, root, arch string) string {
		t.Helper()

		out, err := run(t, root, arch)
		if err != nil {
			t.Fatalf("apt_source_faults: %v\n%s", err, out)
		}

		return out
	}

	image := func(t *testing.T, arch string) string {
		t.Helper()

		root := aptRoot(t)
		writeTreeFile(t, root, "usr/lib/os-release", "VERSION_CODENAME=noble\n")
		writeTreeFile(t, root, "asks", "")
		writeTreeFile(t, root, "etc/apt/apt.conf.d/zz-retries", "Acquire::Retries \"1\";\n")

		if out, err := aptMirrors(t, root, "noble", arch); err != nil {
			t.Fatalf("apt-mirrors.sh: %v\n%s", err, out)
		}

		return root
	}

	for _, arch := range []string{"amd64", "arm64"} {
		if got := faults(t, image(t, arch), arch); got != "" {
			t.Errorf("the gate refuses the build's own %s source: %s", arch, got)
		}

		for _, command := range []string{"apt-get", "apt-config"} {
			if out, err := run(t, image(t, arch), arch, "APT_FAILS="+command); err == nil {
				t.Errorf("the gate answered %q for an %s image whose %s fails", out, arch, command)
			}
		}
	}

	const source = "etc/apt/sources.list.d/ubuntu.sources"

	own := readFile(t, filepath.Join(image(t, "amd64"), source))

	for name, c := range map[string]struct{ path, content, want string }{
		"a continuation line": {
			source, strings.Replace(own, "\nSuites:", "\n https://mirrors.edge.kernel.org/ubuntu/\nSuites:", 1), source + " is not",
		},
		"a disabled source": {source, own + "Enabled: no\n", source + " is not"},
		"another list": {
			"etc/apt/apt-mirrors.txt", "http://azure.archive.ubuntu.com/ubuntu/\tpriority:1\n" + billetMirrors, "apt-mirrors.txt is not",
		},
		"another archive": {
			"asks", "'https://mirrors.edge.kernel.org:443/ubuntu/dists/noble/InRelease' x 0\n", "at https://mirrors.edge.kernel.org:443/ubuntu/",
		},
		"the security pocket": {
			"asks", "'http://security.UBUNTU.com/ubuntu/dists/noble-security/InRelease' x 0\n", "at http://security.UBUNTU.com/ubuntu/",
		},
		"another release": {
			"asks", "'mirror+file:/etc/apt/apt-mirrors.txt/dists/jammy/InRelease' x 0\n", "at mirror+file:/etc/apt/apt-mirrors.txt/dists/jammy ",
		},
		"the delay on for apt-get": {
			"etc/apt/apt.conf.d/zz-later", "Binary::apt-get::Acquire::Retries::delay \"true\";\n", "delay before a retry is not off",
		},
		"the delay on": {"etc/apt/apt.conf.d/zz-later", "Acquire::Retries::Delay \"true\";\n", "delay before a retry is not off"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := image(t, "amd64")
			writeTreeFile(t, root, c.path, c.content)

			if got := faults(t, root, "amd64"); !strings.Contains(got, c.want) || strings.Contains(got, "\n") {
				t.Errorf("the gate said %q, want one fault saying %q", got, c.want)
			}
		})
	}
}

// THE TEMPLATE'S STEP KEEPS THE BASE'S LIST, where GitHub's appends Azure's mirror to it,
// and stops the build on a base that lacks the list or a source that names it. It runs by
// its own shebang, whose -e is what makes either check stop anything.
func TestTheTemplatesAptSourcesStepKeepsBilletsMirrors(t *testing.T) {
	t.Parallel()

	step := func(root string) (string, error) {
		path := filepath.Join(t.TempDir(), "step.sh")
		if err := forkSafeWriteFile(path, []byte(strings.ReplaceAll(
			readFile(t, filepath.Join(runnerImagesDir, "replacements", "configure-apt-sources.sh")),
			" /etc/", " "+root+"/etc/")), 0o755); err != nil {
			t.Fatal(err)
		}

		out, err := exec.CommandContext(t.Context(), path).CombinedOutput()

		return string(out), err
	}

	base := func() string {
		root := aptRoot(t)
		if out, err := aptMirrors(t, root, "noble", "amd64"); err != nil {
			t.Fatalf("apt-mirrors.sh: %v\n%s", err, out)
		}

		return root
	}

	root := base()
	if out, err := step(root); err != nil {
		t.Fatalf("the step: %v\n%s", err, out)
	}

	if got := readFile(t, filepath.Join(root, "etc", "apt", "apt-mirrors.txt")); got != billetMirrors {
		t.Errorf("the step left the list:\n%s", got)
	}

	if got := readFile(t, filepath.Join(root, "etc", "cloud", "templates", "sources.list.ubuntu.deb822.tmpl")); got !=
		readFile(t, filepath.Join(root, "etc", "apt", "sources.list.d", "ubuntu.sources")) {
		t.Errorf("cloud-init's template is not the source:\n%s", got)
	}

	for name, path := range map[string]string{
		"no mirror in the list": "etc/apt/apt-mirrors.txt", "a source that does not name it": "etc/apt/sources.list.d/ubuntu.sources",
	} {
		root := base()
		writeTreeFile(t, root, path, "URIs: http://archive.ubuntu.com/ubuntu/\n")

		if out, err := step(root); err == nil {
			t.Errorf("the step passed a base with %s:\n%s", name, out)
		}
	}
}

// THE x64 GUEST ALONE runs billet's copy of that step, and reads GitHub's test of the retry
// count by its first line; an AMI's sources are its region's, and the arm64 guest has one site.
func TestOnlyTheX64GuestHasTheMirrorListsDifferences(t *testing.T) {
	t.Parallel()

	upstream := readFile(t, filepath.Join(runnerImagesDir, "upstream", "images", "ubuntu", "scripts", "build",
		"configure-apt-sources.sh"))
	digest := sha256.Sum256([]byte(upstream))

	scopes := map[string]string{}

	for line := range strings.SplitSeq(readFile(t, filepath.Join(runnerImagesDir, "differences.tsv")), "\n") {
		if fields := strings.Split(line, "\t"); len(fields) == 4 {
			scopes[fields[0]] += fields[1] + " " + fields[2] + ";"
		}
	}

	for kind, want := range map[string]string{
		"replace:configure-apt-sources.sh:" + hex.EncodeToString(digest[:]): "configure-apt-sources.sh guest-x64;",
		"prepare:apt-tests-retry-delay":                                     "install-apt-common.sh guest-x64;",
	} {
		if scopes[kind] != want {
			t.Errorf("%s applies to %q, want %q", kind, scopes[kind], want)
		}
	}
}

// GITHUB'S TEST OF A SETTING READS ITS FIRST LINE, which `apt-config dump` prints before the
// settings under it, and nothing else of the suite changes.
func TestTheRetryTestReadsTheSettingItAsksFor(t *testing.T) {
	t.Parallel()

	const asks = "(Get-CommandResult \"apt-config dump $setting\").Output"

	root := t.TempDir()
	stageUpstreamTests(t, root, "Apt.Tests.ps1")

	path := filepath.Join(root, "imagegeneration", "tests", "Apt.Tests.ps1")
	before := readFile(t, path)

	if out, err := runPrepare(t, root, "prepare_apt_tests_retry_delay", "prepare_apt_tests_retry_delay"); err != nil {
		t.Fatalf("the prepare failed against the vendored tests: %v\n%s", err, out)
	}

	want := strings.Replace(before, asks, "(Get-CommandResult \"apt-config dump $setting | sed -n 1p\").Output", 1)
	if got := readFile(t, path); got != want || want == before {
		t.Errorf("the prepare left:\n%s", got)
	}

	// A pin that moves the line stops the build at the prepare, and changes nothing.
	if out, err := runPrepare(t, root, "prepare_apt_tests_retry_delay", "prepare_apt_tests_retry_delay"); err == nil {
		t.Errorf("a suite without the line was accepted:\n%s", out)
	}

	if got := readFile(t, path); got != want {
		t.Errorf("the refused prepare rewrote the suite:\n%s", got)
	}
}
