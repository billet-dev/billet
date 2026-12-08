package guestagent

import (
	"fmt"
	"io/fs"
	"net/http"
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

// A THREAD WHOSE COUNTERS FELL IS ANOTHER TASK under the same tid and start: a thread
// that execs from beside its leader takes the leader's pid and start time and keeps
// its own counters. It counts nothing for the interval, the walk goes on, and its
// counters then are its base.
func TestAThreadThatTookItsLeadersPlaceCountsFromThen(t *testing.T) {
	t.Parallel()

	p := newIOProc()
	p.thread(700, 5000, 600, 600)
	p.thread(701, 5001, 100, 100)
	p.thread(702, 5002, 10, 10)

	log, _ := discardLog()
	c := newCollector(p.fs, log)
	c.measureProcessIO(true)
	walkAt(c, at(0), false)

	// THE EXEC: thread 701 is the process's thread 700 now, with its own counters,
	// and thread 702 goes on writing beside it.
	p.threadGone(701)
	p.thread(700, 5000, 120, 120)
	p.thread(702, 5002, 50, 50)
	walkAt(c, at(2*time.Second), false)

	if got, ok := rowsOf(t, c)["Runner.Worker"]; !ok || got.WriteBytes != 40 {
		t.Fatalf("after the exec, written %d (row %v); want 40, thread 702's, and the walk kept", got.WriteBytes,
			ok)
	}

	c.processes = nil
	p.thread(700, 5000, 150, 150)
	walkAt(c, at(4*time.Second), false)

	if got := rowsOf(t, c)["Runner.Worker"]; got.WriteBytes != 30 {
		t.Errorf("the interval after, written %d; want 30, since the exec's", got.WriteBytes)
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

// UNTIL THE NODE HAS SAID how it takes a row's reads and writes, a walk keeps no
// sample and the first base stays, so the first walk after the answer covers
// everything since it.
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

	if got := rowsOf(t, c)["Runner.Worker"]; got.WriteBytes != 130 {
		t.Errorf("written %d after the answer; want 130, since the first walk", got.WriteBytes)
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
			rows := 0
			for _, p := range posts {
				want := tc.want
				if len(p.batch.Processes) == 0 {
					want = "" // a batch of no process samples measured nothing
				}
				if p.batch.ProcessIO != want {
					t.Errorf("offered %s: batch %d says its processes were measured %q, want %q", tc.schemas,
						p.batch.Seq, p.batch.ProcessIO, want)
				}
				for _, s := range p.batch.Processes {
					for _, r := range s.Rows {
						if r.Name == "Runner.Worker" {
							rows++
						}
					}
				}
			}
			// THE FIXTURE'S Runner.Worker HAS A THREAD, so it is a row whichever way
			// it is measured.
			if rows == 0 {
				t.Errorf("offered %s: no batch carried a row for Runner.Worker", tc.schemas)
			}
		})
	}
}

// A NODE ROLLED BACK SINCE ITS HELLO refuses every batch that says how its processes
// were measured: the refused batch is sent again without its process rows, no later
// batch carries any, and the job's steps and test results still arrive.
func TestANodeRolledBackSinceItsHelloStillGetsTheRest(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		node := newFakeNode(t)
		node.schemas = "[1,2,3]"
		node.rolledBack = true
		var log syncBuffer
		r := start(t, testConfig(t, node, &log))

		time.Sleep(35 * time.Second)
		synctest.Wait()

		if _, err := r.stop(); err != nil {
			t.Fatal(err)
		}

		_, posts := node.snapshot()
		if len(posts) < 3 {
			t.Fatalf("%d batches were posted, want at least 3", len(posts))
		}
		if posts[0].status != http.StatusBadRequest || posts[0].batch.ProcessIO == "" {
			t.Fatalf("the first post answered %d and said %q; want it refused for its measure", posts[0].status,
				posts[0].batch.ProcessIO)
		}
		if posts[1].batch.Seq != posts[0].batch.Seq || posts[1].batch.ProcessIO != "" ||
			len(posts[1].batch.Processes) != 0 || posts[1].status != http.StatusNoContent {
			t.Errorf("the second post is batch %d, measured %q, with %d process samples, answered %d; want the "+
				"first again without its process rows, accepted", posts[1].batch.Seq, posts[1].batch.ProcessIO,
				len(posts[1].batch.Processes), posts[1].status)
		}
		for _, p := range posts[2:] {
			if p.batch.ProcessIO != "" || len(p.batch.Processes) != 0 || p.status != http.StatusNoContent {
				t.Errorf("batch %d is measured %q with %d process samples, answered %d; want none, accepted",
					p.batch.Seq, p.batch.ProcessIO, len(p.batch.Processes), p.status)
			}
		}
		final := posts[len(posts)-1]
		if !final.final || len(final.batch.Tests) == 0 {
			t.Errorf("the final batch is final %t with %d suites; want the test results", final.final,
				len(final.batch.Tests))
		}
		if !strings.Contains(log.String(), "no process rows are sent from now on") {
			t.Errorf("the agent did not say why its process rows stopped:\n%s", log.String())
		}
	})
}

// A NODE ROLLED BACK BEFORE THE FINAL BATCH, the first the agent sends, refuses it for
// its process rows, and it is sent once more without them, so the job's test results
// still arrive.
func TestAFinalBatchANodeRolledBackRefusesIsSentWithoutItsProcessRows(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		node := newFakeNode(t)
		node.schemas = "[1,2,3]"
		node.rolledBack = true
		var log syncBuffer
		r := start(t, testConfig(t, node, &log))

		time.Sleep(5 * time.Second)
		synctest.Wait()

		if _, err := r.stop(); err != nil {
			t.Fatal(err)
		}

		_, posts := node.snapshot()
		if len(posts) != 2 {
			t.Fatalf("%d batches were posted, want the final one twice", len(posts))
		}
		first, again := posts[0], posts[1]
		if !first.final || first.status != http.StatusBadRequest || first.batch.ProcessIO == "" {
			t.Fatalf("the first post is final %t, answered %d, measured %q; want the final batch refused for its "+
				"measure", first.final, first.status, first.batch.ProcessIO)
		}
		if !again.final || again.status != http.StatusNoContent || again.batch.ProcessIO != "" ||
			len(again.batch.Processes) != 0 || len(again.batch.Tests) == 0 {
			t.Errorf("the resend is final %t, answered %d, measured %q, with %d process samples and %d suites; "+
				"want it accepted without process rows and with the tests", again.final, again.status,
				again.batch.ProcessIO, len(again.batch.Processes), len(again.batch.Tests))
		}
	})
}
