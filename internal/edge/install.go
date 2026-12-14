package edge

import (
	"io/fs"
	"net/http"

	"github.com/billet-dev/billet/internal/api"
)

// INSTALLING THE APP (#519): a browser adds the app to a home screen from its web manifest and icons,
// which it fetches without the page's session (a manifest without credentials unless asked, an icon at
// install time), so exactly these files are served to anyone, from the app's export, byte for byte. They
// hold billet's name and colours and nothing of a deployment or a person, the same in every deployment,
// and every other name under the prefix is a 404.
const appInstall = "/install/"

// installFiles is every file the install prefix serves, by its name, with its type.
var installFiles = map[string]string{
	"manifest.webmanifest": "application/manifest+json",
	"icon-192.png":         "image/png",
	"icon-512.png":         "image/png",
	"apple-touch-icon.png": "image/png",
}

// installFile serves one of installFiles to anyone.
func (s *Server) installFile(w http.ResponseWriter, r *http.Request) {
	if headOnly(w, r) {
		return
	}

	name := r.PathValue("name")

	kind, ok := installFiles[name]
	if !ok {
		http.NotFound(w, r)

		return
	}

	body, err := fs.ReadFile(s.app.files, "install/"+name)
	if err != nil {
		s.opts.Log.Error("edge: the app's install file could not be read", "name", name, "err", err)
		http.NotFound(w, r)

		return
	}

	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	api.WriteBody(w, body)
}
