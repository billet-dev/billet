package firecracker

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A HOST WHERE NO MICROVM COULD BE STOPPED FAILS THE CHECK, NOT EVERY LAUNCH (#1403): each launch asks
// whether a microVM started now could be stopped through its cgroup (stoppable), so a host where that
// fails registered, advertised capacity and refused everything, while `billet check` said it was fine.
// The check now asks the same: a kernel without cgroup.kill is refused, and the harness's host passes.
func TestAHostWhereNoMicroVMCouldBeStoppedFailsTheCheck(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if err := h.p.checkStoppable(); err != nil {
		t.Fatalf("checkStoppable on a host every launch passes = %v", err)
	}

	h.p.kernelRelease = func() (string, error) { return "5.10.0-1234-generic", nil }

	if err := h.p.checkStoppable(); err == nil || !strings.Contains(err.Error(), "cgroup.kill") {
		t.Fatalf("checkStoppable on kernel 5.10 = %v, want it refused for cgroup.kill", err)
	}
}

// THE CHECK ASKS IT, read from its source, since CheckHost needs /dev/kvm before it gets there and most
// machines running the suite have none.
func TestTheHostCheckAsksWhetherAMicroVMCouldBeStopped(t *testing.T) {
	t.Parallel()

	parsed, err := parser.ParseFile(token.NewFileSet(), "preflight.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	asked := false

	for _, d := range parsed.Decls {
		f, ok := d.(*ast.FuncDecl)
		if !ok || f.Name.Name != "CheckHost" || f.Body == nil {
			continue
		}

		ast.Inspect(f.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "checkStoppable" {
					asked = true
				}
			}

			return true
		})
	}

	if !asked {
		t.Fatal("CheckHost does not ask checkStoppable")
	}
}

// A CGROUP THAT CANNOT BE READ IS SAID, AT MOST EVERY TEN MINUTES (#1403): the listing answers it as a
// microVM that may run, which is right, and the log says why, once a window, never at every read.
func TestACgroupThatCannotBeReadIsSaidOnceAWindow(t *testing.T) {
	t.Parallel()

	var logs syncBuffer

	h := newHarness(t, WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	h.p.cgroupStateFn = func(jail) (cgroupState, error) { return cgroupAbsent, errors.New("permission denied") }

	j := h.p.jailFor(theInstance)

	for range 3 {
		if state := h.p.cgroupKnown(j); state != cgroupPopulated {
			t.Fatalf("a cgroup that cannot be read = %v, want one that may run", state)
		}
	}

	said := func() int { return strings.Count(logs.String(), "could not read a microVM's cgroup") }

	if n := said(); n != 1 {
		t.Fatalf("said %d times in one window, want once:\n%s", n, logs.String())
	}

	// THE WINDOW OVER.
	h.p.cgroupUnreadSaid.Store(time.Now().Add(-cgroupUnreadEvery - time.Second).UnixNano())
	h.p.cgroupKnown(j)

	if n := said(); n != 2 {
		t.Fatalf("said %d times once the window was over, want twice:\n%s", n, logs.String())
	}
}

// A UID A CLEANUP STILL OWES IS NOT REAPED (#1403): a teardown whose jail went but whose cgroup would not
// stops before its claims, and its lifecycle record stands for the cleanup that finishes it. A launch's
// reaper took the uid on the jail's absence alone, though that record said it was owed. It now keeps
// every claim while its holder's lifecycle record stands, and reaps it once the cleanup has finished.
func TestAUIDACleanupStillOwesIsNotReaped(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.UID == 0 {
		t.Fatalf("the launch's resources = %+v, %v; want a uid", res, err)
	}

	uid := res.UID

	if err := h.p.jailFor(theInstance).remove(); err != nil {
		t.Fatalf("remove the jail as a teardown stopped after it leaves it: %v", err)
	}

	claim := filepath.Join(h.p.claimsDir("uids"), strconv.Itoa(uid))

	if h.p.reapClaim(claim) {
		t.Fatal("a launch's reaper took a uid whose holder's lifecycle record still stands")
	}

	if err := os.Remove(h.p.lifecycleFile(theInstance)); err != nil {
		t.Fatal(err)
	}

	if !h.p.reapClaim(claim) {
		t.Fatal("a uid was not reaped once its holder's lifecycle record had gone")
	}
}
