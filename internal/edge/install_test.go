package edge

import (
	"bytes"
	"encoding/json"
	"image/png"
	"io/fs"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

// WHAT INSTALLS THE APP IS SERVED TO ANYONE, EXACTLY THOSE FILES (#519): its manifest and icons, byte for
// byte as the export holds them, signed in or not, with nothing else under the prefix, and nothing of the
// app's page or its other files reachable through it.
func TestTheInstallFilesAreServedToAnyoneAndNothingElse(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)

	// THE FIVE APPROVED FILES, pinned here and never read from the route's own map, so a sixth added to
	// both the export and the map fails: the manifest, its icons and the push worker (#519, ADR-063).
	approved := map[string]string{
		"manifest.webmanifest": "application/manifest+json",
		"icon-192.png":         "image/png",
		"icon-512.png":         "image/png",
		"apple-touch-icon.png": "image/png",
		"push-worker.js":       "text/javascript; charset=utf-8",
	}
	// EACH UNDER THE EDGE'S BASELINE POLICY, but the push worker, which runs under its own: it asks the edge
	// whose browser it is and names its notification's icon, and nothing else.
	policies := map[string]string{"push-worker.js": "default-src 'none'; connect-src 'self'; img-src 'self'"}
	if len(installFiles) != len(approved) {
		t.Errorf("the route serves %d names, %d approved", len(installFiles), len(approved))
	}

	for name, kind := range approved {
		want, err := fs.ReadFile(appFS(t), "install/"+name)
		if err != nil {
			t.Fatalf("the export holds no %s: %v", name, err)
		}

		rec := r.do(http.MethodGet, appInstall+name, nil)
		policy, ok := policies[name]
		if !ok {
			policy = "default-src 'none'; frame-ancestors 'none'; base-uri 'none'"
		}
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), want) || rec.Header().Get("Content-Type") != kind ||
			rec.Header().Get("Content-Security-Policy") != policy {
			t.Errorf("%s signed out: %d %s", name, rec.Code, rec.Header())
		}
	}

	// HEAD OF AN UNKNOWN NAME IS 404 TOO, never a method's refusal that says the path exists.
	if rec := r.do(http.MethodHead, appInstall+"missing.png", nil); rec.Code != http.StatusNotFound {
		t.Errorf("HEAD of an unknown name: %d, want 404", rec.Code)
	}

	for _, p := range []string{
		appInstall + "none.png", appInstall + "index.html", appInstall + "..%2findex.html", appInstall,
		appInstall + "billet/theme.css", appInstall + "manifest.webmanifest/x",
	} {
		if rec := r.do(http.MethodGet, p, nil); rec.Code != http.StatusNotFound || isAppPage(rec) {
			t.Errorf("%s: %d, want 404", p, rec.Code)
		}
	}

	// THE EXPORT HOLDS EXACTLY THESE UNDER THE PREFIX, nothing the route would not serve.
	entries, err := fs.ReadDir(appFS(t), "install")
	if err != nil {
		t.Fatal(err)
	}
	var held []string
	for _, e := range entries {
		held = append(held, e.Name())
	}
	var served []string
	for name := range installFiles {
		served = append(served, name)
	}
	slices.Sort(held)
	slices.Sort(served)
	if !slices.Equal(held, served) {
		t.Errorf("the export holds %v under install/, the route serves %v", held, served)
	}
}

// THE MANIFEST INSTALLS THE APP AT ITS ROOT, STANDING ALONE, WITH ICONS IT CAN FETCH: each icon one the
// install route serves, a PNG of the size it says; and the page links it and the touch icon, under a
// policy that admits the manifest.
func TestTheManifestInstallsTheApp(t *testing.T) {
	t.Parallel()

	raw, err := fs.ReadFile(appFS(t), "install/manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Name       string `json:"name"`
		ID         string `json:"id"`
		StartURL   string `json:"start_url"`
		Scope      string `json:"scope"`
		Display    string `json:"display"`
		ThemeColor string `json:"theme_color"`
		Icons      []struct {
			Src     string `json:"src"`
			Sizes   string `json:"sizes"`
			Type    string `json:"type"`
			Purpose string `json:"purpose"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("the manifest is not JSON: %v", err)
	}
	if m.ID != "/" || m.StartURL != "/" || m.Scope != "/" || m.Display != "standalone" || m.Name != "billet" {
		t.Errorf("the manifest does not install the app at its root standing alone: %s", raw)
	}

	// A 192 AND A 512, distinct, each any and maskable, as Chromium's and Firefox's install criteria want.
	sizes := map[string]bool{}
	for _, icon := range m.Icons {
		sizes[icon.Sizes] = true
		if icon.Purpose != "any maskable" {
			t.Errorf("icon %s is for %q, want any maskable", icon.Src, icon.Purpose)
		}
	}
	if !sizes["192x192"] || !sizes["512x512"] {
		t.Errorf("the manifest's icons are %v, want a 192 and a 512", sizes)
	}

	for _, icon := range m.Icons {
		name, ok := strings.CutPrefix(icon.Src, appInstall)
		if !ok || installFiles[name] != "image/png" || icon.Type != "image/png" {
			t.Errorf("icon %s is not one the install route serves as a PNG", icon.Src)

			continue
		}
		body, err := fs.ReadFile(appFS(t), "install/"+name)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if b := img.Bounds(); icon.Sizes != strconv.Itoa(b.Dx())+"x"+strconv.Itoa(b.Dy()) {
			t.Errorf("%s says %s and is %dx%d", name, icon.Sizes, b.Dx(), b.Dy())
		}
	}

	// THE TOUCH ICON IS iOS'S 180, on its own.
	touch, err := fs.ReadFile(appFS(t), "install/apple-touch-icon.png")
	if err != nil {
		t.Fatal(err)
	}
	if img, err := png.Decode(bytes.NewReader(touch)); err != nil || img.Bounds().Dx() != 180 || img.Bounds().Dy() != 180 {
		t.Errorf("the touch icon is not a 180 PNG: %v", err)
	}

	page, err := fs.ReadFile(appFS(t), "index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{
		`<link rel="manifest" href="/install/manifest.webmanifest" crossorigin="use-credentials">`,
		`<link rel="apple-touch-icon" href="/install/apple-touch-icon.png">`,
		`<meta name="theme-color" content="` + m.ThemeColor + `">`,
	} {
		if !bytes.Contains(page, []byte(link)) {
			t.Errorf("the page does not say %s", link)
		}
	}

	// THE POLICY ADMITS ITS OWN MANIFEST AND NOTHING ELSE'S, as a directive of its own.
	var manifestSrc []string
	for _, directive := range strings.Split(appPolicy, ";") {
		if fields := strings.Fields(directive); len(fields) > 0 && fields[0] == "manifest-src" {
			manifestSrc = fields
		}
	}
	if !slices.Equal(manifestSrc, []string{"manifest-src", "'self'"}) {
		t.Errorf("the app's policy's manifest-src is %v, want exactly 'self'", manifestSrc)
	}
}

// A FILE THE EXPORT HOLDS UNDER THE PREFIX THAT IS NOT APPROVED IS NEVER SERVED: the allowlist decides,
// whatever the export holds.
func TestAnUnapprovedInstallFileIsNotServed(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	r.srv.app.files = fstest.MapFS{
		"install/extra.png":    {Data: []byte("not approved")},
		"install/icon-192.png": {Data: []byte("approved")},
	}

	if rec := r.do(http.MethodGet, appInstall+"extra.png", nil); rec.Code != http.StatusNotFound ||
		bytes.Contains(rec.Body.Bytes(), []byte("not approved")) {
		t.Errorf("an unapproved file the export holds: %d %q, want 404", rec.Code, rec.Body.String())
	}
	if rec := r.do(http.MethodGet, appInstall+"icon-192.png", nil); rec.Code != http.StatusOK ||
		rec.Body.String() != "approved" {
		t.Errorf("an approved file: %d %q, want 200 with the fixture's bytes", rec.Code, rec.Body.String())
	}
}
