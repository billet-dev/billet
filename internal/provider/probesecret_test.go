package provider

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

const probeSecret = "the-probe-a-session-presents-0123456789abcdef"

// A SESSION'S EGRESS PROBE RENDERS REDACTED THROUGH FMT AND SLOG (#1565): held by pointer, at
// every verb, a spec carrying it included.
func TestAnEgressProbeIsRedactedEverywhere(t *testing.T) {
	t.Parallel()

	s := NewProbeSecret(probeSecret)
	spec := Spec{Name: "x", Browser: &BrowserSpec{SessionID: "s", EgressProbe: &EgressProbe{URL: "https://edge.example",
		Probe: s}}}

	for _, verb := range []string{"%v", "%s", "%+v", "%#v", "%q", "%x", "%d", "%T %v", "%p", "%w", "%t"} {
		// HELD BY POINTER, as every field holds it: a verb fmt refuses prints a named string's value as
		// it is, which is why no field holds one.
		for name, v := range map[string]any{"probe": s, "a spec": spec, "a browser spec": spec.Browser,
			"a probe": spec.Browser.EgressProbe} {
			if got := fmt.Sprintf(verb, v); strings.Contains(got, probeSecret) ||
				strings.Contains(got, fmt.Sprintf("%x", probeSecret)) {
				t.Errorf("%s of %s rendered %q", verb, name, got)
			}
		}
	}

	var text, js bytes.Buffer

	slog.New(slog.NewTextHandler(&text, nil)).Info("x", "probe", s, "egress", spec.Browser.EgressProbe)
	slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "probe", s, "egress", spec.Browser.EgressProbe)

	for name, out := range map[string]string{"text": text.String(), "json": js.String()} {
		if strings.Contains(out, probeSecret) || !strings.Contains(out, "[redacted]") {
			t.Errorf("slog's %s handler wrote %q", name, out)
		}
	}

	if s.Reveal() != probeSecret {
		t.Error("the probe does not reveal itself for the request that presents it")
	}

	if NewProbeSecret("") != nil || ProbeSecret("").String() != "" {
		t.Error("an empty probe renders as a redacted one, which would hide that there is none")
	}
}
