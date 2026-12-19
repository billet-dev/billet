package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// amd64Sources is ubuntu:24.04's own deb822 sources on amd64, as the package containers
// start with them.
const amd64Sources = `Types: deb
URIs: http://archive.ubuntu.com/ubuntu/
Suites: noble noble-updates noble-backports
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: http://security.ubuntu.com/ubuntu/
Suites: noble-security
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
`

// portsSources is the same image's sources on arm64, which name only the ports archive,
// in two stanzas (read from ubuntu:24.04's linux/arm64 image on 2026-12-19).
const portsSources = `Types: deb
URIs: http://ports.ubuntu.com/ubuntu-ports/
Suites: noble noble-updates noble-backports
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: http://ports.ubuntu.com/ubuntu-ports/
Suites: noble-security
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
`

// fakeAptGet answers as the scenario file says for the source the sources file names
// (archive, kernel.org or ports) and the step it was asked (update, download for
// --download-only, install otherwise): "<source> <step> <answer>...", one line
// each, the Nth answer for the Nth such call and the last for any after. An update
// answers ok (an index lands), noindex (exit 0, none lands), fail (exit 100, none
// lands) or failindex (exit 100, an index lands); a download or an install ok or fail.
// Every call is recorded with the bound it ran under, each of its arguments, and the
// URIs it was asked under; an answer the scenario lacks is a failure.
const fakeAptGet = `#!/bin/sh
set -eu
step=
for arg in "$@"; do
    case "$arg" in
        update) step=update ;;
        install) [ "$step" = download ] || step=install ;;
        --download-only) step=download ;;
    esac
done
case "$(cat "$SOURCES")" in
    *mirrors.edge.kernel.org*) source=kernel.org ;;
    *ports.ubuntu.com*) source=ports ;;
    *) source=archive ;;
esac
n=$(grep -c "^$source $step " "$CALLS" 2>/dev/null) || true
printf '%s %s bound=[%s] args=[|%s] uris=[%s]\n' "$source" "$step" "$BOUND" \
    "$(printf '%s|' "$@")" "$(grep '^URIs:' "$SOURCES" | tr '\n' ' ')" >>"$CALLS"
answer=$(awk -v s="$source" -v v="$step" -v i="$(( ${n:-0} + 1 ))" \
    '$1 == s && $2 == v { k = 2 + i; if (k > NF) k = NF; print $k }' "$SCENARIO")
case "$step:$answer" in
    update:ok) : >"$LISTS/${source}_InRelease" ;;
    update:failindex) : >"$LISTS/${source}_InRelease"; exit 100 ;;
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

// aptFixture is a container's apt as container-apt.sh sees it, in a directory of the
// test's own, with fakes named by absolute path and an environment built from nothing,
// so nothing reaches a real apt-get or a real apt directory.
type aptFixture struct {
	t                                         *testing.T
	dir, sources, original, lists, calls, bin string
	scenario, aptGet, timeout, ca             string
}

// aptUtilities is every command container-apt.sh and the fakes run, the only ones on
// the fixture's PATH, so no real apt-get or timeout can be reached by name.
var aptUtilities = []string{"awk", "cat", "cp", "date", "find", "grep", "ls", "rm", "sed", "sh", "tr"}

func newAptFixture(t *testing.T, sources string, ca bool) *aptFixture {
	t.Helper()

	dir := t.TempDir()
	f := &aptFixture{
		t: t, dir: dir,
		sources: filepath.Join(dir, "ubuntu.sources"), original: filepath.Join(dir, "image.sources"),
		lists: filepath.Join(dir, "lists"), calls: filepath.Join(dir, "calls"),
		scenario: filepath.Join(dir, "scenario"), aptGet: filepath.Join(dir, "apt-get"),
		timeout: filepath.Join(dir, "timeout"), ca: filepath.Join(dir, "ca.crt"),
		bin: filepath.Join(dir, "bin"),
	}

	for _, d := range []string{f.lists, f.bin} {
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

	for path, body := range map[string]string{f.sources: sources, filepath.Join(f.lists, "lock"): "held"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if ca {
		if err := os.WriteFile(f.ca, []byte("ca"), 0o600); err != nil {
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
		"BILLET_APT_ORIGINAL=" + f.original, "BILLET_APT_CA=" + f.ca,
		"BILLET_APT_GET=" + f.aptGet, "BILLET_APT_TIMEOUT=" + f.timeout,
		"APT_FAKE=" + f.aptGet, "SOURCES=" + f.sources, "LISTS=" + f.lists,
		"CALLS=" + f.calls, "SCENARIO=" + f.scenario,
	}

	out, err := cmd.CombinedOutput()

	r := aptRun{out: string(out)}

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

// installs runs systemd and dbus's install through container-apt.sh.
func (f *aptFixture) installs(scenario string) aptRun {
	return f.run(scenario, "install", "systemd", "dbus")
}

// THE ARCHIVE ALONE SERVES AN INSTALL IT CAN (#2335): its update, a download and one
// install from what was downloaded, each under the 120 s bound, from archive.ubuntu.com
// and security.ubuntu.com over HTTPS, with no mirror named in any call, apt's lock
// kept.
func TestTheArchiveAloneServesAnInstallItCan(t *testing.T) {
	t.Parallel()

	f := newAptFixture(t, amd64Sources, false)

	r := f.installs("archive update ok\narchive download ok\narchive install ok\n")
	if r.code != 0 {
		t.Fatalf("container-apt exited %d:\n%s", r.code, r.out)
	}

	if got := r.steps(); got != "archive update, archive download, archive install" {
		t.Fatalf("the calls were %s, want the archive's update, download and install", got)
	}

	for _, c := range r.calls {
		if !strings.Contains(c, " bound=[-v -k 10 120] ") {
			t.Errorf("a call ran outside its 120 s bound: %s", c)
		}

		if strings.Contains(c, "kernel.org") || strings.Contains(c, "http://") {
			t.Errorf("a call named a mirror or plain http: %s", c)
		}
	}

	if !strings.Contains(r.calls[1], "|install|--download-only|-y|systemd|dbus|]") ||
		!strings.HasSuffix(r.calls[2][:strings.Index(r.calls[2], " uris=")], "|install|-y|systemd|dbus|]") {
		t.Errorf("the download and install asked\n%s\n%s\nwant each package its own argument", r.calls[1], r.calls[2])
	}

	sources := f.read(f.sources)
	for _, want := range []string{"URIs: https://archive.ubuntu.com/ubuntu/\n", "URIs: https://security.ubuntu.com/ubuntu/\n"} {
		if !strings.Contains(sources, want) {
			t.Errorf("the sources left hold no %q:\n%s", want, sources)
		}
	}

	if got := f.read(filepath.Join(f.lists, "lock")); got != "held" {
		t.Errorf("apt's lock was %q after the run, want it kept", got)
	}
}

// THE MIRROR ALONE IS ASKED ONLY WHEN THE ARCHIVE DOES NOT SERVE: an update that fails,
// one that lands no index (apt's exit 0 for an index it could not fetch), one that
// fails having landed one, or a download that fails each moves to the kernel.org mirror
// alone, for both the archive and the security pocket, the archive's own install never
// asked.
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

			f := newAptFixture(t, amd64Sources, false)

			r := f.installs(c.archive + "kernel.org update ok\nkernel.org download ok\nkernel.org install ok\n")
			if r.code != 0 {
				t.Fatalf("container-apt exited %d:\n%s", r.code, r.out)
			}

			if got := r.steps(); got != c.want {
				t.Fatalf("the calls were %s, want %s", got, c.want)
			}

			for _, call := range r.calls {
				if strings.HasPrefix(call, "kernel.org") && (strings.Contains(call, "archive.ubuntu.com") ||
					strings.Contains(call, "security.ubuntu.com")) {
					t.Errorf("the mirror was asked beside the archive: %s", call)
				}
			}

			if sources := f.read(f.sources); strings.Count(sources, "URIs: https://mirrors.edge.kernel.org/ubuntu/\n") != 2 {
				t.Errorf("the sources left are\n%s\nwant the mirror for both pockets", sources)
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

	f := newAptFixture(t, amd64Sources, false)

	r := f.installs("archive update fail ok\narchive download ok\narchive install ok\nkernel.org update fail\n")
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

	f := newAptFixture(t, amd64Sources, false)

	r := f.installs("archive update ok\narchive download ok\narchive install fail ok\nkernel.org update ok\n" +
		"kernel.org download ok\nkernel.org install ok\n")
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

	f := newAptFixture(t, amd64Sources, false)

	r := f.installs("archive update ok\narchive download fail\nkernel.org update noindex\n")
	if r.code != 1 || !strings.Contains(r.out, "no source served the download") {
		t.Fatalf("no source serving: exit %d\n%s", r.code, r.out)
	}

	want := "archive update, archive download, kernel.org update, archive update, archive download, kernel.org update"
	if got := r.steps(); got != want {
		t.Errorf("the calls were %s, want %s", got, want)
	}
}

// AN INDEX LEFT BEFORE THE FIRST ATTEMPT IS NOT ITS: an update that lands none falls to
// the next source whatever the lists directory held, apt's lock kept.
func TestAnIndexLeftBeforeTheFirstAttemptIsNotIts(t *testing.T) {
	t.Parallel()

	f := newAptFixture(t, amd64Sources, false)
	if err := os.WriteFile(filepath.Join(f.lists, "stale_InRelease"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	r := f.installs("archive update noindex\nkernel.org update ok\nkernel.org download ok\nkernel.org install ok\n")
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

// THE HOST'S CA IS NAMED TO APT ON EVERY CALL WHERE THE CONTAINER WAS GIVEN IT, and on
// none where not.
func TestTheHostsCAIsNamedWhereItWasGiven(t *testing.T) {
	t.Parallel()

	const scenario = "archive update fail\nkernel.org update ok\nkernel.org download ok\nkernel.org install ok\n"

	with := newAptFixture(t, amd64Sources, true)

	r := with.installs(scenario)
	if r.code != 0 || len(r.calls) != 4 {
		t.Fatalf("with a CA: exit %d, calls %v\n%s", r.code, r.calls, r.out)
	}

	for _, c := range r.calls {
		if !strings.Contains(c, "|-o|Acquire::https::CAInfo="+with.ca+"|") {
			t.Errorf("a call with a CA given named it not: %s", c)
		}
	}

	r = newAptFixture(t, amd64Sources, false).installs(scenario)
	if r.code != 0 || len(r.calls) != 4 {
		t.Fatalf("without a CA: exit %d, calls %v\n%s", r.code, r.calls, r.out)
	}

	for _, c := range r.calls {
		if strings.Contains(c, "CAInfo") {
			t.Errorf("a call with no CA given named one: %s", c)
		}
	}
}

// ARM64'S PORTS ARCHIVE IS ASKED ON BOTH PASSES over HTTPS, and the run never says it
// asked a mirror it did not.
func TestThePortsArchiveIsAskedOnBothPasses(t *testing.T) {
	t.Parallel()

	f := newAptFixture(t, portsSources, false)

	r := f.installs("ports update fail ok\nports download ok\nports install ok\n")
	if r.code != 0 {
		t.Fatalf("container-apt exited %d:\n%s", r.code, r.out)
	}

	if got := r.steps(); got != "ports update, ports update, ports download, ports install" {
		t.Fatalf("the calls were %s, want the ports archive twice", got)
	}

	if sources := f.read(f.sources); !strings.Contains(sources, "URIs: https://ports.ubuntu.com/ubuntu-ports/\n") {
		t.Errorf("the sources left are\n%s\nwant the ports archive over HTTPS", sources)
	}

	if strings.Contains(r.out, "kernel.org") || !strings.Contains(r.out, "updating from ports") {
		t.Errorf("the output names another source than the one asked:\n%s", r.out)
	}

	r = newAptFixture(t, portsSources, false).installs("ports update fail\n")
	if r.code != 1 || r.steps() != "ports update, ports update" {
		t.Errorf("a ports archive that never serves: exit %d, calls %s", r.code, r.steps())
	}
}

// SOURCES THIS SCRIPT DOES NOT KNOW ARE REFUSED BEFORE ANYTHING IS ASKED: a rewrite
// that matched nothing would ask the image's own sources and say it had asked the
// mirror.
func TestSourcesItDoesNotKnowAreRefused(t *testing.T) {
	t.Parallel()

	const other = "\nTypes: deb\nURIs: http://other.example/ubuntu/\nSuites: noble\nComponents: main\n"

	for name, sources := range map[string]string{
		"already https":      strings.ReplaceAll(amd64Sources, "http://", "https://"),
		"no security pocket": strings.ReplaceAll(amd64Sources, "http://security.ubuntu.com", "http://elsewhere.example"),
		"empty":              "",
		"an extra source":    amd64Sources + other,
		"ports and another":  portsSources + other,
		"both architectures": amd64Sources + "\n" + portsSources,
		"ports and security": portsSources + "\nTypes: deb\nURIs: http://security.ubuntu.com/ubuntu/\nSuites: noble-security\n",
		"a continued field": strings.Replace(amd64Sources, "URIs: http://archive.ubuntu.com/ubuntu/\n",
			"URIs: http://archive.ubuntu.com/ubuntu/\n http://other.example/ubuntu/\n", 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newAptFixture(t, sources, false)

			r := f.installs("archive update ok\narchive download ok\narchive install ok\n")
			if r.code != 1 || !strings.Contains(r.out, "names no Ubuntu sources this script knows") {
				t.Errorf("unknown sources: exit %d\n%s", r.code, r.out)
			}

			if len(r.calls) != 0 {
				t.Errorf("unknown sources asked %v", r.calls)
			}
		})
	}
}

// A SECOND RUN IN THE SAME CONTAINER starts from the image's own sources, which the
// first kept, and asks the archive first again.
func TestASecondRunStartsFromTheImagesSources(t *testing.T) {
	t.Parallel()

	f := newAptFixture(t, amd64Sources, false)

	const scenario = "archive update fail\nkernel.org update ok\nkernel.org download ok\nkernel.org install ok\n"
	if r := f.installs(scenario); r.code != 0 {
		t.Fatalf("the first run exited %d:\n%s", r.code, r.out)
	}

	if got := f.read(f.original); got != amd64Sources {
		t.Fatalf("the image's sources were kept as\n%s", got)
	}

	r := f.installs(scenario)
	if r.code != 0 || r.steps() != "archive update, kernel.org update, kernel.org download, kernel.org install" {
		t.Errorf("the second run: exit %d, calls %s\n%s", r.code, r.steps(), r.out)
	}
}

// A PACKAGE THAT IS AN OPTION IS REFUSED before anything is asked: --simulate would make
// both the download and the install succeed and install nothing.
func TestAnOptionIsNotAPackage(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"install", "--simulate", "systemd"}, {"install", "systemd", "-s"}, {"install", ""}} {
		f := newAptFixture(t, amd64Sources, false)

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
		f := newAptFixture(t, amd64Sources, false)

		r := f.run("archive update ok\n", args...)
		if r.code != 2 || !strings.Contains(r.out, "usage") {
			t.Errorf("container-apt %v: exit %d\n%s", args, r.code, r.out)
		}

		if len(r.calls) != 0 || f.read(f.sources) != amd64Sources {
			t.Errorf("container-apt %v asked %v or rewrote the sources", args, r.calls)
		}

		if _, err := os.Stat(f.original); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("container-apt %v kept the image's sources: %v", args, err)
		}
	}
}
