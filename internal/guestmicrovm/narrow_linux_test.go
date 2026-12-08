//go:build linux && (amd64 || arm64)

package guestmicrovm

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// The test binary run again as the narrowed process: narrowChild narrows itself and execs the
// test binary once more as narrowProbe, which reports what it holds and what the kernel let it
// do.
const (
	narrowChild = "BILLET_GUESTMICROVM_NARROW_CHILD"
	narrowProbe = "BILLET_GUESTMICROVM_NARROW_PROBE"
)

// TestMain runs the test binary as the narrowed child or its probe when asked, and the tests
// otherwise.
func TestMain(m *testing.M) {
	switch {
	// THE PROBE FIRST: it carries the child's variable too, and a narrowed process cannot
	// narrow again.
	case os.Getenv(narrowProbe) != "":
		probe()
		os.Exit(0)
	case os.Getenv(narrowChild) != "":
		// AN AMBIENT CAPABILITY HELD BEFORE: the one kept, which only clearing the ambient set
		// takes away, since the kernel keeps an ambient capability the inheritable set holds.
		err := raiseAmbient(unix.CAP_NET_BIND_SERVICE)

		self, xerr := os.Executable()
		if err == nil {
			err = xerr
		}

		if err == nil {
			env := append(os.Environ(), narrowProbe+"=1")
			err = NarrowAndExec([]uintptr{unix.CAP_NET_BIND_SERVICE}, self, []string{self}, env)
		}

		fmt.Fprintln(os.Stderr, "narrow:", err)
		os.Exit(2)
	}

	os.Exit(m.Run())
}

// raiseAmbient puts c in this thread's inheritable and ambient sets.
func raiseAmbient(c uintptr) error {
	runtime.LockOSThread()

	var sets [2]unix.CapUserData

	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	if err := unix.Capget(&hdr, &sets[0]); err != nil {
		return err
	}

	sets[c/32].Inheritable |= 1 << (c % 32)

	if err := unix.Capset(&hdr, &sets[0]); err != nil {
		return err
	}

	return unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_RAISE, c, 0, 0)
}

// probe prints the narrowed process's /proc status lines the test reads, and what a call the
// filter refuses, and its capabilities would not, answered.
func probe() {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		fmt.Println("status:", err)
	}

	for _, line := range strings.Split(string(status), "\n") {
		for _, field := range []string{"CapInh:", "CapPrm:", "CapEff:", "CapBnd:", "CapAmb:", "NoNewPrivs:", "Seccomp:"} {
			if strings.HasPrefix(line, field) {
				fmt.Println(strings.Join(strings.Fields(line), " "))
			}
		}
	}

	// ADD_KEY NEEDS NO CAPABILITY: only the filter refuses it.
	_, err = unix.AddKey("user", "billet-narrow-probe", []byte("x"), unix.KEY_SPEC_PROCESS_KEYRING)
	fmt.Println("add_key:", errno(err))

	// INIT_MODULE needs CAP_SYS_MODULE, which the narrowed process does not hold either.
	fmt.Println("init_module:", errno(unix.InitModule(nil, "")))
}

func errno(err error) string {
	var e unix.Errno
	if errors.As(err, &e) {
		return e.Error()
	}

	return fmt.Sprint(err)
}

// A NARROWED PROCESS HOLDS ONLY WHAT IT KEEPS, as its /proc says (#1583): its bounding,
// permitted, effective, inheritable and ambient sets narrowed to the one capability kept, no
// new privileges, a seccomp filter; and a call the filter refuses, which needs no capability,
// refused, as loading a kernel module is. Run as root, which holds every capability, as a
// guest built with ALL does (measured 2026-12-08).
func TestANarrowedProcessHoldsOnlyWhatItKeeps(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which holds every capability, to narrow from all of them")
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), self)
	cmd.Env = append(os.Environ(), narrowChild+"=1")

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the narrowed process: %v\n%s", err, out)
	}

	got := map[string]string{}

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		key, value, _ := strings.Cut(line, " ")
		got[key] = value
	}

	kept := fmt.Sprintf("%016x", uint64(1)<<unix.CAP_NET_BIND_SERVICE)

	for key, want := range map[string]string{
		"CapBnd:": kept, "CapPrm:": kept, "CapEff:": kept, "CapInh:": kept, "CapAmb:": "0000000000000000",
		"NoNewPrivs:": "1", "Seccomp:": strconv.Itoa(unix.SECCOMP_MODE_FILTER),
		"add_key:": unix.EPERM.Error(), "init_module:": unix.EPERM.Error(),
	} {
		if got[key] != want {
			t.Errorf("%s %q, want %q\n%s", key, got[key], want, out)
		}
	}
}

// THE FILTER ENDS ALLOWING, AND REFUSES EACH DENIED CALL: its instructions as the kernel runs
// them, checked by walking them for each call.
func TestTheFilterRefusesEachDeniedCallAndAllowsTheRest(t *testing.T) {
	t.Parallel()

	f := seccompFilter()

	run := func(callArch, call uint32) uint32 {
		var acc uint32

		for pc := 0; pc < len(f); pc++ {
			ins := f[pc]

			switch ins.Code {
			case unix.BPF_LD | unix.BPF_W | unix.BPF_ABS:
				acc = map[uint32]uint32{0: call, 4: callArch}[ins.K]
			case unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K:
				if acc == ins.K {
					pc += int(ins.Jt)
				} else {
					pc += int(ins.Jf)
				}
			case unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K:
				if acc >= ins.K {
					pc += int(ins.Jt)
				} else {
					pc += int(ins.Jf)
				}
			case unix.BPF_RET | unix.BPF_K:
				return ins.K
			default:
				t.Fatalf("an instruction the walk does not know: %+v", ins)
			}
		}

		t.Fatal("the filter ran off its end")

		return 0
	}

	// EVERY CALL THE FILTER MUST REFUSE, named here apart from the list it is built from.
	for name, call := range map[string]uintptr{
		"init_module": unix.SYS_INIT_MODULE, "finit_module": unix.SYS_FINIT_MODULE,
		"delete_module": unix.SYS_DELETE_MODULE, "kexec_load": unix.SYS_KEXEC_LOAD,
		"kexec_file_load": unix.SYS_KEXEC_FILE_LOAD, "bpf": unix.SYS_BPF, "perf_event_open": unix.SYS_PERF_EVENT_OPEN,
		"keyctl": unix.SYS_KEYCTL, "add_key": unix.SYS_ADD_KEY, "request_key": unix.SYS_REQUEST_KEY,
		"swapon": unix.SYS_SWAPON, "swapoff": unix.SYS_SWAPOFF, "reboot": unix.SYS_REBOOT, "syslog": unix.SYS_SYSLOG,
		"acct": unix.SYS_ACCT, "settimeofday": unix.SYS_SETTIMEOFDAY, "clock_settime": unix.SYS_CLOCK_SETTIME,
		"clock_adjtime": unix.SYS_CLOCK_ADJTIME, "adjtimex": unix.SYS_ADJTIMEX,
		"open_by_handle_at": unix.SYS_OPEN_BY_HANDLE_AT, "userfaultfd": unix.SYS_USERFAULTFD,
		"quotactl": unix.SYS_QUOTACTL, "vhangup": unix.SYS_VHANGUP,
	} {
		if got := run(auditArch, uint32(call)); got != unix.SECCOMP_RET_ERRNO|uint32(unix.EPERM) {
			t.Errorf("%s (%d) answered %#x", name, call, got)
		}
	}

	for _, call := range []uintptr{unix.SYS_READ, unix.SYS_UNSHARE, unix.SYS_CLONE, unix.SYS_PTRACE, unix.SYS_EXECVE} {
		if got := run(auditArch, uint32(call)); got != unix.SECCOMP_RET_ALLOW {
			t.Errorf("call %d answered %#x, want allowed", call, got)
		}
	}

	if got := run(auditArch+1, unix.SYS_READ); got != unix.SECCOMP_RET_KILL_PROCESS {
		t.Errorf("a call of another architecture answered %#x", got)
	}

	if x32Bit != 0 {
		if got := run(auditArch, x32Bit|unix.SYS_READ); got != unix.SECCOMP_RET_KILL_PROCESS {
			t.Errorf("an x32 call answered %#x", got)
		}
	}
}
