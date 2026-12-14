package edge

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"

	webapp "github.com/billet-dev/billet/app"
	"github.com/billet-dev/billet/internal/api"
)

// THE APP (#519) is served at the edge's origin behind sign-in: its page at each of its client
// routes, which its router's files name (webapp.Routes), and its files under the two prefixes
// Expo's export writes them to. Every other path is the edge's, and an unknown one stays 404:
// the app never answers a path its router does not name.
const (
	appBundles = "/_expo/"
	appAssets  = "/assets/"
)

// appPolicy is the policy the app's page and files are served under: its own scripts,
// stylesheets, images and fonts, the API on this origin (a job's terminal's WebSocket among it),
// and forms posted only here (its sign-out). Never an inline script, never eval. Two inline
// styles are allowed, each by the hash of its exact text:
//   - an empty style element, which react-native-web inserts and then fills through the CSSOM,
//     which no policy governs: measured 2026-12-06 in Chromium with the app's export, its rules
//     applied and nothing refused, where 'self' alone refused the element;
//   - xtermSliderStyle, the one style xterm's WebGL renderer writes for a job's terminal (#533),
//     its scrollbar slider's colours as the app's terminal names them
//     (app/src/ui/terminal.web.tsx): measured 2026-12-07 in Chromium 159 with xterm 6.0.0, its
//     WebGL addon 0.19.0 loaded before the terminal opens and its fit addon 0.11.0, nothing
//     else refused, and the same in WebKit 27.2; the terminal's WebSocket is the API's origin's,
//     which connect-src 'self' admits in Chromium 159, Firefox 159 and WebKit 27.2 (measured
//     the same day). A new xterm is measured again.
//
// Its web manifest is its own (manifest-src 'self'), served to anyone under appInstall (#519).
const appPolicy = "default-src 'none'; script-src 'self'; style-src 'self' " +
	"'sha256-47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=' '" + xtermSliderStyleHash + "'; img-src 'self'; " +
	"font-src 'self'; connect-src 'self'; manifest-src 'self'; form-action 'self'; base-uri 'none'; " +
	"frame-ancestors 'none'"

// xtermSliderStyleHash is the hash of xtermSliderStyle, which
// TestTheTerminalsStyleIsTheOneItsHashNames holds to the text, the app's terminal and the
// xterm it was measured with.
const xtermSliderStyleHash = "sha256-hbqrMTMPEXiVRyrAquyvY19Wo6fpCmJF/PqCFRD1azs="

// appTypes is every kind of file the edge serves of the app, by its extension; any other is
// not served. A test holds every file the export holds to it.
var appTypes = map[string]string{
	".js":    "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".ttf":   "font/ttf",
	".woff":  "font/woff",
	".woff2": "font/woff2",
}

// webApp is the app as this edge serves it.
type webApp struct {
	files  fs.FS
	index  []byte
	routes []string
}

// loadApp reads the app the binary carries and holds its routes apart from the edge's own: a
// route whose first segment is one of the edge's would shadow it, or be shadowed.
func loadApp(files fs.FS, routes []string) (webApp, error) {
	index, err := fs.ReadFile(files, "index.html")
	if err != nil {
		return webApp{}, fmt.Errorf("edge: the app's export holds no page: %w", err)
	}

	taken := edgeSegments()
	for _, rt := range routes {
		if rt == "/" {
			continue
		}

		first := firstSegment(rt)

		// A VARIABLE FIRST would answer every path of its depth, the edge's among them.
		if slices.Contains(taken, first) || strings.HasPrefix(first, "{") {
			return webApp{}, fmt.Errorf("edge: the app's route %s is under /%s, which is the edge's", rt, first)
		}
	}

	return webApp{files: files, index: index, routes: routes}, nil
}

// edgeSegments is the first path segment of every route the edge mounts, whatever its options,
// and of the app's two file prefixes.
func edgeSegments() []string {
	out := []string{firstSegment(appBundles), firstSegment(appAssets), firstSegment(appInstall)}

	for _, rt := range edgeRoutes {
		p := rt.pattern
		if _, after, ok := strings.Cut(p, " "); ok {
			p = after
		}

		if first := firstSegment(p); first != "" && !slices.Contains(out, first) {
			out = append(out, first)
		}
	}

	return out
}

func firstSegment(p string) string {
	first, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")

	return first
}

// appRoutesOf is the app as this binary carries it.
func appRoutesOf() (webApp, error) {
	routes, err := webapp.Routes()
	if err != nil {
		return webApp{}, fmt.Errorf("edge: the app's router: %w", err)
	}

	files, err := webapp.Files()
	if err != nil {
		return webApp{}, fmt.Errorf("edge: the app's export: %w", err)
	}

	return loadApp(files, routes)
}

// appPageRoutes is the app's client routes but its root, which the origin's own route serves.
func (s *Server) appPageRoutes() []string {
	var out []string

	for _, rt := range s.app.routes {
		if rt != "/" {
			out = append(out, rt)
		}
	}

	return out
}

// appHeaders are the app's own over the edge's: its policy. The referrer its sign-out form
// needs (a form posted under no-referrer writes Origin: null, which the sign-out's origin
// check refuses) is postsItself's, which every one of the app's pages is mounted behind.
func appHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", appPolicy)
}

// servePage writes the app's page to a signed-in browser's navigation.
func (s *Server) servePage(w http.ResponseWriter) {
	appHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	api.WriteBody(w, s.app.index)
}

// appFile serves one of the app's files to a signed-in browser, byte for byte as the export
// wrote it: never the page in its place, and a path that names no file of a kind the edge
// serves is a 404. A browser signed out is refused, never sent to sign in: a file is fetched by
// the page, never navigated to.
func (s *Server) appFile(w http.ResponseWriter, r *http.Request) {
	if headOnly(w, r) {
		return
	}

	if !s.browserSession(w, r, func(why *refusal) { s.refuseAsAPI(w, why) }) {
		return
	}

	name := strings.TrimPrefix(r.URL.Path, "/")

	kind, ok := appTypes[path.Ext(name)]
	if !ok || !fs.ValidPath(name) {
		http.NotFound(w, r)

		return
	}

	body, err := fs.ReadFile(s.app.files, name)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.opts.Log.Error("edge: the app's file could not be read", "path", name, "err", err)
		}

		http.NotFound(w, r)

		return
	}

	appHeaders(w)
	w.Header().Set("Content-Type", kind)
	api.WriteBody(w, body)
}

// refuseAsAPI answers a refusal as the API does: its JSON, its status and its challenge.
func (s *Server) refuseAsAPI(w http.ResponseWriter, why *refusal) {
	s.challenge(w, authentication{refused: why}, resourceAPI)
	api.WriteError(w, why.status, why.code, why.message)
}
