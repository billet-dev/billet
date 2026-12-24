package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// A KERNEL PULL THAT FAILS SAYS SO ON THE CONSOLE, in the prelude's own words and never the
// network's, and every attempt's output is kept. Run as the prelude runs it, under its own
// shell options.
func TestThePreludesKernelPullSaysWhyEachAttemptFailed(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		// attempts is what each pull says and ends with; an "ok" one installs the kernel.
		attempts []string
		budget   string
		says     []string
		kernel   bool
		pulls    int
		bound    string
	}{
		"refused, cut off, then installed": {
			attempts: []string{"1|https://example.test/a?sig=SECRET answered 504 Gateway EVIL", "124|downloading", "2|ok"},
			budget:   "5400", kernel: true, pulls: 3, bound: "1200",
			says: []string{"attempt 1 ended with status 1 after [0-9]+s: answered 504", "attempt 2 ended with status 124 after [0-9]+s: cut off"},
		},
		"its last reason, or its log": {
			attempts: []string{"1|could not reach x: then the body gave no byte for its stall", "1|EVIL words", "2|ok"},
			budget:   "5400", kernel: true, pulls: 3, bound: "1200",
			says: []string{"attempt 1 ended with status 1 after [0-9]+s: gave no byte", "attempt 2 ended with status 1 after [0-9]+s: see "},
		},
		"no reason of an earlier attempt's": {
			attempts: []string{"1|answered 503 x", "1|nothing known", "2|ok"},
			budget:   "5400", kernel: true, pulls: 3, bound: "1200",
			says: []string{"attempt 1 ended with status 1 after [0-9]+s: answered 503", "attempt 2 ended with status 1 after [0-9]+s: see "},
		},
		"no attempt with a minute left": {attempts: []string{"2|ok"}, budget: "60", pulls: 0},
		"bounded by what is left":       {attempts: []string{"2|ok"}, budget: "900", kernel: true, pulls: 1, bound: "(900|89[0-9])"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			work, bin := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(work, "attempts"), []byte(strings.Join(c.attempts, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			fake := "#!/bin/bash\nn=$(cat \"$WORK/count\" 2>/dev/null || echo 0)\nn=$((n + 1))\necho \"$n\" >\"$WORK/count\"\n" +
				"echo \"$*\" >>\"$WORK/argv\"\nline=$(sed -n \"${n}p\" \"$WORK/attempts\")\necho \"${line#*|}\"\n" +
				"if [ \"${line#*|}\" = ok ]; then mkdir -p \"$WORK/kernels\"; echo k >\"$WORK/kernels/vmlinux-6.1\"; fi\n" +
				"exit \"${line%%|*}\"\n"
			if err := forkSafeWriteFile(filepath.Join(bin, "timeout"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}

			script := "set -Eeuo pipefail\n" + preludeFunction(t, "pull_kernel") +
				"work=$WORK kernels=$WORK/kernels pull_retry_pause=0\n" +
				"pull=(billet images pull --config /etc/billet/billet.yaml --verify ubuntu-2404-x64)\n" +
				"pull_kernel\necho \"kernel=$kernel\"\n"

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "WORK="+work, "PRELUDE_BUDGET_SECONDS="+c.budget)

			raw, err := cmd.CombinedOutput()
			out := string(raw)
			if err != nil {
				t.Fatalf("the kernel pull ended the prelude: %v\n%s", err, out)
			}

			if got := strings.Contains(out, "kernel="+work+"/kernels/vmlinux-6.1\n"); got != c.kernel {
				t.Errorf("the kernel was found: %v, want %v:\n%s", got, c.kernel, out)
			}

			for _, want := range c.says {
				if !regexp.MustCompile("prelude: kernel pull .*" + want).MatchString(out) {
					t.Errorf("the console was told nothing of %q:\n%s", want, out)
				}
			}

			if strings.Contains(out, "EVIL") || strings.Contains(out, "SECRET") {
				t.Errorf("the console was told what the network said:\n%s", out)
			}

			argv, err := os.ReadFile(filepath.Join(work, "argv"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			pulls := strings.Count(string(argv), "\n")
			if pulls != c.pulls {
				t.Fatalf("%d pulls ran, want %d:\n%s", pulls, c.pulls, argv)
			}

			if pulls == 0 {
				return
			}

			want := regexp.MustCompile("^--kill-after=60 " + c.bound + " billet images pull --config " +
				regexp.QuoteMeta(work) + "/preview/billet.yaml --verify ubuntu-2404-x64\n")
			if !want.Match(argv) {
				t.Errorf("the first pull ran as %q, want %s", argv, want)
			}

			log, err := os.ReadFile(filepath.Join(work, "kernel-pull.log"))
			if err != nil {
				t.Fatal(err)
			}

			for _, a := range c.attempts {
				_, said, _ := strings.Cut(a, "|")
				if !strings.Contains(string(log), said) {
					t.Errorf("the log lost %q:\n%s", said, log)
				}
			}
		})
	}
}

// THE LANE'S HOSTS GIVE UP THE KERNEL WHILE THE LANE STILL WAITS FOR THEM, with twenty
// minutes to boot, enroll and run its first jobs.
func TestTheLanesKernelBudgetFitsItsWait(t *testing.T) {
	t.Parallel()

	number := func(file, pattern string) int {
		t.Helper()

		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		m := regexp.MustCompile(pattern).FindStringSubmatch(string(body))
		if m == nil {
			t.Fatalf("%s has no %s", file, pattern)
		}

		n, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatal(err)
		}

		return n
	}

	budget := number("acceptance/matrix-host.sh", `export PRELUDE_BUDGET_SECONDS=(\d+)`)
	wait := number("../.github/workflows/aws-acceptance.yml",
		`name: Wait for the image store's cold runs\n(?:.*\n){1,3}? +MATRIX_TIMEOUT: "(\d+)"`)

	if budget+20*60 > wait {
		t.Errorf("a host may retry its kernel for %d s of the %d s the lane waits", budget, wait)
	}
}
