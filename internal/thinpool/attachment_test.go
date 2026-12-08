package thinpool

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

// A POOL BOUND TO ITS ATTACHMENT REFUSES A CHANGE ONCE ANY OF IT MOVED (#1496): its drive
// attached again, or another device under its name; one it cannot read is could-not-tell,
// never moved, and refuses too. A pool never bound is never asked.
func TestABoundPoolRefusesAChangeOnceItsAttachmentMoved(t *testing.T) {
	m := dedicatedDrive(t)
	m.install()

	// BUILT DIRECTLY, as the machine's pool is, on the kernel paths the proof answers.
	pool := &Pool{Name: PoolName, Metadata: filepath.Join(m.dev, "nvme1n1p1"), Data: filepath.Join(m.dev, "nvme1n1p2"),
		run: m.run}

	// THE POOL'S OWN DEVICE, which the machine does not stand in, by a number the test moves.
	poolNumber, poolErr := "252:2", error(nil)
	stub := deviceNumber
	deviceNumber = func(path string) (string, error) {
		if path == pool.Device() {
			return poolNumber, poolErr
		}

		return stub(path)
	}
	t.Cleanup(func() { deviceNumber = stub })

	if err := pool.Bound(); err != nil {
		t.Fatalf("a pool never bound was asked: %v", err)
	}

	diskseq := filepath.Join(m.sys, "devices", "nvme1n1", "diskseq")
	was := readFile(t, diskseq)

	// A DRIVE ATTACHED AGAIN SINCE IT WAS PROVED is never bound.
	if err := pool.Bind(Proved{DiskSeq: "1"}); !errors.Is(err, ErrMoved) {
		t.Fatalf("binding a pool whose drive was attached again since its proof answered %v", err)
	}

	if err := pool.Bind(Proved{DiskSeq: was}); err != nil {
		t.Fatal(err)
	}

	if err := pool.Bound(); err != nil {
		t.Fatalf("a pool on the attachment it was bound to answered %v", err)
	}

	m.write(diskseq, "999")

	if err := pool.Bound(); !errors.Is(err, ErrMoved) {
		t.Fatalf("a drive attached again answered %v", err)
	}

	if err := pool.CreateVolume(t.Context(), 7, "billet-0123456789abcdef0123456789abcdef", "/dev/mapper/origin",
		2048); !errors.Is(err, ErrMoved) {
		t.Fatalf("a volume made on a pool that moved answered %v", err)
	}

	m.write(diskseq, was)
	poolNumber = "252:9"

	if err := pool.Bound(); !errors.Is(err, ErrMoved) {
		t.Fatalf("another device under the pool's name answered %v", err)
	}

	poolNumber, poolErr = "", fmt.Errorf("no such device")

	if err := pool.Bound(); err == nil || errors.Is(err, ErrMoved) {
		t.Fatalf("an attachment that cannot be read answered %v, want could-not-tell", err)
	}
}
