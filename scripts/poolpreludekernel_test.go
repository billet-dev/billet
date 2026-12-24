package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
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
		pause    string
	}{
		"refused, cut off, then installed": {
			attempts: []string{"1|billet: https://example.test/a?sig=SECRET answered 504 Gateway EVIL", "124|downloading", "2|ok"},
			budget:   "5400", kernel: true, pulls: 3, bound: "1200",
			says: []string{"attempt 1 ended with status 1 after [0-9]+s: answered 504", "attempt 2 ended with status 124 after [0-9]+s: cut off"},
		},
		"every word of its error, or its log": {
			attempts: []string{"1|billet: the transfer failed: EVIL: the body gave no byte for its stall", "1|billet: billet-pool-join EVIL", "2|ok"},
			budget:   "5400", kernel: true, pulls: 3, bound: "1200",
			says: []string{"attempt 1 ended with status 1 after [0-9]+s: the transfer failed,gave no byte\n", "attempt 2 ended with status 1 after [0-9]+s: see "},
		},
		"no reason of an earlier attempt's": {
			attempts: []string{"1|billet: x answered 503 y", "124|EVIL", "2|ok"},
			budget:   "5400", kernel: true, pulls: 3, bound: "1200",
			says: []string{"attempt 1 ended with status 1 after [0-9]+s: answered 503", "attempt 2 ended with status 124 after [0-9]+s: cut off\n"},
		},
		"no trouble it recovered from": {
			attempts: []string{"1|failed in its transfer; asking again (2 of 3): x answered 504\\nbillet: answered 502\\nbillet: nothing known", "2|ok"},
			budget:   "5400", kernel: true, pulls: 2, bound: "1200",
			says: []string{"attempt 1 ended with status 1 after [0-9]+s: see "},
		},
		"the last trouble of one cut off": {
			attempts: []string{"137|asking again: x answered 504 EVIL", "2|ok"},
			budget:   "5400", kernel: true, pulls: 2, bound: "1200",
			says: []string{"attempt 1 ended with status 137 after [0-9]+s: cut off, last: answered 504\n"},
		},
		"its budget spent": {
			attempts: []string{"1|billet: imagesource: no such artifact at this source: https://EVIL"},
			budget:   "65", pulls: 1, bound: "6[0-9]", pause: "6",
			says: []string{"attempt 1 ended with status 1 after [0-9]+s: no such artifact\n"},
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
				"echo \"$*\" >>\"$WORK/argv\"\nline=$(sed -n \"${n}p\" \"$WORK/attempts\")\nprintf '%b\\n' \"${line#*|}\"\n" +
				"if [ \"${line#*|}\" = ok ]; then mkdir -p \"$WORK/kernels\"; echo k >\"$WORK/kernels/vmlinux-6.1\"; fi\n" +
				"exit \"${line%%|*}\"\n"
			if err := forkSafeWriteFile(filepath.Join(bin, "timeout"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}

			// find -printf IS GNU's, and a pool host is Linux.
			if runtime.GOOS != "linux" {
				stub := "#!/bin/sh\necho \"1 $1/vmlinux-6.1\"\n"
				if err := forkSafeWriteFile(filepath.Join(bin, "find"), []byte(stub), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			pause := c.pause
			if pause == "" {
				pause = "0"
			}

			script := "set -Eeuo pipefail\ntrap 'echo \"stopped at line $LINENO\"' ERR\n" + preludeFunction(t, "pull_kernel") +
				"work=$WORK kernels=$WORK/kernels pull_retry_pause=" + pause + "\n" +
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

			// bash 3.2, a Mac's, runs the trap for a failure "|| true" answers; a host's does not.
			if runtime.GOOS == "linux" && strings.Contains(out, "stopped at line") {
				t.Errorf("a pull that failed ran the prelude's trap:\n%s", out)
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
				if !strings.Contains(string(log), strings.ReplaceAll(said, `\n`, "\n")) {
					t.Errorf("the log lost %q:\n%s", said, log)
				}
			}
		})
	}
}

// THE WORDS THE CONSOLE IS TOLD ARE BILLET'S: one the pull no longer says would leave its
// failure unnamed, and nothing else would notice.
func TestThePreludesKernelPullKnowsThePullsOwnWords(t *testing.T) {
	t.Parallel()

	m := regexp.MustCompile(`words='([^']+)'`).FindStringSubmatch(preludeFunction(t, "pull_kernel"))
	if m == nil {
		t.Fatal("the prelude's pull_kernel names no words")
	}

	var source strings.Builder

	for _, dir := range []string{"../internal/imagesource", "../internal/ops/images"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}

		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}

			body, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}

			for line := range strings.Lines(string(body)) {
				if !strings.HasPrefix(strings.TrimSpace(line), "//") {
					source.WriteString(line)
				}
			}
		}
	}

	// The kernel's own word for a full disk, which no source file spells.
	source.WriteString(syscall.ENOSPC.Error())

	for word := range strings.SplitSeq(m[1], "|") {
		if word == `answered [0-9]{3}\b` {
			word = "answered %s"
		}

		if !strings.Contains(source.String(), word) {
			t.Errorf("no error of the pull says %q", word)
		}
	}
}

// THE LANE'S HOSTS GIVE UP THE KERNEL WHILE THE LANE STILL WAITS FOR THEM, twenty minutes
// ahead, since its wait begins before their order and their boot.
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
