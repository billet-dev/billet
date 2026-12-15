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

// EVERY CRASH HOOK NAMES A STEP OF THE CLOSED LIST, EACH STEP IS HOOKED ONCE IN THE FILE THAT
// OWNS IT, AND A BUILD WITHOUT THE billetcrash TAG NEVER CRASHES (#514): the real crash matrix
// walks crashSteps, so a hook outside it is a crash nothing tests and a step without one a crash
// nothing can cause; a suspension's and its undo's steps are suspend.go's, in the order it passes
// them, and a resume's are resume.go's; and crash_off.go's crashAt is an empty body, so no
// shipped node ever kills itself at one.
func TestEveryCrashHookIsAStepOfTheClosedList(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}

	hooked := map[string]int{}

	// WHICH FILE AND FUNCTION HOOK EACH STEP, and in suspend.go the order a suspension and its undo
	// pass them.
	where := map[string]string{}
	in := map[string]string{}
	inFunc := map[string][]string{}

	var inSuspend []string

	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		var fnName string

		ast.Inspect(file, func(n ast.Node) bool {
			if fn, ok := n.(*ast.FuncDecl); ok {
				fnName = fn.Name.Name
			}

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
			where[step.Name] = name
			in[step.Name] = fnName
			inFunc[fnName] = append(inFunc[fnName], step.Name)

			if name == "suspend.go" {
				inSuspend = append(inSuspend, step.Name)
			}

			return true
		})
	}

	steps := map[string]crashStep{
		"crashSuspendBegun": crashSuspendBegun, "crashSuspendBarrier": crashSuspendBarrier,
		"crashSuspendSnapshots": crashSuspendSnapshots, "crashSuspendScratch": crashSuspendScratch,
		"crashSuspendCaptured": crashSuspendCaptured, "crashSuspendSealed": crashSuspendSealed,
		"crashSuspendRecorded": crashSuspendRecorded, "crashSuspendComplete": crashSuspendComplete,
		"crashSuspendRenamed":  crashSuspendRenamed,
		"crashUndoInvalidated": crashUndoInvalidated, "crashUndoResumed": crashUndoResumed,
		"crashResumeClaimed": crashResumeClaimed, "crashResumeRoot": crashResumeRoot,
		"crashResumePlaced": crashResumePlaced, "crashResumeLoading": crashResumeLoading,
		"crashResumeLoaded": crashResumeLoaded, "crashResumeWaking": crashResumeWaking,
		"crashResumeWoken": crashResumeWoken,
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

		file := "suspend.go"
		if strings.HasPrefix(name, "crashResume") {
			file = "resume.go"
		}

		if hooked[name] == 1 && where[name] != file {
			t.Errorf("%s is hooked in %s, want %s", name, where[name], file)
		}
	}

	// EACH IN THE FUNCTION WHOSE STEP IT NAMES: an undo's hook moved into a suspension that succeeds,
	// or a resume's into another path, would fire where its row is not.
	owners := map[string]string{
		"crashSuspendBegun": "suspendLocked", "crashSuspendBarrier": "capture514",
		"crashSuspendSnapshots": "capture514", "crashSuspendScratch": "capture514",
		"crashSuspendCaptured": "capture514", "crashSuspendSealed": "capture514",
		"crashSuspendRecorded": "capture514", "crashSuspendComplete": "finishSuspension",
		"crashSuspendRenamed":  "finishSuspension",
		"crashUndoInvalidated": "undoSuspend", "crashUndoResumed": "undoSuspend",
		"crashResumeClaimed": "ResumeWorkspace", "crashResumeRoot": "resumeRoot",
		"crashResumePlaced": "placeResume", "crashResumeLoading": "startAndResume",
		"crashResumeLoaded": "startAndResume", "crashResumeWaking": "wakeResumed",
		"crashResumeWoken": "wakeResumed",
	}

	for name := range steps {
		if want, ok := owners[name]; !ok {
			t.Errorf("%s names no function it belongs in; name it here", name)
		} else if hooked[name] == 1 && in[name] != want {
			t.Errorf("%s is hooked in %s, want %s", name, in[name], want)
		}
	}

	// WITHIN ONE FUNCTION, IN crashSteps' ORDER: a resume's steps are spread over the functions it
	// calls, so its order is held where two of them share one.
	for fn, names := range inFunc {
		for i := 1; i < len(names); i++ {
			if slices.Index(crashSteps, steps[names[i-1]]) > slices.Index(crashSteps, steps[names[i]]) {
				t.Errorf("%s passes %s before %s, and crashSteps has them the other way", fn, names[i-1], names[i])
			}
		}
	}

	// EACH STEP A SELECTOR OF ITS OWN: two steps one string would leave the later unreachable.
	selectors := map[crashStep]bool{}
	for _, step := range crashSteps {
		if selectors[step] {
			t.Errorf("crashSteps names %q twice", step)
		}

		selectors[step] = true
	}

	for name := range hooked {
		if _, ok := steps[name]; !ok {
			t.Errorf("a crash hook names %s, which is not a step of the closed list", name)
		}
	}

	var order []crashStep
	for _, name := range inSuspend {
		order = append(order, steps[name])
	}

	// A SUSPENSION'S AND ITS UNDO'S STEPS LEAD crashSteps, in suspend.go's order.
	if len(order) > len(crashSteps) || !slices.Equal(order, crashSteps[:len(order)]) {
		t.Errorf("suspend.go passes its crash hooks in the order %v, and crashSteps begins %v", order,
			crashSteps[:min(len(order), len(crashSteps))])
	}

	// EACH BUILD HAS ITS ONE crashAt: the shipped build the empty one, the matrix's the one that kills.
	for file, want := range map[string]string{"crash_off.go": "//go:build !billetcrash", "crash_on.go": "//go:build billetcrash"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		if first, _, _ := strings.Cut(string(raw), "\n"); first != want {
			t.Errorf("%s begins %q, want %q", file, first, want)
		}
	}
}
