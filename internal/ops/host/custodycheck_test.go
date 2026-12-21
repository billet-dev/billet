package host

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// BILLET CHECK NAMES A PROVED HOLDER'S DROPPED CUSTODY SECRET (#2391): a count read from the node's own state
// directory is said with what it means, none is said kept, a read that failed is could-not-tell, and a check
// run without root reads nothing.
func TestTheCheckNamesADroppedCustodySecret(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{StateDir: "/var/lib/billet"}}

	for _, tc := range []struct {
		name    string
		root    bool
		dropped int
		err     error
		want    string
	}{
		{name: "dropped", root: true, dropped: 2, want: "2 proved holder(s)' custody secrets were dropped"},
		{name: "none dropped", root: true, want: "every proved holder's custody secret is kept"},
		{name: "unreadable", root: true, err: errors.New("permission denied"), want: "cannot be told: permission denied"},
		{name: "not root", want: "cannot be read without root"},
	} {
		var out bytes.Buffer

		asked := ""

		checkCustodyKept(cli.Env{Stdout: &out}, cfg, tc.root, func(dir string) (int, error) {
			asked = dir

			return tc.dropped, tc.err
		})

		if !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: the check said %q, want %q", tc.name, out.String(), tc.want)
		}

		if want := map[bool]string{true: "/var/lib/billet", false: ""}[tc.root]; asked != want {
			t.Errorf("%s: the check read %q, want %q", tc.name, asked, want)
		}
	}
}
