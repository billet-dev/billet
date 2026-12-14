package config

import (
	"strings"
	"testing"
)

// edgeAndBrowsersYAML is validConfig with server.edge's edge and server.browsers' browsers.
func edgeAndBrowsersYAML(edge, browsers string) string {
	indented := "  browsers:\n"
	for _, line := range strings.Split(strings.TrimRight(browsers, "\n"), "\n") {
		indented += "    " + line + "\n"
	}

	return strings.Replace(edgeYAML(edge), "  max_memory: 480GiB\n", "  max_memory: 480GiB\n"+indented, 1)
}

// A SESSION'S EGRESS PROBE NEEDS AN EDGE THAT SERVES IT (#1565): server.edge with its applications,
// at an https public URL its nodes verify; off, nothing is asked of the edge.
func TestAnEgressProbeNeedsAnEdgeThatServesIt(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, edgeAndBrowsersYAML(goodEdge+"applications: {}\n", goodBrowsers+"egress_probe: true\n")))
	if err != nil {
		t.Fatalf("an edge serving sessions at an https URL was refused: %v", err)
	}

	if !cfg.Server.Browsers.EgressProbe {
		t.Error("egress_probe: true is not in force")
	}

	for name, c := range map[string]struct{ yaml, want string }{
		"no edge": {browsersYAML(goodBrowsers + "egress_probe: true\n"), "needs server.edge,"},
		"no applications": {edgeAndBrowsersYAML(goodEdge, goodBrowsers+"egress_probe: true\n"),
			"needs server.edge.applications"},
		"plain http": {edgeAndBrowsersYAML(strings.Replace(goodEdge, "public_url: https://Billet.Example.com",
			"public_url: http://127.0.0.1:8443", 1)+"applications: {}\n", goodBrowsers+"egress_probe: true\n"),
			"to be https"},
	} {
		if _, err := Load(writeConfig(t, c.yaml)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s answered %v, want %q", name, err, c.want)
		}
	}

	if _, err := Load(writeConfig(t, browsersYAML(goodBrowsers))); err != nil {
		t.Errorf("no probe with no edge was refused: %v", err)
	}
}
