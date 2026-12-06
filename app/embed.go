// Package webapp is billet's app (#519) as the binary carries it: its web export, which the
// edge serves, and the file tree of its router, from which the edge derives the one list of
// paths the app answers. The export is built from app/'s sources by scripts/gates/app.sh and
// committed, so a release embeds what the tag says and never runs npm; CI writes it again and
// fails on a byte of difference. Nothing but internal/edge imports this package.
package webapp

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

// The export, and the router's files. all: because both hold names beginning with an
// underscore (_expo, _layout.tsx), which embed would otherwise leave out.
var (
	//go:embed all:dist
	dist embed.FS
	//go:embed all:src/app
	router embed.FS
)

// Files is the export, rooted at its top: index.html, and every file under _expo/ and
// assets/.
func Files() (fs.FS, error) {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		return nil, fmt.Errorf("webapp: the export: %w", err)
	}

	return sub, nil
}

// Routes is the app's client routes as the edge's mux writes a path ("/", "/account",
// "/workspaces/{id}"), read from the router's file tree by Expo Router's grammar, the subset
// of it this app uses: index.tsx is its directory's path, name.tsx a literal segment,
// [name].tsx or a [name] directory a variable one, a (group) directory adds nothing, and
// _layout.tsx and +not-found.tsx are no route. Anything else (a catch-all, another + route, a
// name the grammar does not read) is refused, so the edge serves no app rather than a route
// guessed at.
func Routes() ([]string, error) {
	tree, err := fs.Sub(router, "src/app")
	if err != nil {
		return nil, fmt.Errorf("webapp: the router: %w", err)
	}

	return routesOf(tree)
}

var (
	literal  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	variable = regexp.MustCompile(`^\[([a-z][a-zA-Z0-9]*)\]$`)
	group    = regexp.MustCompile(`^\([a-z0-9-]+\)$`)
)

// routesOf is the routes of a router's file tree, tree rooted at its top.
func routesOf(tree fs.FS) ([]string, error) {
	var routes []string

	err := fs.WalkDir(tree, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		// A DOT-FILE IS NO SCREEN (a Finder's .DS_Store, an editor's swap file), which git
		// ignores while the embed takes it: a tree git calls clean must still serve its app.
		if strings.HasPrefix(path.Base(rel), ".") && rel != "." {
			if d.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		if d.IsDir() {
			return nil
		}

		if !d.Type().IsRegular() {
			return fmt.Errorf("webapp: the router holds %s, which is no file", rel)
		}

		route, ok, err := routeOf(rel)
		if err != nil {
			return err
		}

		if !ok {
			return nil
		}

		// TWO ROUTES THE MUX WOULD TAKE FOR ONE are refused here, never left to panic the
		// edge at its start: their variables are compared blank, whatever each names them.
		if i := slices.IndexFunc(routes, func(r string) bool { return blank(r) == blank(route) }); i >= 0 {
			return fmt.Errorf("webapp: two of the router's files answer %s (%s and %s)", blank(route), routes[i],
				route)
		}

		routes = append(routes, route)

		return nil
	})
	if err != nil {
		return nil, err
	}

	if !slices.Contains(routes, "/") {
		return nil, errors.New("webapp: the router answers no /")
	}

	slices.Sort(routes)

	return routes, nil
}

// routeOf is the path one of the router's files answers, false for a file that answers none.
func routeOf(rel string) (string, bool, error) {
	dir, file := path.Split(rel)

	name, ok := strings.CutSuffix(file, ".tsx")
	if !ok {
		return "", false, fmt.Errorf("webapp: the router holds %s, which is no screen (.tsx)", rel)
	}

	if name == "_layout" || name == "+not-found" {
		return "", false, nil
	}

	var segments []string

	for part := range strings.SplitSeq(strings.TrimSuffix(dir, "/"), "/") {
		if part == "" || group.MatchString(part) {
			continue
		}

		seg, err := segmentOf(part, rel)
		if err != nil {
			return "", false, err
		}

		segments = append(segments, seg)
	}

	if name != "index" {
		seg, err := segmentOf(name, rel)
		if err != nil {
			return "", false, err
		}

		segments = append(segments, seg)
	}

	// A ROUTE'S FIRST SEGMENT IS A LITERAL: a variable there would answer every path of its
	// depth, the edge's own among them (/mcp, /oauth/token), or conflict with them in the mux.
	if len(segments) > 0 && strings.HasPrefix(segments[0], "{") {
		return "", false, fmt.Errorf("webapp: the router's %s begins with a variable, which would answer the edge's own paths",
			rel)
	}

	// EACH VARIABLE ONCE: the mux refuses a pattern naming one twice.
	for i, seg := range segments {
		if strings.HasPrefix(seg, "{") && slices.Contains(segments[:i], seg) {
			return "", false, fmt.Errorf("webapp: the router's %s names the variable %s twice", rel, seg)
		}
	}

	return "/" + strings.Join(segments, "/"), true, nil
}

// blank is route with each variable's name blanked, as the mux compares two patterns.
func blank(route string) string {
	return variableSegment.ReplaceAllString(route, "{}")
}

var variableSegment = regexp.MustCompile(`\{[a-zA-Z0-9]+\}`)

func segmentOf(part, rel string) (string, error) {
	if literal.MatchString(part) {
		return part, nil
	}

	if m := variable.FindStringSubmatch(part); m != nil {
		return "{" + m[1] + "}", nil
	}

	return "", fmt.Errorf("webapp: the router's %s names %q, which is no route this app's grammar reads", rel, part)
}
