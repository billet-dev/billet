package edge

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// xtermSliderStyle is the style xterm's WebGL renderer writes, as measured: its scrollbar
// slider's colours, each from the app's terminal's theme.
const xtermSliderStyle = ".xterm .xterm-scrollable-element > .scrollbar > .slider {\n  background: #ffffff33;\n}\n" +
	".xterm .xterm-scrollable-element > .scrollbar > .slider:hover {\n  background: #ffffff66;\n}\n" +
	".xterm .xterm-scrollable-element > .scrollbar > .slider.active {\n  background: #ffffff80;\n}"

// THE TERMINAL'S ONE STYLE IS THE ONE ITS HASH NAMES (#533): the policy's hash is the measured
// text's, the text's colours are the ones the app's terminal names, and the app depends on the
// xterm it was measured with. A new xterm, or a changed colour, fails here until the style is
// measured again under the policy and the hash, the text and these versions change together.
func TestTheTerminalsStyleIsTheOneItsHashNames(t *testing.T) {
	t.Parallel()

	sum := sha256.Sum256([]byte(xtermSliderStyle))
	if got := "sha256-" + base64.StdEncoding.EncodeToString(sum[:]); got != xtermSliderStyleHash {
		t.Errorf("the measured style hashes to %s; the policy names %s", got, xtermSliderStyleHash)
	}

	if !strings.Contains(appPolicy, "'"+xtermSliderStyleHash+"'") {
		t.Errorf("the app's policy does not name the terminal's style: %s", appPolicy)
	}

	component, err := os.ReadFile("../../app/src/components/terminal.web.tsx")
	if err != nil {
		t.Fatal(err)
	}

	for _, color := range []string{
		`scrollbarSliderBackground: "#ffffff33"`,
		`scrollbarSliderHoverBackground: "#ffffff66"`,
		`scrollbarSliderActiveBackground: "#ffffff80"`,
	} {
		value := color[strings.Index(color, "#") : len(color)-1]
		if !strings.Contains(string(component), color) || !strings.Contains(xtermSliderStyle, value) {
			t.Errorf("the app's terminal and the measured style disagree on %s", color)
		}
	}

	raw, err := os.ReadFile("../../app/package.json")
	if err != nil {
		t.Fatal(err)
	}

	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		t.Fatal(err)
	}

	for name, measured := range map[string]string{"@xterm/xterm": "6.0.0", "@xterm/addon-webgl": "0.19.0",
		"@xterm/addon-fit": "0.11.0"} {
		if got := pkg.Dependencies[name]; got != measured {
			t.Errorf("the app depends on %s %q; its style was measured with %s: measure it again under the "+
				"policy, and change the hash, the style and this version together", name, got, measured)
		}
	}
}
