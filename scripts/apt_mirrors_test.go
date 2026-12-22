package scripts_test

import (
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

// THE GATE TAKES WHAT THE BUILD WRITES AND NOTHING ELSE, the two mirrors on one line that
// #2423 is about among what it refuses.
func TestTheGateHoldsTheImagesAptSourceToOneMirrorFirst(t *testing.T) {
	t.Parallel()

	faults := func(root, machine string) string {
		script := "set -euo pipefail\n" + gateFunction(t, "apt_source_faults") + "\napt_source_faults \"$1\" \"$2\"\n"

		out, err := exec.CommandContext(t.Context(), "bash", "-c", script, "gate", root, machine).CombinedOutput()
		if err != nil {
			t.Fatalf("apt_source_faults: %v\n%s", err, out)
		}

		return string(out)
	}

	for machine, arch := range map[string]string{"x86_64": "amd64", "aarch64": "arm64"} {
		root := aptRoot(t)
		if out, err := aptMirrors(t, root, "noble", arch); err != nil {
			t.Fatalf("apt-mirrors.sh: %v\n%s", err, out)
		}

		if got := faults(root, machine); got != "" {
			t.Errorf("the gate refuses the build's own %s source: %s", machine, got)
		}

		if got := faults(aptRoot(t), machine); !strings.Contains(got, "ubuntu.sources names http://archive.ubuntu.com/ubuntu/") {
			t.Errorf("the gate said %q of a stock %s source", got, machine)
		}
	}

	for name, c := range map[string]struct{ path, content, want string }{
		"two mirrors on one line": {
			"sources.list.d/ubuntu.sources",
			"URIs: https://archive.ubuntu.com/ubuntu/ https://mirrors.edge.kernel.org/ubuntu/\n", "not the mirror list",
		},
		"another list": {
			"apt-mirrors.txt",
			"http://azure.archive.ubuntu.com/ubuntu/\tpriority:1\n" + billetMirrors, "apt-mirrors.txt is not",
		},
		"the delay left on": {"apt.conf.d/90billet-mirrors", "", "90billet-mirrors does not turn off"},
	} {
		root := aptRoot(t)
		if out, err := aptMirrors(t, root, "noble", "amd64"); err != nil {
			t.Fatalf("apt-mirrors.sh: %v\n%s", err, out)
		}

		writeFile(t, filepath.Join(root, "etc", "apt", c.path), c.content, 0o644)

		if got := faults(root, "x86_64"); !strings.Contains(got, c.want) || strings.Count(got, "\n") != 1 {
			t.Errorf("%s: the gate said %q, want one fault saying %q", name, got, c.want)
		}
	}
}

// THE TEMPLATE'S STEP KEEPS THE BASE'S LIST, where GitHub's appends Azure's mirror to it,
// and stops the build on a base that has none.
func TestTheTemplatesAptSourcesStepKeepsBilletsMirrors(t *testing.T) {
	t.Parallel()

	step := func(root string) (string, error) {
		text := strings.ReplaceAll(readFile(t, filepath.Join("runner-images", "replacements", "configure-apt-sources.sh")),
			" /etc/", " "+root+"/etc/")
		out, err := exec.CommandContext(t.Context(), "bash", "-ec", text).CombinedOutput()

		return string(out), err
	}

	root := aptRoot(t)
	if out, err := aptMirrors(t, root, "noble", "amd64"); err != nil {
		t.Fatalf("apt-mirrors.sh: %v\n%s", err, out)
	}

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

	if out, err := step(aptRoot(t)); err == nil {
		t.Errorf("the step passed a base with no mirror list:\n%s", out)
	}
}
