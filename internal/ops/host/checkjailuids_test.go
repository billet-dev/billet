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

		reg, ok := call.Args[2].(*ast.CallExpr)
		if !ok || calleeName(reg) != "Host" || len(stmt.Body.List) != 1 {
			return true
		}

		_, returns := stmt.Body.List[0].(*ast.ReturnStmt)
		asked = asked || returns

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
			registerOther(t, reg, t.TempDir())
		}, refused: "would be refused at its start"},
		"the same base intersecting": {prepare: func(t *testing.T, reg jailuid.Registry, nodeBase string) {
			registerOther(t, reg, nodeBase)
		}},
		"an unreadable registry": {prepare: func(t *testing.T, reg jailuid.Registry, _ string) {
			if err := os.Mkdir(reg.Dir, 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(reg.Dir, "stray"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, refused: "could not read"},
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
