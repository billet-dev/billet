package webapp

import (
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func TestTheRouterIsReadByItsGrammar(t *testing.T) {
	t.Parallel()

	file := func() *fstest.MapFile { return &fstest.MapFile{Data: []byte("x")} }

	got, err := routesOf(fstest.MapFS{
		"_layout.tsx":                 file(),
		"+not-found.tsx":              file(),
		"index.tsx":                   file(),
		"account.tsx":                 file(),
		"(tabs)/workspaces/index.tsx": file(),
		"(tabs)/workspaces/[id].tsx":  file(),
		"schedules/[id]/runs.tsx":     file(),
		"schedules/_layout.tsx":       file(),
	})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"/", "/account", "/schedules/{id}/runs", "/workspaces", "/workspaces/{id}"}
	if !slices.Equal(got, want) {
		t.Fatalf("routes %q, want %q", got, want)
	}
}

// A ROUTE THE GRAMMAR DOES NOT READ REFUSES THE WHOLE APP: a catch-all would answer every path
// below it, an edge route's among them, and a name it guessed at would serve the app where the
// router answers nothing.
func TestARouteTheGrammarDoesNotReadIsRefused(t *testing.T) {
	t.Parallel()

	for name, extra := range map[string]string{
		"a catch-all":              "[...rest].tsx",
		"an optional catch-all":    "docs/[[...rest]].tsx",
		"another + route":          "+html.tsx",
		"an API route":             "hello+api.ts",
		"a file that is no screen": "helpers.ts",
		"an upper-case segment":    "Account.tsx",
		"a dotted segment":         "a.b.tsx",
		"a private file":           "_private.tsx",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := routesOf(fstest.MapFS{
				"index.tsx": &fstest.MapFile{Data: []byte("x")},
				extra:       &fstest.MapFile{Data: []byte("x")},
			})
			if err == nil || !strings.Contains(err.Error(), "webapp:") {
				t.Fatalf("%s: %v, want a refusal", extra, err)
			}
		})
	}
}

func TestTwoFilesAnsweringOnePathAreRefused(t *testing.T) {
	t.Parallel()

	_, err := routesOf(fstest.MapFS{
		"index.tsx":       &fstest.MapFile{Data: []byte("x")},
		"account.tsx":     &fstest.MapFile{Data: []byte("x")},
		"(g)/account.tsx": &fstest.MapFile{Data: []byte("x")},
	})
	if err == nil || !strings.Contains(err.Error(), "two of the router's files answer /account") {
		t.Fatalf("%v, want two files answering /account refused", err)
	}
}

// A ROUTE THAT BEGINS WITH A VARIABLE, OR NAMES ONE TWICE, OR ANSWERS WHAT ANOTHER DOES BY
// ANOTHER VARIABLE'S NAME, IS REFUSED: the first would answer the edge's own paths of its depth,
// and the mux panics on the others at the edge's start.
func TestARouteTheMuxCouldNotTellApartIsRefused(t *testing.T) {
	t.Parallel()

	for name, files := range map[string][]string{
		"a variable first":            {"[id].tsx"},
		"a variable first in a group": {"(g)/[id].tsx"},
		"two variables first":         {"[a]/[b].tsx"},
		"one variable twice":          {"x/[id]/y/[id].tsx"},
		"one route by two names":      {"workspaces/[id].tsx", "workspaces/[name].tsx"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tree := fstest.MapFS{"index.tsx": &fstest.MapFile{Data: []byte("x")}}
			for _, f := range files {
				tree[f] = &fstest.MapFile{Data: []byte("x")}
			}

			if _, err := routesOf(tree); err == nil || !strings.Contains(err.Error(), "webapp:") {
				t.Fatalf("%q: %v, want a refusal", files, err)
			}
		})
	}
}

// A DOT-FILE IN THE ROUTER IS NO SCREEN: a Finder's .DS_Store, which git ignores and the embed
// takes, leaves the app served.
func TestADotFileInTheRouterIsNoRoute(t *testing.T) {
	t.Parallel()

	got, err := routesOf(fstest.MapFS{
		"index.tsx":           &fstest.MapFile{Data: []byte("x")},
		".DS_Store":           &fstest.MapFile{Data: []byte("x")},
		"workspaces/.x.swp":   &fstest.MapFile{Data: []byte("x")},
		".hidden/account.tsx": &fstest.MapFile{Data: []byte("x")},
	})
	if err != nil || !slices.Equal(got, []string{"/"}) {
		t.Fatalf("routes %q, %v; want / alone", got, err)
	}
}

func TestARouterWithNoRootIsRefused(t *testing.T) {
	t.Parallel()

	_, err := routesOf(fstest.MapFS{"account.tsx": &fstest.MapFile{Data: []byte("x")}})
	if err == nil || !strings.Contains(err.Error(), "answers no /") {
		t.Fatalf("%v, want a router with no / refused", err)
	}
}

// THE APP THE BINARY CARRIES READS: its router, and an export whose page loads only files the
// export holds, from the prefixes the edge serves them under (its bundles and assets, and what installs
// it, #519), and nothing inline.
func TestTheEmbeddedAppReads(t *testing.T) {
	t.Parallel()

	routes, err := Routes()
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(routes, "/") || !slices.Contains(routes, "/account") {
		t.Fatalf("the embedded router answers %q", routes)
	}

	page, err := fs.ReadFile(mustFiles(t), "index.html")
	if err != nil {
		t.Fatalf("the export holds no index.html: %v", err)
	}

	refs := regexp.MustCompile(`(?:src|href)="([^"]*)"`).FindAllStringSubmatch(string(page), -1)
	if !regexp.MustCompile(`<script src="/_expo/[^"]+\.js"`).Match(page) ||
		!regexp.MustCompile(`<link rel="stylesheet" href="/assets/[^"]+\.css"`).Match(page) {
		t.Fatalf("the page loads no bundle or no stylesheet:\n%s", page)
	}

	for _, ref := range refs {
		p := ref[1]
		if !strings.HasPrefix(p, "/_expo/") && !strings.HasPrefix(p, "/assets/") && !strings.HasPrefix(p, "/install/") {
			t.Errorf("the page loads %s, outside /_expo/, /assets/ and /install/", p)

			continue
		}

		if _, err := fs.Stat(mustFiles(t), strings.TrimPrefix(p, "/")); err != nil {
			t.Errorf("the page loads %s, which the export does not hold: %v", p, err)
		}
	}

	// EVERY SCRIPT IS ONE OF THE EXPORT'S FILES: the bundle's, and the appearance applied before
	// the first paint (public/assets/billet/appearance.js).
	if n := strings.Count(string(page), "<script"); n != strings.Count(string(page), `<script src="/_expo/`)+
		strings.Count(string(page), `<script src="/assets/`) {
		t.Errorf("the page holds a script that is not one of the export's files:\n%s", page)
	}

	if strings.Contains(string(page), "<style") || strings.Contains(string(page), "style=") {
		t.Errorf("the page holds an inline style, which the app's policy refuses:\n%s", page)
	}
}

func mustFiles(t *testing.T) fs.FS {
	t.Helper()

	files, err := Files()
	if err != nil {
		t.Fatal(err)
	}

	return files
}
