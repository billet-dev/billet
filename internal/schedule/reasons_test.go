package schedule

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
	"time"
)

// EVERY REASON DECLARED IS IN THE CLOSED SET (#1424): read from the source, so a reason added without
// its place in closed.reasons, which MoveRun refuses as unknown, fails here.
func TestEveryReasonDeclaredIsKnown(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "run.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	declared := 0

	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}

		for _, spec := range gen.Specs {
			v, ok := spec.(*ast.ValueSpec)
			if !ok || v.Type == nil || len(v.Values) != 1 {
				continue
			}

			if typ, ok := v.Type.(*ast.Ident); !ok || typ.Name != "Reason" {
				continue
			}

			lit, ok := v.Values[0].(*ast.BasicLit)
			if !ok {
				t.Fatalf("reason %s is not a literal", v.Names[0].Name)
			}

			word, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}

			declared++

			if !Reason(word).Known() {
				t.Errorf("reason %s (%q) is declared but not in the closed set", v.Names[0].Name, word)
			}
		}
	}

	if declared < 20 {
		t.Fatalf("read %d reasons from run.go, want every one declared there", declared)
	}
}

// A RUN ASKED NOW IS ADMITTED BY THE MINUTE (#1423): fewer than the rate in the minute are admitted, and
// at the rate the refusal says when the earliest that must leave does, after a lowered rate too, and
// never less than a second.
func TestARunNowIsAdmittedByTheMinute(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	ago := func(seconds ...int) []time.Time {
		out := make([]time.Time, len(seconds))
		for i, s := range seconds {
			out[i] = now.Add(-time.Duration(s) * time.Second)
		}

		return out
	}

	for name, c := range map[string]struct {
		asked []time.Time
		retry time.Duration
	}{
		"fewer than the rate":     {asked: ago(50, 40, 30, 20, 10)},
		"at the rate":             {asked: ago(50, 40, 30, 20, 10, 5), retry: 10 * time.Second},
		"past it, in any order":   {asked: ago(5, 59, 50, 40, 30, 20, 10), retry: 10 * time.Second},
		"all at once":             {asked: ago(30, 30, 30, 30, 30, 30), retry: 30 * time.Second},
		"leaving at this instant": {asked: ago(60, 50, 40, 30, 20, 10), retry: time.Second},
	} {
		err := AdmitRunNow(c.asked, now)

		exceeded, refused := errors.AsType[*Exceeded](err)
		switch {
		case c.retry == 0 && err != nil:
			t.Errorf("%s: %v, want admitted", name, err)
		case c.retry != 0 && (!refused || exceeded.Which != QuotaRunsNow || exceeded.RetryAfter != c.retry):
			t.Errorf("%s: %v, want refused for %v", name, err, c.retry)
		}
	}
}
