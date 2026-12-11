package app

import (
	"log/slog"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
)

// THE SERVED API NAMES A WORKSPACE'S PREVIEWS AS THE EDGE SERVES THEM (ADR-040, #519): the
// ports its recorded network names that server.workspaces.network still allows, each at the
// edge's own origin for it, and none where the edge serves no previews.
func TestTheServedAPINamesAWorkspacesPreviewsAsTheEdgeServesThem(t *testing.T) {
	githubForWorkspaces(t, "admin")
	a := bareAllocator(t)

	cfg := workspacesConfig(writeTestKey(t))
	cfg.Server.Workspaces.Network.PreviewPorts = []uint16{3000}
	cfg.Server.Edge = &config.EdgeConfig{Listen: "127.0.0.1:0", PublicURL: "http://127.0.0.1:7718",
		Previews: &config.EdgePreviewsConfig{Domain: "previews.localhost"}}

	_, served, _, err := edgeOptions(cfg, a, nil, Steering{}, func(string) string { return "" },
		slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatalf("edgeOptions: %v", err)
	}

	ws := aRunningPreviewWorkspace()

	// 8080 IS RECORDED ON THE WORKSPACE AND NO LONGER ALLOWED, so the edge serves 3000 alone.
	want := []api.PreviewURL{{Port: 3000, URL: "http://p3000-" + ws.ID + ".previews.localhost:7718"}}
	if got := served.Workspaces().PreviewsOf(ws); !slices.Equal(got, want) {
		t.Errorf("the served API's previews: %+v, want %+v", got, want)
	}

	// A WORKSPACE WHOSE RECORDED NETWORK DOES NOT READ offers none.
	ws.Network = "{not json"
	if got := served.Workspaces().PreviewsOf(ws); got == nil || len(got) != 0 {
		t.Errorf("an unreadable network's previews: %+v", got)
	}

	cfg.Server.Edge.Previews = nil

	_, served, _, err = edgeOptions(cfg, a, nil, Steering{}, func(string) string { return "" },
		slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatalf("edgeOptions without previews: %v", err)
	}

	if got := served.Workspaces().PreviewsOf(aRunningPreviewWorkspace()); got == nil || len(got) != 0 {
		t.Errorf("an edge that serves no previews names %+v, want an empty list", got)
	}
}
