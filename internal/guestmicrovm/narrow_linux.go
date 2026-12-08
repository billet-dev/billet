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

// deniedSyscalls are what no process the agent starts may call, whatever its capabilities: a
// guest built with ALL holds every capability and no seccomp filter (measured 2026-12-08), and
// these reach the kernel's own state, its log or its clock, or are exploit primitives no
// browser, engine or forwarder uses. Unshare, chroot, clone and ptrace stay: Chrome's sandbox
// and its crash handler use them.
var deniedSyscalls = []uintptr{
	unix.SYS_INIT_MODULE, unix.SYS_FINIT_MODULE, unix.SYS_DELETE_MODULE, unix.SYS_KEXEC_LOAD,
	unix.SYS_KEXEC_FILE_LOAD, unix.SYS_BPF, unix.SYS_PERF_EVENT_OPEN, unix.SYS_KEYCTL, unix.SYS_ADD_KEY,
	unix.SYS_REQUEST_KEY, unix.SYS_SWAPON, unix.SYS_SWAPOFF, unix.SYS_REBOOT, unix.SYS_SYSLOG, unix.SYS_ACCT,
	unix.SYS_SETTIMEOFDAY, unix.SYS_CLOCK_SETTIME, unix.SYS_CLOCK_ADJTIME, unix.SYS_ADJTIMEX,
	unix.SYS_OPEN_BY_HANDLE_AT, unix.SYS_USERFAULTFD, unix.SYS_QUOTACTL, unix.SYS_VHANGUP,
}

// NarrowAndExec execs path as a process narrowed to keep: every capability outside keep gone
// from its bounding, permitted, effective, inheritable and ambient sets (one dropped from the
// bounding set alone stays held by a process that does not exec), no new privileges, and a
// seccomp filter that refuses deniedSyscalls and kills a call of another architecture. It
// returns only an error: on success the process is path.
//
// ONE THREAD: capabilities and a seccomp filter are a thread's, and execve gives the new
// program the calling thread's, so every step and the exec run on the thread this locks.
func NarrowAndExec(keep []uintptr, path string, argv, env []string) error {
	runtime.LockOSThread()

	last, err := lastCap()
	if err != nil {
		return err
	}

	// THE BOUNDING SET FIRST, while CAP_SETPCAP is still held.
	for c := uintptr(0); c <= last; c++ {
		if slices.Contains(keep, c) {
			continue
		}

		if err := unix.Prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0); err != nil {
			return fmt.Errorf("drop capability %d from the bounding set: %w", c, err)
		}
	}

	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		return fmt.Errorf("clear the ambient set: %w", err)
	}

	var sets [2]unix.CapUserData

	for _, c := range keep {
		if c > last {
			return fmt.Errorf("capability %d is past the kernel's last, %d", c, last)
		}

		sets[c/32].Effective |= 1 << (c % 32)
		sets[c/32].Permitted |= 1 << (c % 32)
		sets[c/32].Inheritable |= 1 << (c % 32)
	}

	if err := unix.Capset(&unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}, &sets[0]); err != nil {
		return fmt.Errorf("set the capabilities: %w", err)
	}

	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no new privileges: %w", err)
	}

	filter := seccompFilter()
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]} //nolint:gosec // a filter of a few dozen instructions

	if err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&prog)), 0, 0); err != nil {
		return fmt.Errorf("install the seccomp filter: %w", err)
	}

	return unix.Exec(path, argv, env)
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

	if n < unix.CAP_LAST_CAP {
		return 0, errors.New("the kernel's last capability is below the one billet knows of")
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
