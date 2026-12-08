//go:build linux && (amd64 || arm64)

package guestmicrovm

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The test binary run again: narrowChild names what the child is asked to narrow to (nobody,
// or an account the narrowing refuses) and narrowExec the copy of the test binary it execs as
// narrowProbe, which reports what it holds and what the kernel let it do.
const (
	narrowChild = "BILLET_GUESTMICROVM_NARROW_CHILD"
	narrowExec  = "BILLET_GUESTMICROVM_NARROW_EXEC"
	narrowProbe = "BILLET_GUESTMICROVM_NARROW_PROBE"
)

// nobody is the account the child narrows to, with a supplementary group of its own.
var nobody = Credential{UID: 65534, GID: 65534, Groups: []uint32{65533}}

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
		narrowSelf(os.Getenv(narrowChild))
	}

	os.Exit(m.Run())
}

// narrowSelf narrows the child as asked, and prints whether the narrowing was refused before
// anything was changed when it returns.
func narrowSelf(ask string) {
	// AN AMBIENT CAPABILITY HELD BEFORE, and not kept, which the narrowed process must not hold.
	err := raiseAmbient(unix.CAP_NET_RAW)

	cred, keep := nobody, []uintptr{unix.CAP_NET_BIND_SERVICE}

	switch ask {
	case "root":
		cred.UID = 0
	case "root-group":
		cred.GID = 0
	case "root-groups":
		cred.Groups = []uint32{65533, 0}
	case "past":
		last, lerr := lastCap()
		if err == nil {
			err = lerr
		}

		keep = append(keep, last+1)
	}

	if err == nil {
		env := append(os.Environ(), narrowProbe+"=1")
		err = NarrowAndExec(cred, keep, os.Getenv(narrowExec), []string{"probe"}, env)
	}

	fmt.Println("refused:", errors.Is(err, ErrNarrowRefused))
	fmt.Fprintln(os.Stderr, "narrow:", err)
	os.Exit(2)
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

// probe prints the narrowed process's /proc status lines the test reads, and what the kernel
// answered what it tried.
func probe() {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		fmt.Println("status:", err)
	}

	for _, line := range strings.Split(string(status), "\n") {
		for _, field := range []string{"Uid:", "Gid:", "Groups:", "CapInh:", "CapPrm:", "CapEff:", "CapBnd:", "CapAmb:", "NoNewPrivs:", "Seccomp:"} {
			if strings.HasPrefix(line, field) {
				fmt.Println(strings.Join(strings.Fields(line), " "))
			}
		}
	}

	// ADD_KEY AND IO_URING_SETUP NEED NO CAPABILITY: only the filter refuses them.
	_, err = unix.AddKey("user", "billet-narrow-probe", []byte("x"), unix.KEY_SPEC_PROCESS_KEYRING)
	fmt.Println("add_key:", errno(err))

	var params [120]byte // struct io_uring_params, zero

	fd, _, e := unix.RawSyscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafe.Pointer(&params[0])), 0)
	if e == 0 {
		_ = unix.Close(int(fd))
	}

	runtime.KeepAlive(&params)
	fmt.Println("io_uring_setup:", errno(e))

	// ROOT'S FILES, which the account no longer owns. Opened for writing and closed, never
	// written.
	for _, path := range []string{"/proc/sys/kernel/core_pattern", "/proc/sysrq-trigger"} {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err == nil {
			_ = f.Close()
		}

		fmt.Println(path+":", errno(err))
	}

	// INIT_MODULE needs CAP_SYS_MODULE, which the narrowed process does not hold either.
	fmt.Println("init_module:", errno(unix.InitModule(nil, "")))

	// THE CAPABILITY KEPT IS HELD: a port below 1024, on a loopback address nothing else uses.
	fmt.Println("bind_low_port:", errno(bindLowPort()))
}

func bindLowPort() error {
	s, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}

	defer unix.Close(s) //nolint:errcheck // a socket only bound

	return unix.Bind(s, &unix.SockaddrInet4{Port: 1, Addr: [4]byte{127, 83, 1, 1}})
}

func errno(err error) string {
	if err == nil {
		return "ok"
	}

	var e unix.Errno
	if errors.As(err, &e) {
		if e == 0 {
			return "ok"
		}

		return e.Error()
	}

	return fmt.Sprint(err)
}

// runNarrowed runs the test binary as a child asked to narrow as ask, exec'ing a copy of it in a
// directory any account can read, and answers what it printed by key.
func runNarrowed(t *testing.T, ask string) map[string]string {
	t.Helper()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	dir, err := os.MkdirTemp("", "billet-narrow-")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // nobody must reach the copy
		t.Fatal(err)
	}

	copied := filepath.Join(dir, "probe")
	if err := copyExecutable(self, copied); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), self)
	cmd.Env = append(os.Environ(), narrowChild+"="+ask, narrowExec+"="+copied)

	out, err := cmd.Output()
	t.Logf("the child asked %q ended %v:\n%s", ask, err, out)

	got := map[string]string{}

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		key, value, _ := strings.Cut(line, " ")
		got[key] = value
	}

	return got
}

func copyExecutable(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}

	defer src.Close() //nolint:errcheck // read only

	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755) //nolint:gosec // nobody must run the copy
	if err != nil {
		return err
	}

	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()

		return err
	}

	return dst.Close()
}

// A NARROWED PROCESS HOLDS ONLY WHAT IT KEEPS, as its /proc says (#1583): it runs as the account
// it was given, with the groups it was given; its bounding, permitted, effective, inheritable and
// ambient sets are the one capability kept, which it can use, and an ambient one it held before
// is gone; it has no new privileges and a seccomp filter, so a call the filter refuses, which
// needs no capability, is refused, as loading a kernel module is; and root's control files are
// not its own. Run as root, which holds every capability, as a guest built with ALL does
// (measured 2026-12-08).
func TestANarrowedProcessHoldsOnlyWhatItKeeps(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which holds every capability, to narrow from all of them")
	}

	got := runNarrowed(t, "nobody")
	kept := fmt.Sprintf("%016x", uint64(1)<<unix.CAP_NET_BIND_SERVICE)

	for key, want := range map[string]string{
		"Uid:": "65534 65534 65534 65534", "Gid:": "65534 65534 65534 65534", "Groups:": "65533",
		"CapBnd:": kept, "CapPrm:": kept, "CapEff:": kept, "CapInh:": kept, "CapAmb:": kept,
		"NoNewPrivs:": "1", "Seccomp:": strconv.Itoa(unix.SECCOMP_MODE_FILTER),
		"add_key:": unix.EPERM.Error(), "io_uring_setup:": unix.EPERM.Error(), "init_module:": unix.EPERM.Error(),
		"/proc/sys/kernel/core_pattern:": unix.EACCES.Error(), "/proc/sysrq-trigger:": unix.EACCES.Error(),
		"bind_low_port:": "ok",
	} {
		if got[key] != want {
			t.Errorf("%s %q, want %q", key, got[key], want)
		}
	}
}

// ROOT'S ACCOUNT, ITS GROUP, AND A CAPABILITY PAST THE KERNEL'S ARE REFUSED before anything is
// changed, by the sentinel.
func TestANarrowingToRootOrPastTheKernelIsRefused(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which could narrow to root")
	}

	for _, ask := range []string{"root", "root-group", "root-groups", "past"} {
		if got := runNarrowed(t, ask); got["refused:"] != "true" || got["Uid:"] != "" {
			t.Errorf("%s: %v, want refused before anything was changed", ask, got)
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
		"quotactl": unix.SYS_QUOTACTL, "vhangup": unix.SYS_VHANGUP, "io_uring_setup": unix.SYS_IO_URING_SETUP,
		"io_uring_enter": unix.SYS_IO_URING_ENTER, "io_uring_register": unix.SYS_IO_URING_REGISTER,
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
