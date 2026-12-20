package host

import (
	"errors"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/deployarchive"
	"github.com/billet-dev/billet/internal/hostauthority"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/wirecert"
)

// newAuthoritylessBackupFixture is a commissioned deployment with no GitHub whose
// control plane serves its node wire at listen, and which has never minted an
// authority: neither the CA directory nor the marker that one was made (#2379).
func newAuthoritylessBackupFixture(t *testing.T, listen string) backupFixture {
	t.Helper()

	f := newBackupFixture(t, true)

	body := "server:\n  listen: " + listen + "\n  state_dir: " + f.stateDir +
		"\n  max_vcpu: 8\n  max_memory: 32GiB\n  jobs: false\n"
	if err := os.WriteFile(f.configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}

	for _, path := range []string{wirecert.CADir(f.stateDir), wirecert.AuthorityMarkerPath(f.stateDir)} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatalf("remove %s: %v", path, err)
		}
	}

	return f
}

func caFiles(t *testing.T, stateDir string) []string {
	t.Helper()

	entries, err := os.ReadDir(wirecert.CADir(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		t.Fatalf("read the CA directory: %v", err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}

	return names
}

// TestABackupOfALoopbackWireMakesTheAuthorityItCarries. A control plane whose node
// wire serves no TLS never reads an authority, so nothing ever minted one, and every
// backup of it refused (#2379: the nightly backup of every browser deployment). The
// backup now makes it, and the archive carries that authority.
func TestABackupOfALoopbackWireMakesTheAuthorityItCarries(t *testing.T) {
	stubLifecycleLock(t)

	f := newAuthoritylessBackupFixture(t, "127.0.0.1:7717")
	dest := filepath.Join(t.TempDir(), "backup")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest}); err != nil {
		t.Fatalf("billet local backup of a loopback wire with no authority yet: %v", err)
	}

	// READ BEFORE ANYTHING LOADS IT: a load backfills a missing marker, so the marker is
	// asked first, and the fingerprint read from the certificate rather than a loader.
	if _, err := os.Stat(wirecert.AuthorityMarkerPath(f.stateDir)); err != nil {
		t.Errorf("the backup made an authority without the marker that it exists: %v", err)
	}

	if names := caFiles(t, f.stateDir); !slices.Contains(names, "ca.crt") || !slices.Contains(names, "ca.key") {
		t.Fatalf("the backup left %v in the CA directory; want ca.crt and ca.key", names)
	}

	certPEM, err := os.ReadFile(filepath.Join(wirecert.CADir(f.stateDir), "ca.crt"))
	if err != nil {
		t.Fatalf("read the authority's certificate: %v", err)
	}

	onDisk, err := wirecert.FingerprintOfCAPEM(certPEM)
	if err != nil {
		t.Fatalf("the authority's certificate does not read: %v", err)
	}

	a, err := deployarchive.Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("the archive it wrote does not open: %v", err)
	}

	if a.Manifest.Authority.Fingerprint != onDisk {
		t.Errorf("the archive carries authority %q, and the one on disk is %q", a.Manifest.Authority.Fingerprint, onDisk)
	}
}

// TestTheBackupMakesNoAuthorityForAnIdentityThatChanged. The identity the backup peeked
// before its exclusion is read again under it, and an authority is made only for the
// deployment the directory holds then: one for another would sit beside an identity it
// does not belong to.
func TestTheBackupMakesNoAuthorityForAnIdentityThatChanged(t *testing.T) {
	stubLifecycleLock(t)

	f := newAuthoritylessBackupFixture(t, "127.0.0.1:7717")

	acc, err := hostauthority.Open(t.Context(), f.stateDir, hostauthority.Intent{Wait: hostauthority.Wait})
	if err != nil {
		t.Fatalf("take the exclusion: %v", err)
	}

	t.Cleanup(func() {
		if err := acc.Release(); err != nil {
			t.Errorf("release the exclusion: %v", err)
		}
	})

	other := strings.Repeat("0", len(f.deployment))
	if other == f.deployment {
		t.Fatalf("the fixture's deployment %q is the stand-in for another", f.deployment)
	}

	err = mintLoopbackAuthority(acc, f.stateDir, other)
	if err == nil || !strings.Contains(err.Error(), "the one this backup began with") {
		t.Fatalf("making an authority for %s beside %s answered %v; want the refusal", other, f.deployment, err)
	}

	if names := caFiles(t, f.stateDir); len(names) != 0 {
		t.Errorf("the refused mint left %v in the CA directory", names)
	}

	// AN IDENTITY THAT CANNOT BE READ, OR IS GONE, IS REFUSED TOO, never taken as the one
	// peeked: the directory's word is what the authority is made for.
	idPath := state.DeploymentIDPath(f.stateDir)

	held, err := os.ReadFile(idPath)
	if err != nil {
		t.Fatalf("read the identity: %v", err)
	}

	for _, tc := range []struct {
		name  string
		stage func() error
		says  string
	}{
		{"unreadable", func() error { return os.WriteFile(idPath, []byte("not a deployment id\n"), 0o600) },
			"read the deployment identity again"},
		{"gone", func() error { return os.Remove(idPath) }, "holds no deployment identity any more"},
	} {
		if err := tc.stage(); err != nil {
			t.Fatalf("stage an identity that is %s: %v", tc.name, err)
		}

		err := mintLoopbackAuthority(acc, f.stateDir, f.deployment)
		if err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("making an authority beside an identity that is %s answered %v; want %q", tc.name, err, tc.says)
		}

		if names := caFiles(t, f.stateDir); len(names) != 0 {
			t.Errorf("the mint refused for an identity that is %s left %v", tc.name, names)
		}
	}

	if err := os.WriteFile(idPath, held, 0o600); err != nil {
		t.Fatalf("put the identity back: %v", err)
	}

	if err := mintLoopbackAuthority(acc, f.stateDir, f.deployment); err != nil {
		t.Fatalf("making the authority for the deployment the directory holds: %v", err)
	}
}

// TestABackupOfALoopbackWireNeverReplacesALostAuthority. Where the marker says an
// authority was made and its files are gone, the backup refuses as it always did and
// mints nothing: a replacement would fail every certificate the old one issued.
func TestABackupOfALoopbackWireNeverReplacesALostAuthority(t *testing.T) {
	stubLifecycleLock(t)

	f := newAuthoritylessBackupFixture(t, "127.0.0.1:7717")

	if err := os.WriteFile(wirecert.AuthorityMarkerPath(f.stateDir), []byte(f.deployment+"\n"), 0o600); err != nil {
		t.Fatalf("write the marker: %v", err)
	}

	if _, err := wirecert.LoadOrCreateCA(f.stateDir, f.deployment); !errors.Is(err, wirecert.ErrAuthorityLost) {
		t.Fatalf("the staged marker does not read as a lost authority (err %v), so this test stages nothing", err)
	}

	dest := filepath.Join(t.TempDir(), "backup")

	err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest})
	if !errors.Is(err, wirecert.ErrAuthorityLost) {
		t.Fatalf("a backup over a lost authority answered %v; want ErrAuthorityLost", err)
	}

	if names := caFiles(t, f.stateDir); len(names) != 0 {
		t.Errorf("a refused backup left %v in the CA directory", names)
	}
}

// TestABackupOfATLSWireDoesNotMakeAnAuthority. A control plane serving its node wire
// over TLS minted its authority at its first start, so one missing here is not the
// backup's to make: it refuses, naming the authority, and mints nothing.
func TestABackupOfATLSWireDoesNotMakeAnAuthority(t *testing.T) {
	stubLifecycleLock(t)

	f := newAuthoritylessBackupFixture(t, "10.0.0.1:7717")
	dest := filepath.Join(t.TempDir(), "backup")

	err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest})
	if !errors.Is(err, wirecert.ErrAuthorityLost) || !strings.Contains(err.Error(), "holds no certificate authority") {
		t.Fatalf("a backup of a TLS wire with no authority answered %v; want its refusal", err)
	}

	if names := caFiles(t, f.stateDir); len(names) != 0 {
		t.Errorf("the backup of a TLS wire made %v", names)
	}
}

// orderedCall is one call a structural test looks for: where it is, and whether it runs
// later than its statement (a defer, a goroutine or a closure).
type orderedCall struct {
	pos      token.Pos
	deferred bool
}

// qualifiedCallee is a call's function as its source names it: a bare name, or a
// package's or receiver's name, a dot and the selector.
func qualifiedCallee(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		if x, ok := fn.X.(*ast.Ident); ok {
			return x.Name + "." + fn.Sel.Name
		}
	}

	return ""
}

// callsIn is every call in fn's body to the names it is asked about.
func callsIn(fn *ast.FuncDecl, names []string) map[string][]orderedCall {
	want := map[string]bool{}
	for _, name := range names {
		want[name] = true
	}

	found := map[string][]orderedCall{}

	var stack []ast.Node

	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}

		if call, ok := n.(*ast.CallExpr); ok && want[qualifiedCallee(call)] {
			c := orderedCall{pos: call.Pos()}

			for _, outer := range stack {
				switch outer.(type) {
				case *ast.DeferStmt, *ast.GoStmt, *ast.FuncLit:
					c.deferred = true
				}
			}

			found[qualifiedCallee(call)] = append(found[qualifiedCallee(call)], c)
		}

		stack = append(stack, n)

		return true
	})

	return found
}

// headCalls is where each statement directly in block calls name as the statement
// itself runs: in an if's or a switch's initialiser and condition, or anywhere in a
// statement with no body of its own; never in a branch, an else, a case, a closure or
// the right of a && or ||.
func headCalls(block *ast.BlockStmt, name string) []token.Pos {
	var heads []ast.Node

	for _, stmt := range block.List {
		switch st := stmt.(type) {
		case *ast.IfStmt:
			heads = append(heads, st.Init, st.Cond)
		case *ast.SwitchStmt:
			heads = append(heads, st.Init, st.Tag)
		case *ast.AssignStmt, *ast.ExprStmt, *ast.DeclStmt, *ast.ReturnStmt:
			heads = append(heads, st)
		}
	}

	var found []token.Pos

	for _, head := range heads {
		if head == nil {
			continue
		}

		var visit func(n ast.Node) bool

		visit = func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.BinaryExpr:
				// THE RIGHT OF && OR || RUNS ONLY ON THE LEFT'S ANSWER.
				if x.Op == token.LAND || x.Op == token.LOR {
					ast.Inspect(x.X, visit)
					return false
				}
			case *ast.CallExpr:
				if qualifiedCallee(x) == name {
					found = append(found, x.Pos())
				}
			}

			return true
		}

		ast.Inspect(head, visit)
	}

	return found
}

// noTLSBranch is the body of the statement directly in fn's body that branches on a wire
// that serves no TLS, and that statement's index there; nil if there is none.
func noTLSBranch(fn *ast.FuncDecl) (*ast.BlockStmt, int) {
	for i, stmt := range fn.Body.List {
		st, ok := stmt.(*ast.IfStmt)
		if !ok || st.Init != nil {
			continue
		}

		not, ok := st.Cond.(*ast.UnaryExpr)
		if !ok || not.Op != token.NOT {
			continue
		}

		if call, ok := not.X.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "WireServesTLS" {
				return st.Body, i
			}
		}
	}

	return nil, -1
}

// refusesOnErr says whether stmt is `if err != nil { return … }` with nothing else in
// its branch and no else.
func refusesOnErr(stmt ast.Stmt) bool {
	st, ok := stmt.(*ast.IfStmt)
	if !ok || st.Init != nil || st.Else != nil || len(st.Body.List) != 1 {
		return false
	}

	cond, ok := st.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.NEQ {
		return false
	}

	x, okX := cond.X.(*ast.Ident)
	y, okY := cond.Y.(*ast.Ident)
	_, returns := st.Body.List[0].(*ast.ReturnStmt)

	return okX && okY && x.Name == "err" && y.Name == "nil" && returns
}

// TestTheBackupMintsAfterItsLedgerAndHandsTheAuthorityBack holds the order the tests
// above cannot reach without root or a ledger that refuses (#2379): the backup makes the
// authority only once its ledger's source is resolved and before its archive is written,
// and the mint reads the identity again, makes the authority, then hands it back. Each is
// called exactly once, as its own statement runs: the ledger source, the archive and the
// mint's three steps directly in their function's body, the mint directly in the branch
// of a wire that serves no TLS, never in another branch, an else, a defer, a goroutine or
// a closure.
func TestTheBackupMintsAfterItsLedgerAndHandsTheAuthorityBack(t *testing.T) {
	backup := findFunc(t, "runLocalBackup")
	mint := findFunc(t, "mintLoopbackAuthority")

	branch, at := noTLSBranch(backup)
	if branch == nil {
		t.Fatal("runLocalBackup has no `if !….WireServesTLS() { … }` directly in its body")
	}

	// THE MINT ONLY ONCE THE LEDGER'S SOURCE IS PROVED: the statement after the one that
	// resolves it refuses on its error, and the wire's branch comes after that refusal.
	resolved := -1

	for i, stmt := range backup.Body.List {
		if len(headCalls(&ast.BlockStmt{List: []ast.Stmt{stmt}}, "ledgerSource")) > 0 {
			resolved = i
		}
	}

	switch {
	case resolved < 0 || resolved+1 >= len(backup.Body.List) || !refusesOnErr(backup.Body.List[resolved+1]):
		t.Error("runLocalBackup does not refuse on ledgerSource's error in the statement right after it")
	case at <= resolved+1:
		t.Error("runLocalBackup's branch on a wire that serves no TLS comes before ledgerSource's error is refused")
	}

	for _, tc := range []struct {
		fn    *ast.FuncDecl
		order []string
		in    map[string]*ast.BlockStmt
	}{
		{backup, []string{"ledgerSource", "mintLoopbackAuthority", "deployarchive.Write"}, map[string]*ast.BlockStmt{
			"ledgerSource": backup.Body, "mintLoopbackAuthority": branch, "deployarchive.Write": backup.Body,
		}},
		{mint, []string{"state.PeekDeploymentID", "wirecert.LoadOrCreateCA", "acc.HandBack"}, map[string]*ast.BlockStmt{
			"state.PeekDeploymentID": mint.Body, "wirecert.LoadOrCreateCA": mint.Body, "acc.HandBack": mint.Body,
		}},
	} {
		fn := tc.fn.Name.Name
		calls := callsIn(tc.fn, tc.order)

		for i, name := range tc.order {
			if len(calls[name]) != 1 {
				t.Fatalf("%s calls %s %d times; want once", fn, name, len(calls[name]))
			}

			c := calls[name][0]
			if c.deferred {
				t.Errorf("%s calls %s later than its statement (deferred, in a goroutine or a closure)", fn, name)
			}

			if !slices.Contains(headCalls(tc.in[name], name), c.pos) {
				t.Errorf("%s calls %s somewhere it may be skipped, not as a statement of its own block runs", fn, name)
			}

			if i > 0 && calls[tc.order[i-1]][0].pos >= c.pos {
				t.Errorf("%s calls %s before %s; want %v in that order", fn, name, tc.order[i-1], tc.order)
			}
		}
	}
}
