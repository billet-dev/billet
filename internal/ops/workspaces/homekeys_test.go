package workspaces

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
)

// AN OWED HOME KEY IS LISTED, AND SETTLED ONLY ONCE THE CLUSTER ITS OPERATOR NAMED SAYS IT IS GONE (#1280), through
// the real commands and a stand-in for the ceph client alone.
func TestAnOwedHomeKeyIsListedAndSettledOnItsClustersWord(t *testing.T) {
	cfgPath := secretsHost(t)

	const (
		compute = "00112233445566778899aabbccddeeff"
		fsid    = "0b7e5a40-d93c-4e23-8289-ff75d0d39b85"
		place   = "cephfs " + fsid + " homes/billet"
		entity  = "billet-home-homes-billet-h0123456789abcdef0123456789abcdef-" + compute
	)

	a, db, closeDB, err := app.OpenOperator(t.Context(), cfgPath)
	if err != nil {
		t.Fatalf("OpenOperator: %v", err)
	}

	if out, err := runHomes(t, "keys", "--config", cfgPath); err != nil ||
		!strings.Contains(out, "No home key is owed its revocation") {
		t.Fatalf("a ledger with no key listed %q, %v", out, err)
	}

	_, err = a.RecordForgottenHomeKeys(t.Context(), place, alloc.HomeOwner{Org: 9, User: 7},
		[]alloc.HomeKey{{Compute: compute, Entity: entity}})

	if err != nil {
		t.Fatalf("RecordForgottenHomeKeys: %v", err)
	}

	// THE CLUSTER: the exit status in `status` is what it answers of the key.
	bin := t.TempDir()
	status, asked := filepath.Join(bin, "status"), filepath.Join(bin, "asked")
	script := "#!/bin/sh\necho \"$*\" >> " + asked + "\ncase \"$*\" in\n*'mon dump'*) echo '{\"fsid\":\"" + fsid +
		"\",\"mons\":[{\"name\":\"a\",\"public_addrs\":{\"addrvec\":[{\"type\":\"v2\",\"addr\":\"10.20.0.5:3300\"}]}}]}' ;;\n" +
		"*'auth get client." + entity + "') echo secret-key; exit $(cat " + status + ") ;;\n*) exit 99 ;;\nesac\n"

	if err := forkSafeWriteFile(filepath.Join(bin, "ceph"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	conf := filepath.Join(bin, "old.conf")
	if err := os.WriteFile(conf, []byte("[global]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{compute, "--by", "ana"}, "pass --conf PATH"},
		{[]string{compute, "--conf", conf}, "pass --by NAME"},
		{[]string{compute, "--conf", conf, "--by", "ana", "--id", ""}, "--id names no identity"},
		{[]string{compute, "--conf", conf, "--by", "--keyring"}, "reads as an option"},
		{[]string{"--conf", conf, "--by", "ana"}, "usage:"},
	} {
		if _, err := runHomes(t, append([]string{"settle-key", "--config", cfgPath}, c.args...)...); err == nil ||
			!strings.Contains(err.Error(), c.says) {
			t.Errorf("settle-key %v answered %v, want it refused saying %q", c.args, err, c.says)
		}
	}

	settle := []string{"settle-key", compute, "--config", cfgPath, "--conf", conf, "--keyring", "/old/k", "--by", "ana"}

	if err := os.WriteFile(status, []byte("2"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A LEDGER BOUND TO NO DEPLOYMENT IS NOT PROVED THIS ONE'S, whatever the cluster says.
	if out, err := runHomes(t, settle...); err == nil || !strings.Contains(err.Error(), "bound to no deployment") {
		t.Fatalf("a key settled in an unbound ledger: %q, %v", out, err)
	}

	bindLedger(t, cfgPath, db)
	closeDB()

	for _, c := range []struct{ status, says string }{{"0", "still exists"}, {"13", "could not tell"}} {
		if err := os.WriteFile(status, []byte(c.status), 0o600); err != nil {
			t.Fatal(err)
		}

		out, err := runHomes(t, settle...)
		if err == nil || !strings.Contains(err.Error(), c.says) || strings.Contains(out+err.Error(), "secret-key") {
			t.Fatalf("a key the cluster answers %s of: %q, %v; want it refused saying %q", c.status, out, err, c.says)
		}

		out, err = runHomes(t, "keys", "--config", cfgPath)
		if err != nil || !strings.Contains(out, compute+"  owner 9/7  "+place) ||
			!strings.Contains(out, "client."+entity) || !strings.Contains(out, "compute not in the ledger") {
			t.Fatalf("a key still owed listed %q, %v", out, err)
		}
	}

	if err := os.WriteFile(status, []byte("2"), 0o600); err != nil {
		t.Fatal(err)
	}

	if out, err := runHomes(t, settle...); err != nil || !strings.Contains(out, "Recorded client."+entity+" revoked") {
		t.Fatalf("a key the cluster says is gone: %q, %v", out, err)
	}

	if got, err := os.ReadFile(asked); err != nil || !strings.Contains(string(got), "--id admin --conf ") ||
		!strings.Contains(string(got), "/old.conf --keyring /old/k ") || strings.Contains(string(got), conf+" ") {
		t.Errorf("the cluster was asked %q, %v; want a copy of the operator's conf, as admin, by their keyring", got, err)
	}

	if out, err := runHomes(t, "keys", "--config", cfgPath); err != nil || strings.Contains(out, compute) {
		t.Errorf("a settled key is still listed owed: %q, %v", out, err)
	}

	if out, err := runHomes(t, "keys", "--settled", "--config", cfgPath); err != nil ||
		!strings.Contains(out, compute) || !strings.Contains(out, "by operator ana") {
		t.Errorf("the settled key listed %q, %v; want it by ana", out, err)
	}
}
