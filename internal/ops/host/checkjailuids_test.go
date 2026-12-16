package host

import (
	"bytes"
	"go/ast"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jailuid"
	"github.com/billet-dev/billet/internal/state"
)

// AND A FIRECRACKER HOST'S CHECK ASKS IT OF THE HOST'S REGISTRY, its error returned: a real
// check needs the jailer and KVM, so the call is held by the source.
func TestTheFirecrackerCheckAsksTheJailUIDRegistry(t *testing.T) {
	t.Parallel()

	fn := findFunc(t, "checkFirecrackerHost")

	var asked bool

	ast.Inspect(fn.Body, func(n ast.Node) bool {
		stmt, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}

		assign, ok := stmt.Init.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			return true
		}

		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok || calleeName(call) != "checkJailUIDs" || len(call.Args) != 3 {
			return true
		}

		// THE HOST'S REGISTRY, by jailuid.Host itself.
		reg, ok := call.Args[2].(*ast.CallExpr)
		if !ok {
			return true
		}

		sel, ok := reg.Fun.(*ast.SelectorExpr)
		if pkg, isIdent := sel.X.(*ast.Ident); !ok || !isIdent || pkg.Name != "jailuid" || sel.Sel.Name != "Host" {
			return true
		}

		// ITS ERROR, AND NOTHING ELSE: `if err := ...; err != nil { return err }`.
		bound, ok := assign.Lhs[0].(*ast.Ident)
		if !ok || len(stmt.Body.List) != 1 {
			return true
		}

		cond, ok := stmt.Cond.(*ast.BinaryExpr)
		if !ok || cond.Op.String() != "!=" {
			return true
		}

		if x, isIdent := cond.X.(*ast.Ident); !isIdent || x.Name != bound.Name {
			return true
		}

		ret, ok := stmt.Body.List[0].(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 1 {
			return true
		}

		if got, isIdent := ret.Results[0].(*ast.Ident); isIdent && got.Name == bound.Name {
			asked = true
		}

		return true
	})

	if !asked {
		t.Fatal("checkFirecrackerHost does not return checkJailUIDs' answer for the host's registry")
	}
}

// `billet check` SAYS WHAT THIS NODE'S START WOULD BE TOLD BY THE HOST'S JAIL-UID REGISTRY
// (#1336): fatal where another deployment on another chroot base holds an intersecting range,
// as the node refuses to start, and where the registry cannot be read; a range shared on one
// base, or a registry with none, passes and is said.
func TestCheckSaysWhatTheJailUIDRegistryWouldTellTheNode(t *testing.T) {
	t.Parallel()

	nodeCfg := func(t *testing.T, base string) *config.Config {
		t.Helper()

		return &config.Config{Node: &config.NodeConfig{StateDir: t.TempDir(), Firecracker: &config.FirecrackerConfig{
			ChrootBase: base, JailUIDMin: config.DefaultJailUIDMin, JailUIDCount: config.DefaultJailUIDCount,
		}}}
	}

	registerOther := func(t *testing.T, reg jailuid.Registry, base string) {
		t.Helper()

		b, err := jailuid.BaseOf(base)
		if err != nil {
			t.Fatal(err)
		}

		if err := reg.Register("fedcba9876543210fedcba9876543210", jailuid.Range{Min: config.DefaultJailUIDMin + 3,
			Count: 1}, b, func(jailuid.Range) (bool, error) { return false, nil }); err != nil {
			t.Fatal(err)
		}
	}

	for name, tc := range map[string]struct {
		prepare func(t *testing.T, reg jailuid.Registry, nodeBase string)
		refused string
	}{
		"an empty registry": {prepare: func(*testing.T, jailuid.Registry, string) {}},
		"another base intersecting": {prepare: func(t *testing.T, reg jailuid.Registry, _ string) {
			t.Helper()
			registerOther(t, reg, t.TempDir())
		}, refused: "would be refused at its start"},
		"the same base intersecting": {prepare: func(t *testing.T, reg jailuid.Registry, nodeBase string) {
			t.Helper()
			registerOther(t, reg, nodeBase)
		}},
		"an unreadable registry": {prepare: func(t *testing.T, reg jailuid.Registry, _ string) {
			t.Helper()

			if err := os.Mkdir(reg.Dir, 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(reg.Dir, "stray"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, refused: "cannot tell"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
			nodeBase := t.TempDir()
			tc.prepare(t, reg, nodeBase)

			var out bytes.Buffer

			err := checkJailUIDs(cli.Env{Stdout: &out, Stderr: &bytes.Buffer{}}, nodeCfg(t, nodeBase), reg)

			switch {
			case tc.refused == "" && err != nil:
				t.Fatalf("checkJailUIDs = %v, want passed", err)
			case tc.refused == "" && !strings.Contains(out.String(), "intersect no other deployment's"):
				t.Fatalf("checkJailUIDs printed %q, want the registry's word", out.String())
			case tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)):
				t.Fatalf("checkJailUIDs = %v, want refused saying %q", err, tc.refused)
			}
		})
	}
}

// CHECK PASSES OVER THIS NODE'S OWN ENTRY, AS ITS START DOES: its range registered on another base
// (a chroot base moved once its jails were gone) refuses nobody's start, its own least, so check
// passes; the identity read where the node reads it.
func TestCheckPassesOverTheNodesOwnEntry(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()

	deployment, err := state.DeploymentID(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}

	old, err := jailuid.BaseOf(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	r := jailuid.Range{Min: config.DefaultJailUIDMin, Count: config.DefaultJailUIDCount}
	if err := reg.Register(deployment, r, old, func(jailuid.Range) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Node: &config.NodeConfig{StateDir: stateDir, Firecracker: &config.FirecrackerConfig{
		ChrootBase: t.TempDir(), JailUIDMin: r.Min, JailUIDCount: r.Count,
	}}}

	var out bytes.Buffer
	if err := checkJailUIDs(cli.Env{Stdout: &out, Stderr: &bytes.Buffer{}}, cfg, reg); err != nil {
		t.Fatalf("checkJailUIDs beside the node's own entry on another base = %v, want passed", err)
	}

	if !strings.Contains(out.String(), "(0 other registered") {
		t.Errorf("checkJailUIDs printed %q, want the node's own entry not counted as another's", out.String())
	}
}

// A CHECK WITHOUT ROOT, REFUSED THE REGISTRY, SAYS IT COULD NOT TELL AND FAILS NOTHING: the node
// runs as root, and its egress is judged the same way.
func TestCheckWithoutRootCouldNotTellTheJailUIDs(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}

	reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
	if err := os.Mkdir(reg.Dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(reg.Dir, 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(reg.Dir, 0o700); err != nil {
			t.Error(err)
		}
	})

	cfg := &config.Config{Node: &config.NodeConfig{StateDir: t.TempDir(), Firecracker: &config.FirecrackerConfig{
		ChrootBase: t.TempDir(), JailUIDMin: config.DefaultJailUIDMin, JailUIDCount: config.DefaultJailUIDCount,
	}}}

	var out bytes.Buffer
	if err := checkJailUIDs(cli.Env{Stdout: &out, Stderr: &bytes.Buffer{}}, cfg, reg); err != nil {
		t.Fatalf("checkJailUIDs refused for want of root = %v, want passed", err)
	}

	if !strings.Contains(out.String(), "could not tell") || !strings.Contains(out.String(), "needs root") {
		t.Errorf("checkJailUIDs printed %q, want it to say it could not tell for want of root", out.String())
	}
}
