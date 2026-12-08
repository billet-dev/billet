//go:build linux && (amd64 || arm64)

package guestmicrovm

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// deniedSyscalls are what no process the agent starts may call, whatever it holds: a guest
// built with ALL holds every capability and no seccomp filter (measured 2026-12-08), and these
// reach the kernel's own state, its log or its clock, or are the surfaces local exploits use and
// no capability guards (io_uring, userfaultfd). Unshare, chroot, clone and ptrace stay: Chrome's
// sandbox takes its user-namespace path under ALL (measured 2026-12-07) and its crash handler
// traces.
var deniedSyscalls = []uintptr{
	unix.SYS_INIT_MODULE, unix.SYS_FINIT_MODULE, unix.SYS_DELETE_MODULE, unix.SYS_KEXEC_LOAD,
	unix.SYS_KEXEC_FILE_LOAD, unix.SYS_BPF, unix.SYS_PERF_EVENT_OPEN, unix.SYS_KEYCTL, unix.SYS_ADD_KEY,
	unix.SYS_REQUEST_KEY, unix.SYS_SWAPON, unix.SYS_SWAPOFF, unix.SYS_REBOOT, unix.SYS_SYSLOG, unix.SYS_ACCT,
	unix.SYS_SETTIMEOFDAY, unix.SYS_CLOCK_SETTIME, unix.SYS_CLOCK_ADJTIME, unix.SYS_ADJTIMEX,
	unix.SYS_OPEN_BY_HANDLE_AT, unix.SYS_USERFAULTFD, unix.SYS_QUOTACTL, unix.SYS_VHANGUP,
	unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER,
}

// Credential is the account a narrowed process runs as. Never root's: a uid 0 holding no
// capability still owns root's files, among them /proc/sys/kernel/core_pattern, whose pipe the
// kernel runs as root with every capability (measured 2026-12-08: a narrowed uid 0 opened it
// and /proc/sysrq-trigger for writing).
type Credential struct {
	UID, GID uint32
	Groups   []uint32
}

// ErrNarrowRefused is a narrowing refused before anything was changed.
var ErrNarrowRefused = errors.New("narrowing refused")

// NarrowAndExec execs path as cred, holding only the capabilities in keep: every other one gone
// from its bounding, permitted, effective, inheritable and ambient sets, no new privileges, and
// a seccomp filter that refuses deniedSyscalls and kills a call of another architecture. It
// returns only an error: on success the process is path. After an error past the refusals the
// process is half narrowed and must exit.
//
// ONE THREAD: credentials, capabilities and a seccomp filter are a thread's, and execve gives the
// new program the calling thread's, so every step and the exec run on the thread this locks; the
// other threads end at the exec.
func NarrowAndExec(cred Credential, keep []uintptr, path string, argv, env []string) error {
	if cred.UID == 0 || cred.GID == 0 || slices.Contains(cred.Groups, 0) {
		return fmt.Errorf("%w: root's account or group", ErrNarrowRefused)
	}

	last, err := lastCap()
	if err != nil {
		return err
	}

	// NO EFFECTIVE SET: the exec of a file granting nothing, as an account that is not root's,
	// takes its effective set from the ambient one.
	var sets [2]unix.CapUserData

	for _, c := range keep {
		if c > last || c >= 64 {
			return fmt.Errorf("%w: capability %d is past the kernel's last, %d", ErrNarrowRefused, c, last)
		}

		sets[c/32].Permitted |= 1 << (c % 32)
		sets[c/32].Inheritable |= 1 << (c % 32)
	}

	runtime.LockOSThread()

	// THE BOUNDING SET FIRST, while CAP_SETPCAP is still held.
	for c := uintptr(0); c <= last; c++ {
		if slices.Contains(keep, c) {
			continue
		}

		if err := unix.Prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0); err != nil {
			return fmt.Errorf("drop capability %d from the bounding set: %w", c, err)
		}
	}

	// KEEPCAPS keeps the permitted set across the change of account, which empties the
	// effective and ambient sets; the capset below narrows it to keep.
	if err := unix.Prctl(unix.PR_SET_KEEPCAPS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("keep capabilities across the account's change: %w", err)
	}

	if err := switchAccount(cred); err != nil {
		return err
	}

	if err := unix.Capset(&unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}, &sets[0]); err != nil {
		return fmt.Errorf("set the capabilities: %w", err)
	}

	// AMBIENT, so a capability kept survives the exec of a file that grants none.
	for _, c := range keep {
		if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_RAISE, c, 0, 0); err != nil {
			return fmt.Errorf("raise capability %d in the ambient set: %w", c, err)
		}
	}

	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no new privileges: %w", err)
	}

	if err := installFilter(seccompFilter()); err != nil {
		return err
	}

	return unix.Exec(path, argv, env)
}

// switchAccount sets this thread's groups, group and account, the account last, since a thread
// that is no longer root can change neither of the others. The raw calls change this thread
// alone, which is the one the exec runs on.
func switchAccount(cred Credential) error {
	groups := make([]uint32, len(cred.Groups)+1) // never empty, so its address is one

	copy(groups, cred.Groups)

	if _, _, e := unix.RawSyscall(unix.SYS_SETGROUPS, uintptr(len(cred.Groups)), uintptr(unsafe.Pointer(&groups[0])), 0); e != 0 {
		return fmt.Errorf("set the groups: %w", e)
	}

	runtime.KeepAlive(groups)

	if _, _, e := unix.RawSyscall(unix.SYS_SETRESGID, uintptr(cred.GID), uintptr(cred.GID), uintptr(cred.GID)); e != 0 {
		return fmt.Errorf("set the group: %w", e)
	}

	if _, _, e := unix.RawSyscall(unix.SYS_SETRESUID, uintptr(cred.UID), uintptr(cred.UID), uintptr(cred.UID)); e != 0 {
		return fmt.Errorf("set the account: %w", e)
	}

	return nil
}

// installFilter installs filter on this thread.
func installFilter(filter []unix.SockFilter) error {
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]} //nolint:gosec // a filter of a few dozen instructions

	if _, _, e := unix.RawSyscall6(unix.SYS_PRCTL, unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&prog)), 0, 0, 0); e != 0 {
		return fmt.Errorf("install the seccomp filter: %w", e)
	}

	runtime.KeepAlive(filter)
	runtime.KeepAlive(&prog)

	return nil
}

// lastCap is the kernel's last capability, which a bounding set is dropped up to.
func lastCap() (uintptr, error) {
	raw, err := os.ReadFile("/proc/sys/kernel/cap_last_cap")
	if err != nil {
		return 0, fmt.Errorf("the kernel's last capability: %w", err)
	}

	n, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 8)
	if err != nil {
		return 0, fmt.Errorf("the kernel's last capability: %w", err)
	}

	return uintptr(n), nil
}

// seccompFilter is the filter: a call of another architecture (and, on x86_64, of x32) kills
// the process; a denied call answers EPERM; anything else is allowed.
func seccompFilter() []unix.SockFilter {
	const (
		ldW  = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeq  = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		jge  = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
		ret  = unix.BPF_RET | unix.BPF_K
		arch = 4 // offsetof(struct seccomp_data, arch)
		nr   = 0 // offsetof(struct seccomp_data, nr)
	)

	f := []unix.SockFilter{
		{Code: ldW, K: arch},
		{Code: jeq, Jt: 1, Jf: 0, K: auditArch},
		{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: ldW, K: nr},
	}

	if x32Bit != 0 {
		f = append(f, unix.SockFilter{Code: jge, Jt: 0, Jf: 1, K: x32Bit},
			unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS})
	}

	for _, call := range deniedSyscalls {
		f = append(f, unix.SockFilter{Code: jeq, Jt: 0, Jf: 1, K: uint32(call)}, //nolint:gosec // a syscall number fits
			unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)})
	}

	return append(f, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW})
}
