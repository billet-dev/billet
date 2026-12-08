package workspaces

import (
	"bytes"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/workspace"
)

// AN OPERATOR SEES EACH REQUEST WITH WHO ASKED BY GITHUB'S ID (#1588), the requester's note and a
// detail never printed bare.
func TestAnOperatorSeesEachGoldenRequest(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	printGoldenRequests(&out, []workspace.GoldenRequest{
		{ID: "0123456789abcdef0123456789abcdef", Scope: "acme/web", RequestedBy: "ada", RequestedByID: 583231,
			RequestedAt: "2026-12-07T09:00:00Z", State: workspace.GoldenRequestRequested, Note: "ours\x1b[2J"},
		{ID: "abcdef0123456789abcdef0123456789", Scope: "acme/api", RequestedBy: "grace", RequestedByID: 9,
			RequestedAt: "2026-12-07T10:00:00Z", State: workspace.GoldenRequestRefused, DecidedBy: "ops",
			Detail: "use the monorepo's\x07"},
	})

	got := out.String()

	for _, want := range []string{"acme/web", "ada (583231)", "requested", `"ours\x1b[2J"`, "grace (9)", "refused",
		"ops", `"use the monorepo's\a"`} {
		if !strings.Contains(got, want) {
			t.Errorf("the listing does not say %q:\n%s", want, got)
		}
	}

	if strings.ContainsAny(got, "\x1b\x07") {
		t.Fatalf("the listing printed a control character bare: %q", got)
	}

	out.Reset()
	printGoldenRequests(&out, nil)

	if !strings.Contains(out.String(), "No golden requests") {
		t.Fatalf("an empty listing says %q", out.String())
	}
}
