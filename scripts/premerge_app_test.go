package scripts_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// fakeNodePin pins the fixture's Node to v99.0.0, a version no host's Node is, so what verify
// sees on its PATH at that version can only be the Node this gate installed, never one the run
// inherited (premerge.sh runs these tests with the real pin on its PATH). The pin's file is one
// the app is built from, so the change also selects the app's gate.
func fakeNodePin(t *testing.T, root string) string {
	t.Helper()

	path := filepath.Join(root, ".github", "tool-versions.env")

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	pinned := regexp.MustCompile(`(?m)^NODE_VERSION=.*$`)
	if !pinned.Match(body) {
		t.Fatal("tool-versions.env pins no NODE_VERSION")
	}

	writeExecutable(t, path, pinned.ReplaceAllString(string(body), "NODE_VERSION=v99.0.0"))

	return "v99.0.0"
}

// nodeDist is a releases' directory as nodejs.org lays one out, for this host: version's tarball,
// whose node answers version, and its SHASUMS256.txt, which names sum in place of the tarball's
// own when sum is not empty.
func nodeDist(t *testing.T, version, sum string) string {
	t.Helper()

	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
	if arch == "" {
		t.Skipf("no Node is published for %s", runtime.GOARCH)
	}

	name := "node-" + version + "-" + runtime.GOOS + "-" + arch
	stage := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stage, name, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	writeExecutable(t, filepath.Join(stage, name, "bin", "node"), "#!/bin/sh\necho "+version+"\n")

	dist := t.TempDir()
	dir := filepath.Join(dist, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	tarball := filepath.Join(dir, name+".tar.xz")
	if out, err := exec.CommandContext(t.Context(), "tar", "-cJf", tarball, "-C", stage, name).CombinedOutput(); err != nil {
		t.Skipf("this host's tar cannot write an xz tarball: %v (%s)", err, out)
	}

	if sum == "" {
		body, err := os.ReadFile(tarball)
		if err != nil {
			t.Fatal(err)
		}

		digest := sha256.Sum256(body)
		sum = hex.EncodeToString(digest[:])
	}

	hookWrite(t, dir, "SHASUMS256.txt", strings.Repeat("0", 64)+"  node-"+version+"-other.tar.xz\n"+sum+"  "+name+".tar.xz\n")

	return dist
}

// THE APP'S GATE RUNS WITH ITS PINNED NODE WHEN WHAT IT IS BUILT FROM CHANGED (#1649): the gate
// installs that Node once into a directory of its own, from the official tarball held to its
// SHASUMS256.txt, and hands it to verify-changed.sh with VERIFY_REQUIRE_APP, so the app's check
// cannot pass unrun; a second run takes the Node already installed; a tarball whose sum is not
// the one named is never installed, and the run fails; and a change the app is not built from
// installs nothing.
func TestThePreMergeGateRunsTheAppsGateWithItsPinnedNode(t *testing.T) {
	t.Parallel()

	t.Run("installed once, then taken", func(t *testing.T) {
		t.Parallel()

		root, remote, base := premergeFixture(t)
		appendChange(t, root, "internal/api/openapi.json")

		version := fakeNodePin(t, root)
		dist := nodeDist(t, version, "")
		tools := t.TempDir()
		log := filepath.Join(t.TempDir(), "app.log")

		code, out, _ := runPremerge(t, root, remote, []string{base}, "PREMERGE_NODE_DIST=file://"+dist,
			"PREMERGE_TOOLS="+tools, "APP_LOG="+log)
		if code != 0 || !strings.Contains(out, "installing the app's Node "+version) {
			t.Fatalf("premerge = %d, want 0 having installed Node %s\n%s", code, version, out)
		}

		if body, err := os.ReadFile(log); err != nil || strings.TrimSpace(string(body)) != "node="+version+" require=1" {
			t.Errorf("verify-changed.sh saw %q (%v), want Node %s on its PATH and the app's gate required", body, err,
				version)
		}

		// THE DOWNLOADS GONE, the second run takes what the first installed.
		if err := os.RemoveAll(dist); err != nil {
			t.Fatal(err)
		}

		code, out, _ = runPremerge(t, root, remote, []string{base}, "PREMERGE_NODE_DIST=file://"+dist,
			"PREMERGE_TOOLS="+tools, "APP_LOG="+log)
		if code != 0 || strings.Contains(out, "installing the app's Node") {
			t.Errorf("a second run = %d, want 0 with the Node already installed\n%s", code, out)
		}
	})

	t.Run("a tarball whose sum is not named is never installed", func(t *testing.T) {
		t.Parallel()

		root, remote, base := premergeFixture(t)
		appendChange(t, root, "app/src/api/schema.ts")

		version := fakeNodePin(t, root)
		dist := nodeDist(t, version, strings.Repeat("ab", 32))
		tools := t.TempDir()
		log := filepath.Join(t.TempDir(), "app.log")

		code, out, _ := runPremerge(t, root, remote, []string{base}, "PREMERGE_NODE_DIST=file://"+dist,
			"PREMERGE_TOOLS="+tools, "APP_LOG="+log)
		if code != 1 || !strings.Contains(out, "it is not installed") || !strings.Contains(out, "premerge:   the app's pinned Node") {
			t.Errorf("premerge with a tarball of another sum = %d, want 1 naming the app's pinned Node\n%s", code, out)
		}

		if body, err := os.ReadFile(log); err != nil || strings.Contains(string(body), "node="+version) ||
			!strings.Contains(string(body), "require=1") {
			t.Errorf("verify-changed.sh saw %q (%v), want no pinned Node and the app's gate required", body, err)
		}

		entries, err := os.ReadDir(tools)
		if err != nil {
			t.Fatal(err)
		}

		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "node-") || strings.HasPrefix(e.Name(), ".install.") {
				t.Errorf("a refused tarball left %s in the tools directory", e.Name())
			}
		}
	})

	t.Run("a change the app is not built from installs nothing", func(t *testing.T) {
		t.Parallel()

		root, remote, base := premergeFixture(t)
		appendChange(t, root, "a.txt")

		tools := t.TempDir()

		code, out, _ := runPremerge(t, root, remote, []string{base},
			"PREMERGE_NODE_DIST=file://"+filepath.Join(t.TempDir(), "none"), "PREMERGE_TOOLS="+tools)
		if code != 0 || strings.Contains(out, "installing the app's Node") ||
			!strings.Contains(out, "nothing the app is built from changed") {
			t.Errorf("premerge with no app change = %d, want 0 having installed nothing\n%s", code, out)
		}
	})
}
