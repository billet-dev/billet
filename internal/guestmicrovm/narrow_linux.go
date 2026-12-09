//go:build linux && (amd64 || arm64)

package guestmicrovm

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// deniedSyscalls are what no process the agent starts may call, whatever it holds: a guest
// built with ALL holds every capability and no seccomp filter (measured 2026-12-08), and these
// reach the kernel's modules, its keyrings, its clock or its reboot, or are the surfaces local
// exploits use that no capability guards (bpf, io_uring, userfaultfd). Unshare, chroot, clone and
// ptrace stay: Chrome's sandbox takes its user-namespace path under ALL (measured 2026-12-07)
// and its crash handler traces. The kernel's log is the agent's to restrict (dmesg_restrict);
// denying syslog does not close /dev/kmsg. The x86_64 MicroVM's kernel loads no module
// (measured 2026-12-07: "function not implemented"), so a socket's family cannot load one
// either; an arm64 image is measured for the same before one ships.
var deniedSyscalls = []uintptr{
	unix.SYS_INIT_MODULE, unix.SYS_FINIT_MODULE, unix.SYS_DELETE_MODULE, unix.SYS_KEXEC_LOAD,
	unix.SYS_KEXEC_FILE_LOAD, unix.SYS_BPF, unix.SYS_PERF_EVENT_OPEN, unix.SYS_KEYCTL, unix.SYS_ADD_KEY,
	unix.SYS_REQUEST_KEY, unix.SYS_SWAPON, unix.SYS_SWAPOFF, unix.SYS_REBOOT, unix.SYS_SYSLOG, unix.SYS_ACCT,
	unix.SYS_SETTIMEOFDAY, unix.SYS_CLOCK_SETTIME, unix.SYS_CLOCK_ADJTIME, unix.SYS_ADJTIMEX,
	unix.SYS_OPEN_BY_HANDLE_AT, unix.SYS_USERFAULTFD, unix.SYS_QUOTACTL, unix.SYS_QUOTACTL_FD, unix.SYS_VHANGUP,
	unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER,
}

// keepable are the capabilities a narrowed process may keep: none that undoes the narrowing
// (CAP_SETPCAP, CAP_SYS_ADMIN, CAP_SYS_MODULE, CAP_SYS_RAWIO, CAP_CHOWN, CAP_FOWNER and the
// rest).
var keepable = []uintptr{unix.CAP_NET_BIND_SERVICE}

// keepableToSwitch are what a process narrowed with a Switch may keep, and all it may: to
// become the one account it switches to (the browser engine starting Chrome as billet-browser,
// ADR-057), and to end that account's processes. Only in a user namespace of its own that maps
// those two accounts and nothing else (NamespacedAttr), which NarrowAndExec checks: held over
// the initial namespace, CAP_SETUID and CAP_SETGID also write a child namespace's maps to any id,
// root's group among them, which no filter of a call's arguments can see, and CAP_KILL reaches
// root's processes. In the namespace the kernel bounds all three to the two accounts, and the
// filter's rule on every call that sets an id stays as a second wall.
var keepableToSwitch = []uintptr{unix.CAP_SETUID, unix.CAP_SETGID, unix.CAP_KILL}

// namespacedAmbient are the capabilities NamespacedAttr carries across the exec into the
// namespace, for NarrowAndExec to narrow from: CAP_SETPCAP for the bounding set and the
// securebits, and keepableToSwitch.
var namespacedAmbient = []uintptr{unix.CAP_SETPCAP, unix.CAP_SETUID, unix.CAP_SETGID, unix.CAP_KILL}

// NamespacedAttr is how the root agent starts a process that NarrowAndExec narrows with a
// Switch (the browser engine): in a new user namespace mapping self's and to's accounts and
// groups to themselves and nothing else, setgroups allowed within them, as self's account with
// no groups, in a session of its own (so it cannot even continue the agent's processes, which a
// process of the agent's session may whatever its account), holding namespacedAmbient over
// that namespace alone, and killed when the thread
// that started it ends.
func NamespacedAttr(self, to Account) (*syscall.SysProcAttr, error) {
	unset := uint32(math.MaxUint32)

	for _, id := range []uint32{self.UID, self.GID, to.UID, to.GID} {
		if id == 0 || id == unset {
			return nil, fmt.Errorf("%w: account or group %d", ErrNarrowRefused, id)
		}
	}

	if self.UID == to.UID || self.GID == to.GID {
		return nil, fmt.Errorf("%w: the switch is the process's own account or group", ErrNarrowRefused)
	}

	if err := refuseOverflow(self, to); err != nil {
		return nil, err
	}

	return &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{
			{ContainerID: int(self.UID), HostID: int(self.UID), Size: 1},
			{ContainerID: int(to.UID), HostID: int(to.UID), Size: 1},
		},
		GidMappings: []syscall.SysProcIDMap{
			{ContainerID: int(self.GID), HostID: int(self.GID), Size: 1},
			{ContainerID: int(to.GID), HostID: int(to.GID), Size: 1},
		},
		GidMappingsEnableSetgroups: true,
		Credential:                 &syscall.Credential{Uid: self.UID, Gid: self.GID, Groups: []uint32{}},
		AmbientCaps:                slices.Clone(namespacedAmbient),
		Pdeathsig:                  syscall.SIGKILL,
		Setsid:                     true,
	}, nil
}

// refuseOverflow refuses an account or a group that is the kernel's overflow id, which every
// id a namespace does not map reads as inside it: one of the two accounts with it could not be
// told, by its owner, from root's files or another account's, nor read back as itself.
func refuseOverflow(accounts ...Account) error {
	for _, f := range []struct {
		path string
		id   func(Account) uint32
	}{
		{"/proc/sys/kernel/overflowuid", func(a Account) uint32 { return a.UID }},
		{"/proc/sys/kernel/overflowgid", func(a Account) uint32 { return a.GID }},
	} {
		raw, err := os.ReadFile(f.path)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrNarrowRefused, err)
		}

		overflow, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 32)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrNarrowRefused, f.path, err)
		}

		for _, a := range accounts {
			if uint64(f.id(a)) == overflow {
				return fmt.Errorf("%w: account or group %d is the overflow id", ErrNarrowRefused, f.id(a))
			}
		}
	}

	return nil
}

// parseIDMap reads a user namespace's uid_map or gid_map: each line exactly three numbers of
// 32 bits, inside, outside and how many.
func parseIDMap(raw string) ([][3]uint64, error) {
	var got [][3]uint64

	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, fmt.Errorf("a line %q", line)
		}

		var m [3]uint64

		for i := range f {
			n, err := strconv.ParseUint(f[i], 10, 32)
			if err != nil {
				return nil, fmt.Errorf("a line %q", line)
			}

			m[i] = n
		}

		got = append(got, m)
	}

	return got, nil
}

// inNamespaceOf answers whether this process's user namespace maps exactly cred's and its
// Switch's accounts and groups, each to itself, and nothing else, relative to the namespace that
// made it, which is the initial one while the agent runs there; and allows setgroups, without
// which the narrowing's own would fail after it had begun, and the process would keep the
// groups it was started with.
func inNamespaceOf(cred Credential) error {
	raw, err := os.ReadFile("/proc/self/setgroups")
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNarrowRefused, err)
	}

	if strings.TrimSpace(string(raw)) != "allow" {
		return fmt.Errorf("%w: a namespace that denies setgroups", ErrNarrowRefused)
	}

	for file, ids := range map[string][2]uint32{
		"/proc/self/uid_map": {cred.UID, cred.Switch.UID},
		"/proc/self/gid_map": {cred.GID, cred.Switch.GID},
	} {
		raw, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrNarrowRefused, file, err)
		}

		got, err := parseIDMap(string(raw))
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrNarrowRefused, file, err)
		}

		want := [][3]uint64{{uint64(ids[0]), uint64(ids[0]), 1}, {uint64(ids[1]), uint64(ids[1]), 1}}
		slices.SortFunc(got, func(a, b [3]uint64) int { return int(a[0]) - int(b[0]) })
		slices.SortFunc(want, func(a, b [3]uint64) int { return int(a[0]) - int(b[0]) })

		if !slices.Equal(got, want) {
			return fmt.Errorf("%w: a switch outside a namespace of its two accounts alone: %s holds %v", ErrNarrowRefused, file, got)
		}
	}

	return nil
}

// The securebits set before the account changes (linux/securebits.h, which x/sys does not
// spell): the permitted set kept across the change, and root's account never again granting a
// capability at an exec, locked in this user namespace (a new one starts from the default, its
// capabilities its own).
const (
	secbitNoroot       = 1 << 0
	secbitNorootLocked = 1 << 1
	secbitKeepCaps     = 1 << 4
)

// Credential is the account a narrowed process runs as, and the signal it is sent when its
// parent ends (zero for none), which a change of account clears and the narrowing sets again
// once Parent, the pid of the process that started it, is proved still its parent. The kernel
// sends that signal when the thread that forked the process ends, so a parent in Go forks it from
// a thread it keeps locked for as long as the process runs, and sets the same signal at the fork
// (SysProcAttr.Pdeathsig), so a parent that ends before the narrowing is answered too.
//
// Never root's account or group: a uid 0 holding no capability still owns root's files, among
// them /proc/sys/kernel/core_pattern, whose pipe the kernel runs as root with every capability
// (measured 2026-12-08: a narrowed uid 0 opened it and /proc/sysrq-trigger for writing). Groups
// such as disk or kmem are the caller's to leave out.
//
// Switch, when set, is the one other account the process may become, and its children: every
// call that sets an account, a group or the groups is held by the filter to the process's own
// ids, Switch's, or unchanged, and the groups to none.
type Credential struct {
	UID, GID    uint32
	Groups      []uint32
	ParentDeath syscall.Signal
	Parent      int
	Switch      *Account
}

// Account is an account and its group.
type Account struct {
	UID, GID uint32
}

// ErrNarrowRefused is a narrowing refused before anything was changed.
var ErrNarrowRefused = errors.New("narrowing refused")

// NarrowAndExec execs path as cred, holding only the capabilities in keep: every other one gone
// from its bounding, permitted, effective, inheritable and ambient sets, root's account granting
// nothing at an exec, no new privileges, and a seccomp filter (seccompFilter). It returns only
// ErrNarrowRefused (refuseNarrowing's refusals, a nil report, a Switch outside a namespace of
// its two accounts alone (inNamespaceOf), an unreadable overflow id or last capability),
// before anything is changed; a failure after that, the exec's included, is
// written to report and ends the process with status 127, since its other threads are still what
// it was. Report must not block (a file, or a pipe its reader drains), since a process blocked
// there is half narrowed.
//
// ONE THREAD: credentials, capabilities, securebits and a seccomp filter are a thread's, and
// execve gives the new program the calling thread's, so every step and the exec run on the thread
// this locks; the other threads end at the exec.
func NarrowAndExec(cred Credential, keep []uintptr, path string, argv, env []string, report io.Writer) error {
	if report == nil {
		return fmt.Errorf("%w: no writer for a failure", ErrNarrowRefused)
	}

	if err := refuseNarrowing(cred, keep); err != nil {
		return err
	}

	if cred.Switch != nil {
		if err := inNamespaceOf(cred); err != nil {
			return err
		}
	}

	last, err := lastCap()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNarrowRefused, err)
	}

	runtime.LockOSThread()

	if err := narrowThread(cred, keep, last); err != nil {
		_, _ = fmt.Fprintln(report, "narrow:", err)
		unix.Exit(127)
	}

	err = unix.Exec(path, argv, env)
	_, _ = fmt.Fprintln(report, "narrow: exec:", err)
	unix.Exit(127)

	return nil
}

// refuseNarrowing refuses root's account or group, the id that means none (which setresuid and
// setresgid read as "leave unchanged"), a parent's death signal the kernel would refuse or with
// no parent named, and a capability outside keepable; and with a Switch, any groups, either
// account the overflow id, and a capability outside keepableToSwitch.
func refuseNarrowing(cred Credential, keep []uintptr) error {
	unset := uint32(math.MaxUint32)

	ids := append([]uint32{cred.UID, cred.GID}, cred.Groups...)
	if cred.Switch != nil {
		ids = append(ids, cred.Switch.UID, cred.Switch.GID)
	}

	for _, id := range ids {
		if id == 0 || id == unset {
			return fmt.Errorf("%w: account or group %d", ErrNarrowRefused, id)
		}
	}

	if cred.ParentDeath < 0 || cred.ParentDeath > 64 {
		return fmt.Errorf("%w: signal %d", ErrNarrowRefused, cred.ParentDeath)
	}

	if cred.ParentDeath != 0 && cred.Parent <= 1 {
		return fmt.Errorf("%w: a parent's death signal with no parent named", ErrNarrowRefused)
	}

	// A SWITCHING PROCESS STARTS IN ITS NAMESPACE WITH namespacedAmbient ALONE: no group of
	// its own the namespace maps, and nothing to keep but keepableToSwitch, which anything else
	// would fail for only once the narrowing had begun.
	if cred.Switch != nil {
		if len(cred.Groups) != 0 {
			return fmt.Errorf("%w: groups beside a switch", ErrNarrowRefused)
		}

		if err := refuseOverflow(Account{UID: cred.UID, GID: cred.GID}, *cred.Switch); err != nil {
			return err
		}
	}

	for _, c := range keep {
		switch {
		case cred.Switch != nil && slices.Contains(keepableToSwitch, c):
		case cred.Switch == nil && slices.Contains(keepable, c):
		default:
			return fmt.Errorf("%w: capability %d is not one a narrowed process may keep", ErrNarrowRefused, c)
		}
	}

	return nil
}

// narrowThread narrows the calling, locked thread, short of its exec.
func narrowThread(cred Credential, keep []uintptr, last uintptr) error {
	// THE BOUNDING SET AND THE SECUREBITS FIRST, while CAP_SETPCAP is still held.
	for c := uintptr(0); c <= last; c++ {
		if slices.Contains(keep, c) {
			continue
		}

		if err := unix.Prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0); err != nil {
			return fmt.Errorf("drop capability %d from the bounding set: %w", c, err)
		}
	}

	// KEEP_CAPS keeps the permitted set across the change of account, which empties the
	// effective and ambient sets; the capset below narrows it to keep.
	if err := unix.Prctl(unix.PR_SET_SECUREBITS, secbitKeepCaps|secbitNoroot|secbitNorootLocked, 0, 0, 0); err != nil {
		return fmt.Errorf("set the securebits: %w", err)
	}

	if err := switchAccount(cred); err != nil {
		return err
	}

	// NO EFFECTIVE SET: the exec of a file granting nothing, as an account that is not root's,
	// takes its effective set from the ambient one.
	var sets [2]unix.CapUserData

	for _, c := range keep {
		sets[c/32].Permitted |= 1 << (c % 32)
		sets[c/32].Inheritable |= 1 << (c % 32)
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

	// THE PARENT'S DEATH AGAIN, which the change of account cleared, then the parent asked
	// whether it is still the one named: one that ended before sent nothing.
	if cred.ParentDeath != 0 {
		if err := unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(cred.ParentDeath), 0, 0, 0); err != nil {
			return fmt.Errorf("set the parent's death signal: %w", err)
		}

		if ppid := unix.Getppid(); ppid != cred.Parent {
			return fmt.Errorf("the parent is %d, not %d", ppid, cred.Parent)
		}
	}

	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no new privileges: %w", err)
	}

	return installFilter(seccompFilter(cred))
}

// CloseInheritedOnExec marks every descriptor above standard error close-on-exec: the first act
// of the program NarrowAndExec execs (the engine), never before that exec, which must carry
// them into it. The agent hands that program descriptors (the engine's listeners, the forwarder's
// socket, a pack to restore) that are not close-on-exec, and Go's fork closes nothing that is
// not, so without it every child (Chrome, Xvfb, a helper) would hold the engine's listeners
// (measured in a MicroVM, 2026-12-09) and could answer the node as the engine. A descriptor
// the program opens itself is close-on-exec already, as Go opens every one, and nothing of it
// execs before this runs.
func CloseInheritedOnExec() error {
	if err := unix.CloseRange(3, math.MaxUint32, unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return fmt.Errorf("mark inherited descriptors close-on-exec: %w", err)
	}

	return nil
}

// ShedForChildren ends every thread's ambient and inheritable sets, keeping its permitted and
// effective ones: what a process narrowed with a Switch does before it starts anything, since a
// change from one account that is not root's to another clears no capability, and a child
// would carry the ambient set across its exec. Without it the switch account's processes (the
// engine's Chrome) would hold CAP_SETUID, and could become the process's own account. Every
// thread, since capabilities are a thread's: through syscall.AllThreadsSyscall, which answers
// ENOTSUP in a binary built with cgo, as billet never is, so it fails closed there.
func ShedForChildren() error {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}

	var sets [2]unix.CapUserData

	if err := unix.Capget(&hdr, &sets[0]); err != nil {
		return fmt.Errorf("read the capabilities: %w", err)
	}

	// THE AMBIENT SET WITH IT, which the kernel keeps within the inheritable one.
	sets[0].Inheritable, sets[1].Inheritable = 0, 0

	if _, _, e := syscall.AllThreadsSyscall(unix.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&sets[0])), 0); e != 0 {
		return fmt.Errorf("end the inheritable set: %w", e)
	}

	runtime.KeepAlive(&hdr)
	runtime.KeepAlive(&sets)

	return nil
}

// switchAccount sets this thread's groups, group and account, the account last, since a thread
// that is no longer root can change neither of the others, and reads them back. The raw calls
// change this thread alone, which is the one the exec runs on.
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

	return checkAccount(cred)
}

// checkAccount reads this thread's account, group and groups back and refuses any that is not
// cred's.
func checkAccount(cred Credential) error {
	var ids [6]uint32

	if _, _, e := unix.RawSyscall(unix.SYS_GETRESUID, uintptr(unsafe.Pointer(&ids[0])), uintptr(unsafe.Pointer(&ids[1])), uintptr(unsafe.Pointer(&ids[2]))); e != 0 {
		return fmt.Errorf("read the account back: %w", e)
	}

	if _, _, e := unix.RawSyscall(unix.SYS_GETRESGID, uintptr(unsafe.Pointer(&ids[3])), uintptr(unsafe.Pointer(&ids[4])), uintptr(unsafe.Pointer(&ids[5]))); e != 0 {
		return fmt.Errorf("read the group back: %w", e)
	}

	runtime.KeepAlive(&ids)

	if ids != [6]uint32{cred.UID, cred.UID, cred.UID, cred.GID, cred.GID, cred.GID} {
		return fmt.Errorf("the account and group read back are %v", ids)
	}

	held := make([]uint32, len(cred.Groups)+1)

	n, _, e := unix.RawSyscall(unix.SYS_GETGROUPS, uintptr(len(held)), uintptr(unsafe.Pointer(&held[0])), 0)
	if e != 0 {
		return fmt.Errorf("read the groups back: %w", e)
	}

	runtime.KeepAlive(held)

	// SORTED, as the kernel keeps a thread's groups.
	want := slices.Clone(cred.Groups)
	slices.Sort(want)

	if !slices.Equal(held[:n], want) {
		return fmt.Errorf("the groups read back are %v", held[:n])
	}

	return nil
}

// installFilter installs filter on this thread.
func installFilter(filter []unix.SockFilter) error {
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}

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
// the process; a denied call answers EPERM, and so does a call that sets an id the process may
// not (setids). Sockets: without a Switch, an AF_PACKET or AF_KEY socket and netfilter's
// (nfnetlink) or xfrm's netlink socket answer EPERM (which a user namespace would otherwise give
// an account with no capability), and every other family is allowed; with a Switch (the browser
// engine and, after it, Chrome), only socketsAllowed's families. Anything else is allowed.
func seccompFilter(cred Credential) []unix.SockFilter {
	const (
		ldW   = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeq   = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		jge   = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
		ret   = unix.BPF_RET | unix.BPF_K
		eperm = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)

		// offsetof(struct seccomp_data, ...), an argument's low word on a little-endian CPU.
		nr   = 0
		arch = 4
		arg0 = 16
		arg2 = 32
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

	if cred.Switch != nil {
		f = append(f, socketsAllowed()...)
	} else {
		f = append(f,
			unix.SockFilter{Code: jeq, Jt: 0, Jf: 9, K: unix.SYS_SOCKET},
			unix.SockFilter{Code: ldW, K: arg0},
			unix.SockFilter{Code: jeq, Jt: 5, Jf: 0, K: unix.AF_PACKET},
			unix.SockFilter{Code: jeq, Jt: 4, Jf: 0, K: unix.AF_KEY},
			unix.SockFilter{Code: jeq, Jt: 0, Jf: 4, K: unix.AF_NETLINK},
			unix.SockFilter{Code: ldW, K: arg2},
			unix.SockFilter{Code: jeq, Jt: 1, Jf: 0, K: unix.NETLINK_NETFILTER},
			unix.SockFilter{Code: jeq, Jt: 0, Jf: 1, K: unix.NETLINK_XFRM},
			unix.SockFilter{Code: ret, K: eperm},
			unix.SockFilter{Code: ldW, K: nr},
		)
	}

	f = append(f, setids(cred)...)

	for _, call := range deniedSyscalls {
		f = append(f, unix.SockFilter{Code: jeq, Jt: 0, Jf: 1, K: uint32(call)},
			unix.SockFilter{Code: ret, K: eperm})
	}

	return append(f, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW})
}

// socketsAllowed is a switching process's rule for socket and socketpair, run with the call's
// number loaded and leaving it loaded for any other call: socketpair AF_UNIX alone, and socket only AF_UNIX, AF_INET (but SOCK_PACKET, the old
// packet socket's type), AF_INET6, and AF_NETLINK's NETLINK_ROUTE; anything else EPERM. A
// switching process is the browser engine and, after it, Chrome, which need no other family,
// and a network namespace confines none of AF_VSOCK, which reaches the host over the MicroVM's
// own transport (Linux 6.1 does not namespace vsock).
func socketsAllowed() []unix.SockFilter {
	const (
		ldW   = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeq   = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		and   = unix.BPF_ALU | unix.BPF_AND | unix.BPF_K
		ret   = unix.BPF_RET | unix.BPF_K
		eperm = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)

		// offsetof(struct seccomp_data, ...), an argument's low word on a little-endian CPU.
		nr   = 0
		arg0 = 16
		arg1 = 24
		arg2 = 32

		// typeMask is the bits of socket's type that name it, without SOCK_NONBLOCK and
		// SOCK_CLOEXEC.
		typeMask   = 0xf
		sockPacket = 10
	)

	// THE OFFSETS ARE COUNTED FROM EACH JUMP'S NEXT INSTRUCTION: [12] reloads the call's number
	// for a family allowed, [11] refuses, and a call that is not socket passes [0] to the end.
	return []unix.SockFilter{
		{Code: jeq, Jt: 0, Jf: 12, K: unix.SYS_SOCKET},   // 0
		{Code: ldW, K: arg0},                             // 1
		{Code: jeq, Jt: 9, Jf: 0, K: unix.AF_UNIX},       // 2 -> 12
		{Code: jeq, Jt: 8, Jf: 0, K: unix.AF_INET6},      // 3 -> 12
		{Code: jeq, Jt: 0, Jf: 3, K: unix.AF_INET},       // 4 -> 5 or 8
		{Code: ldW, K: arg1},                             // 5
		{Code: and, K: typeMask},                         // 6
		{Code: jeq, Jt: 3, Jf: 4, K: sockPacket},         // 7 -> 11 or 12
		{Code: jeq, Jt: 0, Jf: 2, K: unix.AF_NETLINK},    // 8 -> 9 or 11
		{Code: ldW, K: arg2},                             // 9
		{Code: jeq, Jt: 1, Jf: 0, K: unix.NETLINK_ROUTE}, // 10 -> 12 or 11
		{Code: ret, K: eperm},                            // 11
		{Code: ldW, K: nr},                               // 12
		// SOCKETPAIR runs any family's setup: AF_UNIX alone.
		{Code: jeq, Jt: 0, Jf: 4, K: unix.SYS_SOCKETPAIR}, // 13 -> 14 or past
		{Code: ldW, K: arg0},                              // 14
		{Code: jeq, Jt: 1, Jf: 0, K: unix.AF_UNIX},        // 15 -> 17 or 16
		{Code: ret, K: eperm},                             // 16
		{Code: ldW, K: nr},                                // 17
	}
}

// setids is the filter's rule for the calls that set an account or a group, run with the call's
// number loaded and leaving it loaded for a call it does not name: each id argument the
// process's own, its Switch's, or unchanged (-1), else EPERM; setgroups an empty list alone,
// since the filter cannot read a list. A call that passes is allowed.
func setids(cred Credential) []unix.SockFilter {
	const (
		ldW   = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeq   = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		ret   = unix.BPF_RET | unix.BPF_K
		eperm = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
		allow = unix.SECCOMP_RET_ALLOW
		// unset is the id a call leaves unchanged.
		unset = math.MaxUint32
	)

	to := Account{UID: cred.UID, GID: cred.GID}
	if cred.Switch != nil {
		to = *cred.Switch
	}

	uids := [3]uint32{cred.UID, to.UID, unset}
	gids := [3]uint32{cred.GID, to.GID, unset}

	var f []unix.SockFilter

	for _, c := range []struct {
		nr   uintptr
		args int
		ids  [3]uint32
	}{
		{unix.SYS_SETUID, 1, uids}, {unix.SYS_SETREUID, 2, uids}, {unix.SYS_SETRESUID, 3, uids},
		{unix.SYS_SETFSUID, 1, uids}, {unix.SYS_SETGID, 1, gids}, {unix.SYS_SETREGID, 2, gids},
		{unix.SYS_SETRESGID, 3, gids}, {unix.SYS_SETFSGID, 1, gids},
	} {
		// A CALL'S BLOCK: its number, each argument's check (load, three ids that pass on to
		// the next argument, else EPERM), and the allow its arguments reach.
		f = append(f, unix.SockFilter{Code: jeq, Jt: 0, Jf: uint8(5*c.args + 1), K: uint32(c.nr)})

		for arg := range c.args {
			f = append(f,
				unix.SockFilter{Code: ldW, K: uint32(16 + 8*arg)},
				unix.SockFilter{Code: jeq, Jt: 3, Jf: 0, K: c.ids[0]},
				unix.SockFilter{Code: jeq, Jt: 2, Jf: 0, K: c.ids[1]},
				unix.SockFilter{Code: jeq, Jt: 1, Jf: 0, K: c.ids[2]},
				unix.SockFilter{Code: ret, K: eperm},
			)
		}

		f = append(f, unix.SockFilter{Code: ret, K: allow})
	}

	return append(f,
		unix.SockFilter{Code: jeq, Jt: 0, Jf: 4, K: unix.SYS_SETGROUPS},
		unix.SockFilter{Code: ldW, K: 16},
		unix.SockFilter{Code: jeq, Jt: 1, Jf: 0, K: 0},
		unix.SockFilter{Code: ret, K: eperm},
		unix.SockFilter{Code: ret, K: allow},
	)
}
