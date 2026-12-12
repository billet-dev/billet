package microvmimage

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// realImageEnv, set, runs the real image build: it builds billet, builds the image with docker,
// and runs it. It downloads Chrome, so it is never run by accident.
const realImageEnv = "BILLET_TEST_MICROVM_IMAGE"

// docker runs docker with args, failing the test with its output.
func docker(t *testing.T, ctx context.Context, args ...string) string {
	t.Helper()

	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return string(out)
}

// A MICROVM BROWSER IMAGE BUILDS FROM ITS CONTEXT AND RUNS ITS AGENT: billet built for linux/amd64,
// the context unpacked and built with docker (its last step the check of its own paths), the
// accounts at their ids, Xvfb and Chrome present, and the agent, the container's PID 1, answering
// its hooks.
func TestARealMicroVMImageBuildsAndRunsItsAgent(t *testing.T) {
	if os.Getenv(realImageEnv) == "" {
		t.Skipf("set %s to build the image with docker, which downloads Chrome", realImageEnv)
	}

	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("the image is built and run for linux/amd64, on a linux/amd64 host")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()

	bin := filepath.Join(t.TempDir(), "billet")

	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/billet")
	build.Dir = moduleRoot(t)
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")

	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build billet: %v\n%s", err, out)
	}

	billet, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}

	// THE SESSION'S OWN TEST, to run inside the image on its real Chrome.
	guestTest := filepath.Join(t.TempDir(), "guest.test")

	buildTest := exec.CommandContext(ctx, "go", "test", "-c", "-o", guestTest, "./internal/ops/guest")
	buildTest.Dir = moduleRoot(t)
	buildTest.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")

	if out, err := buildTest.CombinedOutput(); err != nil {
		t.Fatalf("build the session's test: %v\n%s", err, out)
	}

	art, err := Context(Options{Billet: billet, ChromeAccepted: true})
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	unzip(t, art, dir)

	// A TAG OF THIS RUN'S OWN, on a shared host, and EVERY LAYER BUILT AGAIN: Chrome's package is
	// Google's current one, which a cached layer would hide from the build's own check. The build
	// cache's records are the host's daemon's to collect: nothing filters them to one build, and the
	// cache is every session's.
	unique := itoa(uint32(os.Getpid())) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	tag := "billet-test-microvm-image:" + unique
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", tag).Run() }) //nolint:noctx,errcheck // cleanup past the test's context

	docker(t, ctx, "build", "--pull", "--no-cache", "--platform", "linux/amd64", "-t", tag, dir)

	// THE ACCOUNTS AT THEIR IDS, XVFB AND CHROME THERE.
	for _, a := range Accounts {
		if got := docker(t, ctx, "run", "--rm", "--entrypoint", "getent", tag, "passwd", a.Name); !strings.HasPrefix(got,
			a.Name+":x:"+itoa(a.UID)+":"+itoa(a.GID)+":") {
			t.Errorf("the image's %s: %q", a.Name, got)
		}
	}

	for _, program := range []string{"/usr/bin/Xvfb", "/opt/google/chrome/chrome"} {
		docker(t, ctx, "run", "--rm", "--entrypoint", "test", tag, "-x", program)
	}

	// FONTS THE CHECK PROVED, NOT SKIPPED AS ABSENT; NO PROOF OR UPDATER LEFT IN THE IMAGE.
	docker(t, ctx, "run", "--rm", "--entrypoint", "test", tag, "-d", "/usr/share/fonts")

	for _, gone := range []string{"/run/billet/browser-path", "/etc/yum.repos.d/google-chrome.repo", "/etc/cron.daily/google-chrome"} {
		if out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--entrypoint", "test", tag, "!", "-e", gone).CombinedOutput(); err != nil {
			t.Errorf("the image holds %s: %v %s", gone, err, out)
		}
	}

	// THE IMAGE'S VALIDATION ON ITS REAL CHROME: the session's test, inside the image, as root in a
	// privileged container with a cgroup namespace of its own, so the session delegates its subtree
	// there and the engine makes its namespaces.
	out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--privileged", "--cgroupns=private",
		"-v", guestTest+":/guest.test:ro", "-e", "BILLET_TEST_IN_MICROVM_IMAGE=1", "--entrypoint", "/guest.test", tag,
		"-test.count=1", "-test.v", "-test.timeout=8m", "-test.run", "^TestTheImagesSessionValidatesRealChrome$").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: TestTheImagesSessionValidatesRealChrome") {
		t.Errorf("the image's validation on its real Chrome: %v\n%s", err, out)
	} else {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, "the validation took") {
				t.Log(strings.TrimSpace(line))
			}
		}
	}

	// THE AGENT, THE CONTAINER'S PID 1, ANSWERS ITS HOOKS: /ready refused here, with no fork to
	// look at on this host, but answered.
	name := "billet-test-microvm-agent-" + unique
	docker(t, ctx, "run", "-d", "--name", name, "-p", "127.0.0.1::"+itoa(HooksPort), tag)

	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() }) //nolint:noctx,errcheck // as above

	port := strings.TrimSpace(docker(t, ctx, "port", name, itoa(HooksPort)+"/tcp"))
	if _, _, err := net.SplitHostPort(port); err != nil {
		t.Fatalf("the agent's port: %q", port)
	}

	hook := func(name string) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+port+"/aws/lambda-microvms/runtime/v1/"+name, http.NoBody)
		if err != nil {
			return 0, err
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}

		_ = resp.Body.Close()

		return resp.StatusCode, nil
	}

	var status int

	for deadline := time.Now().Add(30 * time.Second); ; {
		s, err := hook("ready")
		if err == nil {
			status = s

			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the agent never answered: %v\n%s", err, docker(t, ctx, "logs", name))
		}

		time.Sleep(200 * time.Millisecond)
	}

	// THE AGENT'S OWN REFUSALS: /ready an error, with no fork to look at in a container, and
	// /validate a conflict, with no look taken.
	if status != http.StatusInternalServerError {
		t.Errorf("/ready answered %d on a host with no fork to look at, want 500", status)
	}

	if s, err := hook("validate"); err != nil || s != http.StatusConflict {
		t.Errorf("/validate with no look taken answered %d (%v), want 409", s, err)
	}

	if running := strings.TrimSpace(docker(t, ctx, "inspect", "-f", "{{.State.Running}}", name)); running != "true" {
		t.Errorf("the agent is not running after a hook: %s\n%s", running, docker(t, ctx, "logs", name))
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test")
		}

		dir = parent
	}
}

func unzip(t *testing.T, art []byte, dir string) {
	t.Helper()

	zr, err := zip.NewReader(bytes.NewReader(art), int64(len(art)))
	if err != nil {
		t.Fatal(err)
	}

	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}

		body, err := io.ReadAll(rc)
		_ = rc.Close()

		if err != nil {
			t.Fatal(err)
		}

		// EVERY FILE NO PROGRAM'S MODE: the Dockerfile gives billet its own.
		if err := os.WriteFile(filepath.Join(dir, f.Name), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func itoa(n uint32) string {
	var b [10]byte

	i := len(b)
	for {
		i--
		b[i] = byte('0' + n%10)
		n /= 10

		if n == 0 {
			return string(b[i:])
		}
	}
}
