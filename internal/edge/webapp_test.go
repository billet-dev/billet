package edge

import (
	"bytes"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"

	webapp "github.com/junioryono/billet/app"
)

// appFS is the export the binary carries.
func appFS(t *testing.T) fs.FS {
	t.Helper()

	files, err := webapp.Files()
	if err != nil {
		t.Fatal(err)
	}

	return files
}

// appPathOf is a path the app's route rt answers: each variable segment given a value.
func appPathOf(rt string) string {
	return regexp.MustCompile(`\{[a-zA-Z0-9]+\}`).ReplaceAllString(rt, "ws-1")
}

// appFiles is every file of the export the edge serves, by its path at the origin.
func appFiles(t *testing.T) []string {
	t.Helper()

	var out []string

	err := fs.WalkDir(appFS(t), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		if strings.HasPrefix("/"+p, appBundles) || strings.HasPrefix("/"+p, appAssets) {
			out = append(out, "/"+p)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if !slices.ContainsFunc(out, func(p string) bool { return strings.HasPrefix(p, appBundles) }) {
		t.Fatalf("the export holds no bundle under %s: %q", appBundles, out)
	}

	return out
}

// EVERY ONE OF THE APP'S ROUTES IS ITS PAGE TO A SIGNED-IN BROWSER, AND SENDS ONE SIGNED OUT TO
// SIGN IN AND BACK (#519): to its one way, or offered each, each bringing it back to the path
// it asked for, a path alone; a program is answered the API's 401, never sent anywhere.
func TestEveryAppRouteIsItsPageOrASignIn(t *testing.T) {
	t.Parallel()

	one := githubOnlyRig(t)
	several := newRig(t, nil)
	b := one.signIn()

	if len(one.srv.app.routes) < 2 {
		t.Fatalf("the app answers %q", one.srv.app.routes)
	}

	for _, rt := range one.srv.app.routes {
		p := appPathOf(rt)

		if rec := one.do(http.MethodGet, p, func(req *http.Request) { navigate(req); b.send(req) }); rec.Code !=
			http.StatusOK || !isAppPage(rec) || rec.Header().Get("Content-Security-Policy") != appPolicy {
			t.Errorf("%s signed in: %d %s", p, rec.Code, rec.Header().Get("Content-Security-Policy"))
		}

		want := "/auth/github/start"
		if p != "/" {
			want += "?" + url.Values{"return": {p + "?tab=1"}}.Encode()
		}

		if rec := one.do(http.MethodGet, p+"?tab=1", navigate); p != "/" &&
			(rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want) {
			t.Errorf("%s signed out: %d to %q, want 303 to %q", p, rec.Code, rec.Header().Get("Location"), want)
		}

		rec := several.do(http.MethodGet, p+"?tab=1", navigate)
		if p != "/" && (rec.Code != http.StatusOK ||
			!strings.Contains(rec.Body.String(), `href="/auth/oidc/corp/start?return=`+url.QueryEscape(p+"?tab=1")+`"`)) {
			t.Errorf("%s signed out, several ways: %d %s", p, rec.Code, rec.Body)
		}

		if rec := one.do(http.MethodGet, p, func(req *http.Request) { req.Header.Set("Accept", "application/json") }); rec.Code !=
			http.StatusUnauthorized || !strings.Contains(rec.Header().Get("Content-Type"), "json") {
			t.Errorf("%s to a program: %d %s, want the API's 401", p, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
}

// THE APP ANSWERS ONLY ITS ROUTER'S PATHS: a path beside one, below one, or that names one of
// its files is no page of the app, signed in or not.
func TestAPathTheRouterDoesNotNameIsNeverTheApp(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()

	for _, p := range []string{"/accountx", "/account/more", "/index.html", "/nowhere", "/_expo", "/assets"} {
		if rec := r.do(http.MethodGet, p, func(req *http.Request) { navigate(req); b.send(req) }); rec.Code ==
			http.StatusOK || isAppPage(rec) {
			t.Errorf("%s signed in: %d, the app's page %t", p, rec.Code, isAppPage(rec))
		}
	}
}

// THE APP'S FILES ARE SERVED BYTE FOR BYTE, BY THEIR KIND, TO A SIGNED-IN BROWSER ALONE (#519):
// signed out, a file is the API's 401 and none of its bytes; a bearer token is refused there;
// and a path under either prefix that names no file is a 404, never the page.
func TestTheAppsFilesAreServedToASignedInBrowserAlone(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()

	for _, p := range appFiles(t) {
		want, err := fs.ReadFile(appFS(t), strings.TrimPrefix(p, "/"))
		if err != nil {
			t.Fatal(err)
		}

		rec := r.do(http.MethodGet, p, b.send)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), want) ||
			rec.Header().Get("Content-Type") != appTypes[path.Ext(p)] ||
			rec.Header().Get("Content-Security-Policy") != appPolicy || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s signed in: %d %s", p, rec.Code, rec.Header())
		}

		out := r.do(http.MethodGet, p, nil)
		if out.Code != http.StatusUnauthorized || bytes.Contains(out.Body.Bytes(), want) ||
			!strings.Contains(out.Header().Get("Content-Type"), "json") || out.Header().Get("Location") != "" {
			t.Errorf("%s signed out: %d %s", p, out.Code, out.Header())
		}

		bearer := r.do(http.MethodGet, p, func(req *http.Request) { b.send(req); req.Header.Set("Authorization", "Bearer x") })
		if bearer.Code != http.StatusBadRequest || bytes.Contains(bearer.Body.Bytes(), want) {
			t.Errorf("%s with a bearer token: %d", p, bearer.Code)
		}
	}

	for _, p := range []string{
		appBundles + "static/js/web/none.js", appBundles + "index.html", appAssets + "none.png",
		appAssets + "billet/reset.txt", appBundles + "static", appBundles,
	} {
		if rec := r.do(http.MethodGet, p, func(req *http.Request) { navigate(req); b.send(req) }); rec.Code !=
			http.StatusNotFound || isAppPage(rec) {
			t.Errorf("%s: %d, want 404", p, rec.Code)
		}
	}
}

// EVERY FILE THE EXPORT HOLDS IS ONE THE EDGE SERVES, OR ITS PAGE: a file of a kind appTypes does
// not name, or outside the two prefixes, would be a file the app asks for and never gets.
func TestEveryFileOfTheExportIsServed(t *testing.T) {
	t.Parallel()

	err := fs.WalkDir(appFS(t), ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir(), p == "index.html", p == "metadata.json":
			return nil
		case !strings.HasPrefix("/"+p, appBundles) && !strings.HasPrefix("/"+p, appAssets):
			t.Errorf("the export holds %s, outside %s and %s", p, appBundles, appAssets)
		case appTypes[path.Ext(p)] == "":
			t.Errorf("the export holds %s, of a kind the edge does not serve", p)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// NO ROUTE OF THE APP IS UNDER ONE OF THE EDGE'S (#519): the edge's own routes always win and
// stay as they are, so an app whose router named one is refused whole when the edge is built.
func TestAnAppRouteUnderAnEdgeRouteIsRefused(t *testing.T) {
	t.Parallel()

	files := appFS(t)

	for _, rt := range []string{"/api", "/api/v1/workspaces", "/auth/x", "/oauth", "/mcp", "/.well-known/x",
		"/previews/{id}", "/browser/x", "/healthz", "/_expo", "/assets/{id}"} {
		if _, err := loadApp(files, []string{"/", rt}); err == nil || !strings.Contains(err.Error(), "is the edge's") {
			t.Errorf("an app route %s: %v, want it refused", rt, err)
		}
	}

	if _, err := loadApp(files, []string{"/", "/workspaces", "/workspaces/{id}"}); err != nil {
		t.Errorf("the app's own routes: %v", err)
	}

	// THE EDGE'S FIRST SEGMENTS ARE READ FROM ITS ROUTE TABLE, whatever its options.
	for _, want := range []string{"api", "auth", "oauth", "mcp", ".well-known", "previews", "browser", "healthz", "_expo",
		"assets"} {
		if !slices.Contains(edgeSegments(), want) {
			t.Errorf("the edge's segments %q lack %s", edgeSegments(), want)
		}
	}
}
