package edge

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
)

// AN EDGE FOR APPLICATIONS ALONE TAKES THEIR KEYS AND NOTHING A PERSON SIGNS IN WITH (#1031): with
// applications and nothing else it is built, with any way to sign a person in beside them, or
// without applications, it is refused; and an edge that is not for applications alone still needs
// a way to sign someone in.
func TestAnEdgeForApplicationsAloneTakesTheirKeysAlone(t *testing.T) {
	t.Parallel()

	theAPI, err := api.New(nil, nil, nil, nil, time.Now)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	base := func() Options {
		return Options{Origin: "http://127.0.0.1:8411", Lifetime: 12 * time.Hour, Recheck: 5 * time.Minute,
			Store: newMemStore(time.Now), API: theAPI, Schema: []byte(`{}`), Now: time.Now, Log: slog.New(slog.DiscardHandler),
			Applications: &ApplicationOptions{Store: newMemKeys()}, ApplicationsOnly: true}
	}

	if _, err := New(t.Context(), base()); err != nil {
		t.Fatalf("an edge for applications alone: %v", err)
	}

	for name, change := range map[string]func(*Options){
		"no applications": func(o *Options) { o.Applications = nil },
		"GitHub sign-in":  func(o *Options) { o.GitHub = &fakeGitHub{} },
		"an issuer":       func(o *Options) { o.Issuers = []Issuer{{}} },
		"tokens":          func(o *Options) { o.Tokens = &TokenOptions{} },
		"previews":        func(o *Options) { o.Previews = &PreviewOptions{} },
	} {
		o := base()
		change(&o)

		if _, err := New(t.Context(), o); err == nil || !strings.Contains(err.Error(), "applications alone") {
			t.Errorf("an edge for applications alone with %s: %v, want refused", name, err)
		}
	}

	person := base()
	person.ApplicationsOnly = false

	if _, err := New(t.Context(), person); err == nil || !strings.Contains(err.Error(), "nothing to sign anybody in with") {
		t.Errorf("an edge with neither sign-in nor applications alone: %v, want refused", err)
	}
}
