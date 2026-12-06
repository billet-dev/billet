package firecracker

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
)

// EVERY CRASH HOOK NAMES A STEP OF THE CLOSED LIST, EACH STEP IS HOOKED ONCE, AND A BUILD
// WITHOUT THE billetcrash TAG NEVER CRASHES (#514): the real crash matrix walks crashSteps, so a
// hook outside it is a crash nothing tests and a step without one a crash nothing can cause; and
// crash_off.go's crashAt is an empty body, so no shipped node ever kills itself at one.
func TestEveryCrashHookIsAStepOfTheClosedList(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}

	hooked := map[string]int{}

	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		ast.Inspect(file, func(n ast.Node) bool {
			if fn, ok := n.(*ast.FuncDecl); ok && fn.Name.Name == "crashAt" && fn.Recv == nil {
				if name == "crash_off.go" && len(fn.Body.List) != 0 {
					t.Errorf("crash_off.go's crashAt does something: a build without the tag could crash")
				}

				return false
			}

			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "crashAt" {
				return true
			}

			step, ok := call.Args[0].(*ast.Ident)
			if !ok {
				t.Errorf("%s: a crash hook names %T, not one of the closed list", fset.Position(call.Pos()), call.Args[0])

				return true
			}

			hooked[step.Name]++

			return true
		})
	}

	steps := map[string]crashStep{
		"crashSuspendBegun": crashSuspendBegun, "crashSuspendBarrier": crashSuspendBarrier,
		"crashSuspendSnapshots": crashSuspendSnapshots, "crashSuspendScratch": crashSuspendScratch,
		"crashSuspendCaptured": crashSuspendCaptured, "crashSuspendSealed": crashSuspendSealed,
		"crashSuspendRecorded": crashSuspendRecorded, "crashSuspendComplete": crashSuspendComplete,
		"crashSuspendRenamed": crashSuspendRenamed,
	}

	if len(steps) != len(crashSteps) {
		t.Fatalf("this test names %d steps and crashSteps holds %d; name the new one here too", len(steps),
			len(crashSteps))
	}

	for name, step := range steps {
		if !slices.Contains(crashSteps, step) {
			t.Errorf("%s is not in crashSteps", name)
		}

		if hooked[name] != 1 {
			t.Errorf("%s is hooked %d times, want once", name, hooked[name])
		}
	}

	for name := range hooked {
		if _, ok := steps[name]; !ok {
			t.Errorf("a crash hook names %s, which is not a step of the closed list", name)
		}
	}
}
