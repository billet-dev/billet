package usage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// WHAT A JOB HOLDS IS WHAT ITS HOST NO LONGER COUNTS AS AVAILABLE (#2564): anonymous and
// shared pages, never the file pages beside them, which is where a guest restored from a
// snapshot keeps what it has not written.
func TestHeldMemoryLeavesOutWhatTheKernelCanTakeBack(t *testing.T) {
	t.Parallel()

	stat := func(start int) string {
		return fmt.Sprintf("4242 (fire cracker) S%s %d 0 0\n", strings.Repeat(" 0", 18), start)
	}
	target := Target{CgroupDir: "/cg/guest", PID: 4242, PIDStart: 77}

	for _, tc := range []struct {
		name   string
		target Target
		// before and after are the process's stat as each check reads it, "" for gone.
		before, after, memory string
		want                  int64
		refused               string
	}{
		{"a cold guest", target, stat(77), stat(77), "anon 5000\nfile 700\nshmem 40\nfile_mapped 0\n", 5040, ""},
		{"a restored guest, its memory file mapped", target, stat(77), stat(77),
			"anon 300\nfile 90000\nshmem 0\nfile_mapped 90000\n", 300, ""},
		{"a guest that touched nothing", target, stat(77), stat(77), "anon 0\nfile 0\nshmem 0\n", 0, ""},
		{"another process before", target, stat(78), stat(77), "anon 1\nshmem 0\n", 0, "another process"},
		{"another process after", target, stat(77), stat(78), "anon 1\nshmem 0\n", 0, "another process"},
		{"gone before", target, "", stat(77), "anon 1\nshmem 0\n", 0, "no such file"},
		{"gone after", target, stat(77), "", "anon 1\nshmem 0\n", 0, "no such file"},
		{"no anon", target, stat(77), stat(77), "shmem 0\nfile 9\n", 0, "does not say"},
		{"no shmem", target, stat(77), stat(77), "anon 9\nfile 9\n", 0, "does not say"},
		{"less than nothing", target, stat(77), stat(77), "anon -9\nshmem 0\n", 0, "does not say"},
		{"unparsed", target, stat(77), stat(77), "anon\n", 0, "not a key and a value"},
		{"no process named", Target{CgroupDir: "/cg/guest"}, stat(77), stat(77), "anon 1\nshmem 0\n", 0, "no process"},
		{"no start named", Target{CgroupDir: "/cg/guest", PID: 4242}, stat(0), stat(0), "anon 1\nshmem 0\n", 0,
			"no process"},
		{"no cgroup of its own", Target{Process: true, PID: 4242, PIDStart: 77, CgroupDir: "/cg/guest"}, stat(77),
			stat(77), "anon 1\nshmem 0\n", 0, "no process"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			checks := 0
			r := Reader{Root: "/", ReadFile: func(name string) ([]byte, error) {
				body := tc.memory
				if filepath.Base(name) == "stat" {
					checks++
					body = tc.before
					if checks > 1 {
						body = tc.after
					}
				}
				if body == "" {
					return nil, fmt.Errorf("open %s: %w", name, os.ErrNotExist)
				}

				return []byte(body), nil
			}}
			got, err := r.HeldMemory(tc.target)
			if tc.refused != "" {
				if err == nil || !strings.Contains(strings.ReplaceAll(err.Error(), "file does not exist", "no such file"),
					tc.refused) {
					t.Fatalf("answered %d, %v; want a refusal saying %q", got, err, tc.refused)
				}

				return
			}
			if err != nil || got != tc.want || checks != 2 {
				t.Fatalf("held %d after %d checks, %v; want %d after 2", got, checks, err, tc.want)
			}
		})
	}
}
