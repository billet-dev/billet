package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// standInDeviceNumbers makes /dev/rbd7 device 0x2b0070 and every other path no block
// device, for the test's length. Not parallel: the stand-in is the package's.
func standInDeviceNumbers(t *testing.T) {
	t.Helper()

	was := deviceNumber
	deviceNumber = func(path string) (uint64, error) {
		if path == "/dev/rbd7" {
			return 0x2b0070, nil
		}

		return 0, errors.New(path + " is not a block device")
	}

	t.Cleanup(func() { deviceNumber = was })
}

// A HELD ROOT IS PROVED THE ONE MAPPING OF ITS CLONE'S HEAD, BY ITS DEVICE NUMBER (#1554),
// and a forced unmap is asked only of a device so proved: anything else unmaps nothing.
func TestAHeldRootIsUnmappedForcedOnlyOnceProvedItsOwn(t *testing.T) {
	const rdev = 0x2b0070

	head := `{"id":"7","pool":"billet-cache","name":"billet-abc","snap":"-","device":"/dev/rbd7"}`

	for _, c := range []struct {
		name, mapped string
		rdev         uint64
		want         string
		// unlisted is a second mapping the kernel holds and rbd's listing leaves out.
		unlisted bool
	}{
		{"its one mapping", `[` + head + `]`, rdev, "", false},
		{"another device number", `[` + head + `]`, rdev + 1, "not the", false},
		{"no mapping", `[]`, rdev, "mapped 0 time(s)", false},
		{"two mappings", `[` + head + `,` + strings.Replace(head, "rbd7", "rbd8", 1) + `]`, rdev, "mapped 2 time(s)", false},
		{"a snapshot's mapping", `[` + strings.Replace(head, `"snap":"-"`, `"snap":"g1"`, 1) + `]`, rdev,
			"not once by its head", false},
		{"a row that says not whose", `[` + head + `,{"device":"/dev/rbd9"}]`, rdev, "without its pool and image", false},
		{"a mapping rbd does not list", `[` + head + `]`, rdev, "maps billet-abc 2 time(s)", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			standInDeviceNumbers(t)

			f := newCloneFake()
			f.mapped = c.mapped

			kernel := map[string]string{"7": fakeMonMapFSID}
			if c.unlisted {
				kernel["8"] = fakeMonMapFSID
			}

			client, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run),
				hostMapping(t, kernel))
			if err != nil {
				t.Fatal(err)
			}

			proveErr := client.ProveRootDevice(t.Context(), "billet-abc", c.rdev)
			discardErr := client.DiscardRootHeld(t.Context(), "billet-abc", c.rdev)

			forced, trashed := -1, -1
			for i, call := range f.calls {
				switch subcommandOf(call) {
				case "device unmap":
					if slices.Contains(call, "force") && slices.Contains(call, "billet-cache/billet-abc") {
						forced = i
					}
				case "trash":
					trashed = i
				}
			}

			if c.want == "" {
				if proveErr != nil || discardErr != nil || forced < 0 || trashed < forced {
					t.Fatalf("prove = %v, discard = %v, forced unmap at %d, trash at %d: %v", proveErr, discardErr,
						forced, trashed, f.calls)
				}

				return
			}

			// THE PROOF ALONE READS RBD'S LISTING, which leaves the second out; the discard reads the kernel's.
			refused := proveErr
			if c.unlisted {
				if proveErr != nil {
					t.Errorf("prove = %v, want it answered from rbd's listing", proveErr)
				}

				refused = discardErr
			}

			if refused == nil || !strings.Contains(refused.Error(), c.want) || discardErr == nil {
				t.Errorf("prove = %v, discard = %v, want both refused saying %q", proveErr, discardErr, c.want)
			}

			for _, call := range f.calls {
				if s := subcommandOf(call); s == "device unmap" || s == "trash" {
					t.Fatalf("a root not proved held was %s: %v", s, call)
				}
			}
		})
	}
}

// NOR IS ANOTHER CLUSTER'S MAPPING (#2398) under the same pool, name and number, whose forced unmap would drop what
// that cluster had not been written.
func TestAHeldRootOfAnotherClusterIsNeverForced(t *testing.T) {
	const rdev = 0x2b0070

	for _, tc := range []struct {
		name, mappedFrom string
		own              bool
	}{
		{"the declared cluster's", pinFSIDA, true},
		{"another's", pinFSIDB, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			standInDeviceNumbers(t)

			sysfs := hostTable(t, "billet-cache", "billet-abc", map[string]string{"7": tc.mappedFrom})

			f := newCloneFake()
			f.mapped = `[{"id":"7","pool":"billet-cache","name":"billet-abc","snap":"-","device":"/dev/rbd7"}]`

			cfg := valid()
			cfg.FSID = pinFSIDA

			client, err := New(cfg, WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withSysfs(sysfs),
				withRunner(f.run))
			if err != nil {
				t.Fatal(err)
			}

			client.readMonMap = func(context.Context) ([]byte, error) {
				return fmt.Appendf(nil, `{"fsid":%q,"mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v2",`+
					`"addr":"10.0.0.1:3300"}]}}]}`, pinFSIDA), nil
			}

			proveErr := client.ProveRootDevice(t.Context(), "billet-abc", rdev)
			discardErr := client.DiscardRootHeld(t.Context(), "billet-abc", rdev)

			forced := slices.ContainsFunc(f.calls, func(call []string) bool { return slices.Contains(call, "force") })
			if forced != tc.own || (proveErr == nil) != tc.own || (discardErr == nil) != tc.own {
				t.Errorf("forced %t, prove = %v, discard = %v; want it unmapped %t", forced, proveErr, discardErr, tc.own)
			}
		})
	}
}
