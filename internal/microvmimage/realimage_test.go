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

	if runtime.GOOS != "linux" {
		t.Skip("the image is built for linux/amd64 on a Linux host")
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

	art, err := Context(Options{Billet: billet, ChromeAccepted: true})
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	unzip(t, art, dir)

	tag := "billet-test-microvm-image:" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", tag).Run() }) //nolint:noctx,errcheck // cleanup past the test's context

	docker(t, ctx, "build", "--platform", "linux/amd64", "-t", tag, dir)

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

	// THE AGENT, THE CONTAINER'S PID 1, ANSWERS ITS HOOKS: /ready refused here, with no fork to
	// look at on this host, but answered.
	name := "billet-test-microvm-agent-" + itoa(uint32(os.Getpid()))
	docker(t, ctx, "run", "-d", "--name", name, "-p", "127.0.0.1::9000", tag)

	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() }) //nolint:noctx,errcheck // as above

	port := strings.TrimSpace(docker(t, ctx, "port", name, "9000/tcp"))
	if _, _, err := net.SplitHostPort(port); err != nil {
		t.Fatalf("the agent's port: %q", port)
	}

	var status int

	for deadline := time.Now().Add(30 * time.Second); ; {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+port+"/aws/lambda-microvms/runtime/v1/ready", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}

		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			status = resp.StatusCode
			_ = resp.Body.Close()

			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the agent never answered: %v\n%s", err, docker(t, ctx, "logs", name))
		}

		time.Sleep(200 * time.Millisecond)
	}

	if status == http.StatusOK {
		t.Errorf("/ready answered OK on a host with no fork to look at")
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
