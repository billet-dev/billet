package firecracker

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A LAUNCH PROVES ITS VMM IN ITS CGROUP, AND RECORDS IT, BEFORE ANY GUEST RUNS (#2260): a VMM
// that answers while its jail's cgroup is absent, emptied, unreadable or not proved this jail's
// is refused before anything of its guest is configured or started, and one in its cgroup leaves
// the record that its VMM was found there in this boot.
func TestALaunchProvesItsVMMInItsCgroupBeforeAnyGuestRuns(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		// after serves the VMM, then does to its cgroup what the case says.
		after func(t *testing.T, h *harness, id string)
		says  string
		// notIn is a refusal that its VMM is not in its cgroup (errNotInCgroup).
		notIn bool
	}{
		"in its cgroup": {after: func(*testing.T, *harness, string) {}},
		"no cgroup": {after: func(_ *testing.T, h *harness, id string) {
			h.mu.Lock()
			delete(h.cgroups, id)
			h.mu.Unlock()
		}, notIn: true},
		"an emptied cgroup": {after: func(_ *testing.T, h *harness, id string) {
			h.putCgroup(id, &fakeCgroup{})
		}, notIn: true},
		"a cgroup that cannot be read": {after: func(_ *testing.T, h *harness, id string) {
			h.putCgroup(id, &fakeCgroup{populated: true, readErr: errors.New("permission denied")})
		}, says: "could not be told"},
		"a cgroup another boot's record stands beside": {after: func(t *testing.T, h *harness, id string) {
			t.Helper()
			writeBootRecord(t, h, id, pendingCgroupFile, anotherBoot)
		}, says: "not proved this jail's"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)

			// ITS PROCESS AS A STOP BY PID SEES IT, live until killed, so a stop of it is recorded.
			process := withRecordedVMM(h, func(_ int, dead bool) (bool, error) { return !dead, nil })

			var vmm *fakeVMM

			h.mu.Lock()
			h.onJailer = func(id string) {
				vmm = h.serveVMM(t, id)
				tc.after(t, h, id)
			}
			h.mu.Unlock()

			_, err := h.p.Launch(t.Context(), aSpec())

			if tc.notIn || tc.says != "" {
				if err == nil || (tc.notIn && !errors.Is(err, errNotInCgroup)) ||
					(tc.says != "" && !strings.Contains(err.Error(), tc.says)) {
					t.Fatalf("a launch whose VMM is not proved in its cgroup = %v; want it refused (%q, not in %v)",
						err, tc.says, tc.notIn)
				}

				for _, call := range vmm.calls() {
					t.Fatalf("a launch refused for its cgroup asked its VMM %q first; want nothing of its guest", call)
				}

				// A VMM OUTSIDE ITS CGROUP IS KILLED BY ITS PID, never left running for its uid to be
				// handed on; one whose cgroup could not be read is the unwind's to hold.
				events, dead := process.state()
				if tc.notIn && (!dead || !strings.Contains(strings.Join(events, ","), "signal killed")) {
					t.Fatalf("a VMM refused outside its cgroup: signalled %v, dead %v; want it killed by its pid", events, dead)
				}

				return
			}

			if err != nil {
				t.Fatalf("Launch: %v", err)
			}

			if boot, err := readJailBoot(filepath.Join(h.p.jailFor(theInstance).dir(), hadCgroupFile)); err != nil ||
				boot != thisBoot {
				t.Fatalf("a launch in its cgroup recorded %q, %v; want this boot's record that its VMM was found there",
					boot, err)
			}
		})
	}
}

// writeBootRecord writes a boot record named file into id's jail, as a claim or a stop leaves one.
func writeBootRecord(t *testing.T, h *harness, id, file, boot string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(h.p.jailFor(id).dir(), file), []byte(boot+"\n"), 0o600); err != nil {
		t.Fatalf("write %s's %s: %v", id, file, err)
	}
}

// EVERY PATH THAT STARTS A VMM PROVES IT THROUGH awaitAPI (#2260): each function that calls
// startVMM calls awaitAPI, where the proof is, after it, and nothing else of the VMM's between.
func TestEveryVMMStartIsProvedInItsCgroup(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	starts := 0

	// EVERY NON-TEST FILE OF THE PACKAGE, so a start added anywhere is held to it.
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}

		parsed, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}

		for _, d := range parsed.Decls {
			f, ok := d.(*ast.FuncDecl)
			if !ok || f.Body == nil || f.Name.Name == "startVMM" {
				continue
			}

			var calls []string

			ast.Inspect(f.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
						calls = append(calls, sel.Sel.Name)
					}
				}

				return true
			})

			for i, name := range calls {
				if name != "startVMM" {
					continue
				}

				starts++

				// THE NEXT CALL ON THE PROVIDER THAT ISN'T AN ERROR'S WRAPPING IS THE PROOF'S.
				next := ""

				for _, later := range calls[i+1:] {
					if later != "Errorf" && later != "Join" && later != "Is" {
						next = later

						break
					}
				}

				if next != "awaitAPI" {
					t.Errorf("%s: %s starts a VMM and next calls %s, not awaitAPI, where its cgroup is proved",
						file, f.Name.Name, next)
				}
			}
		}
	}

	if starts != 3 {
		t.Fatalf("found %d starts of a VMM, want the three this proves (a launch, a restore, a resume)", starts)
	}
}
