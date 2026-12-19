package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ubuntuSources is ubuntu:24.04's own deb822 sources, as the package containers start
// with them, and a ports source as arm64's image has.
const ubuntuSources = `Types: deb
URIs: http://archive.ubuntu.com/ubuntu/
Suites: noble noble-updates noble-backports
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: http://security.ubuntu.com/ubuntu/
Suites: noble-security
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: http://ports.ubuntu.com/ubuntu-ports/
Suites: noble
Components: main
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
`

// fakeAptGet answers as the scenario file says for the source the sources file names:
// "<source> update ok|noindex|fail..." and "<source> install ok|fail...", one per line,
// a source being archive or kernel.org, the Nth answer for the Nth such call and the
// last for any after; every call is recorded with the bound it ran under and the URIs
// it was asked under.
const fakeAptGet = `#!/bin/sh
set -eu
verb=
for arg in "$@"; do
    case "$arg" in update | install) verb=$arg ;; esac
done
case "$(cat "$SOURCES")" in
    *mirrors.edge.kernel.org*) source=kernel.org ;;
    *) source=archive ;;
esac
n=$(grep -c "^$source $verb " "$CALLS" 2>/dev/null) || true
printf '%s %s %s bound=[%s] | %s\n' "$source" "$verb" "$*" "$BOUND" \
    "$(grep '^URIs:' "$SOURCES" | tr '\n' ' ')" >>"$CALLS"
answer=$(awk -v s="$source" -v v="$verb" -v i="$(( ${n:-0} + 1 ))" \
    '$1 == s && $2 == v { k = 2 + i; if (k > NF) k = NF; print $k }' "$SCENARIO")
case "$verb:$answer" in
    update:ok) : >"$LISTS/${source}_InRelease" ;;
    update:noindex | install:ok) ;;
    *) exit 100 ;;
esac
`

// fakeTimeout hands "-v -k 10 N" to what it runs as BOUND and runs it, as timeout does
// within its bound.
const fakeTimeout = `#!/bin/sh
BOUND="$1 $2 $3 $4"
export BOUND
shift 4
exec "$@"
`

type aptRun struct {
	calls   []string
	sources string
	out     string
	err     error
}

// runContainerApt runs container-apt.sh install with a scenario, against fakes named by
// absolute path, so nothing falls through to a real apt-get.
func runContainerApt(t *testing.T, scenario string, ca bool, pre func(lists string)) aptRun {
	t.Helper()

	dir := t.TempDir()
	sources, lists := filepath.Join(dir, "ubuntu.sources"), filepath.Join(dir, "lists")
	calls, scenarioFile := filepath.Join(dir, "calls"), filepath.Join(dir, "scenario")

	if err := os.Mkdir(lists, 0o700); err != nil {
		t.Fatal(err)
	}

	for path, body := range map[string]string{sources: ubuntuSources, scenarioFile: scenario,
		filepath.Join(lists, "lock"): ""} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if pre != nil {
		pre(lists)
	}

	aptGet, timeout := filepath.Join(dir, "apt-get"), filepath.Join(dir, "timeout")
	writeExecutable(t, aptGet, fakeAptGet)
	writeExecutable(t, timeout, fakeTimeout)

	caPath := filepath.Join(dir, "ca.crt")
	if ca {
		if err := os.WriteFile(caPath, []byte("ca"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cmd := exec.CommandContext(t.Context(), "sh", "container-apt.sh", "install", "systemd", "dbus")
	cmd.Env = append(os.Environ(), "BILLET_APT_SOURCES="+sources, "BILLET_APT_LISTS="+lists,
		"BILLET_APT_GET="+aptGet, "BILLET_APT_TIMEOUT="+timeout, "BILLET_APT_CA="+caPath, "BILLET_APT_ORIGINAL="+filepath.Join(dir, "image.sources"),
		"SOURCES="+sources, "LISTS="+lists, "CALLS="+calls, "SCENARIO="+scenarioFile)

	out, err := cmd.CombinedOutput()

	var run aptRun

	run.out, run.err = string(out), err

	if body, rerr := os.ReadFile(calls); rerr == nil {
		run.calls = strings.Split(strings.TrimSpace(string(body)), "\n")
	}

	if body, rerr := os.ReadFile(sources); rerr == nil {
		run.sources = string(body)
	}

	return run
}

// sourceOf is the source and verb of each recorded call.
func sourceOf(calls []string) []string {
	out := make([]string, 0, len(calls))

	for _, c := range calls {
		f := strings.Fields(c)
		if len(f) >= 2 {
			out = append(out, f[0]+" "+f[1])
		}
	}

	return out
}

// THE ARCHIVE ALONE SERVES AN INSTALL IT CAN (#2335): one update and one install, both
// from archive.ubuntu.com over HTTPS, with no mirror named in any call, the security
// pocket from security.ubuntu.com and the ports source from its HTTPS archive.
func TestTheArchiveAloneServesAnInstallItCan(t *testing.T) {
	t.Parallel()

	run := runContainerApt(t, "archive update ok\narchive install ok\n", false, nil)
	if run.err != nil {
		t.Fatalf("container-apt: %v\n%s", run.err, run.out)
	}

	if got := strings.Join(sourceOf(run.calls), ", "); got != "archive update, archive install" {
		t.Fatalf("the calls were %s, want the archive's update then install", got)
	}

	for _, c := range run.calls {
		if strings.Contains(c, "kernel.org") || strings.Contains(c, "http://") {
			t.Errorf("a call named a mirror or plain http: %s", c)
		}
	}

	for _, want := range []string{"URIs: https://archive.ubuntu.com/ubuntu/\n", "URIs: https://security.ubuntu.com/ubuntu/\n",
		"URIs: https://ports.ubuntu.com/ubuntu-ports/\n"} {
		if !strings.Contains(run.sources, want) {
			t.Errorf("the sources left hold no %q:\n%s", want, run.sources)
		}
	}

	if !strings.Contains(run.calls[1], "install -y systemd dbus") {
		t.Errorf("the install asked %s, want the packages named", run.calls[1])
	}

	for _, c := range run.calls {
		if !strings.Contains(c, " bound=[-v -k 10 150] ") {
			t.Errorf("a call ran outside its 150 s bound: %s", c)
		}
	}
}

// A SECOND PASS ASKS EACH SOURCE AGAIN, since a crawl is one connection's: an archive
// and a mirror that each fail once are followed by the archive again, which serves.
func TestASecondPassAsksEachSourceAgain(t *testing.T) {
	t.Parallel()

	run := runContainerApt(t, "archive update fail ok\narchive install ok\nkernel.org update fail\n", false, nil)
	if run.err != nil {
		t.Fatalf("container-apt: %v\n%s", run.err, run.out)
	}

	if got := strings.Join(sourceOf(run.calls), ", "); got != "archive update, kernel.org update, archive update, archive install" {
		t.Fatalf("the calls were %s, want the archive, the mirror, then the archive again", got)
	}

	if !strings.Contains(run.out, "installed from archive") {
		t.Errorf("the output does not say which source served:\n%s", run.out)
	}
}

// THE MIRROR ALONE IS ASKED ONLY WHEN THE ARCHIVE DOES NOT SERVE: an update that fails,
// one that lands no index (apt's exit 0 for an index it could not fetch), or an install
// that fails each moves to the kernel.org mirror alone, for both the archive and the
// security pocket, the ports source unchanged.
func TestTheMirrorAloneIsAskedOnlyWhenTheArchiveDoesNotServe(t *testing.T) {
	t.Parallel()

	for name, archive := range map[string]string{
		"an update that fails":    "archive update fail\n",
		"an update with no index": "archive update noindex\n",
		"an install that fails":   "archive update ok\narchive install fail\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			run := runContainerApt(t, archive+"kernel.org update ok\nkernel.org install ok\n", false, nil)
			if run.err != nil {
				t.Fatalf("container-apt: %v\n%s", run.err, run.out)
			}

			calls := sourceOf(run.calls)
			if len(calls) < 2 || calls[len(calls)-2] != "kernel.org update" || calls[len(calls)-1] != "kernel.org install" {
				t.Fatalf("the calls were %v, want the mirror's update then install last", calls)
			}

			for _, c := range run.calls {
				if strings.HasPrefix(c, "kernel.org") && (strings.Contains(c, "archive.ubuntu.com") ||
					strings.Contains(c, "security.ubuntu.com")) {
					t.Errorf("the mirror was asked beside the archive: %s", c)
				}
			}

			if strings.Count(run.sources, "URIs: https://mirrors.edge.kernel.org/ubuntu/\n") != 2 ||
				!strings.Contains(run.sources, "URIs: https://ports.ubuntu.com/ubuntu-ports/\n") {
				t.Errorf("the sources left are\n%s\nwant the mirror for both pockets and the ports archive", run.sources)
			}

			if !strings.Contains(run.out, "installed from kernel.org") {
				t.Errorf("the output does not say which source served:\n%s", run.out)
			}
		})
	}
}

// NO SOURCE THAT SERVES IS A FAILURE THAT SAYS SO, and an index an earlier attempt left
// is never the next attempt's: the archive's index, its install failing, does not stand
// for a mirror whose update landed none.
func TestNoSourceThatServesIsAFailure(t *testing.T) {
	t.Parallel()

	run := runContainerApt(t, "archive update ok\narchive install fail\nkernel.org update noindex\n", false, nil)

	var exit *exec.ExitError
	if !asExitError(run.err, &exit) || exit.ExitCode() != 1 || !strings.Contains(run.out, "no source served the install") {
		t.Fatalf("no source serving: %v\n%s", run.err, run.out)
	}

	want := "archive update, archive install, kernel.org update, archive update, archive install, kernel.org update"
	if got := strings.Join(sourceOf(run.calls), ", "); got != want {
		t.Errorf("the calls were %s, want two passes and the mirror's install never asked over the archive's index", got)
	}
}

// AN INDEX LEFT BEFORE THE FIRST ATTEMPT IS NOT ITS: an update that lands none falls to
// the next source whatever the lists directory held, its lock kept.
func TestAnIndexLeftBeforeTheFirstAttemptIsNotIts(t *testing.T) {
	t.Parallel()

	run := runContainerApt(t, "archive update noindex\nkernel.org update ok\nkernel.org install ok\n", false,
		func(lists string) {
			if err := os.WriteFile(filepath.Join(lists, "stale_InRelease"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		})
	if run.err != nil {
		t.Fatalf("container-apt: %v\n%s", run.err, run.out)
	}

	if got := sourceOf(run.calls); len(got) != 3 || got[1] != "kernel.org update" {
		t.Errorf("the calls were %v, want the archive's update, then the mirror", got)
	}
}

// THE HOST'S CA IS NAMED TO APT WHERE THE CONTAINER WAS GIVEN IT, and never where not.
func TestTheHostsCAIsNamedWhereItWasGiven(t *testing.T) {
	t.Parallel()

	with := runContainerApt(t, "archive update ok\narchive install ok\n", true, nil)
	if with.err != nil || !strings.Contains(with.calls[0], "Acquire::https::CAInfo=") {
		t.Errorf("with a CA: %v, calls %v; want it named", with.err, with.calls)
	}

	without := runContainerApt(t, "archive update ok\narchive install ok\n", false, nil)
	if without.err != nil || strings.Contains(without.calls[0], "CAInfo") {
		t.Errorf("without a CA: %v, calls %v; want none named", without.err, without.calls)
	}
}

// A CALL THAT NAMES NO PACKAGE IS REFUSED, and nothing is asked.
func TestAnInstallOfNothingIsRefused(t *testing.T) {
	t.Parallel()

	cmd := exec.CommandContext(t.Context(), "sh", "container-apt.sh", "install")
	cmd.Env = append(os.Environ(), "BILLET_APT_GET=/nonexistent", "BILLET_APT_TIMEOUT=/nonexistent")

	out, err := cmd.CombinedOutput()

	var exit *exec.ExitError
	if !asExitError(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(string(out), "usage") {
		t.Errorf("an install of nothing: %v\n%s", err, out)
	}
}

func asExitError(err error, target **exec.ExitError) bool {
	e, ok := err.(*exec.ExitError) //nolint:errorlint // CombinedOutput returns it unwrapped.
	if ok {
		*target = e
	}

	return ok
}
