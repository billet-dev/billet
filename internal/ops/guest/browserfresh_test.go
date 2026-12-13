package guest

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
)

// --FRESH-BOOT AND --SOCKETS GO TOGETHER, with none of a MicroVM's flags: a fresh engine started any
// other way serves nothing.
func TestAFreshContainersEngineIsStartedWhole(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"serve", "--fresh-boot"},
		{"serve", "--sockets", "/run/billet/engine"},
		{"serve", "--fresh-boot", "--sockets", "/run/billet/engine", "--microvm"},
		{"serve", "--fresh-boot", "--sockets", "/run/billet/engine", "--narrowed"},
		{"serve", "--fresh-boot", "--sockets", "/run/billet/engine", "--launches", "/sys/fs/cgroup/x"},
		{"serve", "--fresh-boot", "--sockets", "/run/billet/engine", "--egress-port", "1"},
	} {
		var out bytes.Buffer

		env := cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}
		if err := browser(t.Context(), env, args); !errors.Is(err, errFreshFlags) {
			t.Errorf("%q: %v, want errFreshFlags", args, err)
		}
	}
}
