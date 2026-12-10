//go:build linux

package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// LINUX'S ALONE: a resume's scratch is mounted on the host, and its teardown unmounts it, which
// only Linux does (unmountScratch refuses elsewhere, where no scratch is made).

// A SCRATCH IS REMOVED BY ITS OWN NAMES ONCE ITS VMM IS GONE, AND A RECORD NAMING ANOTHER'S IS
// REFUSED: the file under the node's scratch directory goes, and a record whose names are not
// this compute's keeps the jail.
func TestAScratchIsRemovedByItsOwnNames(t *testing.T) {
	t.Parallel()

	h := suspendedHarness(t, func(res *resources) {})

	scratch, err := h.p.scratchFor(theInstance)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(scratch.File, []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}

	j := h.p.jailFor(theInstance)

	// AND A RESUME'S, beside it: a resumed VMM suspended again holds both.
	resumed, err := h.p.resumeScratchFor(theInstance, j)
	if err != nil {
		t.Fatal(err)
	}

	if resumed.File == scratch.File || resumed.Mapper == scratch.Mapper || resumed.Mount == "" {
		t.Fatalf("a resume's scratch %+v is not apart from a suspension's %+v", resumed, scratch)
	}

	if err := os.WriteFile(resumed.File, []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.Scratch, res.ResumeScratch = &scratch, &resumed
	h.disk.stamp(theInstance, "")

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if _, err := os.Stat(scratch.File); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the scratch file is still there after its VMM's teardown: %v", err)
	}

	if _, err := os.Stat(resumed.File); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the resume's scratch file is still there after its VMM's teardown: %v", err)
	}

	// ONE MADE UNDER A STATE DIRECTORY THE NODE HAS SINCE LEFT IS ITS OWN ALL THE SAME, by its name.
	moved := suspendedHarness(t, func(res *resources) {})
	moved.disk.stamp(theInstance, "")

	before := filepath.Join(t.TempDir(), "scratch", theLease+".img")
	if err := os.MkdirAll(filepath.Dir(before), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(before, []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}

	mj := moved.p.jailFor(theInstance)

	mres, err := resourcesOf(mj)
	if err != nil {
		t.Fatal(err)
	}

	mres.Scratch = &scratchRecord{File: before, Mapper: scratchMapperPrefix + theLease}

	if err := moved.p.writeResources(mj, mres); err != nil {
		t.Fatal(err)
	}

	if _, err := moved.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy of a jail whose scratch was made under another state directory: %v", err)
	}

	if _, err := os.Stat(before); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the scratch made under another state directory is still there: %v", err)
	}

	other := suspendedHarness(t, func(res *resources) {
		res.Scratch = &scratchRecord{File: filepath.Join(os.TempDir(), "not-this-one.img"),
			Mapper: scratchMapperPrefix + theLease}
	})
	other.disk.stamp(theInstance, "")

	if _, err := other.p.Destroy(t.Context(), theInstance); err == nil ||
		!strings.Contains(err.Error(), "not its own") {
		t.Errorf("a record naming another scratch = %v, want it refused", err)
	}
}
