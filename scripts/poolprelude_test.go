package scripts_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakePreludeCurl writes the URL it was asked for into the file it was told to write,
// so a checksum taken of that URL passes only for the download that was wanted, and
// records every call.
const fakePreludeCurl = `out="" url=""
while [ "$#" -gt 0 ]; do
	case $1 in
	-o) out=$2; shift ;;
	https://*) url=$1 ;;
	esac
	shift
done
echo "$url" >>"$FAKE/curl.log"
printf '%s' "$url" >"$out"
`

// fakePreludeInstall stops the prelude at the binary's install, with its own status, once
// it has recorded the exact arguments and the bytes it was handed.
const fakePreludeInstall = `{ printf '[%s]' "$@"; echo; cat "${@: -2:1}"; echo; } >>"$FAKE/install.log"
exit 47
`

// fakePreludeChecksum runs the real sha256sum named by $REAL_SHA256SUM and records its
// verdict on each check, so a binary refused is told from one never checked.
const fakePreludeChecksum = `"$REAL_SHA256SUM" "$@"
status=$?
echo "$* $status" >>"$FAKE/sha256sum.log"
exit "$status"
`

// fakePreludeSignedCurl is fakePreludeCurl that also records whether a fetch was signed
// for S3, so the plane's archive is told fetched over plain https.
const fakePreludeSignedCurl = `out="" url="" signed=no
while [ "$#" -gt 0 ]; do
	case $1 in
	-o) out=$2; shift ;;
	--aws-sigv4) signed=yes ;;
	https://*) url=$1 ;;
	esac
	shift
done
echo "$url signed=$signed" >>"$FAKE/curl.log"
printf '%s' "$url" >"$out"
`

// fakePreludeBillet answers `billet version --release` with $FAKE_RELEASE, or as a billet
// without the flag does when it is unset.
const fakePreludeBillet = `if [ "$*" = "version --release" ] && [ "${FAKE_RELEASE:-}" = - ]; then
	exit 0
fi
if [ "$*" = "version --release" ] && [ -n "${FAKE_RELEASE:-}" ]; then
	echo "$FAKE_RELEASE"
	exit 0
fi
# AS A BILLET FROM BEFORE --release REFUSES IT: on stdout, where its flag set writes, so
# only the exit status says it is a refusal.
echo "flag provided but not defined: -release"
echo "Usage of billet version:"
exit 2
`

// preludeUpToItsBinary writes the collection's prelude with its work directory in a
// temporary one, for a run with every command that would change the machine faked.
func preludeUpToItsBinary(t *testing.T) string {
	t.Helper()
	template, err := os.ReadFile("../ansible_collections/billet_dev/billet/examples/pool-host-prelude/prelude.sh")
	if err != nil {
		t.Fatal(err)
	}
	const work = "work=/var/lib/billet-pool-prelude\n"
	if strings.Count(string(template), work) != 1 {
		t.Fatalf("the prelude no longer sets its work directory as %q once", work)
	}
	// THE INSTALLED BILLET IS THE ONE ASKED, by its path; here the fake on PATH stands in.
	const check = "/usr/bin/billet version --release"
	if strings.Count(string(template), check) != 1 {
		t.Fatalf("the prelude no longer asks %q once", check)
	}
	// RUN BY A POOL HOST'S BASH, never by an older one standing at /bin/bash. A pool host
	// is Linux, whose bash is 5 (5.2 on Ubuntu 24.04, 5.3 on 26.04). macOS's /bin/bash
	// is 3.2.57, which fires an ERR trap that set -E carries into a $(...) although its
	// caller handles the failure with `|| v=""`: there the prelude printed the trap's
	// "stopped at line" beside its own refusal, and under bash 5.3 it did not (#1846,
	// measured 2026-12-10). So the prelude runs under the bash on PATH, and a machine
	// whose bash is older than a pool host's could not run it as one does.
	const shebang = "#!/bin/bash\n"
	if !strings.HasPrefix(string(template), shebang) {
		t.Fatalf("the prelude no longer begins with %q", shebang)
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("this test runs the prelude, which needs bash on PATH")
	}
	major, err := exec.CommandContext(t.Context(), bash, "-c", "echo ${BASH_VERSINFO[0]}").Output()
	if err != nil {
		t.Fatalf("ask %s its version: %v", bash, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(major)))
	if err != nil {
		t.Fatalf("%s says its major version is %q", bash, major)
	}
	if n < 4 {
		t.Skipf("the prelude runs on a pool host's bash, 4 or newer; %s is bash %d", bash, n)
	}
	body := "#!" + bash + "\n" + strings.TrimPrefix(string(template), shebang)
	body = strings.Replace(body, work, "work="+t.TempDir()+"\n", 1)
	body = strings.Replace(body, check, "billet version --release", 1)
	script := filepath.Join(t.TempDir(), "prelude.sh")
	if err := forkSafeWriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	return script
}

// A POOL HOST INSTALLS THE ARCHIVE ITS PLANE VERIFIED (#1558): with the plane's archive and
// sha256 exported, the prelude fetches that archive over plain https, in place of the
// binary rendered for the deployment (an S3 key here, which would be signed), checks it
// against the plane's sha256, and installs it; an archive that is not the plane's sha256's
// is never installed.
func TestAPoolHostInstallsTheArchiveItsPlaneVerified(t *testing.T) {
	t.Parallel()
	realSum, err := exec.LookPath("sha256sum")
	if err != nil {
		t.Skip("this test runs the prelude, which needs sha256sum on PATH")
	}
	sum := func(url string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(url))) }
	const plane, own = "https://github.com/billet-dev/billet/releases/download/v0.58.0/billet_0.58.0_linux_amd64.tar.gz",
		"runs/42/billet"
	for _, c := range []struct {
		name, machine string
		sha           string
		installed     bool
	}{
		{"the plane's archive", "x86_64", sum(plane), true},
		// AN ARM64 HOST NAMED ARM64'S BINARY STILL TAKES THE PLANE'S, which the plane chose
		// for the order's architecture.
		{"the plane's archive on an arm64 host", "aarch64", sum(plane), true},
		{"an archive that is not the plane's sha256's", "x86_64", sum(own), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newMatrixFakes(t, "sha256sum", "tar")
			f.command(t, "uname", `echo "`+c.machine+`"`)
			f.command(t, "apt-get", "exit 0")
			f.command(t, "curl", fakePreludeSignedCurl)
			f.command(t, "install", fakePreludeInstall)
			f.command(t, "sha256sum", fakePreludeChecksum)
			out, code := f.run(t, preludeUpToItsBinary(t), []string{"REAL_SHA256SUM=" + realSum,
				"ARTIFACT_BUCKET=runs", "ARTIFACT_REGION=us-west-2", "BILLET_KEY=" + own, "BILLET_SHA256=" + sum(own),
				"BILLET_KEY_ARM64=" + own + "-arm64", "BILLET_SHA256_ARM64=" + sum(own+"-arm64"),
				"BILLET_POOL_RELEASE=v0.58.0", "BILLET_POOL_URL=" + plane, "BILLET_POOL_SHA256=" + c.sha})
			fetched, err := os.ReadFile(filepath.Join(f.dir, "curl.log"))
			if err != nil || string(fetched) != plane+" signed=no\n" {
				t.Fatalf("fetched %q (%v), want the plane's archive alone, unsigned:\n%s", fetched, err, out)
			}
			installed, err := os.ReadFile(filepath.Join(f.dir, "install.log"))
			if !c.installed {
				if code != 1 || !os.IsNotExist(err) {
					t.Fatalf("an archive failing the plane's sha256: exit %d, installed %q (%v):\n%s", code, installed,
						err, out)
				}

				return
			}
			if want := "[-m][0755][-o][root][-g][root][billet][/usr/bin/billet]\n" + plane + "\n"; code != 47 ||
				string(installed) != want {
				t.Fatalf("exit %d, installed %q (%v), want %q:\n%s", code, installed, err, want, out)
			}
		})
	}
}

// A POOL HOST WHOSE BILLET IS NOT ITS PLANE'S RELEASE STOPS AT ONCE (#1558), naming both,
// before anything is fetched for the host's preparation: another release, a billet that
// cannot say (an older one, without --release), and a billet that can under a plane that
// says none (an older one, whose join it would refuse); the plane's own release, and an
// older billet under an older plane, go on to the collection.
func TestAPoolHostWhoseBilletIsNotItsPlanesStops(t *testing.T) {
	t.Parallel()
	realSum, err := exec.LookPath("sha256sum")
	if err != nil {
		t.Skip("this test runs the prelude, which needs sha256sum on PATH")
	}
	sum := func(url string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(url))) }
	const binary, collection = "https://example.test/billet", "https://example.test/collection.tar.gz"
	for _, c := range []struct {
		name, plane, own string
		want             string
	}{
		{"its plane's release", "v0.58.0", "v0.58.0", ""},
		{"a newer billet", "v0.58.0", "v0.59.0", "prelude: this host's billet is v0.59.0 and its control plane runs v0.58.0"},
		// A PLANE FROM BEFORE #1558 EXPORTS NO RELEASE: a billet that can say its own would
		// refuse that join, and one from before --release joins as it did.
		{"an older plane", "", "v0.58.0",
			"prelude: this host's billet is v0.58.0 and its control plane names no release, so its join would refuse"},
		{"an older plane and billet", "", "", ""},
		{"an older billet", "v0.58.0", "",
			"prelude: this host's billet is a billet that cannot say its release and its control plane runs v0.58.0"},
		// A BILLET THAT ANSWERS NOTHING SAYS NO RELEASE.
		{"a billet that says nothing", "v0.58.0", "-",
			"prelude: this host's billet is a billet that cannot say its release and its control plane runs v0.58.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newMatrixFakes(t, "sha256sum", "tar", "timeout")
			f.command(t, "uname", `echo x86_64`)
			f.command(t, "apt-get", "exit 0")
			f.command(t, "curl", fakePreludeCurl)
			f.command(t, "install", "exit 0")
			f.command(t, "billet", fakePreludeBillet)
			f.command(t, "sha256sum", fakePreludeChecksum)
			env := []string{"REAL_SHA256SUM=" + realSum, "BILLET_URL=" + binary, "BILLET_SHA256=" + sum(binary),
				"COLLECTION_URL=" + collection, "COLLECTION_SHA256=" + sum(binary), "FAKE_RELEASE=" + c.own}
			if c.plane != "" {
				env = append(env, "BILLET_POOL_RELEASE="+c.plane)
			}
			out, code := f.run(t, preludeUpToItsBinary(t), env)
			fetched, err := os.ReadFile(filepath.Join(f.dir, "curl.log"))
			if err != nil {
				t.Fatalf("nothing was fetched: %v\n%s", err, out)
			}
			if c.want == "" {
				// ON TO THE COLLECTION, which this test's wrong checksum then stops.
				if string(fetched) != binary+"\n"+collection+"\n" || strings.Contains(out, "control plane runs") {
					t.Fatalf("the plane's own release fetched %q:\n%s", fetched, out)
				}

				return
			}
			// REFUSED BY ITS OWN WORDS, never by the ERR trap's line for a command that failed.
			if code != 1 || !strings.Contains(out, c.want) || strings.Contains(out, "stopped at line") ||
				string(fetched) != binary+"\n" {
				t.Fatalf("exit %d, fetched %q, want a stop saying %q before the collection:\n%s", code, fetched, c.want, out)
			}
		})
	}
}

// AN ARM64 POOL HOST INSTALLS ARM64'S BILLET, AND AN X64 HOST ITS OWN: the collection's
// prelude, run up to the binary's install with every command that would change the
// machine faked, fetches the binary named for the host's architecture, passes its
// checksum and installs what it fetched; an arm64 host named no binary of its own
// fetches the one named for both; a binary whose checksum is not the one named is never
// installed.
func TestThePoolPreludeFetchesTheHostsOwnArchitecturesBillet(t *testing.T) {
	t.Parallel()
	template, err := os.ReadFile("../ansible_collections/billet_dev/billet/examples/pool-host-prelude/prelude.sh")
	if err != nil {
		t.Fatal(err)
	}
	const work = "work=/var/lib/billet-pool-prelude\n"
	if strings.Count(string(template), work) != 1 {
		t.Fatalf("the prelude no longer sets its work directory as %q once", work)
	}
	realSum, err := exec.LookPath("sha256sum")
	if err != nil {
		t.Skip("this test runs the prelude, which needs sha256sum on PATH")
	}
	sum := func(url string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(url))) }
	const x64, arm = "https://example.test/billet-amd64", "https://example.test/billet-arm64"
	both := []string{"BILLET_URL=" + x64, "BILLET_SHA256=" + sum(x64),
		"BILLET_URL_ARM64=" + arm, "BILLET_SHA256_ARM64=" + sum(arm)}
	for _, c := range []struct {
		name, machine string
		env           []string
		want          string
		installed     bool
	}{
		{"an arm64 host named both", "aarch64", both, arm, true},
		{"an x64 host named both", "x86_64", both, x64, true},
		{"an arm64 host named one", "aarch64", both[:2], x64, true},
		{"a checksum that is not the binary's", "aarch64",
			[]string{"BILLET_URL=" + x64, "BILLET_SHA256=" + sum(x64), "BILLET_URL_ARM64=" + arm,
				"BILLET_SHA256_ARM64=" + sum(x64)}, arm, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newMatrixFakes(t, "sha256sum", "tar")
			f.command(t, "uname", `echo "`+c.machine+`"`)
			f.command(t, "apt-get", "exit 0")
			f.command(t, "curl", fakePreludeCurl)
			// THE STOP: the install is where the prelude would first change the machine.
			f.command(t, "install", fakePreludeInstall)
			f.command(t, "sha256sum", fakePreludeChecksum)
			script := filepath.Join(t.TempDir(), "prelude.sh")
			body := strings.Replace(string(template), work, "work="+t.TempDir()+"\n", 1)
			if err := forkSafeWriteFile(script, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			out, code := f.run(t, script, append([]string{"REAL_SHA256SUM=" + realSum}, c.env...))
			fetched, err := os.ReadFile(filepath.Join(f.dir, "curl.log"))
			if err != nil || string(fetched) != c.want+"\n" {
				t.Fatalf("fetched %q (%v), want %s alone:\n%s", fetched, err, c.want, out)
			}
			checked, err := os.ReadFile(filepath.Join(f.dir, "sha256sum.log"))
			verdict := "0"
			if !c.installed {
				verdict = "1"
			}
			if err != nil || string(checked) != "-c - "+verdict+"\n" {
				t.Fatalf("the checksum's verdicts were %q (%v), want one check answering %s:\n%s", checked, err, verdict, out)
			}
			installed, err := os.ReadFile(filepath.Join(f.dir, "install.log"))
			if !c.installed {
				if code != 1 || !os.IsNotExist(err) {
					t.Fatalf("a binary failing its checksum: exit %d, installed %q (%v):\n%s", code, installed, err, out)
				}
				return
			}
			if code != 47 {
				t.Fatalf("the prelude did not stop at the faked install: exit %d:\n%s", code, out)
			}
			if want := "[-m][0755][-o][root][-g][root][billet][/usr/bin/billet]\n" + c.want + "\n"; string(installed) != want {
				t.Fatalf("installed %q (%v), want %q:\n%s", installed, err, want, out)
			}
		})
	}
}
