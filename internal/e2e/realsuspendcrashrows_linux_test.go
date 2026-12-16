//go:build linux

package e2e

import (
	"strings"
	"testing"
)

// A SHAKE-OUT WALKS ONLY THE ROWS IT NAMES, in the matrix's order, and a name that is no row is
// refused rather than walking nothing.
func TestTheCrashMatrixWalksTheRowsItIsNamed(t *testing.T) {
	names := func(rows []crashRow) string {
		var out []string
		for _, r := range rows {
			out = append(out, r.step+"/"+r.armed)
		}

		return strings.Join(out, " ")
	}

	t.Setenv(crashRowsEnv, "")

	all, err := crashRows()
	if err != nil {
		t.Fatal(err)
	}

	if len(all) != 19 || all[17] != (crashRow{"suspend-sealed", "undo-invalidated"}) {
		t.Fatalf("every row is %s; want nineteen, the undo's last", names(all))
	}

	t.Setenv(crashRowsEnv, "undo-resumed, resume-loaded,suspend-captured")

	some, err := crashRows()
	if err != nil {
		t.Fatal(err)
	}

	if got, want := names(some), "suspend-captured/ resume-loaded/ suspend-sealed/undo-resumed"; got != want {
		t.Fatalf("the rows named are %q; want %q", got, want)
	}

	t.Setenv(crashRowsEnv, "suspend-captured,resume-lodaed")

	if rows, err := crashRows(); err == nil || !strings.Contains(err.Error(), `"resume-lodaed"`) {
		t.Fatalf("a name that is no row walked %s (%v); want it refused by name", names(rows), err)
	}
}
