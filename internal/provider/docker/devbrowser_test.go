package docker

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/provider"
)

// decodeProfile decodes a seccomp profile as the daemon reads one, numbers kept as written.
func decodeProfile(t *testing.T, b []byte) map[string]any {
	t.Helper()

	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()

	var p map[string]any
	if err := dec.Decode(&p); err != nil {
		t.Fatal(err)
	}

	return p
}

// A DEV BROWSER'S SECCOMP PROFILE IS DOCKER'S DEFAULT, PINNED, WITH ONE RULE ADDED: the four calls
// Chrome's namespace sandbox makes, allowed whatever the container's capabilities, and nothing of
// the default changed; an embedded copy that is not the pinned one writes no profile.
func TestADevBrowsersSeccompProfileIsDockersDefaultWithOneRule(t *testing.T) {
	out, err := devBrowserProfile()
	if err != nil {
		t.Fatal(err)
	}

	got, want := decodeProfile(t, out), decodeProfile(t, mobyDefaultProfile)

	calls, ok := got["syscalls"].([]any)
	defaults, dok := want["syscalls"].([]any)

	if !ok || !dok || len(calls) != len(defaults)+1 {
		t.Fatalf("the profile holds %d rules, want the default's %d and one", len(calls), len(defaults))
	}

	added, ok := calls[len(calls)-1].(map[string]any)
	if !ok || added["action"] != "SCMP_ACT_ALLOW" || len(added) != 3 {
		t.Fatalf("the added rule is %v, want one allowing its calls and nothing else", calls[len(calls)-1])
	}

	listed, ok := added["names"].([]any)
	if !ok {
		t.Fatalf("the added rule names no calls: %v", added)
	}

	var names []string

	for _, n := range listed {
		name, ok := n.(string)
		if !ok {
			t.Fatalf("the added rule names %v, which is no call", n)
		}

		names = append(names, name)
	}

	if !slices.Equal(names, []string{"clone", "clone3", "unshare", "setns"}) {
		t.Errorf("the added rule allows %v, want Chrome's namespace calls alone", names)
	}

	got["syscalls"] = calls[:len(calls)-1]
	if !reflect.DeepEqual(got, want) {
		t.Error("the profile changed something of Docker's default beside the one rule it adds")
	}

	// A COPY THAT IS NOT THE PINNED ONE writes nothing.
	pinned := mobyDefaultProfile

	t.Cleanup(func() { mobyDefaultProfile = pinned })

	mobyDefaultProfile = bytes.Replace(pinned, []byte("SCMP_ACT_ERRNO"), []byte("SCMP_ACT_ALLOW"), 1)

	if _, err := devBrowserProfile(); err == nil || !strings.Contains(err.Error(), mobyProfilePin) {
		t.Errorf("a changed copy of the default answered %v, want it refused as not the pinned one", err)
	}
}

// linuxBillet builds a trivial static program for goos and goarch, as the browser image's billet
// stands in, and answers its bytes.
func linuxBillet(t *testing.T, goos, goarch string) []byte {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module probe\n\ngo 1.26\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "probe")

	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", out, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch, "GOFLAGS=")

	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build a %s/%s program: %v\n%s", goos, goarch, err, b)
	}

	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// A DEV BROWSER IMAGE CARRIES A STATIC LINUX BILLET FOR THE DAEMON'S MACHINE: one for the other
// machine, one for another system, or none, is refused before anything is built.
func TestADevBrowserImageCarriesALinuxBilletForTheDaemonsMachine(t *testing.T) {
	if testing.Short() {
		t.Skip("builds programs")
	}

	amd64, arm64 := linuxBillet(t, "linux", "amd64"), linuxBillet(t, "linux", "arm64")

	for _, c := range []struct {
		name   string
		billet []byte
		arch   config.Arch
		ok     bool
	}{
		{"linux/amd64 for x64", amd64, config.ArchX64, true},
		{"linux/arm64 for arm64", arm64, config.ArchARM64, true},
		{"linux/amd64 for arm64", amd64, config.ArchARM64, false},
		{"linux/arm64 for x64", arm64, config.ArchX64, false},
		{"darwin/arm64 for arm64", linuxBillet(t, "darwin", "arm64"), config.ArchARM64, false},
		{"nothing", nil, config.ArchX64, false},
		{"not an executable", []byte("#!/bin/sh\n"), config.ArchX64, false},
	} {
		if err := linuxExecutableFor(c.billet, c.arch); (err == nil) != c.ok {
			t.Errorf("%s: %v, want accepted %v", c.name, err, c.ok)
		}
	}
}

// A DEV BROWSER IMAGE IS PINNED UBUNTU, GOOGLE'S CHROME AND THIS BILLET, serving a fresh engine
// once Chrome's path is taken, and nothing in it runs Chrome without its sandbox.
func TestADevBrowserImageServesAFreshEngineFromGooglesChrome(t *testing.T) {
	t.Parallel()

	df := devDockerfile()

	for _, want := range []string{
		"FROM ubuntu:24.04@sha256:", "google-chrome-stable", "signed-by=/usr/share/keyrings/google-chrome.gpg",
		"rm -f /etc/apt/sources.list.d/google-chrome.list /etc/cron.daily/google-chrome",
		"--uid 65532 --gid 65531", "COPY billet /usr/libexec/billet/billet",
		`ENTRYPOINT ["/bin/sh", "-c", "/usr/libexec/billet/billet guest browser harden && ` +
			`exec /usr/libexec/billet/billet guest browser serve --fresh-boot \"$@\"", "billet-dev-browser"]`,
	} {
		if !strings.Contains(df, want) {
			t.Errorf("the Dockerfile lacks %q:\n%s", want, df)
		}
	}

	if strings.Contains(df, "no-sandbox") {
		t.Errorf("the Dockerfile names Chrome's sandbox off:\n%s", df)
	}
}

// devBrowsersFor is a dev browser backend whose docker CLI is one that fails anything asked of it,
// so a test proves a refusal asked the daemon nothing.
func devBrowsersFor(t *testing.T, chrome bool) *DevBrowsers {
	t.Helper()

	d, err := NewDevBrowsers(DevBrowsersOptions{Owner: "dev-deployment", Dir: t.TempDir(), ChromeAccepted: chrome,
		Billet: func() ([]byte, error) { return nil, errors.New("no billet in this test") },
		Docker: filepath.Join(t.TempDir(), "no-docker")})
	if err != nil {
		t.Fatal(err)
	}

	return d
}

// devSessionSpec is a browser session's spec, with a list of allowed hosts or none.
func devSessionSpec(t *testing.T, hosts []string) provider.Spec {
	t.Helper()

	session := strings.Repeat("b", 32)
	pol := egress.Public()

	if hosts != nil {
		var err error

		if pol, err = egress.CompileHosts(hosts); err != nil {
			t.Fatal(err)
		}
	}

	return provider.Spec{
		Name: provider.InstanceName(strings.Repeat("c", 32)), Workload: provider.WorkloadBrowser,
		Browser: &provider.BrowserSpec{SessionID: session}, Workspace: &provider.WorkspaceSpec{WorkspaceID: session},
		Egress: pol, Trust: provider.TrustTrusted,
	}
}

// A DEV BROWSER BACKEND REFUSES WHAT IT CANNOT HOLD, ASKING THE DAEMON NOTHING: a session with a list
// of allowed hosts (nothing here enforces one), work that is not trusted, a job, an application's
// golden, a golden without Chrome accepted, and a port its engine does not serve.
func TestADevBrowserBackendRefusesWhatItCannotHold(t *testing.T) {
	t.Parallel()

	d := devBrowsersFor(t, true)
	ctx := t.Context()

	if _, err := d.LaunchBrowser(ctx, devSessionSpec(t, []string{"example.com"}), "", provider.SnapshotEvidence{}); err == nil ||
		!strings.Contains(err.Error(), "list of allowed hosts") {
		t.Errorf("a session with a list: %v, want refused for its list", err)
	}

	untrusted := devSessionSpec(t, nil)
	untrusted.Trust = provider.TrustUntrusted

	if _, err := d.LaunchBrowser(ctx, untrusted, "", provider.SnapshotEvidence{}); err == nil ||
		!strings.Contains(err.Error(), "shares this machine's kernel") {
		t.Errorf("untrusted work: %v, want refused for its trust", err)
	}

	job := provider.Spec{Name: provider.InstanceName(strings.Repeat("d", 32)), Workload: provider.WorkloadJob,
		Trust: provider.TrustTrusted}
	if _, err := d.Launch(ctx, job); err == nil || !strings.Contains(err.Error(), "builds their goldens alone") {
		t.Errorf("a job: %v, want refused", err)
	}

	build := provider.Spec{Name: provider.InstanceName(strings.Repeat("e", 32)), Workload: provider.WorkloadGoldenBuild,
		Trust: provider.TrustTrusted}

	app := build
	app.Application = &provider.GoldenApplication{}

	if _, err := d.Launch(ctx, app); err == nil || !strings.Contains(err.Error(), "builds a browser's alone") {
		t.Errorf("an application's golden: %v, want refused", err)
	}

	if _, err := devBrowsersFor(t, false).Launch(ctx, build); !errors.Is(err, ErrChromeNotAccepted) {
		t.Errorf("a golden without Chrome accepted: %v, want ErrChromeNotAccepted", err)
	}

	if _, err := d.DialBrowser(ctx, untrusted.Name, untrusted.Browser.SessionID, 22); !errors.Is(err, provider.ErrNoGuestListener) {
		t.Errorf("a port the engine does not serve: %v, want ErrNoGuestListener", err)
	}

	if err := d.Accepts(provider.TrustUnknown); err == nil {
		t.Error("work of unknown trust was accepted")
	}
}

// A DEV BROWSER BACKEND'S CONTAINERS ARE KNOWN BY A LABEL OF THEIR OWN, never the owner label a job
// node's sweep destroys by, and its images carry no label a container could inherit as its owner.
func TestADevBrowsersContainersAreNoJobNodesToSweep(t *testing.T) {
	t.Parallel()

	for _, label := range []string{devOwnerLabel, devSessionLabel, devImageLabel, devBuilderLabel} {
		if label == ownerLabel {
			t.Errorf("a dev browser's label %q is a job node's owner label", label)
		}
	}
}
