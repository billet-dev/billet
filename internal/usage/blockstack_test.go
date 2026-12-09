package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/loopdev"
)

// blockDevice lays a whole block device out as sysfs does: its directory with its
// dev file, and /sys/dev/block/<dev> and /sys/class/block/<name> linking to it.
func (tr tree) blockDevice(dev, name string) {
	tr.t.Helper()
	tr.deviceAt(dev, name, "/sys/devices/virtual/block/"+name)
}

// partition lays out a partition of disk, as sysfs does: a directory inside the
// disk's, holding a partition file.
func (tr tree) partition(dev, name, disk string) {
	tr.t.Helper()
	dir := "/sys/devices/virtual/block/" + disk + "/" + name
	tr.deviceAt(dev, name, dir)
	tr.write(dir+"/partition", "1\n")
}

func (tr tree) deviceAt(dev, name, dir string) {
	tr.t.Helper()
	tr.write(dir+"/dev", dev+"\n")
	for _, link := range []string{"/sys/dev/block/" + dev, "/sys/class/block/" + name} {
		full := filepath.Join(tr.root, link)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			tr.t.Fatal(err)
		}
		target, err := filepath.Rel(filepath.Dir(full), filepath.Join(tr.root, dir))
		if err != nil {
			tr.t.Fatal(err)
		}
		if err := os.Symlink(target, full); err != nil {
			tr.t.Fatal(err)
		}
	}
}

// slave records that upper is made of lower, as a dm or md device's slaves/ does.
// loopStatus is a loop's backing device as the kernel's status answers it: the
// device-mapper device its backing_file names, in either form the kernel prints
// (`/dev/dm-<n>`, or `/dm-<n>` once the namespace that attached it ended), any other
// backing a regular file (no device of its own), and no backing_file a loop bound to
// nothing.
func (tr tree) loopStatus(loop string) (string, bool, error) {
	raw, err := os.ReadFile(filepath.Join(tr.root, "sys", "devices", "virtual", "block", loop, "loop", "backing_file"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	n, ok := strings.CutPrefix(filepath.Base(strings.TrimSuffix(string(raw), "\n")), "dm-")
	if !ok || n == "" || strings.Trim(n, "0123456789") != "" {
		return loopdev.NoBacking, true, nil
	}

	return "252:" + n, true, nil
}

func (tr tree) slave(upperDir, lower string) {
	tr.t.Helper()
	full := filepath.Join(tr.root, upperDir, "slaves", lower)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		tr.t.Fatal(err)
	}
	if err := os.Symlink("../../"+lower, full); err != nil {
		tr.t.Fatal(err)
	}
}

const (
	thinVolumeWritten = 9145487360
	hostRootWritten   = 53248
	cephWritten       = 3817472
)

// ubuntu01Stack is one running VM's block devices on ubuntu-01, as its cgroup's
// io.stat and sysfs showed them on 2026-12-08 (kernel 7.0.0-44-generic): its root, a
// thin volume (dm-9) on the pool billet-roots (dm-2) over nvme1n1's two partitions,
// and the external origin rbd0; the host's own root md0, over a partition of nvme2n1,
// where the jail's files are; and a Ceph volume rbd21. With loop, a direct-io loop
// (loop3) over the thin volume, as node.firecracker.root_pool.direct_loops attaches
// one, charged too.
func ubuntu01Stack(t *testing.T, loop bool) (tree, Target, func(string) (string, error)) {
	t.Helper()

	tr := newTree(t)
	for dev, name := range map[string]string{"252:9": "dm-9", "252:2": "dm-2", "251:0": "rbd0", "259:5": "nvme1n1",
		"9:0": "md0", "259:0": "nvme2n1", "251:336": "rbd21", "7:3": "loop3"} {
		tr.blockDevice(dev, name)
	}
	tr.partition("259:6", "nvme1n1p1", "nvme1n1")
	tr.partition("259:7", "nvme1n1p2", "nvme1n1")
	tr.partition("259:2", "nvme2n1p2", "nvme2n1")
	tr.slave("/sys/devices/virtual/block/dm-9", "dm-2")
	tr.slave("/sys/devices/virtual/block/dm-9", "rbd0")
	tr.slave("/sys/devices/virtual/block/dm-2", "nvme1n1p1")
	tr.slave("/sys/devices/virtual/block/dm-2", "nvme1n1p2")
	tr.slave("/sys/devices/virtual/block/md0", "nvme2n1p2")

	stat := "259:0 rbytes=0 wbytes=53248 rios=0 wios=13 dbytes=0 dios=0\n" +
		"9:0 rbytes=0 wbytes=53248 rios=0 wios=13 dbytes=0 dios=0\n" +
		"251:336 rbytes=1048576 wbytes=3817472 rios=4 wios=40 dbytes=0 dios=0\n" +
		"251:0 rbytes=4194304 wbytes=0 rios=16 wios=0 dbytes=0 dios=0\n" +
		"259:5 rbytes=0 wbytes=9145487360 rios=0 wios=8000 dbytes=0 dios=0\n" +
		"252:2 rbytes=0 wbytes=9145487360 rios=0 wios=8000 dbytes=0 dios=0\n" +
		"252:9 rbytes=4194304 wbytes=9145487360 rios=16 wios=8000 dbytes=0 dios=0\n"
	if loop {
		tr.write("/sys/devices/virtual/block/loop3/loop/backing_file", "/dev/dm-9\n")
		tr.write("/sys/devices/virtual/block/loop3/loop/dio", "1\n")
		stat += "7:3 rbytes=4194304 wbytes=9145487360 rios=16 wios=8000 dbytes=0 dios=0\n"
	}
	tr.write(refCgroup+"/io.stat", stat)
	tr.write(refCgroup+"/memory.stat", "file_dirty 0\n")

	backing := func(path string) (string, error) {
		if path == "/dev/dm-9" {
			return "252:9", nil
		}

		return "", errors.New("fixture: no such backing")
	}

	return tr, Target{CgroupDir: refCgroup}, backing
}

// A WRITE IS COUNTED ONCE, at the top of the stack it went through: a guest's root
// write was charged at its thin volume, the pool and the pool's drive, and with a
// direct-io loop on the volume at the loop too; the host's own files at md0 and its
// member; a Ceph volume once. The reads go the same way: the origin's reads are the
// thin volume's.
func TestAWriteIsCountedOnceAtTheTopOfItsStack(t *testing.T) {
	t.Parallel()

	for _, loop := range []bool{false, true} {
		tr, target, backing := ubuntu01Stack(t, loop)
		s := Reader{Root: tr.root, LoopBacking: backing, LoopStatus: tr.loopStatus}.Read(target)
		wantWritten := int64(thinVolumeWritten + hostRootWritten + cephWritten)
		wantRead := int64(4194304 + 1048576)
		if !s.IOOK || s.DiskWrite != wantWritten || s.DiskRead != wantRead {
			t.Errorf("loop %v: written %d, read %d (ok %v); want %d written and %d read, each byte once",
				loop, s.DiskWrite, s.DiskRead, s.IOOK, wantWritten, wantRead)
		}
	}
}

// THE LAYER BELOW TAKES OVER, the same bytes once: a sample read after the thin
// volume left io.stat (its VMM gone) counts the pool, never the pool and its drive.
func TestAStackWhoseTopLeftCountsTheLayerBelowOnce(t *testing.T) {
	t.Parallel()

	tr, target, backing := ubuntu01Stack(t, false)
	raw, err := os.ReadFile(filepath.Join(tr.root, refCgroup, "io.stat"))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for line := range strings.Lines(string(raw)) {
		if !strings.HasPrefix(line, "252:9 ") {
			kept = append(kept, line)
		}
	}
	tr.write(refCgroup+"/io.stat", strings.Join(kept, ""))

	s := Reader{Root: tr.root, LoopBacking: backing, LoopStatus: tr.loopStatus}.Read(target)
	if want := int64(thinVolumeWritten + hostRootWritten + cephWritten); !s.IOOK || s.DiskWrite != want {
		t.Errorf("written %d (ok %v) with the volume gone from io.stat; want %d", s.DiskWrite, s.IOOK, want)
	}
}

// A STACK THAT CANNOT BE READ IS COULD-NOT-TELL, never a sum: the job's running
// maximum would keep an over-count for good.
func TestAStackThatCannotBeReadMeasuresNoIO(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name  string
		spoil func(tr tree)
		// backing, where set, answers a loop's backing file in the fixture's place,
		// and status its status.
		backing func(string) (string, error)
		status  func(string) (string, bool, error)
	}{
		{name: "a listed device gone from sysfs", spoil: func(tr tree) { tr.remove("/sys/dev/block/252:9") }},
		{name: "a slave gone from sysfs", spoil: func(tr tree) { tr.remove("/sys/class/block/dm-2") }},
		{name: "a slave whose dev is not MAJ:MIN", spoil: func(tr tree) {
			tr.write("/sys/devices/virtual/block/dm-2/dev", "dm-2\n")
		}},
		{name: "a partition's disk that cannot be read", spoil: func(tr tree) {
			tr.remove("/sys/devices/virtual/block/nvme1n1/dev")
		}},
		{
			name: "a loop whose backing file was deleted",
			spoil: func(tr tree) {
				tr.write("/sys/devices/virtual/block/loop3/loop/backing_file", "/var/lib/billet/root.img (deleted)\n")
			},
			// ANY PATH ANSWERED, so only the refusal of a deleted file can refuse it.
			backing: func(string) (string, error) { return "252:9", nil },
		},
		{
			name: "a loop whose backing file cannot be read",
			spoil: func(tr tree) {
				tr.write("/sys/devices/virtual/block/loop3/loop/backing_file", "/var/lib/billet/root.img\n")
			},
			backing: func(string) (string, error) { return "", errors.New("fixture: stat failed") },
		},
		// THE KERNEL'S STATUS IS WHAT NAMES A LOOP'S BACKING (#1837): one it cannot
		// answer, or answers for a loop being torn down, is could-not-tell.
		{
			name:   "a loop whose status cannot be read",
			spoil:  func(tree) {},
			status: func(string) (string, bool, error) { return "", false, errors.New("fixture: ioctl failed") },
		},
		// A LOOP TORN DOWN WITH BYTES ON IT, by a reader that remembers nothing.
		{
			name:  "a loop being torn down",
			spoil: func(tree) {},
			status: func(string) (string, bool, error) {
				return "", false, fmt.Errorf("%w: open loop3: no such device or address", loopdev.ErrSettling)
			},
		},
		// NOT A DEVICE NUMBER, though sysfs would resolve it to the thin volume's.
		{
			name:   "a loop whose backing device is not MAJ:MIN",
			spoil:  func(tree) {},
			status: func(string) (string, bool, error) { return "../block/252:9", true, nil },
		},
		// A BUFFERED LOOP'S WRITES ARE DIRTY in its backing's cache too, which
		// file_dirty would count beside the loop's own line.
		{name: "a loop that is not direct-io", spoil: func(tr tree) {
			tr.write("/sys/devices/virtual/block/loop3/loop/dio", "0\n")
		}},
		{name: "a loop whose dio cannot be read", spoil: func(tr tree) {
			tr.remove("/sys/devices/virtual/block/loop3/loop/dio")
		}},
		// A LOOP WITH BYTES AND NO BACKING was backed by something whose total stands.
		{name: "a detached loop with bytes, read by a reader that remembers nothing", spoil: func(tr tree) {
			tr.remove("/sys/devices/virtual/block/loop3/loop/backing_file")
		}},
		{name: "a device io.stat names twice", spoil: func(tr tree) {
			raw, err := os.ReadFile(filepath.Join(tr.root, refCgroup, "io.stat"))
			if err != nil {
				tr.t.Fatal(err)
			}
			tr.write(refCgroup+"/io.stat", string(raw)+"251:336 rbytes=0 wbytes=1 rios=0 wios=1 dbytes=0 dios=0\n")
		}},
	} {
		tr, target, backing := ubuntu01Stack(t, true)
		c.spoil(tr)
		if c.backing != nil {
			backing = c.backing
		}
		status := tr.loopStatus
		if c.status != nil {
			status = c.status
		}
		if s := (Reader{Root: tr.root, LoopBacking: backing, LoopStatus: status}).Read(target); s.IOOK || s.DiskWrite != 0 {
			t.Errorf("%s: written %d (ok %v); want io unmeasured", c.name, s.DiskWrite, s.IOOK)
		}
	}
}

// A LOOP OVER A FILE ON NO BLOCK DEVICE (a tmpfs, major 0) has nothing beneath it,
// and one over a file on a disk has that disk beneath it.
func TestALoopsBackingIsBeneathIt(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name, backing string
		want          int64
	}{
		{"a file on a tmpfs", "", 2 << 20},
		{"a file on md0", "9:0", 1 << 20},
	} {
		tr := newTree(t)
		tr.blockDevice("7:0", "loop0")
		tr.blockDevice("9:0", "md0")
		tr.write("/sys/devices/virtual/block/loop0/loop/backing_file", "/var/lib/billet/a file\n")
		tr.write("/sys/devices/virtual/block/loop0/loop/dio", "1\n")
		tr.write(refCgroup+"/io.stat", "7:0 rbytes=0 wbytes=1048576 rios=0 wios=1 dbytes=0 dios=0\n"+
			"9:0 rbytes=0 wbytes=1048576 rios=0 wios=1 dbytes=0 dios=0\n")
		tr.write(refCgroup+"/memory.stat", "file_dirty 0\n")

		var asked string
		backing := func(path string) (string, error) { asked = path; return c.backing, nil }
		s := Reader{Root: tr.root, LoopBacking: backing, LoopStatus: tr.loopStatus}.Read(Target{CgroupDir: refCgroup})
		if !s.IOOK || s.DiskWrite != c.want || asked != "/var/lib/billet/a file" {
			t.Errorf("%s: written %d (ok %v), backing asked of %q; want %d, asked of the backing file", c.name,
				s.DiskWrite, s.IOOK, asked, c.want)
		}
	}
}

// io.stat IS READ BY DEVICE: a line naming no MAJ:MIN with anything on it, or one
// device twice, is refused rather than summed; one with nothing on it is left out;
// a policy's keys of its own are no counters.
func TestIOStatIsReadByDevice(t *testing.T) {
	t.Parallel()

	got, err := parseIOStat("8:0 rbytes=1 wbytes=2 rios=1 wios=1 dbytes=0 dios=0 cost.vrate=100.00 cost.usage=3\n\n" +
		"(unknown) rbytes=0 wbytes=0 rios=0 wios=0 dbytes=0 dios=0\n8:16 rbytes=3 wbytes=4\n")
	if err != nil || len(got) != 2 || got[0] != (ioDevice{"8:0", 1, 2}) || got[1] != (ioDevice{"8:16", 3, 4}) {
		t.Errorf("parsed %+v, %v", got, err)
	}
	for _, bad := range []string{"sda rbytes=1 wbytes=1\n", "8: rbytes=1\n", "8:0 rbytes=1\n8:0 wbytes=1\n",
		"8:0 rbytes=-1\n", "8:0 wbytes\n", "(unknown) rbytes=0 wbytes=0 rios=0 wios=1 dbytes=0 dios=0\n"} {
		if _, err := parseIOStat(bad); err == nil {
			t.Errorf("io.stat %q parsed", bad)
		}
	}
}

// AN EDGE THAT GOES LEAVES ITS LOWER DEVICE BELOW, for the job's life: a loop
// detached, or an md member gone, leaves both ends' totals in io.stat, and the lower
// read as a top would add its whole history to the job's maximum.
func TestAnEdgeThatGoesLeavesItsLowerDeviceBelow(t *testing.T) {
	t.Parallel()

	for name, cut := range map[string]func(tr tree){
		"the loop detached": func(tr tree) {
			tr.remove("/sys/devices/virtual/block/loop3/loop/backing_file")
			tr.remove("/sys/devices/virtual/block/loop3/loop/dio")
		},
		"md0's member gone": func(tr tree) { tr.remove("/sys/devices/virtual/block/md0/slaves/nvme2n1p2") },
		"the thin volume's table reloaded without the pool": func(tr tree) {
			tr.remove("/sys/devices/virtual/block/dm-9/slaves/dm-2")
		},
	} {
		tr, target, backing := ubuntu01Stack(t, true)
		target.stack = &stackMemory{}
		r := Reader{Root: tr.root, LoopBacking: backing, LoopStatus: tr.loopStatus}
		want := int64(thinVolumeWritten + hostRootWritten + cephWritten)
		if s := r.Read(target); !s.IOOK || s.DiskWrite != want {
			t.Fatalf("%s: before, written %d (ok %v); want %d", name, s.DiskWrite, s.IOOK, want)
		}
		cut(tr)
		if s := r.Read(target); !s.IOOK || s.DiskWrite != want {
			t.Errorf("%s: after, written %d (ok %v); want %d, the edge's lower device kept below", name,
				s.DiskWrite, s.IOOK, want)
		}
	}
}

// A LOOP THAT NEVER CARRIED A BYTE needs no backing: a loop device the cgroup listed
// once, unbound, is nothing below anything.
func TestAnUnboundLoopWithNoBytesIsNothingBelow(t *testing.T) {
	t.Parallel()

	tr := newTree(t)
	tr.blockDevice("7:9", "loop9")
	tr.blockDevice("251:16", "rbd1")
	tr.write(refCgroup+"/io.stat", "7:9 rbytes=0 wbytes=0 rios=0 wios=0 dbytes=0 dios=0\n"+
		"251:16 rbytes=0 wbytes=4096 rios=0 wios=1 dbytes=0 dios=0\n")
	tr.write(refCgroup+"/memory.stat", "file_dirty 0\n")
	if s := (Reader{Root: tr.root}).Read(Target{CgroupDir: refCgroup}); !s.IOOK || s.DiskWrite != 4096 {
		t.Errorf("written %d (ok %v); want 4096", s.DiskWrite, s.IOOK)
	}
}

// cutAndGrow cuts the thin volume's edge to the pool, as a table reloaded without it
// would, and has the Ceph volume, a top, write grown more: what a read after the cut
// must add, and nothing else.
func cutAndGrow(tr tree, grown int64) {
	tr.t.Helper()
	tr.remove("/sys/devices/virtual/block/dm-9/slaves/dm-2")
	raw, err := os.ReadFile(filepath.Join(tr.root, refCgroup, "io.stat"))
	if err != nil {
		tr.t.Fatal(err)
	}
	from := fmt.Sprintf("251:336 rbytes=1048576 wbytes=%d ", cephWritten)
	to := fmt.Sprintf("251:336 rbytes=1048576 wbytes=%d ", cephWritten+grown)
	if !strings.Contains(string(raw), from) {
		tr.t.Fatal("the fixture's io.stat has no Ceph volume line to grow")
	}
	tr.write(refCgroup+"/io.stat", strings.Replace(string(raw), from, to, 1))
}

// A MONITOR'S JOB REMEMBERS ITS STACK: an edge that goes between two of its samples
// leaves the lower device below, so the job's maximum never takes the pool's whole
// history on top of the thin volume's, and what a top wrote after it is counted.
// Whether the job was started, adopted from a checkpoint (which carries what its
// earlier process found), or adopted without one.
func TestAMonitorsJobRemembersItsStack(t *testing.T) {
	t.Parallel()

	const grown = 1 << 20
	want := int64(thinVolumeWritten + hostRootWritten + cephWritten + grown)

	for _, how := range []string{"started", "resumed from a checkpoint", "resumed without one"} {
		tr, target, _ := ubuntu01Stack(t, false)
		now := time.Unix(1_800_000_000, 0)
		clock := func() time.Time { return now }
		m := runMonitor(t, tr.root, Options{Interval: time.Second, Now: clock})
		m.Tick()
		m.Start("vm", target, 2)
		now = now.Add(time.Second)
		m.Tick()

		switch how {
		case "resumed from a checkpoint":
			c, ok := m.Checkpoint("vm")
			if !ok || c.Stack == nil || !slices.Contains(c.Stack.Below, "252:2") {
				t.Fatalf("%s: the checkpoint carried %+v (ok %v); want the pool below", how, c.Stack, ok)
			}
			data, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			// THE EDGE GOES BETWEEN THE TWO PROCESSES, which only the carried stack knows.
			cutAndGrow(tr, grown)
			from, err := ReadCheckpoint(data)
			if err != nil {
				t.Fatal(err)
			}
			m = runMonitor(t, tr.root, Options{Interval: time.Second, Now: clock})
			m.Tick()
			if err := m.Resume("vm", target, 2, &from); err != nil {
				t.Fatalf("%s: %v", how, err)
			}
		case "resumed without one":
			m = runMonitor(t, tr.root, Options{Interval: time.Second, Now: clock})
			m.Tick()
			if err := m.Resume("vm", target, 2, nil); err != nil {
				t.Fatalf("%s: %v", how, err)
			}
			now = now.Add(time.Second)
			m.Tick()
			cutAndGrow(tr, grown)
		default:
			cutAndGrow(tr, grown)
		}
		now = now.Add(time.Second)
		m.Tick()

		s, ok := m.Final("vm")
		if !ok {
			t.Fatalf("%s: Final found no job", how)
		}
		if !s.Measured.IO || s.Latest.DiskWrite != want {
			t.Errorf("%s: written %d (measured %v) after the volume's edge to the pool went; want %d, the "+
				"Ceph volume's growth and nothing of the pool's", how, s.Latest.DiskWrite, s.Measured.IO, want)
		}
	}
}

// A CHECKPOINT'S STACK IS DEVICES: a name that is not MAJ:MIN, or more devices than
// a job has, refuses the checkpoint.
func TestACheckpointsStackIsDevices(t *testing.T) {
	t.Parallel()

	tr, target, _ := ubuntu01Stack(t, false)
	now := time.Unix(1_800_000_000, 0)
	m := runMonitor(t, tr.root, Options{Interval: time.Second, Now: func() time.Time { return now }})
	m.Tick()
	m.Start("vm", target, 2)
	now = now.Add(time.Second)
	m.Tick()
	c, ok := m.Checkpoint("vm")
	if !ok {
		t.Fatal("no checkpoint")
	}
	many := make([]string, maxCarriedDevices+1)
	for i := range many {
		many[i] = fmt.Sprintf("252:%d", i)
	}
	for name, stack := range map[string]*CarriedStack{
		"a name":          {Below: []string{"dm-2"}},
		"a loop's name":   {Below: []string{"252:2"}, Backed: []string{"loop3"}},
		"too many below":  {Below: many},
		"too many backed": {Below: []string{}, Backed: many},
	} {
		c.Stack = stack
		data, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ReadCheckpoint(data); err == nil {
			t.Errorf("%s: a checkpoint carrying %v was read", name, stack)
		}
	}
}

// A DEVICE THAT APPEARS BETWEEN A SAMPLE'S READS is walked like the rest, and a stack
// that cannot be read then is could-not-tell too.
func TestADeviceThatAppearsMidSampleIsWalked(t *testing.T) {
	t.Parallel()

	tr, target, backing := ubuntu01Stack(t, false)
	stat := filepath.Join(tr.root, refCgroup, "io.stat")
	base, err := os.ReadFile(stat)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	readFile := func(name string) ([]byte, error) {
		if name != stat {
			return os.ReadFile(name)
		}
		reads++
		if reads == 1 {
			return base, nil
		}
		// A DEVICE SYSFS DOES NOT KNOW, from the second read on.
		return append(append([]byte{}, base...), "252:77 rbytes=0 wbytes=4096 rios=0 wios=1 dbytes=0 dios=0\n"...), nil
	}
	s := Reader{Root: tr.root, LoopBacking: backing, LoopStatus: tr.loopStatus, ReadFile: readFile}.Read(target)
	if s.IOOK || reads < 2 {
		t.Errorf("written %d (ok %v) over %d reads of io.stat; want io unmeasured", s.DiskWrite, s.IOOK, reads)
	}
}

// THE STACK IS NO PART OF THE COMPUTE: a target carrying a job's memory is the same
// compute as the checkpoint's, which carries it beside the target.
func TestAStackIsNoPartOfTheCompute(t *testing.T) {
	t.Parallel()

	target := Target{CgroupDir: refCgroup, PID: 7, PIDStart: 70}
	remembering := target
	remembering.stack = &stackMemory{below: map[string]bool{"252:2": true}}
	if !(Checkpoint{Target: target}).sameCompute(remembering) {
		t.Error("a target carrying its job's stack memory was taken for another compute")
	}
}

// A LOOP OVER A BLOCK DEVICE IS COUNTED BY ITS BACKING DEVICE, WHATEVER PATH THE
// KERNEL PRINTS FOR IT (#1719, #1837): one a node process attached reads `/dm-<n>`
// once that process's mount namespace ended, which names no file here, and is still
// the thin volume's loop, counted once at its top; its path is never followed.
func TestALoopIsCountedByItsBackingDeviceWhateverItsPathReads(t *testing.T) {
	t.Parallel()

	tr, target, _ := ubuntu01Stack(t, true)
	tr.write("/sys/devices/virtual/block/loop3/loop/backing_file", "/dm-9\n")

	var asked []string
	backing := func(path string) (string, error) {
		asked = append(asked, path)

		return "", errors.New("fixture: no such file")
	}
	s := Reader{Root: tr.root, LoopBacking: backing, LoopStatus: tr.loopStatus}.Read(target)
	if want := int64(thinVolumeWritten + hostRootWritten + cephWritten); !s.IOOK || s.DiskWrite != want || len(asked) != 0 {
		t.Errorf("written %d (ok %v), its path followed %q; want %d, by its device alone", s.DiskWrite, s.IOOK,
			asked, want)
	}
}

// A LOOP'S STATUS SAYS WHETHER IT IS DETACHED, AND AN UNREAD ONE IS NEVER THAT
// (#1837): a loop with nothing on it that the kernel says is bound to nothing, or
// is tearing down, is detached, its lower device left a top, while one whose status
// cannot be read is could-not-tell, never a detached loop.
func TestALoopsStatusSaysWhetherItIsDetached(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name   string
		status func(string) (string, bool, error)
		ok     bool
	}{
		{"bound to nothing", func(string) (string, bool, error) { return "", false, nil }, true},
		{"unread", func(string) (string, bool, error) { return "", false, errors.New("fixture: ioctl failed") }, false},
		{"being torn down", func(string) (string, bool, error) {
			return "", false, fmt.Errorf("%w: open loop3", loopdev.ErrSettling)
		}, true},
	} {
		tr, target, backing := ubuntu01Stack(t, true)
		raw, err := os.ReadFile(filepath.Join(tr.root, refCgroup, "io.stat"))
		if err != nil {
			t.Fatal(err)
		}
		tr.write(refCgroup+"/io.stat", strings.Replace(string(raw),
			"7:3 rbytes=4194304 wbytes=9145487360 rios=16 wios=8000 dbytes=0 dios=0",
			"7:3 rbytes=0 wbytes=0 rios=0 wios=0 dbytes=0 dios=0", 1))

		s := Reader{Root: tr.root, LoopBacking: backing, LoopStatus: c.status}.Read(target)
		want := int64(thinVolumeWritten + hostRootWritten + cephWritten)
		switch {
		case c.ok && (!s.IOOK || s.DiskWrite != want):
			t.Errorf("a loop %s: written %d (ok %v); want %d, the loop detached", c.name, s.DiskWrite, s.IOOK, want)
		case !c.ok && s.IOOK:
			t.Errorf("a loop %s: written %d (ok %v); want io unmeasured", c.name, s.DiskWrite, s.IOOK)
		}
	}
}
