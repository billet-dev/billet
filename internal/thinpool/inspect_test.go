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
			t.Helper()

			m := dedicatedDrive(t)
			m.disk("nvme2n1")

			return m
		}, DriveBlank, ""},
		{"a partitioned drive with nothing on it", "nvme2n1", func(t *testing.T) *machine {
			t.Helper()

			m := dedicatedDrive(t)
			m.disk("nvme2n1", "nvme2n1p1")
			m.blkid["nvme2n1"] = "PTTYPE=gpt\n"
			m.label("nvme2n1p1", "spare", "")

			return m
		}, DriveBlank, ""},
		{"a system drive", "nvme0n1", dedicatedDrive, DriveRefused, "is mounted or used as swap"},
		{"a partition", "nvme1n1p2", dedicatedDrive, DriveRefused,
			"nvme1n1p2 is a partition of nvme1n1; a pool is made on a whole drive"},
		{"a filesystem written on a whole drive", "nvme2n1", func(t *testing.T) *machine {
			t.Helper()

			m := dedicatedDrive(t)
			m.disk("nvme2n1")
			m.blkid["nvme2n1"] = "TYPE=xfs\n"

			return m
		}, DriveRefused, "holds xfs"},
		{"a whole drive mounted", "nvme2n1", func(t *testing.T) *machine {
			t.Helper()

			m := dedicatedDrive(t)
			m.disk("nvme2n1")
			m.mount = append(m.mount, m.number("nvme2n1"))

			return m
		}, DriveRefused, "is mounted or used as swap"},
		{"the pool's drive with an LVM label", "nvme1n1", func(t *testing.T) *machine {
			t.Helper()

			m := dedicatedDrive(t)
			m.blkid["nvme1n1"] = "TYPE=LVM2_member\n"

			return m
		}, DriveRefused, "LVM2_member"},
		{"the pool's drive with a third partition", "nvme1n1", func(t *testing.T) *machine {
			t.Helper()

			m := dedicatedDrive(t)
			m.addPart("nvme1n1", "nvme1n1p3")

			return m
		}, DriveRefused, "not the pool's two alone"},
		{"a drive whose labels are another's", "nvme2n1", func(t *testing.T) *machine {
			t.Helper()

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

// THE POOL ONLY BY UDEV'S LINKS TO ITS LABELS (#707): billet's own pool drive on a host
// whose links to the labels are missing is never answered as the pool, nor as blank.
func TestAPoolWithoutItsLabelsLinksIsNotThePool(t *testing.T) {
	m := dedicatedDrive(t)
	m.install()

	got, err := Inspect(t.Context(), m.run, filepath.Join(m.dev, "nvme1n1"))
	if err != nil || got.State != DriveRefused || !strings.Contains(got.Reason, "names no partition") {
		t.Fatalf("Inspect of the pool's drive with no label links = %+v, %v, want refused for its labels", got, err)
	}
}

// BILLET'S OWN POOL, NOT ACTIVE AND NOT FOUND BY ITS LINKS, IS NEVER BLANK (#707): its
// partitions carry no signature blkid knows, so only their labels say a pool is there, and
// a drive called blank is one init erases.
func TestAnInactivePoolIsNeverBlank(t *testing.T) {
	m := newMachine(t)
	m.disk("nvme1n1", "nvme1n1p1", "nvme1n1p2")
	m.blkid["nvme1n1"] = "PTTYPE=gpt\n"
	m.label("nvme1n1p1", MetadataLabel, "")
	m.label("nvme1n1p2", DataLabel, "")
	m.install()

	got, err := Inspect(t.Context(), m.run, filepath.Join(m.dev, "nvme1n1"))
	if err != nil || got.State != DriveRefused || !strings.Contains(got.Reason, "a root pool's") {
		t.Fatalf("Inspect of an inactive pool's drive with no label links = %+v, %v, want refused for its labels",
			got, err)
	}

	if _, err := ProveBlank(t.Context(), m.run, filepath.Join(m.dev, "nvme1n1")); err == nil {
		t.Fatal("ProveBlank proved an inactive pool's drive blank, so init would erase it")
	}
}

// A DEVICE THE KERNEL DOES NOT LIST IS NO ANSWER (#707): could-not-tell is an error, never
// a drive called blank or refused.
func TestADeviceInspectCannotReadIsNoAnswer(t *testing.T) {
	m := dedicatedDrive(t)
	m.install()

	if got, err := Inspect(t.Context(), m.run, filepath.Join(m.dev, "nvme9n1")); err == nil ||
		!strings.Contains(err.Error(), "resolve") {
		t.Fatalf("Inspect of a device that does not exist = %+v, %v, want its path's resolution refused", got, err)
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
