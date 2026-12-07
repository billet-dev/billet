package app

import (
	"context"
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/thinroot"
)

// A POOL IS GONE BY ITS DEVICES' PROOF, OR BY A READABLE IDENTITY THAT IS NOT THE ONE THE
// REGISTRY RECORDS (#1496): a drive replaced and given a pool of its own by init is not the
// pool the registry describes; an identity that cannot be read, the same one, or none
// recorded proves nothing.
func TestAPoolIsGoneByItsDevicesOrByAnotherIdentity(t *testing.T) {
	t.Parallel()

	notGone := errors.New("thinpool: a partition is still labelled as the pool's")
	unreadable := errors.New("blkid: read failed")

	for name, c := range map[string]struct {
		recorded   string
		gone       error
		there      string
		identityOf error
		proved     bool
	}{
		"its devices are gone":         {recorded: "uuid-a", gone: nil, proved: true},
		"another pool is there":        {recorded: "uuid-a", gone: notGone, there: "uuid-b", proved: true},
		"the same pool is there":       {recorded: "uuid-a", gone: notGone, there: "uuid-a"},
		"what is there cannot be read": {recorded: "uuid-a", gone: notGone, identityOf: unreadable},
		"no pool is recorded":          {gone: notGone, there: "uuid-b"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			if c.recorded != "" {
				if err := thinroot.BindPool(t.Context(), dir, c.recorded); err != nil {
					t.Fatal(err)
				}
			}

			err := poolGone(t.Context(), dir, "/dev/disk/by-partlabel/billet-thin-meta",
				func(context.Context) error { return c.gone },
				func(context.Context) (string, error) { return c.there, c.identityOf })

			if c.proved != (err == nil) {
				t.Fatalf("poolGone answered %v, want proved %t", err, c.proved)
			}
		})
	}
}
