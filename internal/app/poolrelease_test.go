package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/releasesource"
	"github.com/junioryono/billet/internal/wirecert"
)

// testPoolRelease is a plane built from a commit: its hosts are held to its version
// alone, and no manifest is asked for.
var testPoolRelease = PoolHostRelease{Version: "v0.0.0-20261205123456-abcdef123456"}

// testPlane is a plane at testPoolRelease.
func testPlane(t *testing.T) *planeRelease {
	t.Helper()
	plane, err := newPlaneRelease(poolBootConfig(), testPoolRelease.Version, slog.Default())
	if err != nil {
		t.Fatalf("a plane at %s: %v", testPoolRelease.Version, err)
	}
	plane.fetched = func(context.Context) (*releasesource.Manifest, string, error) {
		t.Error("a plane built from a commit asked for a release manifest")

		return nil, "", errors.New("no manifest")
	}

	return plane
}

const (
	testAMD64Sum = "1111111111111111111111111111111111111111111111111111111111111111"
	testARM64Sum = "2222222222222222222222222222222222222222222222222222222222222222"
	testDebSum   = "3333333333333333333333333333333333333333333333333333333333333333"
)

// releasePlane is a plane at v0.58.0 whose manifest is what answer says, standing in for
// its fetch and verification, and counts how often it was asked.
func releasePlane(t *testing.T, answer func(tag string) (*releasesource.Manifest, string, error)) (*planeRelease, *atomic.Int32) {
	t.Helper()
	plane, err := newPlaneRelease(poolBootConfig(), "v0.58.0", slog.Default())
	if err != nil {
		t.Fatalf("a plane at v0.58.0: %v", err)
	}
	var asked atomic.Int32
	plane.fetched = func(context.Context) (*releasesource.Manifest, string, error) {
		asked.Add(1)

		return answer(plane.version)
	}

	return plane, &asked
}

func manifestFor(tag string) *releasesource.Manifest {
	v := strings.TrimPrefix(tag, "v")

	return &releasesource.Manifest{Version: tag, Artifacts: []releasesource.Artifact{
		{Name: "billet_" + v + "_linux_amd64.deb", OS: "linux", Arch: "amd64", Kind: releasesource.KindDeb, SHA256: testDebSum},
		{Name: "billet_" + v + "_linux_amd64.tar.gz", OS: "linux", Arch: "amd64", Kind: releasesource.KindArchive,
			SHA256: testAMD64Sum},
		{Name: "billet_" + v + "_linux_arm64.tar.gz", OS: "linux", Arch: "arm64", Kind: releasesource.KindArchive,
			SHA256: testARM64Sum},
	}}
}

// joinedWith runs a boot as a host would, with billet a function that records the
// release its environment exports, and answers it ("unset" for none), the boot's output
// and its error.
func joinedWith(t *testing.T, boot []byte) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "boot.sh")
	if err := forkSafeWriteFile(script, []byte(strings.ReplaceAll(string(boot), "/run/", dir+"/")), 0o700); err != nil {
		t.Fatalf("write the boot: %v", err)
	}
	seen := filepath.Join(dir, "release")
	// A PROGRAM OF ITS OWN, as billet is, so it sees only what the boot exported.
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := forkSafeWriteFile(filepath.Join(bin, "billet"),
		[]byte("#!/bin/sh\nprintf '%s' \"${BILLET_POOL_RELEASE-unset}\" >\"$SEEN\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "bash", script)
	cmd.Env = append(os.Environ(), "SEEN="+seen, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	raw, rerr := os.ReadFile(seen)
	if errors.Is(rerr, os.ErrNotExist) {
		return "", string(out), err
	}
	if rerr != nil {
		t.Fatal(rerr)
	}

	return string(raw), string(out), err
}

// A RELEASE PLANE'S HOST INSTALLS THE ARCHIVE ITS VERIFIED MANIFEST NAMES FOR THE HOST'S
// ARCHITECTURE (#1558): each order's boot exports the plane's release, the archive's
// address and its sha256 to the prelude and its release to the join; the manifest is
// asked for once a process, and each order's log line traces both.
func TestAReleasePlanesHostInstallsTheArchiveItsManifestNames(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := wirecert.LoadOrCreateCA(dir, "dep-1"); err != nil {
		t.Fatal(err)
	}
	cfg := poolBootConfig()
	cfg.Server.IdentityDir = dir
	plane, asked := releasePlane(t, func(tag string) (*releasesource.Manifest, string, error) {
		return manifestFor(tag), "feedface", nil
	})
	var logged strings.Builder
	plane.log = slog.New(slog.NewTextHandler(&logged, nil))
	prelude := `echo "release=$BILLET_POOL_RELEASE url=$BILLET_POOL_URL sha=$BILLET_POOL_SHA256" >&2` + "\n"
	for _, c := range []struct {
		arch      config.Arch
		name, sum string
	}{
		{config.ArchX64, "billet_0.58.0_linux_amd64.tar.gz", testAMD64Sum},
		{config.ArchARM64, "billet_0.58.0_linux_arm64.tar.gz", testARM64Sum},
	} {
		boot, err := poolBootFor(cfg, prelude, plane)(t.Context(), "p01", c.arch, "tok")
		if err != nil {
			t.Fatalf("%s: %v", c.arch, err)
		}
		release, out, err := joinedWith(t, boot)
		if err != nil {
			t.Fatalf("%s: the boot failed: %v\n%s", c.arch, err, out)
		}
		want := "release=v0.58.0 url=https://github.com/billet-dev/billet/releases/download/v0.58.0/" + c.name +
			" sha=" + c.sum
		if !strings.Contains(out, want) {
			t.Errorf("%s: the prelude saw %q, want %q", c.arch, out, want)
		}
		if release != "v0.58.0" {
			t.Errorf("%s: the join saw BILLET_POOL_RELEASE %q, want v0.58.0", c.arch, release)
		}
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("the manifest was asked for %d times for two orders, want once", n)
	}
	for _, want := range []string{"order=p01 arch=x64 release=v0.58.0 manifest_sha256=feedface archive_sha256=" +
		testAMD64Sum + " prelude_sha256=" + fmt.Sprintf("%x", sha256.Sum256([]byte(prelude))), "arch=arm64",
		"archive_sha256=" + testARM64Sum} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the log does not say %q:\n%s", want, logged.String())
		}
	}
}

// A MANIFEST THAT CANNOT BE VERIFIED RENDERS NO BOOT; its failure is answered from memory
// for a minute, so a source that stopped answering holds no step, and asked again after
// it. Another release's manifest is not this plane's.
func TestAReleasePlaneWhoseManifestIsNotVerifiedRendersNoBoot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := wirecert.LoadOrCreateCA(dir, "dep-1"); err != nil {
		t.Fatal(err)
	}
	cfg := poolBootConfig()
	cfg.Server.IdentityDir = dir
	var fail atomic.Bool
	fail.Store(true)
	plane, asked := releasePlane(t, func(tag string) (*releasesource.Manifest, string, error) {
		if fail.Load() {
			return nil, "", errors.New("releasesource: the signature does not verify")
		}

		return manifestFor(tag), "feedface", nil
	})
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	plane.now = func() time.Time { return now }
	boot, err := poolBootFor(cfg, "true", plane)(t.Context(), "p01", config.ArchX64, "tok")
	if err == nil || boot != nil || !strings.Contains(err.Error(), "does not verify") {
		t.Fatalf("an unverified manifest rendered %q, %v", boot, err)
	}
	fail.Store(false)
	now = now.Add(manifestRetryAfter - time.Second)
	if _, _, err := plane.forArch(t.Context(), config.ArchX64); err == nil || asked.Load() != 1 {
		t.Fatalf("within a minute of the failure: %v, asked %d times, want the failure from memory", err, asked.Load())
	}
	now = now.Add(time.Second)
	if _, err := poolBootFor(cfg, "true", plane)(t.Context(), "p02", config.ArchX64, "tok"); err != nil {
		t.Fatalf("the order a minute after a failed fetch: %v", err)
	}
	if n := asked.Load(); n != 2 {
		t.Errorf("the manifest was asked for %d times, want again a minute after its failure", n)
	}

	// A STEP THAT WAS ITSELF CANCELLED SAYS NOTHING OF THE SOURCE: its failure is not
	// remembered, and the next asks at once.
	var once atomic.Bool
	cut, cutAsked := releasePlane(t, func(tag string) (*releasesource.Manifest, string, error) {
		if once.CompareAndSwap(false, true) {
			return nil, "", context.Canceled
		}

		return manifestFor(tag), "feedface", nil
	})
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := cut.forArch(cancelled, config.ArchX64); err == nil {
		t.Fatal("a cancelled step's fetch answered a release")
	}
	if _, _, err := cut.forArch(t.Context(), config.ArchX64); err != nil || cutAsked.Load() != 2 {
		t.Fatalf("after a cancelled step: %v, asked %d times, want asked again at once", err, cutAsked.Load())
	}

	other, _ := releasePlane(t, func(string) (*releasesource.Manifest, string, error) {
		return manifestFor("v0.57.0"), "feedface", nil
	})
	if _, _, err := other.forArch(t.Context(), config.ArchX64); err == nil || !strings.Contains(err.Error(), "v0.57.0") {
		t.Fatalf("another release's manifest answered %v", err)
	}
}

// roundTrip serves the release source's requests from a map of URL to body, recording
// each; a URL it does not hold is a 404.
type roundTrip struct {
	mu     sync.Mutex
	bodies map[string]string
	asked  []string
}

func (r *roundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, req.URL.String())
	body, ok := r.bodies[req.URL.String()]
	status := http.StatusOK
	if !ok {
		status = http.StatusNotFound
	}

	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{},
		Request: req}, nil
}

// A PLANE'S OWN MANIFEST IS HELD TO THE SIGNER A ROLLOUT TRUSTS: through the real fetch, a
// manifest published without its signature is refused, after the signature was asked for,
// and so renders no host's boot.
func TestAPlanesOwnManifestMustBeSigned(t *testing.T) {
	t.Parallel()
	plane, err := newPlaneRelease(poolBootConfig(), "v0.58.0", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	served := &roundTrip{bodies: map[string]string{
		releasesource.ManifestURL(releasesource.DefaultRepo, "v0.58.0"): `{"schema":1,"version":"v0.58.0"}`,
	}}
	plane.client.HTTP = &http.Client{Transport: served}
	if _, _, err := plane.forArch(t.Context(), config.ArchX64); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("an unsigned manifest answered %v", err)
	}
	served.mu.Lock()
	defer served.mu.Unlock()
	if !strings.Contains(strings.Join(served.asked, " "), releasesource.BundleURL(releasesource.DefaultRepo, "v0.58.0")) {
		t.Fatalf("the signature was never asked for: %v", served.asked)
	}
}

// THE POOL ASKS ITS RELEASE BEFORE IT ORDERS: newPool gives the pool a Ready hook that
// resolves the plane's release, so a manifest it cannot verify orders nothing rather than
// being recorded as a source's refusal (internal/pool's tests drive what the pool does
// with the hook's answer).
func TestThePoolAsksItsReleaseBeforeItOrders(t *testing.T) {
	t.Parallel()
	f, err := parser.ParseFile(token.NewFileSet(), "pool.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// THE HOOK, DRIVEN: it answers the plane's could-not-tell, and the boot of the same
	// plane answers it from memory without asking again.
	dir := t.TempDir()
	if _, err := wirecert.LoadOrCreateCA(dir, "dep-1"); err != nil {
		t.Fatal(err)
	}
	cfg := poolBootConfig()
	cfg.Server.IdentityDir = dir
	plane, asked := releasePlane(t, func(string) (*releasesource.Manifest, string, error) {
		return nil, "", errors.New("releasesource: the signature does not verify")
	})
	if err := poolReadyFor(plane)(t.Context(), config.ArchX64); err == nil || !strings.Contains(err.Error(), "does not verify") {
		t.Fatalf("the Ready hook answered %v over an unverified manifest", err)
	}
	if _, err := poolBootFor(cfg, "true", plane)(t.Context(), "p01", config.ArchX64, "tok"); err == nil || asked.Load() != 1 {
		t.Fatalf("the boot after Ready refused: %v, the manifest asked %d times, want once", err, asked.Load())
	}

	// AND newPool WIRES IT: the pool it builds is handed that hook over the plane its boot
	// renders with.
	var ready, boot string
	var handed bool
	ast.Inspect(f, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "newPool" {
			return true
		}
		ast.Inspect(fn.Body, func(m ast.Node) bool {
			switch x := m.(type) {
			case *ast.AssignStmt:
				for i, lhs := range x.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok || i >= len(x.Rhs) {
						continue
					}
					if recv, ok := sel.X.(*ast.Ident); !ok || recv.Name != "terms" {
						continue
					}
					call, ok := x.Rhs[i].(*ast.CallExpr)
					if !ok || len(call.Args) == 0 {
						continue
					}
					fun, ok := call.Fun.(*ast.Ident)
					last, isIdent := call.Args[len(call.Args)-1].(*ast.Ident)
					switch {
					case !ok || !isIdent:
					case sel.Sel.Name == "Ready" && fun.Name == "poolReadyFor":
						ready = last.Name
					case sel.Sel.Name == "Boot" && fun.Name == "poolBootFor":
						boot = last.Name
					}
				}
			case *ast.CallExpr:
				if s, ok := x.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "New" && len(x.Args) > 1 &&
					isIdentNamed(s.X, "pool") {
					if id, ok := x.Args[1].(*ast.Ident); ok && id.Name == "terms" {
						handed = true
					}
				}
			}

			return true
		})

		return false
	})
	if ready == "" || ready != boot || !handed {
		t.Fatalf("newPool's Ready is poolReadyFor(%q) and its Boot poolBootFor(…, %q); handed to pool.New: %t",
			ready, boot, handed)
	}
}

// isIdentNamed says e is the identifier name.
func isIdentNamed(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)

	return ok && id.Name == name
}

// A PLANE BUILT FROM A COMMIT HOLDS ITS HOSTS TO ITS VERSION ALONE: it has no manifest, so
// it asks for none, and its boot exports no archive, leaving the operator's binary to the
// version checks.
func TestAPlaneBuiltFromACommitHoldsItsHostsToItsVersionAlone(t *testing.T) {
	t.Parallel()
	host, digest, err := testPlane(t).forArch(t.Context(), config.ArchARM64)
	if err != nil || host != testPoolRelease || digest != "" {
		t.Fatalf("a commit's plane answered %+v, %q, %v", host, digest, err)
	}
	boot, err := PoolBoot(poolBootConfig(), "true\n", "SHA256:ab", "p01", "tok", host)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(boot), "export BILLET_POOL_URL") ||
		!strings.Contains(string(boot), "\nunset BILLET_POOL_URL BILLET_POOL_SHA256\n") ||
		!strings.Contains(string(boot), "export BILLET_POOL_RELEASE='"+testPoolRelease.Version+"'") {
		t.Fatalf("a commit's plane rendered:\n%s", boot)
	}
}

// A PLANE THAT NAMES NO ONE BUILD ORDERS NO HOST: two binaries reporting "(devel)" may be
// any two builds, so no host could be held to it, and the pool is refused at its start,
// by the plane's own check.
func TestAPlaneThatNamesNoOneBuildOrdersNoHost(t *testing.T) {
	t.Parallel()
	prelude := filepath.Join(t.TempDir(), "prelude.sh")
	if err := os.WriteFile(prelude, []byte("true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := poolBootConfig()
	cfg.Server.Pool.BootPrelude = prelude
	for _, v := range []string{"(devel)", "(unknown)", "", "v0.0.0-20261205123456-abcdef123456+dirty", "0.58.0"} {
		if _, _, err := newPool(cfg, nil, "dep", nil, v); err == nil ||
			!strings.Contains(err.Error(), "no pool host could be held to its build") {
			t.Errorf("a plane at %q answered %v", v, err)
		}
	}
	for _, v := range []string{"v0.58.0", testPoolRelease.Version} {
		if _, _, err := newPool(cfg, nil, "dep", nil, v); err != nil {
			t.Errorf("a plane at %q: %v", v, err)
		}
	}
}

// A BOOT HOLDING A HOST TO NOTHING IS REFUSED: no release, one naming no one build, an
// archive without its digest or the reverse, an archive not over https or holding what
// would end its quoted word or its line, a digest that is not one.
func TestABootHoldingAHostToNothingIsRefused(t *testing.T) {
	t.Parallel()
	url := "https://github.com/billet-dev/billet/releases/download/v0.58.0/billet_0.58.0_linux_amd64.tar.gz"
	for name, h := range map[string]PoolHostRelease{
		"no release":         {},
		"a devel release":    {Version: "(devel)"},
		"no digest":          {Version: "v0.58.0", URL: url},
		"no archive":         {Version: "v0.58.0", SHA256: testAMD64Sum},
		"plain http":         {Version: "v0.58.0", URL: "http" + strings.TrimPrefix(url, "https"), SHA256: testAMD64Sum},
		"a quote":            {Version: "v0.58.0", URL: url + "'x", SHA256: testAMD64Sum},
		"a newline":          {Version: "v0.58.0", URL: url + "\nx", SHA256: testAMD64Sum},
		"a NUL":              {Version: "v0.58.0", URL: url + "\x00", SHA256: testAMD64Sum},
		"a space":            {Version: "v0.58.0", URL: url + " x", SHA256: testAMD64Sum},
		"a digest too short": {Version: "v0.58.0", URL: url, SHA256: testAMD64Sum[1:]},
		"a digest in capitals": {Version: "v0.58.0", URL: url,
			SHA256: strings.ToUpper("abcdef") + testAMD64Sum[6:]},
	} {
		if _, err := PoolBoot(poolBootConfig(), "true\n", "fp", "p01", "tok", h); err == nil {
			t.Errorf("%s: a boot was rendered", name)
		}
	}
	if _, err := PoolBoot(poolBootConfig(), "true\n", "fp", "p01", "tok",
		PoolHostRelease{Version: "v0.58.0", URL: url, SHA256: testAMD64Sum}); err != nil {
		t.Errorf("a release's archive: %v", err)
	}
}

// A PRELUDE THAT DOES NOT DECODE STOPS THE BOOT BEFORE THE JOIN: base64 that is not, and
// base64 of what is not gzip, each fail the decoding pipeline under the boot's pipefail,
// so the join never runs and nothing of the prelude is run.
func TestAPreludeThatDoesNotDecodeStopsTheBoot(t *testing.T) {
	t.Parallel()
	boot, err := PoolBoot(poolBootConfig(), "echo prelude-ran >&2\n", "fp", "p01", "tok", testPoolRelease)
	if err != nil {
		t.Fatal(err)
	}
	text := string(boot)
	start := strings.Index(text, "'"+preludeEnd+"' | gunzip")
	start += strings.IndexByte(text[start:], '\n') + 1
	end := strings.Index(text[start:], preludeEnd+"\n") + start
	for name, packed := range map[string]string{
		"not base64": "!!!!not base64!!!!\n",
		"not gzip":   "bm90IGd6aXAK\n",
		"cut short":  text[start:start+(end-start)/2] + "\n",
		// WHOLE GZIP, THEN BASE64 THAT IS NOT: gunzip succeeds and base64 fails, which only
		// the boot's pipefail stops.
		"garbage after": text[start:end] + "!!!!\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			broken := []byte(text[:start] + packed + text[end:])
			release, out, err := joinedWith(t, broken)
			if err == nil || release != "" || strings.Contains(out, "prelude-ran") {
				t.Fatalf("a boot whose prelude did not decode: %v, the join saw %q:\n%s", err, release, out)
			}
		})
	}
}

// A RELEASE PLANE'S BOOT IS MEASURED AT ITS START WITH AN ARCHIVE'S ADDRESS AND DIGEST: a
// prelude that fits only without them is refused before any order, not once per order.
func TestAReleasePlanesBootIsMeasuredWithItsArchive(t *testing.T) {
	t.Parallel()
	plane, _ := releasePlane(t, func(string) (*releasesource.Manifest, string, error) {
		return nil, "", errors.New("not asked")
	})
	sent := func(n int, host PoolHostRelease) int {
		boot, err := renderPoolBoot(poolBootConfig(), incompressible(n), "SHA256:"+strings.Repeat("a", 64),
			"p000000000000", tokenStandIn, host)
		if err != nil {
			t.Fatal(err)
		}

		return len(boot)
	}
	// THE LARGEST PRELUDE THAT FITS WITHOUT THE ARCHIVE, by bisection over its length.
	bare := PoolHostRelease{Version: "v0.58.0"}
	lo, hi := 0, 4*maxBootPayload
	for hi-lo > 1 {
		if mid := (lo + hi) / 2; sent(mid, bare) <= maxBootPayload {
			lo = mid
		} else {
			hi = mid
		}
	}
	if sent(lo, plane.standIn()) <= maxBootPayload {
		t.Fatalf("a prelude that fits without the archive fits with it too: the stand-in adds nothing")
	}
	prelude := filepath.Join(t.TempDir(), "prelude.sh")
	if err := os.WriteFile(prelude, []byte(incompressible(lo)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := poolBootConfig()
	cfg.Server.Pool.BootPrelude = prelude
	if _, _, err := newPool(cfg, nil, "dep", nil, "v0.58.0"); err == nil || !strings.Contains(err.Error(), "boot_prelude") {
		t.Fatalf("a prelude with no room for the archive answered %v", err)
	}
}
