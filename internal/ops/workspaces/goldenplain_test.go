package workspaces

import (
	"bytes"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
)

// --plain BUILDS A REPOSITORY'S GOLDEN OF ITS IMAGE ALONE, reading no declaration (#518): so it
// takes no --ref, which names where one is read, and no --browser, whose golden is no
// repository's; each refused before any configuration is read.
func TestAPlainBuildTakesNoRefAndIsNoBrowsers(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		args []string
		says string
	}{
		"with --ref":          {[]string{"--plain", "--ref", "main", "--scope", "acme/web"}, "--plain reads no declaration"},
		"with --browser":      {[]string{"--plain", "--browser"}, "a browser golden is no repository's"},
		"with an empty --ref": {[]string{"--plain", "--ref=", "--scope", "acme/web"}, "--plain reads no declaration"},
	} {
		var out bytes.Buffer

		err := buildGolden(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, append(c.args, "--image", "img",
			"--vcpu", "2", "--memory", "4GiB", "--config", "/nonexistent/billet.yaml"))
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("--plain %s = %v, want it refused saying %q", name, err, c.says)
		}
	}
}

// A SHAPE IS NAMED BY THE FLAGS GIVEN, WHOLE AND MORE THAN ZERO (#519): one without the other, or a zero
// given, is refused rather than read as no shape, which would build every size the repository declares.
func TestABuildsShapeIsTheFlagsGiven(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		args []string
		says string
	}{
		"--vcpu alone":        {[]string{"--vcpu", "2"}, "name both, or neither"},
		"--memory alone":      {[]string{"--memory", "4GiB"}, "name both, or neither"},
		"a zero --vcpu":       {[]string{"--vcpu", "0", "--memory", "4GiB"}, "each more than zero"},
		"--size with a shape": {[]string{"--size", "small", "--vcpu", "2", "--memory", "4GiB"}, "not with --vcpu"},
		"--size with --plain": {[]string{"--size", "small", "--plain"}, "not with --base, --browser or --plain"},
		"an empty --size":     {[]string{"--size="}, "an empty one names none"},
	} {
		var out bytes.Buffer

		err := buildGolden(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, append(c.args, "--scope", "acme/web",
			"--image", "img", "--config", "/nonexistent/billet.yaml"))
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s = %v, want it refused saying %q", name, err, c.says)
		}
	}
}
