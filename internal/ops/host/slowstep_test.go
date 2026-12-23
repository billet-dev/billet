package host

import (
	"bytes"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestASlowStepSaysWhatItIsDoing(t *testing.T) {
	t.Parallel()

	errStep := errors.New("the step's own answer")

	for name, tc := range map[string]struct {
		takes time.Duration
		want  string
	}{
		"quick":     {takes: 2 * time.Second},
		"slow":      {takes: 4 * time.Second, want: "checking the ledger, 3s so far\n"},
		"very slow": {takes: 40 * time.Second, want: "checking the ledger, 3s so far\nchecking the ledger, 33s so far\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var said bytes.Buffer

				err := whileSlow(&said, "checking the ledger", func() error {
					time.Sleep(tc.takes)

					return errStep
				})
				if !errors.Is(err, errStep) {
					t.Errorf("whileSlow answered %v, want the step's own error", err)
				}

				if got := said.String(); got != tc.want {
					t.Errorf("a step of %s said %q, want %q", tc.takes, got, tc.want)
				}
			})
		})
	}
}
