package guestagent

import (
	"fmt"
	"io/fs"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/guestreport"
)

// wholeCollector is a collector the node told to take the whole process's reads and
// writes, as every node before SchemaThreadIO did.
func wholeCollector(proc fs.FS, log *limitedLog) *collector {
	c := newCollector(proc, log)
	c.measureProcessIO(false)

	return c
}

// ioProc is a /proc of one process, pid 700, named Runner.Worker, whose whole io and
// whose threads' io a case sets: the guest's CPU and the files a walk reads beside.
type ioProc struct {
	fs fstest.MapFS
}

func newIOProc() ioProc {
	p := ioProc{fs: fstest.MapFS{}}
	p.fs["stat"] = &fstest.MapFile{Data: []byte("cpu  100 0 100 1000 0 0 0 0 0 0\n")}
	p.fs["700/stat"] = &fstest.MapFile{Data: []byte(statLine(700, "Runner.Worker", 5000))}
	p.fs["700/status"] = &fstest.MapFile{Data: []byte("Name:\tRunner.Worker\nVmRSS:\t    1024 kB\n")}
	p.whole(0, 0)

	return p
}

func statLine(pid int, comm string, start uint64) string {
	return fmt.Sprintf("%d (%s) S 1 %d %d 0 -1 4194560 1 0 0 0 30 10 0 0 20 0 1 0 %d 1 1 0\n", pid, comm, pid, pid,
		start)
}

func (p ioProc) whole(read, written int64) {
	p.fs["700/io"] = &fstest.MapFile{Data: fmt.Appendf(nil, "read_bytes: %d\nwrite_bytes: %d\n", read, written)}
}

func (p ioProc) thread(tid int, start uint64, read, written int64) {
	task := fmt.Sprintf("700/task/%d", tid)
	p.fs[task+"/stat"] = &fstest.MapFile{Data: []byte(statLine(tid, "Runner.Worker", start))}
	p.fs[task+"/io"] = &fstest.MapFile{Data: fmt.Appendf(nil, "read_bytes: %d\nwrite_bytes: %d\n", read, written)}
}

func (p ioProc) threadGone(tid int) {
	task := fmt.Sprintf("700/task/%d", tid)
	delete(p.fs, task+"/stat")
	delete(p.fs, task+"/io")
}

// rowsOf is the rows of the one process sample c holds, by name.
func rowsOf(t *testing.T, c *collector) map[string]guestreport.ProcessUsage {
	t.Helper()

	if len(c.processes) != 1 {
		t.Fatalf("kept %d process samples, want 1", len(c.processes))
	}

	rows := map[string]guestreport.ProcessUsage{}
	for _, r := range c.processes[0].Rows {
		rows[r.Name] = r.ProcessUsage
	}

	return rows
}

// A PROCESS'S ROW IS ITS OWN THREADS' where the node takes SchemaThreadIO: a child it
// reaped adds to /proc/<pid>/io (measured on kernel 7.0: 64 MiB a child wrote
// appears in its parent's at the reap, and in none of its threads'), and only the
// whole-process measure takes that in. A thread new since the last walk counts whole,
// one gone takes what it did since then with it, and a tid reused by a thread that
// started at another time is a new thread.
func TestARowIsItsOwnThreadsWhereTheNodeTakesThem(t *testing.T) {
	t.Parallel()

	p := newIOProc()
	p.whole(1000, 1000)
	p.thread(700, 5000, 600, 600)
	p.thread(701, 5001, 400, 400)

	log, _ := discardLog()
	threads := newCollector(p.fs, log)
	threads.measureProcessIO(true)
	whole := wholeCollector(p.fs, log)
	walkAt(threads, at(0), false)
	walkAt(whole, at(0), false)

	const reaped = 16 << 20
	p.whole(1000+reaped+80, 1000+reaped+80)
	p.thread(700, 5000, 650, 650) // +50
	p.threadGone(701)             // what it did since the base goes with it
	p.thread(702, 5002, 30, 30)   // new: all of it
	p.thread(703, 5003, 10, 10)   // new: all of it
	walkAt(threads, at(2*time.Second), false)
	walkAt(whole, at(2*time.Second), false)

	if got := rowsOf(t, threads)["Runner.Worker"]; got.ReadBytes != 90 || got.WriteBytes != 90 {
		t.Errorf("by its threads, read %d and written %d; want 90 each, never the child it reaped", got.ReadBytes,
			got.WriteBytes)
	}

	if got := rowsOf(t, whole)["Runner.Worker"]; got.WriteBytes != reaped+80 {
		t.Errorf("as a whole, written %d; want %d, the child it reaped included", got.WriteBytes, reaped+80)
	}

	// A TID REUSED by a thread that started later is a new thread, all of it counted,
	// though it holds less than the one before it held.
	threads.processes = nil
	p.threadGone(703)
	p.thread(703, 6000, 5, 5)
	walkAt(threads, at(4*time.Second), false)

	if got := rowsOf(t, threads)["Runner.Worker"]; got.WriteBytes != 5 {
		t.Errorf("a tid reused, written %d; want 5, the new thread's whole", got.WriteBytes)
	}
}

// A THREAD'S COUNTERS THAT GO BACK are could-not-tell: no sample, and the base stays.
func TestAThreadsCountersThatGoBackSendNoSample(t *testing.T) {
	t.Parallel()

	p := newIOProc()
	p.thread(700, 5000, 600, 600)

	log, said := discardLog()
	c := newCollector(p.fs, log)
	c.measureProcessIO(true)
	walkAt(c, at(0), false)

	p.thread(700, 5000, 600, 500)
	walkAt(c, at(2*time.Second), false)

	if len(c.processes) != 0 || !strings.Contains(said.String(), "a thread's counters went back") {
		t.Errorf("kept %d process samples after a thread's counters went back, and said %q; want none, and why",
			len(c.processes), said.String())
	}
}

// A THREAD THAT EXITS WHILE ITS PROCESS IS READ is left out of the row, and the walk
// is kept: the threads still there are what the process did.
func TestAThreadThatExitsMidWalkIsLeftOut(t *testing.T) {
	t.Parallel()

	for _, gone := range []struct {
		name string
		err  error
	}{{"700/task/701/stat", fs.ErrNotExist}, {"700/task/701/io", syscall.ESRCH}} {
		p := newIOProc()
		p.thread(700, 5000, 600, 600)
		p.thread(701, 5001, 400, 400)

		w := watch(t, p.fs)
		log, _ := discardLog()
		c := newCollector(w, log)
		c.measureProcessIO(true)
		walkAt(c, at(0), false)

		p.thread(700, 5000, 650, 650)
		p.thread(701, 5001, 440, 440)
		w.fail[gone.name] = gone.err
		walkAt(c, at(2*time.Second), false)

		if got := rowsOf(t, c)["Runner.Worker"]; got.WriteBytes != 50 {
			t.Errorf("%s gone: written %d; want 50, the thread still there", gone.name, got.WriteBytes)
		}
	}
}

// UNTIL THE NODE HAS SAID how it takes a row's reads and writes, a walk keeps only its
// base, and the first walk after the answer is measured from the last one before it.
func TestAWalkBeforeTheNodeAnswersKeepsOnlyItsBase(t *testing.T) {
	t.Parallel()

	p := newIOProc()
	p.thread(700, 5000, 100, 100)

	log, _ := discardLog()
	c := newCollector(p.fs, log)
	walkAt(c, at(0), false)
	p.thread(700, 5000, 200, 200)
	walkAt(c, at(2*time.Second), false)

	if len(c.processes) != 0 {
		t.Fatalf("kept %d process samples before the node answered, want none", len(c.processes))
	}

	c.measureProcessIO(true)
	c.measureProcessIO(false) // the first answer stands
	p.thread(700, 5000, 230, 230)
	walkAt(c, at(4*time.Second), false)

	if got := rowsOf(t, c)["Runner.Worker"]; got.WriteBytes != 30 {
		t.Errorf("written %d after the answer; want 30, since the walk before it", got.WriteBytes)
	}
}

// AN AGENT MARKS ITS BATCHES MEASURED BY THREADS ONLY FOR A NODE THAT OFFERS IT, and
// measures them so only then: a node that does not know the field refuses the batch,
// and one that does not offer it reads every row as the whole process's.
func TestBatchesAreMarkedByThreadsOnlyForANodeThatOffersIt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		schemas string
		want    string
	}{{"[1]", ""}, {"[1,2]", ""}, {"[1,2,3]", guestreport.ProcessIOThreads}, {"[1,3]", guestreport.ProcessIOThreads}} {
		synctest.Test(t, func(t *testing.T) {
			node := newFakeNode(t)
			node.schemas = tc.schemas
			var log syncBuffer
			r := start(t, testConfig(t, node, &log))

			time.Sleep(25 * time.Second)
			synctest.Wait()

			if _, err := r.stop(); err != nil {
				t.Fatal(err)
			}

			_, posts := node.snapshot()
			if len(posts) == 0 {
				t.Fatalf("offered %s: no batch was sent", tc.schemas)
			}
			for _, p := range posts {
				if p.batch.ProcessIO != tc.want {
					t.Errorf("offered %s: batch %d says its processes were measured %q, want %q", tc.schemas,
						p.batch.Seq, p.batch.ProcessIO, tc.want)
				}
			}
		})
	}
}
