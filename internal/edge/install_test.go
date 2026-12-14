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
)

// WHAT INSTALLS THE APP IS SERVED TO ANYONE, EXACTLY THOSE FILES (#519): its manifest and icons, byte for
// byte as the export holds them, signed in or not, with nothing else under the prefix, and nothing of the
// app's page or its other files reachable through it.
func TestTheInstallFilesAreServedToAnyoneAndNothingElse(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)

	for name, kind := range installFiles {
		want, err := fs.ReadFile(appFS(t), "install/"+name)
		if err != nil {
			t.Fatalf("the export holds no %s: %v", name, err)
		}

		rec := r.do(http.MethodGet, appInstall+name, nil)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), want) || rec.Header().Get("Content-Type") != kind {
			t.Errorf("%s signed out: %d %s", name, rec.Code, rec.Header())
		}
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
		Name     string `json:"name"`
		StartURL string `json:"start_url"`
		Scope    string `json:"scope"`
		Display  string `json:"display"`
		Icons    []struct {
			Src   string `json:"src"`
			Sizes string `json:"sizes"`
			Type  string `json:"type"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("the manifest is not JSON: %v", err)
	}
	if m.StartURL != "/" || m.Scope != "/" || m.Display != "standalone" || m.Name != "billet" || len(m.Icons) < 2 {
		t.Errorf("the manifest does not install the app at its root standing alone: %s", raw)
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

	page, err := fs.ReadFile(appFS(t), "index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{`<link rel="manifest" href="/install/manifest.webmanifest">`,
		`<link rel="apple-touch-icon" href="/install/apple-touch-icon.png">`} {
		if !bytes.Contains(page, []byte(link)) {
			t.Errorf("the page does not link %s", link)
		}
	}
	if !strings.Contains(appPolicy, "manifest-src 'self'") {
		t.Errorf("the app's policy does not admit its manifest: %s", appPolicy)
	}
}
