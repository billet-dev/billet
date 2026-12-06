package ceph

import (
	"errors"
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
	}{
		{"its one mapping", `[` + head + `]`, rdev, ""},
		{"another device number", `[` + head + `]`, rdev + 1, "not the"},
		{"no mapping", `[]`, rdev, "mapped 0 time(s)"},
		{"two mappings", `[` + head + `,` + strings.Replace(head, "rbd7", "rbd8", 1) + `]`, rdev, "mapped 2 time(s)"},
		{"a snapshot's mapping", `[` + strings.Replace(head, `"snap":"-"`, `"snap":"g1"`, 1) + `]`, rdev,
			"not once by its head"},
		{"a row that says not whose", `[` + head + `,{"device":"/dev/rbd9"}]`, rdev, "without its pool and image"},
	} {
		t.Run(c.name, func(t *testing.T) {
			standInDeviceNumbers(t)

			f := newCloneFake()
			f.mapped = c.mapped

			client, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run))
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

			if proveErr == nil || !strings.Contains(proveErr.Error(), c.want) || discardErr == nil {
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
