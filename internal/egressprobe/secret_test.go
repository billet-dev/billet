package egressprobe

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

const theSecret = "the-probe-a-session-presents-0123456789abcdef"

// A PROBE RENDERS REDACTED THROUGH FMT, SLOG AND ENCODING/JSON (#1565): its secret held by pointer,
// at every verb, and a Probe holding it, which a log or an error might be handed.
func TestAProbesSecretIsRedactedEverywhere(t *testing.T) {
	t.Parallel()

	s := NewSecret(theSecret)
	p := Probe{URL: "https://edge.example" + Path, Secret: s}

	for _, verb := range []string{"%v", "%s", "%+v", "%#v", "%q", "%x", "%d", "%T %v", "%p", "%w", "%t"} {
		for name, v := range map[string]any{"the secret": s, "the probe": p, "a pointer to the probe": &p} {
			if got := fmt.Sprintf(verb, v); strings.Contains(got, theSecret) ||
				strings.Contains(got, fmt.Sprintf("%x", theSecret)) {
				t.Errorf("%s of %s rendered %q", verb, name, got)
			}
		}
	}

	var text, js bytes.Buffer

	slog.New(slog.NewTextHandler(&text, nil)).Info("x", "secret", s, "probe", p)
	slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "secret", s, "probe", p)

	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}

	for name, out := range map[string]string{"slog's text": text.String(), "slog's json": js.String(), "json": string(b)} {
		if strings.Contains(out, theSecret) || !strings.Contains(out, "[redacted]") {
			t.Errorf("%s wrote %q", name, out)
		}
	}

	if s.Reveal() != theSecret {
		t.Error("the secret does not reveal itself for the request that presents it")
	}

	if NewSecret("") != nil || Secret("").String() != "" {
		t.Error("an empty probe renders as a redacted one, which would hide that there is none")
	}
}
