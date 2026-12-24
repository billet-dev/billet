package workspaces

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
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
		{[]string{compute, "--conf", conf, "--by", strings.Repeat("a", 250)}, "--by is too long"},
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
	if out, err := runHomes(t, settle...); err == nil || !strings.Contains(err.Error(), `bound to deployment ""`) {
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
			!strings.Contains(out, "client."+entity) || !strings.Contains(out, "compute not in the ledger: a key a restored ledger forgot") {
			t.Fatalf("a key still owed listed %q, %v", out, err)
		}
	}

	// THE CONTROL PLANE'S OWN KEY IS LEFT TO IT, by its configuration and the name it makes there: beside one given in
	// another group it is said and not asked about, and alone it is refused.
	cfgPath = cephHomesHost(t, cfgPath, conf)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	homes, err := app.NewCephFSHomes(*cfg.Server.Workspaces.Homes.CephFS, secretsDeployment)
	if err != nil {
		t.Fatalf("NewCephFSHomes: %v", err)
	}
	defer homes.Close()

	own := homes.Entity(nodeapi.HomeOwner{Org: 9, User: 7}, compute)

	a, _, closeDB, err = app.OpenOperator(t.Context(), cfgPath)
	if err != nil {
		t.Fatalf("OpenOperator: %v", err)
	}

	_, err = a.RecordForgottenHomeKeys(t.Context(), "cephfs "+fsid+" homes/newer", alloc.HomeOwner{Org: 9, User: 7},
		[]alloc.HomeKey{{Compute: compute, Entity: own}})

	closeDB()

	if err != nil {
		t.Fatalf("RecordForgottenHomeKeys: %v", err)
	}

	if err := os.WriteFile(status, []byte("2"), 0o600); err != nil {
		t.Fatal(err)
	}

	if out, err := runHomes(t, settle...); err != nil || !strings.Contains(out, "Recorded client."+entity+" revoked") ||
		!strings.Contains(out, "Still owed: client."+own+", given at cephfs "+fsid+" homes/newer; the control plane revokes "+
			"it itself") {
		t.Fatalf("a key the cluster says is gone: %q, %v", out, err)
	}

	if got, err := os.ReadFile(asked); err != nil || !strings.Contains(string(got), "--id admin --conf ") ||
		!strings.Contains(string(got), "/old.conf --keyring /old/k ") || strings.Contains(string(got), conf+" ") {
		t.Errorf("the cluster was asked %q, %v; want a copy of the operator's conf, as admin, by their keyring", got, err)
	}

	if out, err := runHomes(t, "keys", "--config", cfgPath); err != nil || strings.Contains(out, entity) {
		t.Errorf("a settled key is still listed owed: %q, %v", out, err)
	}

	if out, err := runHomes(t, settle...); err == nil || !strings.Contains(err.Error(), "revokes client."+own+" itself") {
		t.Fatalf("the control plane's own key: %q, %v; want it left to it", out, err)
	}

	if got, err := os.ReadFile(asked); err != nil || strings.Contains(string(got), own) {
		t.Errorf("the cluster was asked of the control plane's own key: %q, %v", got, err)
	}

	if out, err := runHomes(t, "keys", "--config", cfgPath); err != nil || !strings.Contains(out, own) {
		t.Errorf("the control plane's own key is no longer listed owed: %q, %v", out, err)
	}

	if out, err := runHomes(t, "keys", "--settled", "--config", cfgPath); err != nil ||
		!strings.Contains(out, compute) || !strings.Contains(out, "by operator ana") {
		t.Errorf("the settled key listed %q, %v; want it by ana", out, err)
	}
}

// cephHomesHost is cfgPath's deployment with CephFS homes in the volume homes and the group newer, on conf's cluster.
func cephHomesHost(t *testing.T, cfgPath, conf string) string {
	t.Helper()

	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	withHomes := strings.Replace(string(body), "  max_memory: 32GiB\n", `  max_memory: 32GiB
  workspaces:
    golden_images: [acme-web@verified]
    max_vcpu: 4
    max_memory: 8GiB
    network:
      egress:
        allow: [registry.npmjs.org]
    homes:
      backend: cephfs
      cephfs:
        fs: homes
        group: newer
        conf_path: `+conf+"\n", 1)
	if withHomes == string(body) {
		t.Fatal("the test's configuration no longer has the line the homes block goes under")
	}

	if err := os.WriteFile(cfgPath, []byte(withHomes), 0o600); err != nil {
		t.Fatal(err)
	}

	return cfgPath
}
