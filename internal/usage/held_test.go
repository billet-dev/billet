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

	// mem is a memory.stat whose anonymous lists hold lists.
	mem := func(anon, shmem, file, lists int) string {
		return fmt.Sprintf("anon %d\nfile %d\nshmem %d\nfile_mapped %d\ninactive_anon %d\nactive_anon %d\n"+
			"inactive_file 1\nunevictable 2\n", anon, file, shmem, file, lists/4, lists-lists/4)
	}
	one := mem(1, 0, 0, 1)

	for _, tc := range []struct {
		name   string
		target Target
		// before and after are the process's stat until memory.stat is read and from then
		// on, "" for gone.
		before, after, memory string
		want                  int64
		refused               string
	}{
		{"a cold guest", target, stat(77), stat(77), mem(5000, 40, 700, 5040), 5040, ""},
		{"a restored guest, its memory file mapped", target, stat(77), stat(77), mem(300, 0, 90000, 300), 300, ""},
		{"a guest that touched nothing", target, stat(77), stat(77), mem(0, 0, 0, 0), 0, ""},
		{"pages freed lazily", target, stat(77), stat(77), mem(9000, 0, 0, 1000), 1000, ""},
		{"lists ahead of what is mapped", target, stat(77), stat(77), mem(1000, 40, 0, 9000), 1040, ""},
		{"another process before", target, stat(78), stat(77), one, 0, "another process"},
		{"another process after", target, stat(77), stat(78), one, 0, "another process"},
		{"gone before", target, "", stat(77), one, 0, "no such file"},
		{"gone after", target, stat(77), "", one, 0, "no such file"},
		{"no anon", target, stat(77), stat(77), strings.TrimPrefix(one, "anon 1\n"), 0, "how much is anon"},
		{"no shmem", target, stat(77), stat(77), strings.Replace(one, "shmem 0\n", "", 1), 0, "how much is shmem"},
		{"no inactive list", target, stat(77), stat(77), strings.Replace(one, "inactive_anon 0\n", "", 1), 0,
			"how much is inactive_anon"},
		{"no active list", target, stat(77), stat(77), strings.Replace(one, "\nactive_anon 1\n", "\n", 1), 0,
			"how much is active_anon"},
		{"less than no anon", target, stat(77), stat(77), mem(-9, 0, 0, 1), 0, "how much is anon"},
		{"less than no shmem", target, stat(77), stat(77), mem(9, -9, 0, 1), 0, "how much is shmem"},
		{"unparsed", target, stat(77), stat(77), "anon\n", 0, "not a key and a value"},
		{"no process named", Target{CgroupDir: "/cg/guest"}, stat(77), stat(77), one, 0, "no process"},
		{"no start named", Target{CgroupDir: "/cg/guest", PID: 4242}, stat(0), stat(0), one, 0, "no process"},
		{"no cgroup named", Target{PID: 4242, PIDStart: 77}, stat(77), stat(77), one, 0, "no process"},
		{"no cgroup of its own", Target{Process: true, PID: 4242, PIDStart: 77, CgroupDir: "/cg/guest"}, stat(77),
			stat(77), one, 0, "no process"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			read := false
			r := Reader{Root: "/", ReadFile: func(name string) ([]byte, error) {
				body := tc.before
				switch {
				case filepath.Base(name) == "memory.stat":
					body, read = tc.memory, true
				case read:
					body = tc.after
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
			if err != nil || got != tc.want {
				t.Fatalf("held %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}
