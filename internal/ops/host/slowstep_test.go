package host

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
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

// slowWriter takes a second to write, so a step can end while its line is on the way.
type slowWriter struct{ wrote time.Time }

func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(time.Second)
	w.wrote = time.Now()

	return len(p), nil
}

func TestASlowStepsLineIsWrittenBeforeItReturns(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var w slowWriter
		if err := whileSlow(&w, "x", func() error { time.Sleep(3500 * time.Millisecond); return nil }); err != nil {
			t.Fatal(err)
		}
		if w.wrote.IsZero() || w.wrote.After(time.Now()) {
			t.Error("returned with its line still being written")
		}
	})
}

// THE LEDGER'S TWO READS ARE WHERE A CHECK WAITS LONGEST (#2515), so each is asked inside whileSlow, on standard error.
func TestTheChecksLedgerReadsSayTheyAreSlow(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "check.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]int{"open(ctx, cfg)": 0, "db.IntegrityCheck(ctx)": 0}
	outside := map[string]int{"open(ctx, cfg)": 0, "db.IntegrityCheck(ctx)": 0}

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if _, named := outside[types.ExprString(call)]; named {
			outside[types.ExprString(call)]++
		}
		if types.ExprString(call.Fun) != "whileSlow" || types.ExprString(call.Args[0]) != "env.Stderr" {
			return true
		}
		ast.Inspect(call, func(n ast.Node) bool {
			if inner, ok := n.(*ast.CallExpr); ok {
				if _, named := want[types.ExprString(inner)]; named {
					want[types.ExprString(inner)]++
				}
			}

			return true
		})

		return true
	})

	for call, n := range want {
		if n != 1 || outside[call] != 1 {
			t.Errorf("%s is called %d times, %d of them inside whileSlow on standard error; want one, inside", call, outside[call], n)
		}
	}
}
