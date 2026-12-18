//go:build darwin

package tart

import (
	"os"
	"path/filepath"
	"testing"
)

// THE REAL READER JUDGES THE BOOT VOLUME AND A LINK IN THE STORE (#1460): a directory under this test's temporary
// directory is on the boot volume's data volume, which the judge refuses, and a vms/ that is a link is read as one.
func TestTheRealReaderJudgesTheBootVolumeAndALink(t *testing.T) {
	dir := t.TempDir()

	v, err := readStoreVolume(dir)
	if err != nil {
		t.Fatal(err)
	}

	if v.Mount == "" || v.FSType == "" || v.Device == 0 || v.Inode == 0 || !v.IsDir || v.UID != uint32(os.Getuid()) {
		t.Fatalf("the real reader read %+v", v)
	}

	if err := judgeStoreVolume(dir, v); err == nil {
		t.Fatalf("a store on the boot volume (%s) was judged fit", v.Mount)
	}

	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "vms")); err != nil {
		t.Fatal(err)
	}

	v, err = readStoreVolume(dir)
	if err != nil || len(v.Subdirs) != 1 || !v.Subdirs[0].IsLink {
		t.Fatalf("a vms/ that is a link read as %+v, %v", v.Subdirs, err)
	}
}
