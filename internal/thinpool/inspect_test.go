package thinpool

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A DRIVE IS INSPECTED AS BLANK, AS BILLET'S POOL, OR REFUSED (#707), reading only: the
// pool by its labels' links to its own two partitions, proved dedicated; blank only as
// ProveBlank proves it; and anything else, a partition among it, refused with a reason.
func TestADriveIsInspectedAsBlankAsThePoolOrRefused(t *testing.T) {
	cases := []struct {
		name   string
		drive  string
		build  func(t *testing.T) *machine
		want   DriveState
		reason string
	}{
		{"billet's pool", "nvme1n1", dedicatedDrive, DrivePool, ""},
		{"a blank drive", "nvme2n1", func(t *testing.T) *machine {
			m := dedicatedDrive(t)
			m.disk("nvme2n1")

			return m
		}, DriveBlank, ""},
		{"a partitioned drive with nothing on it", "nvme2n1", func(t *testing.T) *machine {
			m := dedicatedDrive(t)
			m.disk("nvme2n1", "nvme2n1p1")
			m.blkid["nvme2n1"] = "PTTYPE=gpt\n"
			m.label("nvme2n1p1", "spare", "")

			return m
		}, DriveBlank, ""},
		{"a system drive", "nvme0n1", dedicatedDrive, DriveRefused, "is mounted or used as swap"},
		{"a partition", "nvme1n1p2", dedicatedDrive, DriveRefused, "is a partition of nvme1n1"},
		{"the pool's drive with an LVM label", "nvme1n1", func(t *testing.T) *machine {
			m := dedicatedDrive(t)
			m.blkid["nvme1n1"] = "TYPE=LVM2_member\n"

			return m
		}, DriveRefused, "LVM2_member"},
		{"the pool's drive with a third partition", "nvme1n1", func(t *testing.T) *machine {
			m := dedicatedDrive(t)
			m.addPart("nvme1n1", "nvme1n1p3")

			return m
		}, DriveRefused, "not the pool's two alone"},
		{"a drive whose labels are another's", "nvme2n1", func(t *testing.T) *machine {
			m := dedicatedDrive(t)
			m.disk("nvme2n1", "nvme2n1p1", "nvme2n1p2")
			m.blkid["nvme2n1"] = "PTTYPE=gpt\n"
			m.label("nvme2n1p1", MetadataLabel, "")
			m.label("nvme2n1p2", DataLabel, "TYPE=ext4\n")

			return m
		}, DriveRefused, "not a partition of nvme2n1"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := c.build(t)
			m.linkLabels("nvme1n1")
			m.install()

			got, err := Inspect(t.Context(), m.run, filepath.Join(m.dev, c.drive))
			if err != nil {
				t.Fatalf("Inspect(%s) = %v", c.drive, err)
			}

			if got.Drive != c.drive || got.State != c.want || !strings.Contains(got.Reason, c.reason) ||
				(c.want != DriveRefused && got.Reason != "") {
				t.Errorf("Inspect(%s) = %+v, want %s with a reason containing %q", c.drive, got, c.want, c.reason)
			}

			for _, ran := range m.ran {
				if !strings.Contains(ran, "exec blkid -p -o export") {
					t.Errorf("Inspect ran %q, which is no read", ran)
				}
			}
		})
	}
}

// A DEVICE THE KERNEL DOES NOT LIST IS NO ANSWER (#707): could-not-tell is an error, never
// a drive called blank or refused.
func TestADeviceInspectCannotReadIsNoAnswer(t *testing.T) {
	m := dedicatedDrive(t)
	m.install()

	if got, err := Inspect(t.Context(), m.run, filepath.Join(m.dev, "nvme9n1")); err == nil {
		t.Fatalf("Inspect of a device that does not exist = %+v, want an error", got)
	}
}

// linkLabels links the pool's two labels to drive's first two partitions, as udev does.
func (m *machine) linkLabels(drive string) {
	m.t.Helper()

	for i, label := range []string{MetadataLabel, DataLabel} {
		link := filepath.Join(m.dev, "by-partlabel", label)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			m.t.Fatal(err)
		}

		if err := os.Symlink(filepath.Join(m.dev, drive+"p"+strconv.Itoa(i+1)), link); err != nil {
			m.t.Fatal(err)
		}
	}
}
