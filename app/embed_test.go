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
		"src/app/_layout.tsx":                 file(),
		"src/app/+not-found.tsx":              file(),
		"src/app/index.tsx":                   file(),
		"src/app/account.tsx":                 file(),
		"src/app/(tabs)/workspaces/index.tsx": file(),
		"src/app/(tabs)/workspaces/[id].tsx":  file(),
		"src/app/schedules/[id]/runs.tsx":     file(),
		"src/app/schedules/_layout.tsx":       file(),
	}, "src/app")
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
		"a catch-all":              "src/app/[...rest].tsx",
		"an optional catch-all":    "src/app/docs/[[...rest]].tsx",
		"another + route":          "src/app/+html.tsx",
		"an API route":             "src/app/hello+api.ts",
		"a file that is no screen": "src/app/helpers.ts",
		"an upper-case segment":    "src/app/Account.tsx",
		"a dotted segment":         "src/app/a.b.tsx",
		"a private file":           "src/app/_private.tsx",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := routesOf(fstest.MapFS{
				"src/app/index.tsx": &fstest.MapFile{Data: []byte("x")},
				extra:               &fstest.MapFile{Data: []byte("x")},
			}, "src/app")
			if err == nil || !strings.Contains(err.Error(), "webapp:") {
				t.Fatalf("%s: %v, want a refusal", extra, err)
			}
		})
	}
}

func TestTwoFilesAnsweringOnePathAreRefused(t *testing.T) {
	t.Parallel()

	_, err := routesOf(fstest.MapFS{
		"src/app/index.tsx":       &fstest.MapFile{Data: []byte("x")},
		"src/app/account.tsx":     &fstest.MapFile{Data: []byte("x")},
		"src/app/(g)/account.tsx": &fstest.MapFile{Data: []byte("x")},
	}, "src/app")
	if err == nil || !strings.Contains(err.Error(), "two of the router's files answer /account") {
		t.Fatalf("%v, want two files answering /account refused", err)
	}
}

func TestARouterWithNoRootIsRefused(t *testing.T) {
	t.Parallel()

	_, err := routesOf(fstest.MapFS{"src/app/account.tsx": &fstest.MapFile{Data: []byte("x")}}, "src/app")
	if err == nil || !strings.Contains(err.Error(), "answers no /") {
		t.Fatalf("%v, want a router with no / refused", err)
	}
}

// THE APP THE BINARY CARRIES READS: its router, and an export whose page loads only files the
// export holds, from the two prefixes the edge serves them under, and nothing inline.
func TestTheEmbeddedAppReads(t *testing.T) {
	t.Parallel()

	routes, err := Routes()
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(routes, "/") || !slices.Contains(routes, "/account") {
		t.Fatalf("the embedded router answers %q", routes)
	}

	page, err := fs.ReadFile(Files(), "index.html")
	if err != nil {
		t.Fatalf("the export holds no index.html: %v", err)
	}

	refs := regexp.MustCompile(`(?:src|href)="([^"]*)"`).FindAllStringSubmatch(string(page), -1)
	if len(refs) < 2 {
		t.Fatalf("the page loads %d files, want its bundle and its stylesheet:\n%s", len(refs), page)
	}

	for _, ref := range refs {
		p := ref[1]
		if !strings.HasPrefix(p, "/_expo/") && !strings.HasPrefix(p, "/assets/") {
			t.Errorf("the page loads %s, outside /_expo/ and /assets/", p)

			continue
		}

		if _, err := fs.Stat(Files(), strings.TrimPrefix(p, "/")); err != nil {
			t.Errorf("the page loads %s, which the export does not hold: %v", p, err)
		}
	}

	if n := strings.Count(string(page), "<script"); n != strings.Count(string(page), `<script src="/_expo/`) {
		t.Errorf("the page holds a script that is not one of the export's files:\n%s", page)
	}

	if strings.Contains(string(page), "<style") || strings.Contains(string(page), "style=") {
		t.Errorf("the page holds an inline style, which the app's policy refuses:\n%s", page)
	}
}
