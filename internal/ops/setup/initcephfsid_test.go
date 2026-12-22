package setup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

const (
	initFSIDA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	initFSIDB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

// INIT DECLARES THE CLUSTER ITS HOST REACHES, AND A RE-RUN KEEPS WHAT WAS DECLARED (#2398): never replaced by whatever
// the host reaches by then, nor dropped because Ceph does not answer; only --ceph-fsid changes it. Not parallel: it
// steers the cluster every init reads.
func TestInitDeclaresTheClusterItsHostReaches(t *testing.T) {
	wasRead, wasOS := readCephFSID, cli.HostOS

	t.Cleanup(func() { readCephFSID, cli.HostOS = wasRead, wasOS })

	cli.HostOS = "linux"

	var asked config.CephConfig

	// init in dir, answering the fsid of the config it wrote: the one there, or, where it differs, the one beside it.
	run := func(dir, answer string, answered error, extra ...string) (string, error) {
		readCephFSID = func(_ context.Context, cfg config.CephConfig) (string, error) {
			asked = cfg

			return answer, answered
		}

		path := filepath.Join(dir, "billet.yaml")

		if err := Init(t.Context(), processEnv(), append([]string{"--config", path, "--org", "acme", "--provider",
			"firecracker", "--ceph-user", "billet-n1", "--ceph-keyring", "/etc/ceph/n1.keyring"}, extra...)); err != nil {
			return "", err
		}

		if _, err := os.Stat(path + ".new"); err == nil {
			path += ".new"
		}

		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		cfg, err := config.ParseUnvalidated(path, raw)
		if err != nil {
			t.Fatalf("the generated config does not parse: %v", err)
		}

		return cfg.Node.Ceph.FSID, nil
	}

	down := errors.New("timed out")

	for _, tc := range []struct {
		name, declared, answer string
		answered               error
		extra                  []string
		want                   string
	}{
		{"no cluster answers", "", "", down, nil, ""},
		{"the cluster reached", "", initFSIDA, nil, nil, initFSIDA},
		{"a re-run reaching another", initFSIDA, initFSIDB, nil, nil, initFSIDA},
		{"a re-run no cluster answers", initFSIDA, "", down, nil, initFSIDA},
		{"the operator's word", initFSIDA, initFSIDA, nil, []string{"--ceph-fsid", strings.ToUpper(initFSIDB)}, initFSIDB},
	} {
		dir := t.TempDir()

		if tc.declared != "" {
			if got, err := run(dir, tc.declared, nil); err != nil || got != tc.declared {
				t.Fatalf("%s: the first init wrote %q (%v), want %q", tc.name, got, err, tc.declared)
			}
		}

		if got, err := run(dir, tc.answer, tc.answered, tc.extra...); err != nil || got != tc.want {
			t.Errorf("%s: init wrote node.ceph.fsid %q (%v), want %q", tc.name, got, err, tc.want)
		}
	}

	if asked.User != "billet-n1" || asked.KeyringPath != "/etc/ceph/n1.keyring" {
		t.Errorf("the cluster was asked as %+v, want as the identity init was given", asked)
	}

	if _, err := run(t.TempDir(), "", nil, "--ceph-fsid", "home"); err == nil || !strings.Contains(err.Error(), "--ceph-fsid") {
		t.Errorf("--ceph-fsid home = %v, want it refused", err)
	}

	// A CONFIG FOR ANOTHER HOST NEVER DECLARES THIS ONE'S CLUSTER.
	readCephFSID = func(context.Context, config.CephConfig) (string, error) {
		t.Error("a config for another host read this one's cluster")

		return initFSIDA, nil
	}

	if got := chooseCephFSID(t.Context(), io.Discard, "", "", false, "", ""); got != "" {
		t.Errorf("a config for another host declares %q", got)
	}
}

// AN INVENTORY BLOCK FOR ANOTHER MACHINE NEVER TAKES THE CLUSTER THIS HOST'S CONFIG DECLARES (#2398), one for this host
// keeps it, and the command it prints to emit again with an App carries what was declared.
func TestAnAnsibleBlockDeclaresOnlyItsOwnHostsCluster(t *testing.T) {
	path := filepath.Join(t.TempDir(), "billet.yaml")
	if err := os.WriteFile(path, []byte("node:\n  ceph:\n    fsid: "+initFSIDA+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	another := []string{"--max-vcpu", "8", "--max-memory", "32GiB", "--arch", "x64"}

	for _, tc := range []struct {
		name  string
		extra []string
		want  string
	}{
		{"this host", nil, initFSIDA},
		{"another", another, ""},
		{"another whose cluster is given", append([]string{"--ceph-fsid", initFSIDB}, another...), initFSIDB},
	} {
		var out, notes bytes.Buffer

		env := processEnv()
		env.Stdout, env.Stderr = &out, &notes

		if err := Init(t.Context(), env, append([]string{"--config", path, "--emit", "ansible", "--org", "acme",
			"--provider", "firecracker"}, tc.extra...)); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}

		for _, fsid := range []string{initFSIDA, initFSIDB} {
			if got := strings.Contains(out.String(), "fsid: "+fsid); got != (fsid == tc.want) {
				t.Errorf("%s: the block declares %s: %t, want %q", tc.name, fsid, got, tc.want)
			}

			if got := strings.Contains(out.String()+notes.String(), "--ceph-fsid "+fsid); got != (fsid == tc.want) {
				t.Errorf("%s: the command to emit again carries %s: %t, want %q", tc.name, fsid, got, tc.want)
			}
		}
	}
}
