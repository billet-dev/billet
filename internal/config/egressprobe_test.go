package config

import (
	"strings"
	"testing"
)

// probedEdge is goodEdge serving sessions with its own TLS, as an edge a session's probe is
// measured at must.
const probedEdge = goodEdge + "applications: {}\ntls:\n  cert_file: /etc/billet/edge.crt\n  key_file: /etc/billet/edge.key\n"

// probedYAML is validConfig with server.edge's edge and a good server.browsers asking for the probe.
func probedYAML(edge string) string {
	indented := "  browsers:\n"
	for _, line := range strings.Split(strings.TrimRight(goodBrowsers+"egress_probe: true\n", "\n"), "\n") {
		indented += "    " + line + "\n"
	}

	return strings.Replace(edgeYAML(edge), "  max_memory: 480GiB\n", "  max_memory: 480GiB\n"+indented, 1)
}

// A SESSION'S EGRESS PROBE NEEDS AN EDGE THAT SERVES IT (#1565): server.edge with its applications,
// at an https public URL its nodes verify; off, nothing is asked of the edge.
func TestAnEgressProbeNeedsAnEdgeThatServesIt(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, probedYAML(probedEdge)))
	if err != nil {
		t.Fatalf("an edge serving sessions at an https URL was refused: %v", err)
	}

	if !cfg.Server.Browsers.EgressProbe {
		t.Error("egress_probe: true is not in force")
	}

	for name, c := range map[string]struct{ yaml, want string }{
		"no edge":         {browsersYAML(goodBrowsers + "egress_probe: true\n"), "needs server.edge,"},
		"no applications": {probedYAML(strings.Replace(probedEdge, "applications: {}\n", "", 1)), "needs server.edge.applications"},
		"plain http": {probedYAML(strings.Replace(probedEdge, "public_url: https://Billet.Example.com",
			"public_url: http://127.0.0.1:8443", 1)), "to be https"},
		"a proxy's TLS": {probedYAML(goodEdge + "applications: {}\n"),
			"needs server.edge.tls"},
		"an issuer's assertion": {probedYAML(strings.Replace(probedEdge, "    audience: billet\n",
			"    audience: billet\n    assertion:\n      header: Cf-Access-Jwt-Assertion\n", 1)), "beside an issuer's assertion"},
	} {
		if _, err := Load(writeConfig(t, c.yaml)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s answered %v, want %q", name, err, c.want)
		}
	}

	if _, err := Load(writeConfig(t, browsersYAML(goodBrowsers))); err != nil {
		t.Errorf("no probe with no edge was refused: %v", err)
	}
}
