package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeAptGet answers as the scenario file says for the source the written sources name
// (archive, kernel.org or ports) and the step it was asked (update, download for
// --download-only, install otherwise): "<source> <step> <answer>...", one line each, the
// Nth answer for the Nth such call and the last for any after. An update answers ok (an
// index lands), noindex (exit 0, none lands), dirindex (exit 0, a directory of an
// index's name lands), fail (exit 100, none lands) or failindex (exit 100, an index
// lands); a download or an install ok or fail. An install of a local
// .deb with --no-download fails, as apt's did after a download on ubuntu:24.04
// (2026-12-19). Every call is recorded with the bound it ran under and each of its
// arguments; an answer the scenario lacks is a failure.
const fakeAptGet = `#!/bin/sh
set -eu
step=
nodownload=
deb=
for arg in "$@"; do
    case "$arg" in
        update) step=update ;;
        install) [ "$step" = download ] || step=install ;;
        --download-only) step=download ;;
        --no-download) nodownload=1 ;;
        *.deb) deb=1 ;;
    esac
done
case "$(cat "$SOURCES")" in
    *mirrors.edge.kernel.org*) source=kernel.org ;;
    *ports.ubuntu.com*) source=ports ;;
    *) source=archive ;;
esac
n=$(grep -c "^$source $step " "$CALLS" 2>/dev/null) || true
printf '%s %s bound=[%s] args=[|%s]\n' "$source" "$step" "$BOUND" "$(printf '%s|' "$@")" >>"$CALLS"
if [ -n "$nodownload" ] && [ -n "$deb" ]; then
    echo "E: Internal Error, Pathname to install is not absolute" >&2
    exit 100
fi
answer=$(awk -v s="$source" -v v="$step" -v i="$(( ${n:-0} + 1 ))" \
    '$1 == s && $2 == v { k = 2 + i; if (k > NF) k = NF; print $k }' "$SCENARIO")
case "$step:$answer" in
    update:ok) : >"$LISTS/${source}_InRelease" ;;
    update:failindex) : >"$LISTS/${source}_InRelease"; exit 100 ;;
    update:dirindex) mkdir "$LISTS/${source}_InRelease" ;;
    update:noindex | download:ok | install:ok) ;;
    *) exit 100 ;;
esac
`

// fakeTimeout runs only the fake apt-get, handing "-v -k 10 N" to it as BOUND, as
// timeout does within its bound; anything else it is asked to run is refused.
const fakeTimeout = `#!/bin/sh
if [ "$5" != "$APT_FAKE" ]; then
    echo "fake timeout asked to run $5" >&2
    exit 99
fi
BOUND="$1 $2 $3 $4"
export BOUND
shift 4
exec "$@"
`

// aptUtilities is every command container-apt.sh and the fakes run, the only ones on
// the fixture's PATH, so no real apt-get, timeout or dpkg can be reached by name.
var aptUtilities = []string{"awk", "cat", "date", "find", "grep", "mkdir", "rm", "sed", "sh", "tr"}

// aptFixture is a container's apt as container-apt.sh sees it, in a directory of the
// test's own, with fakes named by absolute path and an environment built from nothing.
type aptFixture struct {
	t                                         *testing.T
	sources, lists, osRelease, calls, bin, ca string
	scenario, aptGet, timeout, arch           string
}

func newAptFixture(t *testing.T, arch string, ca bool) *aptFixture {
	t.Helper()

	dir := t.TempDir()
	f := &aptFixture{
		t: t, arch: arch,
		sources: filepath.Join(dir, "billet.sources"), lists: filepath.Join(dir, "lists"),
		osRelease: filepath.Join(dir, "os-release"), calls: filepath.Join(dir, "calls"),
		bin: filepath.Join(dir, "bin"), ca: filepath.Join(dir, "ca.crt"),
		scenario: filepath.Join(dir, "scenario"), aptGet: filepath.Join(dir, "apt-get"),
		timeout: filepath.Join(dir, "timeout"),
	}

	for _, d := range []string{f.lists, filepath.Join(f.lists, "partial"), f.bin} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	for _, name := range aptUtilities {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if err := os.Symlink(path, filepath.Join(f.bin, name)); err != nil {
			t.Fatal(err)
		}
	}

	files := map[string]string{
		filepath.Join(f.lists, "lock"): "held",
		f.osRelease:                    "PRETTY_NAME=\"Ubuntu 24.04.3 LTS\"\nVERSION_ID=\"24.04\"\nVERSION_CODENAME=noble\nID=ubuntu\n",
	}
	if ca {
		files[f.ca] = "ca"
	}

	for path, body := range files {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeExecutable(t, f.aptGet, fakeAptGet)
	writeExecutable(t, f.timeout, fakeTimeout)

	return f
}

type aptRun struct {
	calls []string
	out   string
	code  int
}

// run runs container-apt.sh with args under a scenario, its call record emptied first.
func (f *aptFixture) run(scenario string, args ...string) aptRun {
	f.t.Helper()

	if err := os.WriteFile(f.scenario, []byte(scenario), 0o600); err != nil {
		f.t.Fatal(err)
	}

	if err := os.RemoveAll(f.calls); err != nil {
		f.t.Fatal(err)
	}

	cmd := exec.CommandContext(f.t.Context(), "/bin/sh", append([]string{"container-apt.sh"}, args...)...)
	cmd.Env = []string{
		"PATH=" + f.bin, "LC_ALL=C",
		"BILLET_APT_SOURCES=" + f.sources, "BILLET_APT_LISTS=" + f.lists,
		"BILLET_APT_OS_RELEASE=" + f.osRelease, "BILLET_APT_ARCH=" + f.arch,
		"BILLET_APT_CA=" + f.ca, "BILLET_APT_GET=" + f.aptGet, "BILLET_APT_TIMEOUT=" + f.timeout,
		"APT_FAKE=" + f.aptGet, "SOURCES=" + f.sources, "LISTS=" + f.lists,
		"CALLS=" + f.calls, "SCENARIO=" + f.scenario,
	}

	out, err := cmd.CombinedOutput()

	r := aptRun{out: string(out)}

	// A COMMAND THE FIXTURE'S PATH LACKS fails the fake that ran it, which the script
	// would read as an answer; it is the test's failure instead.
	if strings.Contains(r.out, "not found") {
		f.t.Fatalf("a command was not found on the fixture's PATH:\n%s", r.out)
	}

	var exit *exec.ExitError

	switch {
	case err == nil:
	case errors.As(err, &exit):
		r.code = exit.ExitCode()
	default:
		f.t.Fatalf("container-apt did not run: %v", err)
	}

	body, err := os.ReadFile(f.calls)

	switch {
	case err == nil:
		r.calls = strings.Split(strings.TrimSpace(string(body)), "\n")
	case !errors.Is(err, os.ErrNotExist):
		f.t.Fatal(err)
	}

	return r
}

func (f *aptFixture) read(path string) string {
	f.t.Helper()

	body, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}

	return string(body)
}

// args is the whole argument vector every call is asked with, before its own: the
// script's sources as apt's only source list, and the CA where one was given.
func (f *aptFixture) args(ca bool, own ...string) string {
	v := []string{"-q", "-o", "Acquire::Retries=3", "-o", "Acquire::http::Timeout=30",
		"-o", "Dir::Etc::sourcelist=" + f.sources, "-o", "Dir::Etc::sourceparts=-"}
	if ca {
		v = append(v, "-o", "Acquire::https::CAInfo="+f.ca)
	}

	return "args=[|" + strings.Join(append(v, own...), "|") + "|]"
}

// steps is each call's source and step, in order.
func (r aptRun) steps() string {
	out := make([]string, 0, len(r.calls))

	for _, c := range r.calls {
		if f := strings.Fields(c); len(f) >= 2 {
			out = append(out, f[0]+" "+f[1])
		}
	}

	return strings.Join(out, ", ")
}

// sourcesFor is the deb822 file the script writes for a place on noble.
func sourcesFor(main, security string) string {
	return "Types: deb\nURIs: " + main + "\nSuites: noble noble-updates noble-backports\n" +
		"Components: main universe restricted multiverse\n" +
		"Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n\n" +
		"Types: deb\nURIs: " + security + "\nSuites: noble-security\n" +
		"Components: main universe restricted multiverse\n" +
		"Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n"
}

const (
	kernelOrg = "https://mirrors.edge.kernel.org/ubuntu/"
	ports     = "https://ports.ubuntu.com/ubuntu-ports/"
)

// THE ARCHIVE ALONE SERVES AN INSTALL IT CAN (#2335): its update, a download and one
// install, each under the 120 s bound and against the script's own sources as apt's
// only source list, which name archive.ubuntu.com and security.ubuntu.com over HTTPS,
// and apt's lock and partial directory kept.
func TestTheArchiveAloneServesAnInstallItCan(t *testing.T) {
	t.Parallel()

	f := newAptFixture(t, "amd64", false)

	r := f.run("archive update ok\narchive download ok\narchive install ok\n", "install", "systemd", "dbus")
	if r.code != 0 {
		t.Fatalf("container-apt exited %d:\n%s", r.code, r.out)
	}

	want := []string{
		"archive update bound=[-v -k 10 120] " + f.args(false, "update"),
		"archive download bound=[-v -k 10 120] " + f.args(false, "install", "--download-only", "-y", "systemd", "dbus"),
		"archive install bound=[-v -k 10 120] " + f.args(false, "install", "-y", "systemd", "dbus"),
	}
	if got := strings.Join(r.calls, "\n"); got != strings.Join(want, "\n") {
		t.Fatalf("the calls were\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}

	if got, want := f.read(f.sources), sourcesFor("https://archive.ubuntu.com/ubuntu/", "https://security.ubuntu.com/ubuntu/"); got != want {
		t.Errorf("the sources written are\n%s\nwant\n%s", got, want)
	}

	if got := f.read(filepath.Join(f.lists, "lock")); got != "held" {
		t.Errorf("apt's lock was %q after the run, want it kept", got)
	}

	if _, err := os.Stat(filepath.Join(f.lists, "partial")); err != nil {
		t.Errorf("apt's partial directory: %v, want it kept", err)
	}
}

// A LOCAL .deb IS DOWNLOADED FOR AND INSTALLED ONCE, never with --no-download, which
// cannot install one after a download, from the archive or from the mirror.
func TestALocalPackageIsInstalledOnce(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct{ scenario, want string }{
		"from the archive": {"archive update ok\narchive download ok\narchive install ok\n",
			"archive update, archive download, archive install"},
		"from the mirror": {"archive update fail\nkernel.org update ok\nkernel.org download ok\nkernel.org install ok\n",
			"archive update, kernel.org update, kernel.org download, kernel.org install"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newAptFixture(t, "amd64", true)

			r := f.run(c.scenario, "install", "/tmp/billet.deb")
			if r.code != 0 {
				t.Fatalf("container-apt exited %d:\n%s", r.code, r.out)
			}

			if got := r.steps(); got != c.want {
				t.Fatalf("the calls were %s, want %s", got, c.want)
			}

			last := r.calls[len(r.calls)-1]
			if !strings.HasSuffix(last, " "+f.args(true, "install", "-y", "/tmp/billet.deb")) {
				t.Errorf("the install asked %s", last)
			}
		})
	}
}

// THE MIRROR ALONE IS ASKED ONLY WHEN THE ARCHIVE DOES NOT SERVE: an update that fails,
// one that lands no index (apt's exit 0 for an index it could not fetch), one that
// fails having landed one, or a download that fails each moves to the kernel.org mirror
// alone, for both stanzas, the archive's own install never asked.
func TestTheMirrorAloneIsAskedOnlyWhenTheArchiveDoesNotServe(t *testing.T) {
	t.Parallel()

	const mirror = "kernel.org update, kernel.org download, kernel.org install"

	for name, c := range map[string]struct{ archive, want string }{
		"an update that fails":         {"archive update fail\n", "archive update, " + mirror},
		"an update with no index":      {"archive update noindex\n", "archive update, " + mirror},
		"an update that fails indexed": {"archive update failindex\n", "archive update, " + mirror},
		"a download that fails": {"archive update ok\narchive download fail\n",
			"archive update, archive download, " + mirror},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newAptFixture(t, "amd64", false)

			r := f.run(c.archive+"kernel.org update ok\nkernel.org download ok\nkernel.org install ok\n",
				"install", "systemd", "dbus")
			if r.code != 0 {
				t.Fatalf("container-apt exited %d:\n%s", r.code, r.out)
			}

			if got := r.steps(); got != c.want {
				t.Fatalf("the calls were %s, want %s", got, c.want)
			}

			if got, want := f.read(f.sources), sourcesFor(kernelOrg, kernelOrg); got != want {
				t.Errorf("the sources written are\n%s\nwant\n%s", got, want)
			}

			if !strings.Contains(r.out, "installed from kernel.org") {
				t.Errorf("the output does not say which source served:\n%s", r.out)
			}
		})
	}
}

// A SECOND PASS ASKS EACH SOURCE AGAIN, since a crawl is one connection's: an archive
// and a mirror that each fail once are followed by the archive again, which serves.
func TestASecondPassAsksEachSourceAgain(t *testing.T) {
	t.Parallel()

	f := newAptFixture(t, "amd64", false)

	r := f.run("archive update fail ok\narchive download ok\narchive install ok\nkernel.org update fail\n",
		"install", "systemd")
	if r.code != 0 {
		t.Fatalf("container-apt exited %d:\n%s", r.code, r.out)
	}

	want := "archive update, kernel.org update, archive update, archive download, archive install"
	if got := r.steps(); got != want {
		t.Fatalf("the calls were %s, want %s", got, want)
	}

	if !strings.Contains(r.out, "installed from archive") {
		t.Errorf("the output does not say which source served:\n%s", r.out)
	}
}

// AN INSTALL THAT FAILS IS THE SCRIPT'S FAILURE, never another attempt's: a package
// whose maintainer script fails once and passes when run again would otherwise be
// called installed.
func TestAnInstallThatFailsIsNotRetried(t *testing.T) {
	t.Parallel()

	f := newAptFixture(t, "amd64", false)

	r := f.run("archive update ok\narchive download ok\narchive install fail ok\nkernel.org update ok\n"+
		"kernel.org download ok\nkernel.org install ok\n", "install", "systemd", "dbus")
	if r.code != 1 || !strings.Contains(r.out, "the install of systemd dbus failed") {
		t.Fatalf("a failed install: exit %d\n%s", r.code, r.out)
	}

	if got := r.steps(); got != "archive update, archive download, archive install" {
		t.Errorf("the calls were %s, want nothing after the failed install", got)
	}
}

// NO SOURCE THAT SERVES IS A FAILURE THAT SAYS SO, after two passes, and an index an
// earlier attempt left is never the next attempt's: the archive's index, its download
// failing, does not stand for a mirror whose update landed none.
func TestNoSourceThatServesIsAFailure(t *testing.T) {
	t.Parallel()

	f := newAptFixture(t, "amd64", false)

	r := f.run("archive update ok\narchive download fail\nkernel.org update noindex\n", "install", "systemd")
	if r.code != 1 || !strings.Contains(r.out, "no source served the download") {
		t.Fatalf("no source serving: exit %d\n%s", r.code, r.out)
	}

	want := "archive update, archive download, kernel.org update, archive update, archive download, kernel.org update"
	if got := r.steps(); got != want {
		t.Errorf("the calls were %s, want %s", got, want)
	}
}

// AN INDEX LEFT BEFORE THE FIRST ATTEMPT IS NOT ITS, a file or a directory: an update
// that lands none falls to the next source whatever the lists directory held, apt's
// lock kept.
func TestAnIndexLeftBeforeTheFirstAttemptIsNotIts(t *testing.T) {
	t.Parallel()

	f := newAptFixture(t, "amd64", false)
	if err := os.WriteFile(filepath.Join(f.lists, "stale_InRelease"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(f.lists, "other_InRelease"), 0o700); err != nil {
		t.Fatal(err)
	}

	r := f.run("archive update noindex\nkernel.org update ok\nkernel.org download ok\nkernel.org install ok\n",
		"install", "systemd")
	if r.code != 0 {
		t.Fatalf("container-apt exited %d:\n%s", r.code, r.out)
	}

	want := "archive update, kernel.org update, kernel.org download, kernel.org install"
	if got := r.steps(); got != want {
		t.Errorf("the calls were %s, want %s", got, want)
	}

	if got := f.read(filepath.Join(f.lists, "lock")); got != "held" {
		t.Errorf("apt's lock was %q after the run, want it kept", got)
	}
}

// AN INDEX THAT IS NOT A FILE DOES NOT SAY AN UPDATE LANDED ONE: an archive's update
// that leaves only a directory of an index's name sends the run to the mirror.
func TestAnIndexThatIsNotAFileIsNone(t *testing.T) {
	t.Parallel()

	f := newAptFixture(t, "amd64", false)

	r := f.run("archive update dirindex\nkernel.org update ok\nkernel.org download ok\nkernel.org install ok\n",
		"install", "systemd")
	if r.code != 0 {
		t.Fatalf("container-apt exited %d:\n%s", r.code, r.out)
	}

	want := "archive update, kernel.org update, kernel.org download, kernel.org install"
	if got := r.steps(); got != want {
		t.Errorf("the calls were %s, want %s", got, want)
	}
}

// THE HOST'S CA IS NAMED TO APT ON EVERY CALL WHERE THE CONTAINER WAS GIVEN IT, and on
// none where not.
func TestTheHostsCAIsNamedWhereItWasGiven(t *testing.T) {
	t.Parallel()

	const scenario = "archive update fail\nkernel.org update ok\nkernel.org download ok\nkernel.org install ok\n"

	for _, ca := range []bool{true, false} {
		f := newAptFixture(t, "amd64", ca)

		r := f.run(scenario, "install", "systemd")
		if r.code != 0 || len(r.calls) != 4 {
			t.Fatalf("CA %v: exit %d, calls %v\n%s", ca, r.code, r.calls, r.out)
		}

		owns := [][]string{{"update"}, {"update"}, {"install", "--download-only", "-y", "systemd"}, {"install", "-y", "systemd"}}
		for i, c := range r.calls {
			if !strings.HasSuffix(c, " "+f.args(ca, owns[i]...)) {
				t.Errorf("CA %v: call %d was %s", ca, i, c)
			}
		}
	}
}

// ARM64'S PORTS ARCHIVE IS ASKED ON BOTH PASSES over HTTPS, its pockets and its security
// pocket both from it, and the run never says it asked a mirror it did not.
func TestThePortsArchiveIsAskedOnBothPasses(t *testing.T) {
	t.Parallel()

	f := newAptFixture(t, "arm64", false)

	r := f.run("ports update fail ok\nports download ok\nports install ok\n", "install", "systemd")
	if r.code != 0 {
		t.Fatalf("container-apt exited %d:\n%s", r.code, r.out)
	}

	if got := r.steps(); got != "ports update, ports update, ports download, ports install" {
		t.Fatalf("the calls were %s, want the ports archive twice", got)
	}

	if got, want := f.read(f.sources), sourcesFor(ports, ports); got != want {
		t.Errorf("the sources written are\n%s\nwant\n%s", got, want)
	}

	if strings.Contains(r.out, "kernel.org") || !strings.Contains(r.out, "updating from ports") {
		t.Errorf("the output names another source than the one asked:\n%s", r.out)
	}

	r = newAptFixture(t, "arm64", false).run("ports update fail\n", "install", "systemd")
	if r.code != 1 || r.steps() != "ports update, ports update" {
		t.Errorf("a ports archive that never serves: exit %d, calls %s", r.code, r.steps())
	}
}

// WHAT DECIDES THE SOURCES IS READ, OR NOTHING IS ASKED: an architecture without Ubuntu
// sources here, an os-release that names no release, and one that cannot be read.
func TestSourcesItCannotNameAreRefused(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		arch      string
		osRelease *string
		says      string
	}{
		"another architecture": {arch: "riscv64", says: "no Ubuntu sources for architecture riscv64"},
		"no release":           {arch: "amd64", osRelease: ptr("ID=ubuntu\n"), says: "names no release"},
		"a release not a name": {arch: "amd64", osRelease: ptr("VERSION_CODENAME=noble x\n"), says: "names no release"},
		"no os-release":        {arch: "amd64", osRelease: ptr(""), says: ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newAptFixture(t, c.arch, false)

			if c.osRelease != nil {
				if *c.osRelease == "" {
					if err := os.Remove(f.osRelease); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(f.osRelease, []byte(*c.osRelease), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			r := f.run("archive update ok\narchive download ok\narchive install ok\n", "install", "systemd")
			if r.code == 0 || !strings.Contains(r.out, c.says) {
				t.Errorf("exit %d\n%s\nwant a refusal saying %q", r.code, r.out, c.says)
			}

			if len(r.calls) != 0 {
				t.Errorf("it asked %v", r.calls)
			}
		})
	}
}

func ptr(s string) *string { return &s }

// A PACKAGE THAT IS AN OPTION OR A REMOVAL IS REFUSED before anything is asked:
// --simulate would make both the download and the install succeed and install nothing,
// and dbus- removes dbus.
func TestAnOptionIsNotAPackage(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"install", "--simulate", "systemd"}, {"install", "systemd", "-s"},
		{"install", ""}, {"install", "dbus-"}} {
		f := newAptFixture(t, "amd64", false)

		r := f.run("archive update ok\narchive download ok\narchive install ok\n", args...)
		if r.code != 2 || !strings.Contains(r.out, "is not a package") {
			t.Errorf("container-apt %q: exit %d\n%s", args, r.code, r.out)
		}

		if len(r.calls) != 0 {
			t.Errorf("container-apt %q asked %v", args, r.calls)
		}
	}
}

// A CALL THAT NAMES NO PACKAGE IS REFUSED, and nothing is asked or written.
func TestAnInstallOfNothingIsRefused(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"install"}, {}, {"remove", "systemd"}} {
		f := newAptFixture(t, "amd64", false)

		r := f.run("archive update ok\n", args...)
		if r.code != 2 || !strings.Contains(r.out, "usage") {
			t.Errorf("container-apt %v: exit %d\n%s", args, r.code, r.out)
		}

		if len(r.calls) != 0 {
			t.Errorf("container-apt %v asked %v", args, r.calls)
		}

		if _, err := os.Stat(f.sources); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("container-apt %v wrote sources: %v", args, err)
		}
	}
}
