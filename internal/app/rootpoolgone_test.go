package app

import (
	"context"
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/thinroot"
)

// A POOL IS GONE BY ITS DEVICES' PROOF, OR BY ANOTHER POOL PROVED AT THEM (#1496): a drive
// replaced and given a pool of its own by init is not the pool the registry describes; another
// pool not proved, or none recorded, proves nothing, and the recorded identity is what that
// proof is asked about.
func TestAPoolIsGoneByItsDevicesOrByAnotherPool(t *testing.T) {
	t.Parallel()

	notGone := errors.New("thinpool: a partition is still labelled as the pool's")
	notAnother := errors.New("thinpool: the recorded pool's metadata is still listed")

	for name, c := range map[string]struct {
		recorded string
		gone     error
		another  error
		proved   bool
	}{
		"its devices are gone":           {recorded: "uuid-a", gone: nil, proved: true},
		"another pool is proved there":   {recorded: "uuid-a", gone: notGone, proved: true},
		"another pool is not proved":     {recorded: "uuid-a", gone: notGone, another: notAnother},
		"no pool is recorded":            {gone: notGone},
		"no pool recorded, devices gone": {gone: nil, proved: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			if c.recorded != "" {
				if err := thinroot.BindPool(t.Context(), dir, c.recorded); err != nil {
					t.Fatal(err)
				}
			}

			var asked []string

			err := poolGone(t.Context(), dir,
				func(context.Context) error { return c.gone },
				func(_ context.Context, recorded string) error {
					asked = append(asked, recorded)

					return c.another
				})

			if c.proved != (err == nil) {
				t.Fatalf("poolGone answered %v, want proved %t", err, c.proved)
			}

			if c.gone != nil && c.recorded != "" && (len(asked) != 1 || asked[0] != c.recorded) {
				t.Fatalf("another pool was asked about %v, want the recorded %s", asked, c.recorded)
			}

			if c.recorded == "" && len(asked) != 0 {
				t.Fatalf("another pool was asked about %v with none recorded", asked)
			}
		})
	}
}
