package app

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jailuid"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/simulated"
)

const (
	declaredFSID = "3ca15a40-d93c-4e23-8289-ff75d0d39b85"
	reachedFSID  = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

// A NODE DOES NOT START ON A CLUSTER OTHER THAN THE ONE ITS OPERATOR DECLARED (#2398), and records nothing first; one
// whose cluster does not answer starts, saying so, and one on the declared cluster, or declaring none, goes on. Not
// parallel: it steers PATH.
func TestANodeStartsOnlyOnTheClusterItDeclares(t *testing.T) {
	for _, tc := range []struct {
		name, declared, ceph string
		refused              bool
		said                 string
	}{
		{"another cluster", declaredFSID, "echo " + reachedFSID, true, ""},
		{"the declared cluster", declaredFSID, "echo " + declaredFSID, false, ""},
		{"no answer", declaredFSID, "echo 'timed out' >&2; exit 1", false, "could not tell"},
		{"none declared", "", "echo " + reachedFSID, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			for _, name := range []string{"rbd", "ceph"} {
				if err := forkSafeWriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+tc.ceph+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			t.Setenv("PATH", bin)

			state := t.TempDir()
			cfg := &config.Config{Node: &config.NodeConfig{
				Name: "epyc-1", Provider: config.ProviderFirecracker, StateDir: state,
				Firecracker: &config.FirecrackerConfig{ChrootBase: filepath.Join(state, "jails")},
				Ceph: &config.CephConfig{User: "billet", ImagePool: "billet-images", CachePool: "billet-cache",
					FSID: tc.declared},
			}}

			var said bytes.Buffer

			err := holdDeclaredCluster(t.Context(), cfg, slog.New(slog.NewTextHandler(&said, nil)))
			if provider.IsStoreElsewhere(err) != tc.refused || (err != nil) != tc.refused {
				t.Fatalf("holdDeclaredCluster = %v, want refused %t", err, tc.refused)
			}

			if (tc.said == "") != (said.Len() == 0) || !strings.Contains(said.String(), tc.said) {
				t.Errorf("it said %q, want %q", said.String(), tc.said)
			}

			// AND THE NODE'S START ASKS IT, before it claims the deployment or records that it ran.
			cfg.Node.LockDir = t.TempDir()
			cfg.Node.ServerAddr = "http://127.0.0.1:1"

			n, err := OpenNode(t.Context(), cfg, NodeOptions{InvocationID: "inv-1", JailUIDs: jailuid.Registry{
				Dir: filepath.Join(t.TempDir(), "jail-uids")}})
			if err == nil {
				t.Cleanup(func() { _ = n.Close() })
			}

			if provider.IsStoreElsewhere(err) != tc.refused {
				t.Fatalf("OpenNode = %v, want refused for its cluster %t", err, tc.refused)
			}

			// WHAT GOES ON HAS RECORDED THAT IT RAN, whatever this machine then lacks to run a microVM; what is
			// refused has recorded nothing.
			left := entries(t, state)
			if tc.refused && len(left) != 0 || !tc.refused && !slices.Contains(left, "endings.json") {
				t.Errorf("the start recorded %v (%v), refused %t", left, err, tc.refused)
			}
		})
	}
}

// A NODE REGISTERS THE CLUSTER ITS OPERATOR DECLARED BESIDE ITS STORE (#2398), at its start and at every reading after,
// and one that declares none says none.
func TestANodeRegistersTheClusterItDeclares(t *testing.T) {
	t.Parallel()

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	for _, fsid := range []string{declaredFSID, ""} {
		cfg := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{FSID: fsid}}}
		if c := nodeCapability(t.Context(), cfg, p, nil, slog.New(slog.DiscardHandler)); c == nil || c.DeclaredFSID != fsid {
			t.Errorf("a node declaring %q registers %+v", fsid, c)
		}
	}

	if c := nodeCapability(t.Context(), &config.Config{Node: &config.NodeConfig{}}, p, nil,
		slog.New(slog.DiscardHandler)); c == nil || c.DeclaredFSID != "" {
		t.Errorf("a node with no Ceph registers %+v", c)
	}

	src, err := os.ReadFile("node.go")
	if err != nil {
		t.Fatal(err)
	}

	if n := strings.Count(string(src), "nodeCapability(ctx, cfg, n.provider, homes,"); n != 2 ||
		strings.Contains(string(src), "NodeWorkspaceCapability(") {
		t.Errorf("node.go reads its capability through nodeCapability %d times, want both, and no other way", n)
	}
}
