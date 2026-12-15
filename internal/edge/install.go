package edge

import (
	"io/fs"
	"net/http"

	"github.com/billet-dev/billet/internal/api"
)

// INSTALLING THE APP (#519): a browser adds the app to a home screen from its web manifest and icons,
// which it may fetch without the page's session (an icon at install time), so exactly these files are
// served to anyone, from the app's export, byte for byte. The page asks the manifest with its
// credentials (crossorigin="use-credentials"), since an identity-aware proxy in front of the edge, such
// as Cloudflare Access, answers a request without its cookie with its own sign-in before the edge sees
// it. They hold billet's name and colours and nothing of a deployment or a person, the same in every
// deployment, and every other name under the prefix is a 404.
const appInstall = "/install/"

// installFiles is every file the install prefix serves, by its name, with its type.
var installFiles = map[string]string{
	"manifest.webmanifest": "application/manifest+json",
	"icon-192.png":         "image/png",
	"icon-512.png":         "image/png",
	"apple-touch-icon.png": "image/png",
	pushWorker:             "text/javascript; charset=utf-8",
}

// pushWorker is the app's push worker (#519, ADR-063), served here beside the manifest so its scope,
// /install/, controls no page of the app.
const pushWorker = "push-worker.js"

// pushWorkerPolicy is the worker's own policy, which a worker runs under rather than the page's: it asks the
// edge whose browser it is (connect-src 'self') and names its notification's icon (img-src 'self'), and
// nothing else. Measured 2026-12-15 in Chromium 159: a worker under the edge's baseline policy had its
// fetch of /api/v1/session refused, and under this one it was answered. The page registers the worker
// under the app's policy unchanged, which names no worker-src: script-src 'self' admits a same-origin
// worker, measured the same day in the same browser.
const pushWorkerPolicy = "default-src 'none'; connect-src 'self'; img-src 'self'"

// installFile serves one of installFiles to anyone.
func (s *Server) installFile(w http.ResponseWriter, r *http.Request) {
	// AN UNKNOWN NAME IS 404 TO A GET OR A HEAD, before anything else is said of it (another method is the
	// mux's 405, as on every route the edge mounts for GET).
	name := r.PathValue("name")

	kind, ok := installFiles[name]
	if !ok {
		http.NotFound(w, r)

		return
	}

	if headOnly(w, r) {
		return
	}

	body, err := fs.ReadFile(s.app.files, "install/"+name)
	if err != nil {
		s.opts.Log.Error("edge: the app's install file could not be read", "name", name, "err", err)
		http.NotFound(w, r)

		return
	}

	// THE EDGE'S OWN BASELINE POLICY, which every response it writes carries, is kept, but for the push
	// worker's, which is the policy it runs under.
	if name == pushWorker {
		w.Header().Set("Content-Security-Policy", pushWorkerPolicy)
	}
	w.Header().Set("Content-Type", kind)
	api.WriteBody(w, body)
}
