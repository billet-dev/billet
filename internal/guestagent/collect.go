package guestagent

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/guestreport"
)

// maxProcesses bounds the processes one walk reads, and maxProcessThreads one
// process's threads. A guest holding more is one whose processes the agent could
// not tell, rather than one it reads partly.
const (
	maxProcesses      = 1 << 15
	maxProcessThreads = 1 << 14
)

// The device and interface whose totals a Sample carries: a Firecracker guest's
// root disk and its one network interface.
const (
	guestDisk      = "vda"
	guestInterface = "eth0"
)

// procKey names one process across walks: a pid the kernel reuses starts at
// another time.
type procKey struct {
	pid   int
	start uint64
}

// procCounters is what one process had used by one walk: its CPU, the reads and
// writes of the whole process (its reaped children's folded in by the kernel), and
// each live thread's own.
type procCounters struct {
	cpu, read, written int64
	threads            map[threadKey]ioBytesRead
}

// threadKey names one thread across walks: a tid the kernel reuses starts at
// another time.
type threadKey struct {
	tid   int
	start uint64
}

// ioBytesRead is one thread's own read_bytes and write_bytes.
type ioBytesRead struct {
	read, written int64
}

// processIO is how a process row's reads and writes are measured, which the node's
// answer to the hello decides (guestreport.SchemaThreadIO) and which every process
// sample of the agent's shares.
type processIO int

const (
	// ioUnknown is before the node answered: a walk keeps its base and no sample,
	// so no row is sent measured one way in a batch that says the other.
	ioUnknown processIO = iota
	// ioWhole is /proc/<pid>/io: the kernel adds every child the process reaps into
	// it, so a parent repeats what its exited descendants did.
	ioWhole
	// ioThreads is the sum of the process's live threads' own
	// /proc/<pid>/task/<tid>/io, which takes in no child: what a thread that
	// exited between two walks did since the first is in no row.
	ioThreads
)

// collector reads the guest's totals and processes from a /proc tree and holds
// what it read until the sender cuts a batch. What it holds is bounded by one
// batch: a reading that would pass a batch's bound is not taken, and the next one
// taken covers the time since the last, because every figure but a level is a
// counter. The last place of each kind is the final reading's alone, so a job that
// ends while the node is not taking batches still has its end read.
type collector struct {
	proc fs.FS
	// clock stamps each reading when it is read, never when it fell due, so a
	// loop held past a tick does not date counters read late as read on time.
	clock func() time.Time

	samples    []guestreport.Sample
	lastSample *guestreport.Sample

	processes  []guestreport.ProcessSample
	lastProcAt int64
	// base is every process the last kept walk read, and baseBusy the guest's
	// busy CPU after it; the next walk is measured from them.
	base     map[procKey]procCounters
	baseBusy int64
	haveBase bool

	// processIO is how the rows' reads and writes are measured, ioUnknown until the
	// node said (measureProcessIO).
	processIO processIO

	// agentCPU is the agent's own CPU, once haveAgentCPU says it was read.
	agentCPU     int64
	haveAgentCPU bool

	log *limitedLog
}

// room is how many readings of a kind the collector holds: one fewer than a batch
// takes, unless this is the final reading.
func room(bound int, final bool) int {
	if final {
		return bound
	}

	return bound - 1
}

func newCollector(proc fs.FS, log *limitedLog) *collector {
	return &collector{proc: proc, log: log, clock: time.Now}
}

// measureProcessIO says how the node takes process rows' reads and writes, once:
// from each process's own threads, or the whole process's as every node before
// SchemaThreadIO took them. Both bases are kept from the first walk on, so the
// sample after it is measured from the last walk either way.
func (c *collector) measureProcessIO(threads bool) {
	if c.processIO != ioUnknown {
		return
	}
	c.processIO = ioWhole
	if threads {
		c.processIO = ioThreads
	}
}

// sample reads the guest's totals at now and keeps them, unless the pending
// samples have no room or the reading goes back on the one kept before it (a clock
// stepped back, a counter the kernel moved back), which the node would refuse in a
// merge.
func (c *collector) sample(final bool) {
	if len(c.samples) >= room(guestreport.MaxBatchSamples, final) {
		return
	}

	s, err := c.readSample()
	if err != nil {
		c.log.printf("totals", "the guest's totals were not read, so no sample is sent for now: %v", err)

		return
	}

	if c.lastSample != nil && !follows(&s, c.lastSample) {
		c.log.printf("totals-back", "the guest's clock or a counter went back; the sample is not sent")

		return
	}

	c.samples = append(c.samples, s)
	c.lastSample = &c.samples[len(c.samples)-1]
}

// follows reports whether s comes after prev: a later time, and no counter lower.
func follows(s, prev *guestreport.Sample) bool {
	return s.AtMillis > prev.AtMillis &&
		s.CPUBusyTicks >= prev.CPUBusyTicks && s.CPUTotalTicks >= prev.CPUTotalTicks &&
		s.DiskReadBytes >= prev.DiskReadBytes && s.DiskWriteBytes >= prev.DiskWriteBytes &&
		s.NetRxBytes >= prev.NetRxBytes && s.NetTxBytes >= prev.NetTxBytes
}

func (c *collector) readSample() (guestreport.Sample, error) {
	var s guestreport.Sample

	stat, err := readProc(c.proc, "stat", totalsFileLimit)
	if err != nil {
		return s, fmt.Errorf("stat: %w", err)
	}

	// The instant of a sample is when its CPU counters were read.
	s.AtMillis = c.clock().UnixMilli()

	if s.CPUBusyTicks, s.CPUTotalTicks, err = cpuTicks(stat); err != nil {
		return s, err
	}

	meminfo, err := readProc(c.proc, "meminfo", totalsFileLimit)
	if err != nil {
		return s, fmt.Errorf("meminfo: %w", err)
	}

	if s.MemUsedBytes, s.MemAvailableBytes, s.MemCachedBytes, err = memory(meminfo); err != nil {
		return s, err
	}

	diskstats, err := readProc(c.proc, "diskstats", totalsFileLimit)
	if err != nil {
		return s, fmt.Errorf("diskstats: %w", err)
	}

	if s.DiskReadBytes, s.DiskWriteBytes, err = diskBytes(diskstats, guestDisk); err != nil {
		return s, err
	}

	dev, err := readProc(c.proc, "net/dev", totalsFileLimit)
	if err != nil {
		return s, fmt.Errorf("net/dev: %w", err)
	}

	if s.NetRxBytes, s.NetTxBytes, err = netBytes(dev, guestInterface); err != nil {
		return s, err
	}

	if s.AtMillis <= 0 || s.AtMillis > guestreport.MaxValue || s.CPUTotalTicks > guestreport.MaxValue {
		return s, fmt.Errorf("%w: the clock or the CPU total is past what a report carries", errCouldNotTell)
	}

	return s, nil
}

// walkProcesses walks the guest's processes at now and keeps what each did since the
// last kept walk, by name. The first walk only sets the base. A walk that could
// not read every live process, or that the pending process samples have no room
// for, keeps nothing and leaves the base where it was, so the next kept walk
// covers the time since it.
func (c *collector) walkProcesses(final bool) {
	if len(c.processes) >= room(guestreport.MaxBatchProcessSamples, final) {
		return
	}

	current, rows, sum, err := c.walk()
	if err != nil {
		c.log.printf("processes", "the guest's processes were not all read, so no process sample is sent for now: %v", err)

		return
	}

	// The guest's busy CPU is read AFTER the walk, so it includes everything the
	// processes it read had used when they were read.
	stat, err := readProc(c.proc, "stat", totalsFileLimit)
	if err != nil {
		c.log.printf("processes", "the guest's CPU was not read, so no process sample is sent for now: stat: %v", err)

		return
	}

	busy, _, err := cpuTicks(stat)
	if err != nil {
		c.log.printf("processes", "the guest's CPU was not read, so no process sample is sent for now: %v", err)

		return
	}

	// The walk ends when the busy CPU it is measured against was read.
	at := c.clock().UnixMilli()
	if c.haveBase && at <= c.lastProcAt {
		c.log.printf("processes-back", "the guest's clock went back; no process sample is sent for now")

		return
	}

	if !c.haveBase {
		c.base, c.baseBusy, c.haveBase, c.lastProcAt = current, busy, true, at

		return
	}

	// UNTIL THE NODE HAS SAID how it takes a row's reads and writes, no sample is
	// kept, since none could be sent in a batch that says how it was made, and the
	// first base stays, so the first sample after the answer covers the time since.
	if c.processIO == ioUnknown {
		return
	}

	kept, other, err := guestreport.Fold(rows)
	if err != nil {
		c.log.printf("processes", "the guest's processes did not fold into a sample: %v", err)

		return
	}

	// THE RESIDUAL is the busy CPU no live process was charged with: what a process
	// that exited since the last walk used, and the interrupts no process is
	// charged with. The walk and the stat read are not one instant, so it can come
	// out a little below zero, which is no CPU.
	residual := max(busy-c.baseBusy-sum, 0)

	// Fold's rows share an array with every name it folded away; a sample held
	// for long keeps only its own.
	c.processes = append(c.processes, guestreport.ProcessSample{
		AtMillis: at, Rows: slices.Clone(kept), Other: other, ResidualCPUTicks: residual,
	})
	c.base, c.baseBusy, c.lastProcAt = current, busy, at
}

// walk reads every process: what each has used, and one row per process of what it
// used since the base, with the sum of their CPU. A process that exited while it
// was read is left out, and what it used goes to the residual.
func (c *collector) walk() (map[procKey]procCounters, []guestreport.ProcessRow, int64, error) {
	pids, err := c.pids()
	if err != nil {
		return nil, nil, 0, err
	}

	current := make(map[procKey]procCounters, len(pids))
	rows := make([]guestreport.ProcessRow, 0, len(pids))

	var sum int64

	for _, pid := range pids {
		key, counters, row, err := c.readProcess(pid)
		if errors.Is(err, errGone) {
			continue
		}

		if err != nil {
			return nil, nil, 0, err
		}

		current[key] = counters

		prev, seen := c.base[key]
		if seen {
			if counters.cpu < prev.cpu || counters.read < prev.read || counters.written < prev.written {
				return nil, nil, 0, fmt.Errorf("%w: a process's counters went back", errCouldNotTell)
			}

			row.CPUTicks, row.ReadBytes, row.WriteBytes =
				counters.cpu-prev.cpu, counters.read-prev.read, counters.written-prev.written
		}

		if c.processIO == ioThreads {
			row.ReadBytes, row.WriteBytes = threadsSince(prev.threads, counters.threads)
		}

		sum += row.CPUTicks
		rows = append(rows, row)
	}

	return current, rows, sum, nil
}

// readProcess is one process's stat, status and io, never its cmdline or environ,
// which can hold a secret. Its row carries everything the process has used; walk
// makes that what it used since the base.
func (c *collector) readProcess(pid int) (procKey, procCounters, guestreport.ProcessRow, error) {
	dir := strconv.Itoa(pid)

	statData, err := readProc(c.proc, dir+"/stat", processFileLimit)
	if err != nil {
		return procKey{}, procCounters{}, guestreport.ProcessRow{}, err
	}

	st, err := parsePIDStat(statData)
	if err != nil {
		return procKey{}, procCounters{}, guestreport.ProcessRow{}, err
	}

	status, err := readProc(c.proc, dir+"/status", processFileLimit)
	if err != nil {
		return procKey{}, procCounters{}, guestreport.ProcessRow{}, err
	}

	rss, err := residentBytes(status, st)
	if err != nil {
		return procKey{}, procCounters{}, guestreport.ProcessRow{}, err
	}

	ioData, err := readProc(c.proc, dir+"/io", processFileLimit)
	if err != nil {
		return procKey{}, procCounters{}, guestreport.ProcessRow{}, err
	}

	read, written, err := ioBytes(ioData)
	if err != nil {
		return procKey{}, procCounters{}, guestreport.ProcessRow{}, err
	}

	// THE THREADS ARE READ unless the node takes the whole process's: before it has
	// said, they are the base the first sample after its answer is measured from.
	var threads map[threadKey]ioBytesRead
	if c.processIO != ioWhole {
		if threads, err = c.readThreads(dir); err != nil {
			return procKey{}, procCounters{}, guestreport.ProcessRow{}, err
		}
	}

	counters := procCounters{cpu: st.cpu, read: read, written: written, threads: threads}

	return procKey{pid: pid, start: st.start}, counters, guestreport.ProcessRow{
		Name: textOrMark(guestreport.Clean(st.comm, guestreport.MaxNameBytes)),
		ProcessUsage: guestreport.ProcessUsage{
			Procs: 1, CPUTicks: st.cpu, RSSBytes: rss, ReadBytes: read, WriteBytes: written,
		},
	}, nil
}

// readThreads is each live thread's own reads and writes, by its tid and start. A
// thread that exited while it was read is left out; the process gone is errGone.
func (c *collector) readThreads(dir string) (map[threadKey]ioBytesRead, error) {
	tids, err := c.list(dir+"/task", maxProcessThreads)
	if err != nil {
		return nil, err
	}

	threads := make(map[threadKey]ioBytesRead, len(tids))

	for _, tid := range tids {
		task := dir + "/task/" + strconv.Itoa(tid)

		statData, err := readProc(c.proc, task+"/stat", processFileLimit)
		if errors.Is(err, errGone) {
			continue
		}

		if err != nil {
			return nil, err
		}

		st, err := parsePIDStat(statData)
		if err != nil {
			return nil, err
		}

		ioData, err := readProc(c.proc, task+"/io", processFileLimit)
		if errors.Is(err, errGone) {
			continue
		}

		if err != nil {
			return nil, err
		}

		read, written, err := ioBytes(ioData)
		if err != nil {
			return nil, err
		}

		threads[threadKey{tid: tid, start: st.start}] = ioBytesRead{read: read, written: written}
	}

	return threads, nil
}

// threadsSince is what a process's live threads read and wrote since the base: a
// thread the base held, since it; one it did not, all of it, since a thread's own
// counters start at zero. A thread gone since the base takes what it did since
// then with it.
//
// A THREAD WHOSE COUNTERS FELL is another task under the same tid and start: a
// thread that execs from beside its leader takes the leader's pid and start time
// and keeps its own counters (de_thread), and the old leader's go with it. Where
// they fell it counts nothing this interval, and its counters now are its base for
// the next, which loses one interval of one thread, as a thread gone does; failing
// the walk would stop every process sample of the guest for as long as that process
// lived. Where they did not, it counts their rise over the old leader's, which is
// wrong by at most what the execing thread had done before the base.
func threadsSince(base, now map[threadKey]ioBytesRead) (int64, int64) {
	var read, written int64

	for key, n := range now {
		b := base[key]
		if n.read < b.read || n.written < b.written {
			continue
		}

		read, written = add(read, n.read-b.read), add(written, n.written-b.written)
	}

	return read, written
}

// add is a+b held at guestreport.MaxValue, the largest a report carries.
func add(a, b int64) int64 {
	if a > guestreport.MaxValue-b {
		return guestreport.MaxValue
	}

	return a + b
}

// list names the numbered entries of a /proc directory, at most limit of them; the
// directory gone is errGone.
func (c *collector) list(name string, limit int) ([]int, error) {
	dir, err := c.proc.Open(name)
	if err != nil {
		return nil, procError(err)
	}
	defer dir.Close()

	lister, ok := dir.(fs.ReadDirFile)
	if !ok {
		return nil, fmt.Errorf("%w: %s cannot be listed", errCouldNotTell, name)
	}

	var out []int

	for {
		entries, err := lister.ReadDir(256)
		for _, e := range entries {
			n, parseErr := strconv.Atoi(e.Name())
			if parseErr != nil || n <= 0 || !e.IsDir() {
				continue
			}

			if len(out) == limit {
				return nil, fmt.Errorf("%w: more than %d entries in %s", errCouldNotTell, limit, name)
			}

			out = append(out, n)
		}

		if errors.Is(err, io.EOF) || (err == nil && len(entries) == 0) {
			return out, nil
		}

		if err != nil {
			return nil, procError(err)
		}
	}
}

// pids lists the processes in the tree, at most maxProcesses of them.
func (c *collector) pids() ([]int, error) {
	dir, err := c.proc.Open(".")
	if err != nil {
		return nil, fmt.Errorf("%w: list the processes: %w", errCouldNotTell, err)
	}
	defer dir.Close()

	lister, ok := dir.(fs.ReadDirFile)
	if !ok {
		return nil, fmt.Errorf("%w: the process tree cannot be listed", errCouldNotTell)
	}

	var pids []int

	for {
		entries, err := lister.ReadDir(256)
		for _, e := range entries {
			pid, parseErr := strconv.Atoi(e.Name())
			if parseErr != nil || pid <= 0 || !e.IsDir() {
				continue
			}

			if len(pids) == maxProcesses {
				return nil, fmt.Errorf("%w: more than %d processes", errCouldNotTell, maxProcesses)
			}

			pids = append(pids, pid)
		}

		if errors.Is(err, io.EOF) || (err == nil && len(entries) == 0) {
			return pids, nil
		}

		if err != nil {
			return nil, fmt.Errorf("%w: list the processes: %w", errCouldNotTell, err)
		}
	}
}

// readAgentCPU is the CPU the agent has used since it started, from its own stat.
// The figure only rises; a failed read keeps the last one read, which is still a
// true figure for the time it was read, and before any was read the figure is
// unknown, which haveAgentCPU says.
func (c *collector) readAgentCPU() {
	data, err := readProc(c.proc, "self/stat", processFileLimit)
	if err == nil {
		var st pidStat

		if st, err = parsePIDStat(data); err == nil {
			c.agentCPU, c.haveAgentCPU = max(c.agentCPU, st.cpu), true

			return
		}
	}

	c.log.printf("self", "the agent's own CPU was not read; the last figure read is sent: %v", err)
}

// take hands over everything pending, which the batch being cut now carries.
func (c *collector) take() ([]guestreport.Sample, []guestreport.ProcessSample) {
	samples, processes := c.samples, c.processes
	c.samples, c.processes = nil, nil

	// lastSample pointed into the slice just handed over; it stays the sample the
	// next one must follow.
	if c.lastSample != nil {
		last := *c.lastSample
		c.lastSample = &last
	}

	return samples, processes
}

// textOrMark is text Clean left empty, which the schema refuses, as a mark that
// says the name was there and could not be shown.
func textOrMark(s string) string {
	if s == "" {
		return "?"
	}

	return s
}
