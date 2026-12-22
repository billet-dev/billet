package ceph

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	storecontract "github.com/billet-dev/billet/internal/store"
)

// A CLIENT THAT DECLARES ITS CLUSTER ACTS ON NO OTHER, ITS FIRST OPERATION INCLUDED (#2398): started on a configuration
// that reaches another, its pins, its store and a command no operation bound are each refused, and nothing but the
// question of which cluster it is was asked of that one.
func TestADeclaredClusterIsTheOnlyOneActedOn(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := &twoClusters{live: "B"}
	c := pinClientDeclaring(t, h, pinFSIDA)

	if _, _, err := c.PinStore(ctx, ""); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("a pin expecting nothing = %v, want the other cluster refused", err)
	}

	if _, _, err := c.PinStore(ctx, c.storeIDOf(pinFSIDB)); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("a pin expecting the other cluster = %v, want it refused", err)
	}

	if got, err := c.StoreID(ctx); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("StoreID = %q, %v; want the other cluster refused", got, err)
	}

	if _, err := c.list(ctx, "billet-cache"); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("a listing no operation bound = %v, want the other cluster refused", err)
	}

	if err := c.execStream(ctx, c.bin, append(c.identity(), "export", "x", "-"), nil, &bytes.Buffer{}); !errors.Is(err,
		ErrStoreElsewhere) {
		t.Errorf("a stream no operation bound = %v, want the other cluster refused", err)
	}

	// WHICH CLUSTER IT REACHES IS STILL SAID, for the check that compares the two.
	if got, err := c.ReachedFSID(ctx); err != nil || got != pinFSIDB {
		t.Errorf("ReachedFSID = %q, %v; want B's", got, err)
	}

	pinnedToA := withPin(ctx, &pinned{owner: c, mons: pinMonsA, fsid: pinFSIDA})
	if got, err := c.ReachedFSID(pinnedToA); err != nil || got != pinFSIDB {
		t.Errorf("ReachedFSID under a pin of A = %q, %v; want the cluster reached, B's", got, err)
	}

	for _, call := range h.calls {
		if !slices.Contains(call, "dump") && !slices.Contains(call, "fsid") {
			t.Errorf("the other cluster was asked %v", call)
		}
	}
}

// AND ON THE CLUSTER IT DECLARES, A COMMAND NO OPERATION BOUND IS SENT THAT CLUSTER'S MONITORS (#2398), while one that
// asks this host's kernel alone is run as it is, and works while no cluster answers.
func TestAnUnboundCommandOfADeclaredClusterIsBoundToIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := &twoClusters{live: "A"}
	c := pinClientDeclaring(t, h, pinFSIDA)

	if n, err := c.list(ctx, "billet-cache"); err != nil || n != 1 {
		t.Fatalf("list = %d, %v", n, err)
	}

	if last := h.calls[len(h.calls)-1]; last[0] != "-m" || last[1] != pinMonsA {
		t.Errorf("the listing ran %v, want it sent the declared cluster's monitors", last)
	}

	for _, local := range [][]string{{"device", "list"}, {"device", "unmap", "/dev/rbd0"}, {"device", "unmap", "-o",
		"force", "/dev/rbd0"}} {
		fresh := &twoClusters{live: "B"}

		_, err := pinClientDeclaring(t, fresh, pinFSIDA).rbdCmd(ctx, true, local...)
		if err != nil || len(fresh.calls) != 1 || !slices.Contains(fresh.calls[0], "device") {
			t.Errorf("%v ran %v (%v), want it run alone, asking no cluster", local, fresh.calls, err)
		}
	}

	mapped := &twoClusters{live: "B"}
	if _, err := pinClientDeclaring(t, mapped, pinFSIDA).rbdMap(ctx, "billet-cache/x"); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("a map no operation bound = %v, want the other cluster refused", err)
	}
}

// A MONITOR MAP THAT COULD NOT BE READ IS NEVER THE ANSWER OF THE COMMAND IT WOULD HAVE BOUND (#2398): a keyring the
// client cannot find is said in ENOENT's words, and an image read as absent on it would be published as none.
func TestAnUnreadMonitorMapIsNotAMissingImage(t *testing.T) {
	t.Parallel()

	for _, code := range []int{1, 2} {
		c := pinClientDeclaring(t, &twoClusters{live: "A"}, pinFSIDA)
		c.readMonMap = func(context.Context) ([]byte, error) {
			return nil, cacheExitError{code: code, message: "auth: unable to find a keyring: (2) No such file or directory"}
		}

		if _, found, err := c.newestGeneration(t.Context(), "ubuntu", "c", false); err == nil || found {
			t.Errorf("status %d: the newest generation = %t, %v; want could-not-tell", code, found, err)
		}

		if _, err := c.list(t.Context(), "billet-cache"); isNoSuchFile(err) || exitedWith(err, enoent) {
			t.Errorf("status %d: the listing's failure %v reads as a missing image", code, err)
		}
	}
}

// A MAPPING THE KERNEL HOLDS FROM ANOTHER CLUSTER IS NOT THE DECLARED ONE'S VOLUME (#2398), whatever its pool and name
// say, and one whose cluster cannot be read is could-not-tell; a client that declares none asks nothing.
func TestAMappingOfAnotherClusterIsNotTheVolume(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, declared, mappedFrom string
		id                         string
		found                      bool
	}{
		{"the declared cluster's", pinFSIDA, pinFSIDA, "5", true},
		{"another's", pinFSIDA, pinFSIDB, "5", false},
		{"unreadable", pinFSIDA, "", "5", false},
		{"no id", pinFSIDA, pinFSIDA, "", false},
		{"none declared", "", pinFSIDB, "5", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sysfs := t.TempDir()

			if tc.mappedFrom != "" {
				dir := filepath.Join(sysfs, "bus", "rbd", "devices", "5")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(filepath.Join(dir, "cluster_fsid"), []byte(tc.mappedFrom+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			cfg := valid()
			cfg.FSID = tc.declared

			c, err := New(cfg, WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withSysfs(sysfs),
				withRunner(func(context.Context, string, []string) ([]byte, error) {
					return fmt.Appendf(nil, `[{"id":%q,"pool":"billet-cache","namespace":"","name":"v","snap":"-",`+
						`"device":"/dev/rbd5"}]`, tc.id), nil
				}))
			if err != nil {
				t.Fatal(err)
			}

			device, err := c.MappedDevice(t.Context(), storecontract.Volume{Handle: "billet-cache/v", Device: "/dev/rbd5"})
			if tc.found && (err != nil || device != "/dev/rbd5") {
				t.Errorf("MappedDevice = %q, %v; want the volume's", device, err)
			}

			if !tc.found && (!errors.Is(err, storecontract.ErrDeviceUnknown) || errors.Is(err, storecontract.ErrVolumeGone)) {
				t.Errorf("MappedDevice = %q, %v; want could-not-tell", device, err)
			}

			if tc.id == "" {
				return
			}

			// NOR THE ONE A HELD ROOT'S DISCARD WOULD FORCE FROM ITS HOST, dropping what that cluster was not written.
			if _, err := c.heldRootDevice(t.Context(), "v", 0); !tc.found &&
				(err == nil || !strings.Contains(err.Error(), "cluster")) {
				t.Errorf("heldRootDevice = %v, want it refused for its cluster", err)
			}

			if _, mapped, err := c.originRow(t.Context(), "v"); (err == nil) != tc.found || mapped != tc.found {
				t.Errorf("originRow = %t, %v; want it found %t", mapped, err, tc.found)
			}
		})
	}
}

// NOR IS IT A WORKSPACE'S OR A RESUMED ROOT'S (#2398), though its pool, its name and its image's id all agree, as a
// cluster restored from another's copy, or two whose ids collide, would have them.
func TestAWorkspaceMappingOfAnotherClusterIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, declared, mappedFrom string
		found                      bool
	}{
		{"the declared cluster's", pinFSIDA, pinFSIDA, true},
		{"another's", pinFSIDA, pinFSIDB, false},
		{"none declared", "", pinFSIDB, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sysfs := t.TempDir()

			dir := filepath.Join(sysfs, "bus", "rbd", "devices", "5")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}

			for attr, value := range map[string]string{"pool": "billet-cache", "pool_ns": "", "name": "v",
				"current_snap": "-", "client_id": "client42", "image_id": "d1d1", "cluster_fsid": tc.mappedFrom} {
				if err := os.WriteFile(filepath.Join(dir, attr), []byte(value+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			cfg := valid()
			cfg.FSID = tc.declared

			c, err := New(cfg, WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withSysfs(sysfs),
				withRunner(func(context.Context, string, []string) ([]byte, error) {
					return []byte(`{"name":"v","id":"d1d1","size":1073741824,"features":["layering"]}`), nil
				}))
			if err != nil {
				t.Fatal(err)
			}

			// THE FAKE RUNNER'S MONITOR MAP IS OF ITS OWN CLUSTER; this one answers the declared.
			c.readMonMap = func(context.Context) ([]byte, error) {
				return fmt.Appendf(nil, `{"fsid":%q,"mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v2",`+
					`"addr":"10.0.0.1:3300"}]}}]}`, pinFSIDA), nil
			}

			mapped, err := c.mappingsOfThisImage(t.Context(), "billet-cache/v", "v")
			if (err == nil) != tc.found || (len(mapped) == 1) != tc.found {
				t.Errorf("mappingsOfThisImage = %+v, %v; want it found %t", mapped, err, tc.found)
			}

			if err != nil && !strings.Contains(err.Error(), "mapped from the cluster "+bounded(tc.mappedFrom)) {
				t.Errorf("mappingsOfThisImage = %v, want it refused for its cluster", err)
			}
		})
	}
}
