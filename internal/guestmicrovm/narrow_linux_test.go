//go:build linux && (amd64 || arm64)

package guestmicrovm

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The test binary run again: narrowChild names what the child is asked to narrow to (nobody,
// or what the narrowing refuses) and narrowExec the copy of the test binary it execs as
// narrowProbe, which reports what it holds and what the kernel let it do.
const (
	narrowChild = "BILLET_GUESTMICROVM_NARROW_CHILD"
	narrowExec  = "BILLET_GUESTMICROVM_NARROW_EXEC"
	narrowProbe = "BILLET_GUESTMICROVM_NARROW_PROBE"
)

// engine and browser are the accounts a child narrowed with a switch runs as and may become,
// as the browser engine and Chrome are, each with a group of its own.
var (
	engine  = Account{UID: 65530, GID: 65529}
	browser = Account{UID: 65532, GID: 65531}
)

// narrowAgent names the test's own pid to the engine's probe, which must not be able to signal
// it, as the engine must not signal the root agent.
const narrowAgent = "BILLET_GUESTMICROVM_NARROW_AGENT"

// nobody is the account the child narrows to, with supplementary groups of its own, given out of
// order, which the kernel sorts, and none of them the engine's or the browser's.
var nobody = Credential{UID: 65534, GID: 65534, Groups: []uint32{65533, 65527}, ParentDeath: syscall.SIGKILL}

// statusFields are the /proc status lines a child and its probe report.
var statusFields = []string{"Uid:", "Gid:", "Groups:", "CapInh:", "CapPrm:", "CapEff:", "CapBnd:", "CapAmb:", "NoNewPrivs:", "Seccomp:"}

// TestMain runs the test binary as the narrowed child or its probe when asked, and the tests
// otherwise.
func TestMain(m *testing.M) {
	switch {
	// THE PROBE FIRST: it carries the child's variable too, and a narrowed process cannot
	// narrow again.
	case os.Getenv(narrowProbe) == "ns-switch":
		probeSwitch()
		os.Exit(0)
	case os.Getenv(narrowProbe) == "nested":
		os.Exit(0)
	case os.Getenv(narrowProbe) == "switched":
		probeSwitched()
		os.Exit(0)
	case os.Getenv(narrowProbe) != "":
		probe()
		os.Exit(0)
	case os.Getenv(sweepChild) != "":
		sweepSelf()
		os.Exit(0)
	case os.Getenv(narrowChild) != "":
		narrowSelf(os.Getenv(narrowChild))
	}

	os.Exit(m.Run())
}

// narrowSelf narrows the child as asked. When the narrowing returns, it prints whether it was
// refused and what the child still holds, which a refusal must have left as it was.
func narrowSelf(ask string) {
	// AN AMBIENT CAPABILITY HELD BEFORE, and not kept, which the narrowed process must not hold:
	// outside a namespace, where the child holds every capability to raise it from.
	var err error
	if !strings.HasPrefix(ask, "ns-") {
		err = raiseAmbient(unix.CAP_NET_RAW)
	}

	cred, keep, path := nobody, []uintptr{unix.CAP_NET_BIND_SERVICE}, os.Getenv(narrowExec)
	cred.Groups = append([]uint32(nil), nobody.Groups...)
	cred.Parent = os.Getppid()

	switch ask {
	case "root":
		cred.UID = 0
	case "root-group":
		cred.GID = 0
	case "root-groups":
		cred.Groups = append(cred.Groups, 0)
	case "unset-account":
		cred.UID = math.MaxUint32
	case "unset-group":
		cred.GID = math.MaxUint32
	case "unset-groups":
		cred.Groups = append(cred.Groups, math.MaxUint32)
	case "setuid":
		keep = append(keep, unix.CAP_SETUID)
	case "ns-switch", "ns-deny-switch", "switch-initial-namespace":
		// THE ENGINE, in a namespace of its two accounts or, refused, outside one.
		cred = Credential{UID: engine.UID, GID: engine.GID, ParentDeath: syscall.SIGKILL, Parent: os.Getppid(),
			Switch: &browser}
		keep = []uintptr{unix.CAP_SETUID, unix.CAP_SETGID, unix.CAP_KILL}
	case "switch-root":
		cred.Switch = &Account{UID: 0, GID: browser.GID}
		keep = append(keep, unix.CAP_SETUID)
	case "switch-root-group":
		cred.Switch = &Account{UID: browser.UID, GID: 0}
		keep = append(keep, unix.CAP_SETGID)
	case "switch-unset":
		cred.Switch = &Account{UID: math.MaxUint32, GID: browser.GID}
	case "switch-chown":
		cred.Switch = &browser
		keep = append(keep, unix.CAP_CHOWN)
	case "switch-fowner":
		cred.Switch = &browser
		keep = append(keep, unix.CAP_FOWNER)
	case "no-parent":
		cred.Parent = 0
	case "bad-exec":
		path = filepath.Join(filepath.Dir(path), "absent")
	case "bad-signal":
		cred.ParentDeath = 65
	case "negative-signal":
		cred.ParentDeath = -1
	case "wrong-parent":
		cred.Parent = os.Getpid()
	}

	if err == nil {
		var report io.Writer = os.Stderr
		if ask == "no-report" {
			report = nil
		}

		env := append(os.Environ(), narrowProbe+"="+ask)
		err = NarrowAndExec(cred, keep, path, []string{"probe"}, env, report)
	}

	fmt.Println("refused:", errors.Is(err, ErrNarrowRefused))
	fmt.Println("why:", strings.ReplaceAll(fmt.Sprint(err), " ", "_"))
	printStatus()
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

// printStatus prints this thread's /proc status lines the tests read.
func printStatus() { printStatusAs("") }

// printStatusAs prints this thread's /proc status lines the tests read, each under prefix.
func printStatusAs(prefix string) {
	status, err := os.ReadFile("/proc/thread-self/status")
	if err != nil {
		fmt.Println("status:", err)
	}

	for _, line := range strings.Split(string(status), "\n") {
		for _, field := range statusFields {
			if strings.HasPrefix(line, field) {
				fmt.Println(prefix + strings.Join(strings.Fields(line), " "))
			}
		}
	}
}

// probe prints the narrowed process's /proc status lines, its securebits and parent's death
// signal, and what the kernel answered what it tried.
func probe() {
	printStatus()

	bits, err := unix.PrctlRetInt(unix.PR_GET_SECUREBITS, 0, 0, 0, 0)
	fmt.Println("securebits:", bits, errno(err))

	var sig int32

	_, _, e := unix.RawSyscall(unix.SYS_PRCTL, unix.PR_GET_PDEATHSIG, uintptr(unsafe.Pointer(&sig)), 0)
	runtime.KeepAlive(&sig)
	fmt.Println("pdeathsig:", sig, errno(e))

	// ADD_KEY, IO_URING_SETUP AND A NETFILTER NETLINK SOCKET NEED NO CAPABILITY: only the filter
	// refuses them.
	_, err = unix.AddKey("user", "billet-narrow-probe", []byte("x"), unix.KEY_SPEC_PROCESS_KEYRING)
	fmt.Println("add_key:", errno(err))

	var params [120]byte // struct io_uring_params, zero

	fd, _, e := unix.RawSyscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafe.Pointer(&params[0])), 0)
	if e == 0 {
		_ = unix.Close(int(fd))
	}

	runtime.KeepAlive(&params)
	fmt.Println("io_uring_setup:", errno(e))

	for name, protocol := range map[string]int{
		"netlink_netfilter:": unix.NETLINK_NETFILTER, "netlink_xfrm:": unix.NETLINK_XFRM, "netlink_route:": unix.NETLINK_ROUTE,
	} {
		s, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, protocol)
		if err == nil {
			_ = unix.Close(s)
		}

		fmt.Println(name, errno(err))
	}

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

	defer func() { _ = unix.Close(s) }()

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

// narrowed is what a child asked to narrow printed, by key, its exit status and its standard
// error.
type narrowed struct {
	printed map[string]string
	status  int
	stderr  string
}

// runNarrowed runs the test binary as a child asked to narrow as ask, exec'ing a copy of it in a
// directory any account can read.
func runNarrowed(t *testing.T, ask string) narrowed {
	t.Helper()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// THE COPY'S DIRECTORY AND ITS PARENT, both made 0700, opened to nobody.
	dir := t.TempDir()
	for _, d := range []string{dir, filepath.Dir(dir)} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}

	copied := filepath.Join(dir, "probe")
	if err := forkSafeWriteFile(copied, data, 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), self)
	cmd.Env = append(os.Environ(), narrowChild+"="+ask, narrowExec+"="+copied, narrowAgent+"="+strconv.Itoa(os.Getpid()))

	// AS THE AGENT STARTS THE ENGINE: in a user namespace of its two accounts.
	if strings.HasPrefix(ask, "ns-") {
		attr, err := NamespacedAttr(engine, browser)
		if err != nil {
			t.Fatal(err)
		}

		if ask == "ns-deny-switch" {
			attr.GidMappingsEnableSetgroups = false
		}

		cmd.SysProcAttr = attr
	}

	var stderr strings.Builder

	cmd.Stderr = &stderr

	out, err := cmd.Output()
	t.Logf("the child asked %q ended %v:\n%s%s", ask, err, out, stderr.String())

	got := narrowed{printed: map[string]string{}, stderr: stderr.String()}

	var exit *exec.ExitError

	switch {
	case errors.As(err, &exit):
		got.status = exit.ExitCode()
	case err != nil:
		t.Fatal(err)
	}

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}

		key, value, _ := strings.Cut(line, " ")
		got.printed[key] = value
	}

	return got
}

// sysctl reads a sysctl's value, or "" for one this kernel does not have.
func sysctl(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}

	if err != nil {
		t.Fatal(err)
	}

	return strings.TrimSpace(string(raw))
}

// A NARROWED PROCESS HOLDS ONLY WHAT IT KEEPS, as its /proc says (#1583): it runs as the account
// it was given, with the groups it was given; its bounding, permitted, effective, inheritable and
// ambient sets are the one capability kept, which it can use, and an ambient one it held before
// is gone; root's account grants nothing, locked; its parent's death still kills it; it has no
// new privileges and a seccomp filter, so a call the filter refuses, which needs no capability,
// is refused, as loading a kernel module is; and root's control files are not its own. Run as
// root, which holds every capability, as a guest built with ALL does (measured 2026-12-08).
func TestANarrowedProcessHoldsOnlyWhatItKeeps(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which holds every capability, to narrow from all of them")
	}

	// A HOST WHOSE SYSCTLS ANSWER FOR THE FILTER OR THE CAPABILITY proves nothing.
	if v := sysctl(t, "/proc/sys/kernel/io_uring_disabled"); v != "" && v != "0" {
		t.Fatalf("io_uring_disabled is %s, which refuses io_uring without the filter", v)
	}

	if v := sysctl(t, "/proc/sys/net/ipv4/ip_unprivileged_port_start"); v != "1024" {
		t.Fatalf("ip_unprivileged_port_start is %s, which lets port 1 be bound without the capability", v)
	}

	child := runNarrowed(t, "nobody")
	if child.status != 0 {
		t.Fatalf("the probe ended %d", child.status)
	}

	got := child.printed
	kept := fmt.Sprintf("%016x", uint64(1)<<unix.CAP_NET_BIND_SERVICE)

	for key, want := range map[string]string{
		"Uid:": "65534 65534 65534 65534", "Gid:": "65534 65534 65534 65534", "Groups:": "65527 65533",
		"CapBnd:": kept, "CapPrm:": kept, "CapEff:": kept, "CapInh:": kept, "CapAmb:": kept,
		"securebits:": "3 ok", "pdeathsig:": strconv.Itoa(int(syscall.SIGKILL)) + " ok",
		"NoNewPrivs:": "1", "Seccomp:": strconv.Itoa(unix.SECCOMP_MODE_FILTER),
		"add_key:": unix.EPERM.Error(), "io_uring_setup:": unix.EPERM.Error(), "init_module:": unix.EPERM.Error(),
		"netlink_netfilter:": unix.EPERM.Error(), "netlink_xfrm:": unix.EPERM.Error(), "netlink_route:": "ok",
		"/proc/sys/kernel/core_pattern:": unix.EACCES.Error(), "/proc/sysrq-trigger:": unix.EACCES.Error(),
		"bind_low_port:": "ok",
	} {
		if got[key] != want {
			t.Errorf("%s %q, want %q", key, got[key], want)
		}
	}
}

// ROOT'S ACCOUNT OR GROUP, THE ID THAT MEANS NONE, A CAPABILITY THAT UNDOES THE NARROWING, A
// PARENT'S DEATH SIGNAL THE KERNEL WOULD REFUSE OR WITH NO PARENT NAMED, AND NO WRITER FOR A
// FAILURE ARE REFUSED, by the sentinel, with nothing changed: the child is still root with every
// capability, the ambient one it raised, no new privileges and no filter.
func TestANarrowingThatWouldNotHoldIsRefusedBeforeAnythingChanges(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which could narrow to root")
	}

	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}

	var bounding string

	for _, line := range strings.Split(string(status), "\n") {
		if v, ok := strings.CutPrefix(line, "CapBnd:"); ok {
			bounding = strings.TrimSpace(v)
		}
	}

	raised := fmt.Sprintf("%016x", uint64(1)<<unix.CAP_NET_RAW)

	for _, ask := range []string{
		"root", "root-group", "root-groups", "unset-account", "unset-group", "unset-groups", "setuid", "no-parent",
		"bad-signal", "negative-signal", "no-report", "switch-root", "switch-root-group", "switch-unset",
		"switch-chown", "switch-fowner", "switch-initial-namespace",
	} {
		child := runNarrowed(t, ask)
		if child.status != 2 {
			t.Errorf("%s: the child ended %d, want 2, its own exit after the narrowing returned", ask, child.status)
		}

		got := child.printed

		for key, want := range map[string]string{
			"refused:": "true", "Uid:": "0 0 0 0", "Gid:": "0 0 0 0", "CapBnd:": bounding, "CapAmb:": raised,
			"NoNewPrivs:": "0", "Seccomp:": "0",
		} {
			if got[key] != want {
				t.Errorf("%s: %s %q, want %q", ask, key, got[key], want)
			}
		}
	}
}

// A NARROWING THAT FAILS PAST ITS FIRST CHANGE ENDS THE PROCESS, 127, with what failed on the
// writer it was given, and never returns: an exec of nothing, and a parent that is not the one
// named.
func TestANarrowingThatFailsAfterAChangeEndsTheProcess(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which a narrowing changes")
	}

	for ask, failed := range map[string]string{"bad-exec": "narrow: exec:", "wrong-parent": "narrow: the parent is"} {
		child := runNarrowed(t, ask)

		if child.status != 127 || !strings.HasPrefix(child.stderr, failed) {
			t.Errorf("%s: ended %d with %q, want 127 with %q", ask, child.status, child.stderr, failed)
		}

		if _, returned := child.printed["refused:"]; returned {
			t.Errorf("%s: the narrowing returned", ask)
		}
	}
}

// THE FILTER ENDS ALLOWING, AND REFUSES EACH DENIED CALL: its instructions as the kernel runs
// them, checked by walking them for each call.
func TestTheFilterRefusesEachDeniedCallAndAllowsTheRest(t *testing.T) {
	t.Parallel()

	f := seccompFilter(nobody)
	if len(f) > unix.BPF_MAXINSNS {
		t.Fatalf("%d instructions, past the kernel's %d", len(f), unix.BPF_MAXINSNS)
	}

	run := func(callArch, call uint32, args ...uint32) uint32 { return walkFilter(t, f, callArch, call, args...) }

	eperm := unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)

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
		"quotactl": unix.SYS_QUOTACTL, "quotactl_fd": unix.SYS_QUOTACTL_FD, "vhangup": unix.SYS_VHANGUP,
		"io_uring_setup": unix.SYS_IO_URING_SETUP, "io_uring_enter": unix.SYS_IO_URING_ENTER,
		"io_uring_register": unix.SYS_IO_URING_REGISTER,
	} {
		if got := run(auditArch, uint32(call)); got != eperm {
			t.Errorf("%s (%d) answered %#x", name, call, got)
		}
	}

	for _, call := range []uintptr{unix.SYS_READ, unix.SYS_UNSHARE, unix.SYS_CLONE, unix.SYS_PTRACE, unix.SYS_EXECVE} {
		if got := run(auditArch, uint32(call)); got != unix.SECCOMP_RET_ALLOW {
			t.Errorf("call %d answered %#x, want allowed", call, got)
		}
	}

	// A SOCKET IS REFUSED ONLY AS A PACKET OR KEY SOCKET OR NETFILTER'S OR XFRM'S NETLINK, the netlink ones
	// by their family and their protocol together.
	for _, c := range []struct {
		family, protocol, want uint32
	}{
		{unix.AF_NETLINK, unix.NETLINK_NETFILTER, eperm},
		{unix.AF_NETLINK, unix.NETLINK_XFRM, eperm},
		{unix.AF_PACKET, 0, eperm},
		{unix.AF_PACKET, 0x0300, eperm}, // htons(ETH_P_ALL)
		{unix.AF_KEY, 2, eperm},         // PF_KEY_V2
		{unix.AF_NETLINK, unix.NETLINK_ROUTE, unix.SECCOMP_RET_ALLOW},
		{unix.AF_INET, unix.NETLINK_NETFILTER, unix.SECCOMP_RET_ALLOW},
		// A FAMILY THAT IS A DENIED CALL'S NUMBER: the call's number loaded again, never the
		// family, before the denied calls are compared.
		{unix.SYS_KEYCTL, 0, unix.SECCOMP_RET_ALLOW},
		{unix.AF_NETLINK, unix.SYS_KEYCTL, unix.SECCOMP_RET_ALLOW},
	} {
		if got := run(auditArch, unix.SYS_SOCKET, c.family, 0, c.protocol); got != c.want {
			t.Errorf("socket(%d, _, %d) answered %#x, want %#x", c.family, c.protocol, got, c.want)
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

// THE ACCOUNT READ BACK IS THE ONE ASKED FOR, or it is refused: the account, the group and each
// group, whatever order the groups were given in. Read from this process as it is, root or not.
func TestTheAccountReadBackIsTheOneAskedFor(t *testing.T) {
	t.Parallel()

	held, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}

	cur := Credential{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}

	for i := len(held) - 1; i >= 0; i-- {
		cur.Groups = append(cur.Groups, uint32(held[i]))
	}

	if err := checkAccount(cur); err != nil {
		t.Fatalf("this process's own account: %v", err)
	}

	for name, change := range map[string]func(*Credential){
		"account": func(c *Credential) { c.UID++ },
		"group":   func(c *Credential) { c.GID++ },
		"groups":  func(c *Credential) { c.Groups = append(c.Groups, 54321) },
		"a group": func(c *Credential) { c.Groups = append([]uint32{54321}, c.Groups[min(1, len(c.Groups)):]...) },
	} {
		c := cur
		c.Groups = slices.Clone(cur.Groups)
		change(&c)

		if err := checkAccount(c); err == nil {
			t.Errorf("%s changed: read back as the one asked for", name)
		}
	}
}

// walkFilter runs f as the kernel would for a call of callArch numbered call with args, and
// answers what it returned.
func walkFilter(t *testing.T, f []unix.SockFilter, callArch, call uint32, args ...uint32) uint32 {
	t.Helper()

	arg := func(i int) uint32 {
		if i < len(args) {
			return args[i]
		}

		return 0
	}

	var acc uint32

	for pc := 0; pc < len(f); pc++ {
		ins := f[pc]

		switch ins.Code {
		case unix.BPF_LD | unix.BPF_W | unix.BPF_ABS:
			v, ok := map[uint32]uint32{0: call, 4: callArch, 16: arg(0), 24: arg(1), 32: arg(2)}[ins.K]
			if !ok {
				t.Fatalf("a load of offset %d, which the walk does not know", ins.K)
			}

			acc = v
		case unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K:
			if acc == ins.K {
				pc += int(ins.Jt)
			} else {
				pc += int(ins.Jf)
			}
		case unix.BPF_ALU | unix.BPF_AND | unix.BPF_K:
			acc &= ins.K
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

// A CALL THAT SETS AN ACCOUNT OR A GROUP SETS ONLY THE PROCESS'S OWN, ITS SWITCH'S, OR NONE, in
// every argument, whatever its others say, and setgroups an empty list alone; with no Switch,
// only its own.
func TestTheFilterHoldsEveryAccountSetToOwnOrSwitch(t *testing.T) {
	t.Parallel()

	// EVERY ACCOUNT AND GROUP A NUMBER OF ITS OWN, so a rule holding one to the other is seen.
	const (
		self, selfGroup, other, otherGroup, stranger = 65534, 65530, 65532, 65531, 65533
		supplementary                                = 65527
		unset                                        = math.MaxUint32
	)

	eperm := unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	switching := Credential{UID: self, GID: selfGroup, Groups: []uint32{supplementary},
		Switch: &Account{UID: other, GID: otherGroup}}

	for name, cred := range map[string]Credential{"with a switch": switching, "without": {UID: self, GID: selfGroup}} {
		f := seccompFilter(cred)
		uids, gids := []uint32{self, unset}, []uint32{selfGroup, unset}

		if cred.Switch != nil {
			uids, gids = append(uids, other), append(gids, otherGroup)
		}

		for call, args := range map[string]struct {
			nr      uintptr
			args    int
			allowed []uint32
		}{
			"setuid": {unix.SYS_SETUID, 1, uids}, "setreuid": {unix.SYS_SETREUID, 2, uids},
			"setresuid": {unix.SYS_SETRESUID, 3, uids}, "setfsuid": {unix.SYS_SETFSUID, 1, uids},
			"setgid": {unix.SYS_SETGID, 1, gids}, "setregid": {unix.SYS_SETREGID, 2, gids},
			"setresgid": {unix.SYS_SETRESGID, 3, gids}, "setfsgid": {unix.SYS_SETFSGID, 1, gids},
		} {
			// EACH ARGUMENT ALONE CARRYING EACH ID, the others an id that passes.
			for i := range args.args {
				for _, id := range []uint32{0, self, selfGroup, other, otherGroup, stranger, supplementary, unset} {
					given := []uint32{args.allowed[0], args.allowed[0], args.allowed[0]}[:args.args]
					given[i] = id

					want := eperm
					if slices.Contains(args.allowed, id) {
						want = unix.SECCOMP_RET_ALLOW
					}

					if got := walkFilter(t, f, auditArch, uint32(args.nr), given...); got != want {
						t.Errorf("%s: %s(%v) answered %#x, want %#x", name, call, given, got, want)
					}
				}
			}
		}

		for size, want := range map[uint32]uint32{0: unix.SECCOMP_RET_ALLOW, 1: eperm, 2: eperm} {
			if got := walkFilter(t, f, auditArch, unix.SYS_SETGROUPS, size); got != want {
				t.Errorf("%s: setgroups of %d answered %#x, want %#x", name, size, got, want)
			}
		}

		// A CALL IT DOES NOT NAME passes on as it would have, the number still loaded.
		if got := walkFilter(t, f, auditArch, unix.SYS_KEYCTL, 0); got != eperm {
			t.Errorf("%s: a denied call after the account's rule answered %#x", name, got)
		}

		if got := walkFilter(t, f, auditArch, unix.SYS_READ, 0); got != unix.SECCOMP_RET_ALLOW {
			t.Errorf("%s: read answered %#x", name, got)
		}
	}
}

// setid makes one raw call that sets an account or a group on this thread, and answers its
// errno's words.
func setid(nr uintptr, args ...uintptr) string {
	args = append(args, 0, 0, 0)
	_, _, e := unix.RawSyscall(nr, args[0], args[1], args[2])

	return errno(e)
}

// probeSwitch is the engine narrowed in its namespace: it prints what it holds; which calls
// that set an account or a group were refused; whether it could signal the agent; whether it
// could start a process in a user namespace of its own mapping its own ids (it can), root's
// group, or an account outside its two (it cannot); then it ends its inheritable and ambient
// sets as the engine must before it starts anything, and starts the test binary again as the
// browser account, printing what that process held, each line under "switched-".
func probeSwitch() {
	runtime.LockOSThread()
	printStatus()

	unset := uintptr(math.MaxUint32)
	group := [1]uint32{0}

	for name, got := range map[string]string{
		"setuid_root:":       setid(unix.SYS_SETUID, 0),
		"setresuid_root:":    setid(unix.SYS_SETRESUID, unset, 0, unset),
		"setreuid_root:":     setid(unix.SYS_SETREUID, unset, 0),
		"setresgid_root:":    setid(unix.SYS_SETRESGID, 0, unset, unset),
		"setgid_root:":       setid(unix.SYS_SETGID, 0),
		"setresuid_another:": setid(unix.SYS_SETRESUID, 65533, 65533, 65533),
		"setresgid_another:": setid(unix.SYS_SETRESGID, 65533, 65533, 65533),
		"setgroups_root:":    setid(unix.SYS_SETGROUPS, 1, uintptr(unsafe.Pointer(&group[0]))),
		"socket_vsock:":      socketOf(unix.AF_VSOCK, unix.SOCK_STREAM, 0),
		"socket_inet:":       socketOf(unix.AF_INET, unix.SOCK_STREAM, 0),
		"socketpair_vsock:":  socketPairOf(unix.AF_VSOCK),
		"socketpair_unix:":   socketPairOf(unix.AF_UNIX),
		"nested_own:":        nested1(engine.UID, engine.UID, engine.GID, engine.GID),
		"nested_both:": nested(
			[]syscall.SysProcIDMap{idMap(engine.UID, engine.UID), idMap(browser.UID, browser.UID)},
			[]syscall.SysProcIDMap{idMap(engine.GID, engine.GID), idMap(browser.GID, browser.GID)}),
		"nested_root_group:":  nested1(engine.UID, engine.UID, engine.GID, 0),
		"nested_foreign_uid:": nested1(engine.UID, 65533, engine.GID, engine.GID),
		"nested_root_uid:":    nested1(engine.UID, 0, engine.GID, engine.GID),
	} {
		fmt.Println(name, got)
	}

	runtime.KeepAlive(&group)

	agent, err := strconv.Atoi(os.Getenv(narrowAgent))
	if err != nil {
		fmt.Println("agent:", err)

		return
	}

	fmt.Println("signal_agent:", errno(unix.Kill(agent, 0)))
	fmt.Println("sigcont_agent:", errno(unix.Kill(agent, syscall.SIGCONT)))

	if err := ShedForChildren(); err != nil {
		fmt.Println("shed:", err)

		return
	}

	printStatusAs("shed-")

	self, err := os.Executable()
	if err != nil {
		fmt.Println("self:", err)

		return
	}

	cmd := exec.Command(self) //nolint:noctx // the probe's child ends on its own
	cmd.Env = append(os.Environ(), narrowProbe+"=switched")
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: browser.UID, Gid: browser.GID, Groups: []uint32{}}}

	var out strings.Builder

	cmd.Stdout = &out

	if err := cmd.Start(); err != nil {
		fmt.Println("started:", errno(err))

		return
	}

	// THE BROWSER ACCOUNT'S PROCESS IS THE ENGINE'S TO SIGNAL, before it is reaped.
	fmt.Println("signal_browser:", errno(unix.Kill(cmd.Process.Pid, 0)))
	fmt.Println("started:", errno(cmd.Wait()))

	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		fmt.Println("switched-" + line)
	}
}

// nested1 is nested with one account's map and one group's.
func nested1(uidInside, uidOutside, gidInside, gidOutside uint32) string {
	return nested([]syscall.SysProcIDMap{idMap(uidInside, uidOutside)}, []syscall.SysProcIDMap{idMap(gidInside, gidOutside)})
}

func idMap(inside, outside uint32) syscall.SysProcIDMap {
	return syscall.SysProcIDMap{ContainerID: int(inside), HostID: int(outside), Size: 1}
}

// nested starts the test binary in a new user namespace with uids and gids as its maps, as the
// engine would to reach an id through a child namespace's maps, and answers how it ended.
func nested(uids, gids []syscall.SysProcIDMap) string {
	self, err := os.Executable()
	if err != nil {
		return err.Error()
	}

	cmd := exec.Command(self) //nolint:noctx // the probe's child ends on its own
	cmd.Env = append(os.Environ(), narrowProbe+"=nested")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  unix.CLONE_NEWUSER,
		UidMappings: uids,
		GidMappings: gids,
	}

	return errno(cmd.Run())
}

// probeSwitched is what the switching process started as the switch account: it prints what it
// holds, and whether it could become the account that started it.
func probeSwitched() {
	runtime.LockOSThread()
	printStatus()
	fmt.Println("to_engine:", setid(unix.SYS_SETRESUID, uintptr(engine.UID), uintptr(engine.UID), uintptr(engine.UID)))
}

// THE ENGINE IN ITS NAMESPACE REACHES ONLY ITS TWO ACCOUNTS (ADR-057, #1031): started as the
// agent starts it and narrowed with a switch, it holds the capabilities to become the browser
// account and end its processes and nothing else; it cannot set root's account, group or groups
// or an account outside its two; it cannot map root's group, root's account or a foreign one into
// a child namespace, though it can its own (so the refusals are the maps', not the namespace's);
// it cannot signal the agent; and the process it starts as the browser account, once it has shed
// its inheritable and ambient sets, holds nothing and cannot become the engine's account, which
// rests on that process holding no capability: the filter it inherits allows the engine's ids.
func TestAnEngineInItsNamespaceReachesOnlyItsTwoAccounts(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which holds every capability, to narrow from all of them")
	}

	if builtWithCgo {
		t.Skip("build with CGO_ENABLED=0, as billet is: under cgo ShedForChildren cannot reach every thread")
	}

	got := runNarrowed(t, "ns-switch")
	kept := fmt.Sprintf("%016x", uint64(1)<<unix.CAP_SETUID|1<<unix.CAP_SETGID|1<<unix.CAP_KILL)
	none := "0000000000000000"
	eperm := unix.EPERM.Error()
	as := func(id uint32) string { return fmt.Sprintf("%d %d %d %d", id, id, id, id) }

	for key, want := range map[string]string{
		"refused:": "", "Uid:": as(engine.UID), "Gid:": as(engine.GID), "Groups:": "",
		"CapPrm:": kept, "CapEff:": kept, "CapAmb:": kept, "CapBnd:": kept, "NoNewPrivs:": "1",
		"Seccomp:":     strconv.Itoa(unix.SECCOMP_MODE_FILTER),
		"setuid_root:": eperm, "setresuid_root:": eperm, "setreuid_root:": eperm, "setresgid_root:": eperm,
		"setgid_root:": eperm, "setresuid_another:": eperm, "setresgid_another:": eperm, "setgroups_root:": eperm,
		"socket_vsock:": eperm, "socket_inet:": "ok",
		"socketpair_vsock:": eperm, "socketpair_unix:": "ok",
		"nested_own:": "ok", "nested_both:": "ok", "signal_agent:": eperm, "sigcont_agent:": eperm,
		"signal_browser:": "ok",
		"shed-CapPrm:":    kept, "shed-CapEff:": kept, "shed-CapAmb:": none, "shed-CapInh:": none,
		"started:": "ok", "switched-Uid:": as(browser.UID), "switched-Gid:": as(browser.GID),
		"switched-CapPrm:": none, "switched-CapEff:": none, "switched-CapAmb:": none, "switched-CapInh:": none,
		"switched-NoNewPrivs:": "1", "switched-Seccomp:": strconv.Itoa(unix.SECCOMP_MODE_FILTER),
		"switched-to_engine:": eperm,
	} {
		if got.printed[key] != want {
			t.Errorf("%s %q, want %q", key, got.printed[key], want)
		}
	}

	// THE MAPS REFUSED, each as the kernel refuses a map: no process started.
	for _, key := range []string{"nested_root_group:", "nested_foreign_uid:", "nested_root_uid:"} {
		if v := got.printed[key]; v != eperm {
			t.Errorf("%s %q, want %q", key, v, eperm)
		}
	}
}

// A NAMESPACE THAT DENIES SETGROUPS IS NO ENGINE'S: refused before anything changes, rather than
// failing once the narrowing has begun with the groups the process was started with.
func TestAnEngineInANamespaceDenyingSetgroupsIsRefused(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the namespace")
	}

	got := runNarrowed(t, "ns-deny-switch")
	if got.printed["refused:"] != "true" || got.status != 2 || !strings.Contains(got.printed["why:"], "setgroups") {
		t.Errorf("refused %q for %q, ended %d; want refused for setgroups, 2", got.printed["refused:"],
			got.printed["why:"], got.status)
	}
}

// THE AGENT'S START OF A SWITCHING PROCESS maps its two accounts and groups to themselves and
// nothing else, and refuses root's, the unset id, or a switch to its own account or group.
func TestNamespacedAttrMapsTheTwoAccountsAlone(t *testing.T) {
	t.Parallel()

	attr, err := NamespacedAttr(engine, browser)
	if err != nil {
		t.Fatal(err)
	}

	id := func(i uint32) syscall.SysProcIDMap {
		return syscall.SysProcIDMap{ContainerID: int(i), HostID: int(i), Size: 1}
	}

	if attr.Cloneflags != unix.CLONE_NEWUSER ||
		!slices.Equal(attr.UidMappings, []syscall.SysProcIDMap{id(engine.UID), id(browser.UID)}) ||
		!slices.Equal(attr.GidMappings, []syscall.SysProcIDMap{id(engine.GID), id(browser.GID)}) ||
		attr.Credential == nil || attr.Credential.Uid != engine.UID || attr.Credential.Gid != engine.GID ||
		len(attr.Credential.Groups) != 0 || attr.Pdeathsig != syscall.SIGKILL || !attr.Setsid ||
		!attr.GidMappingsEnableSetgroups ||
		!slices.Equal(attr.AmbientCaps, []uintptr{unix.CAP_SETPCAP, unix.CAP_SETUID, unix.CAP_SETGID, unix.CAP_KILL}) {
		t.Errorf("%+v", attr)
	}

	for name, pair := range map[string][2]Account{
		"root's account":  {{UID: 0, GID: 1}, browser},
		"root's group":    {engine, {UID: 2, GID: 0}},
		"the unset id":    {engine, {UID: math.MaxUint32, GID: 3}},
		"its own account": {engine, {UID: engine.UID, GID: 4}},
		"its own group":   {engine, {UID: 5, GID: engine.GID}},
		"the overflow id": {engine, {UID: 65534, GID: 6}},
		"overflow group":  {{UID: 7, GID: 65534}, browser},
	} {
		if _, err := NamespacedAttr(pair[0], pair[1]); !errors.Is(err, ErrNarrowRefused) {
			t.Errorf("%s: %v, want refused", name, err)
		}
	}
}

// IN A BINARY BUILT WITH CGO, SHEDDING FAILS CLOSED: the error the caller refuses to start on,
// before anything changed.
func TestShedForChildrenFailsClosedUnderCgo(t *testing.T) {
	t.Parallel()

	if !builtWithCgo {
		t.Skip("built without cgo, as billet is, where shedding reaches every thread")
	}

	if err := ShedForChildren(); !errors.Is(err, unix.ENOTSUP) {
		t.Errorf("%v, want ENOTSUP", err)
	}
}

// A NAMESPACE'S MAP IS READ AS THREE NUMBERS A LINE, and anything else refused rather than
// read short or long.
func TestAnIDMapIsThreeNumbersALine(t *testing.T) {
	t.Parallel()

	got, err := parseIDMap("     65530      65530          1\n     65532      65532          1\n")
	if err != nil || !slices.Equal(got, [][3]uint64{{65530, 65530, 1}, {65532, 65532, 1}}) {
		t.Errorf("%v, %v", got, err)
	}

	for _, raw := range []string{"0 0", "0 0 4294967295 7", "0 0 x", "0 0 4294967296", "", "1 1 1\n2 2"} {
		if got, err := parseIDMap(raw); err == nil {
			t.Errorf("%q read as %v", raw, got)
		}
	}
}

// A SWITCH TAKES NO GROUPS, NOTHING TO KEEP BUT keepableToSwitch, AND NEITHER ACCOUNT THE
// OVERFLOW ID, each refused before anything changes: and without a switch, nothing of
// keepableToSwitch.
func TestASwitchIsRefusedWhatItCouldNotNarrowTo(t *testing.T) {
	t.Parallel()

	switching := Credential{UID: engine.UID, GID: engine.GID, Switch: &browser}
	toSwitch := []uintptr{unix.CAP_SETUID, unix.CAP_SETGID, unix.CAP_KILL}

	if err := refuseNarrowing(switching, toSwitch); err != nil {
		t.Fatalf("the engine's own narrowing: %v", err)
	}

	for name, c := range map[string]struct {
		cred Credential
		keep []uintptr
	}{
		"groups beside a switch":        {Credential{UID: engine.UID, GID: engine.GID, Groups: []uint32{65527}, Switch: &browser}, toSwitch},
		"NET_BIND beside a switch":      {switching, []uintptr{unix.CAP_NET_BIND_SERVICE}},
		"a switch to the overflow id":   {Credential{UID: engine.UID, GID: engine.GID, Switch: &Account{UID: 65534, GID: browser.GID}}, toSwitch},
		"an engine of the overflow id":  {Credential{UID: engine.UID, GID: 65534, Switch: &browser}, toSwitch},
		"SETUID with no switch":         {Credential{UID: engine.UID, GID: engine.GID}, []uintptr{unix.CAP_SETUID}},
		"CHOWN beside a switch":         {switching, append(slices.Clone(toSwitch), unix.CAP_CHOWN)},
		"FOWNER beside a switch":        {switching, append(slices.Clone(toSwitch), unix.CAP_FOWNER)},
		"SETPCAP beside a switch":       {switching, append(slices.Clone(toSwitch), unix.CAP_SETPCAP)},
		"a switch to root's account":    {Credential{UID: engine.UID, GID: engine.GID, Switch: &Account{UID: 0, GID: browser.GID}}, toSwitch},
		"a switch to root's group":      {Credential{UID: engine.UID, GID: engine.GID, Switch: &Account{UID: browser.UID, GID: 0}}, toSwitch},
		"a switch to the unset account": {Credential{UID: engine.UID, GID: engine.GID, Switch: &Account{UID: math.MaxUint32, GID: browser.GID}}, toSwitch},
		"a switch to the unset group":   {Credential{UID: engine.UID, GID: engine.GID, Switch: &Account{UID: browser.UID, GID: math.MaxUint32}}, toSwitch},
	} {
		if err := refuseNarrowing(c.cred, c.keep); !errors.Is(err, ErrNarrowRefused) {
			t.Errorf("%s: %v, want refused", name, err)
		}
	}
}

// socketOf makes a socket and closes it, and answers what the kernel said.
func socketOf(family, typ, protocol int) string {
	fd, err := unix.Socket(family, typ|unix.SOCK_CLOEXEC, protocol)
	if err == nil {
		_ = unix.Close(fd)
	}

	return errno(err)
}

// A SWITCHING PROCESS OPENS ONLY THE SOCKETS THE BROWSER AND ITS ENGINE NEED: AF_UNIX, AF_INET
// but its old packet type, AF_INET6 and NETLINK_ROUTE; never AF_VSOCK, which a network namespace
// does not confine, nor any other family or netlink protocol. One without a switch keeps the
// narrower refusals it had, so AF_VSOCK there is the caller's.
func TestASwitchingProcessOpensOnlyTheSocketsItNeeds(t *testing.T) {
	t.Parallel()

	eperm := unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	allow := uint32(unix.SECCOMP_RET_ALLOW)
	switching := seccompFilter(Credential{UID: engine.UID, GID: engine.GID, Switch: &browser})
	plain := seccompFilter(Credential{UID: engine.UID, GID: engine.GID})

	for name, c := range map[string]struct {
		family, typ, protocol uint32
		switching, plain      uint32
	}{
		"unix":                   {unix.AF_UNIX, unix.SOCK_STREAM, 0, allow, allow},
		"inet stream":            {unix.AF_INET, unix.SOCK_STREAM | unix.SOCK_CLOEXEC | unix.SOCK_NONBLOCK, 0, allow, allow},
		"inet dgram":             {unix.AF_INET, unix.SOCK_DGRAM, 0, allow, allow},
		"inet6":                  {unix.AF_INET6, unix.SOCK_STREAM, 0, allow, allow},
		"inet SOCK_PACKET":       {unix.AF_INET, unix.SOCK_PACKET, 0x0300, eperm, allow},
		"inet SOCK_PACKET|flags": {unix.AF_INET, unix.SOCK_PACKET | unix.SOCK_CLOEXEC, 0, eperm, allow},
		"netlink route":          {unix.AF_NETLINK, unix.SOCK_RAW, unix.NETLINK_ROUTE, allow, allow},
		"netlink uevent":         {unix.AF_NETLINK, unix.SOCK_RAW, unix.NETLINK_KOBJECT_UEVENT, eperm, allow},
		"netlink netfilter":      {unix.AF_NETLINK, unix.SOCK_RAW, unix.NETLINK_NETFILTER, eperm, eperm},
		"vsock":                  {unix.AF_VSOCK, unix.SOCK_STREAM, 0, eperm, allow},
		"packet":                 {unix.AF_PACKET, unix.SOCK_RAW, 0, eperm, eperm},
		"key":                    {unix.AF_KEY, unix.SOCK_RAW, 2, eperm, eperm},
		"bluetooth":              {unix.AF_BLUETOOTH, unix.SOCK_STREAM, 0, eperm, allow},
		"alg":                    {unix.AF_ALG, unix.SOCK_SEQPACKET, 0, eperm, allow},
	} {
		if got := walkFilter(t, switching, auditArch, unix.SYS_SOCKET, c.family, c.typ, c.protocol); got != c.switching {
			t.Errorf("%s, switching: %#x, want %#x", name, got, c.switching)
		}

		if got := walkFilter(t, plain, auditArch, unix.SYS_SOCKET, c.family, c.typ, c.protocol); got != c.plain {
			t.Errorf("%s, without a switch: %#x, want %#x", name, got, c.plain)
		}
	}

	// ANOTHER CALL, its number a family the rule names, passes on with its number loaded.
	for _, call := range []uintptr{unix.AF_UNIX, unix.AF_INET, unix.AF_INET6, unix.AF_NETLINK, unix.SYS_READ} {
		if got := walkFilter(t, switching, auditArch, uint32(call), unix.AF_VSOCK, 0, 0); got != allow {
			t.Errorf("call %d after the socket rule: %#x, want allowed", call, got)
		}
	}

	if got := walkFilter(t, switching, auditArch, unix.SYS_KEYCTL, unix.AF_UNIX, 0, 0); got != eperm {
		t.Errorf("a denied call after the socket rule: %#x", got)
	}
}

// socketPairOf makes a socket pair of family and closes it, and answers what the kernel said.
func socketPairOf(family int) string {
	fds, err := unix.Socketpair(family, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err == nil {
		_ = unix.Close(fds[0])
		_ = unix.Close(fds[1])
	}

	return errno(err)
}

// A SWITCHING PROCESS'S SOCKET PAIRS ARE AF_UNIX ALONE, since socketpair runs any family's setup;
// and THE SOCKET RULE HANDS ON THE CALL'S NUMBER, not an argument it loaded, to whatever rule
// follows: walked alone before a tail that answers which call it was handed.
func TestTheSocketRuleRefusesOtherPairsAndHandsOnTheCall(t *testing.T) {
	t.Parallel()

	eperm := unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	allow := uint32(unix.SECCOMP_RET_ALLOW)
	switching := seccompFilter(Credential{UID: engine.UID, GID: engine.GID, Switch: &browser})
	plain := seccompFilter(Credential{UID: engine.UID, GID: engine.GID})

	for name, c := range map[string]struct{ family, switching, plain uint32 }{
		"unix":  {unix.AF_UNIX, allow, allow},
		"vsock": {unix.AF_VSOCK, eperm, allow},
		"tipc":  {unix.AF_TIPC, eperm, allow},
		"inet":  {unix.AF_INET, eperm, allow},
	} {
		if got := walkFilter(t, switching, auditArch, unix.SYS_SOCKETPAIR, c.family, unix.SOCK_STREAM, 0); got != c.switching {
			t.Errorf("socketpair %s, switching: %#x, want %#x", name, got, c.switching)
		}

		if got := walkFilter(t, plain, auditArch, unix.SYS_SOCKETPAIR, c.family, unix.SOCK_STREAM, 0); got != c.plain {
			t.Errorf("socketpair %s, without a switch: %#x, want %#x", name, got, c.plain)
		}
	}

	const (
		socketTail = 0x50c
		pairTail   = 0x9a1
	)

	jeq := uint16(unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K)
	ret := uint16(unix.BPF_RET | unix.BPF_K)
	// THE CALL'S NUMBER LOADED FIRST, as the filter's own head leaves it.
	head := []unix.SockFilter{{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}}
	f := append(append(head, socketsAllowed()...),
		unix.SockFilter{Code: jeq, Jt: 0, Jf: 1, K: unix.SYS_SOCKET},
		unix.SockFilter{Code: ret, K: socketTail},
		unix.SockFilter{Code: jeq, Jt: 0, Jf: 1, K: unix.SYS_SOCKETPAIR},
		unix.SockFilter{Code: ret, K: pairTail},
		unix.SockFilter{Code: ret, K: allow})

	for _, c := range []struct{ family, typ, protocol uint32 }{
		{unix.AF_UNIX, unix.SOCK_STREAM, 0}, {unix.AF_INET, unix.SOCK_STREAM, 0}, {unix.AF_INET6, unix.SOCK_DGRAM, 0},
		{unix.AF_NETLINK, unix.SOCK_RAW, unix.NETLINK_ROUTE},
	} {
		if got := walkFilter(t, f, auditArch, unix.SYS_SOCKET, c.family, c.typ, c.protocol); got != socketTail {
			t.Errorf("socket(%d, %d, %d) handed on %#x, want the socket call's number", c.family, c.typ, c.protocol, got)
		}
	}

	if got := walkFilter(t, f, auditArch, unix.SYS_SOCKETPAIR, unix.AF_UNIX, unix.SOCK_STREAM, 0); got != pairTail {
		t.Errorf("socketpair(AF_UNIX) handed on %#x, want the socketpair call's number", got)
	}
}

// AN INHERITED DESCRIPTOR IS CLOSED AT THE NEXT EXEC once the sweep has run: one made without
// close-on-exec, as the agent's hand-off makes them, carries the flag after it, and standard
// error does not.
func TestCloseInheritedOnExecMarksEveryDescriptorAboveStandardError(t *testing.T) {
	var fds [2]int
	if err := unix.Pipe2(fds[:], 0); err != nil {
		t.Fatal(err)
	}

	defer func() { _ = unix.Close(fds[0]); _ = unix.Close(fds[1]) }()

	for _, fd := range fds {
		if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC != 0 {
			t.Fatalf("descriptor %d starts with flags %#x, %v", fd, flags, err)
		}
	}

	stderr, err := unix.FcntlInt(2, unix.F_GETFD, 0)
	if err != nil {
		t.Fatal(err)
	}

	if err := CloseInheritedOnExec(); err != nil {
		t.Fatal(err)
	}

	for _, fd := range fds {
		if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
			t.Errorf("descriptor %d after the sweep has flags %#x, %v", fd, flags, err)
		}
	}

	if after, err := unix.FcntlInt(2, unix.F_GETFD, 0); err != nil || after != stderr {
		t.Errorf("standard error's flags changed from %#x to %#x, %v", stderr, after, err)
	}
}

// sweepChild makes the test binary a process handed a descriptor at 3, as the agent hands the
// engine its listeners, which sweeps and reports fd 3's flags before and after.
const sweepChild = "BILLET_GUESTMICROVM_SWEEP_CHILD"

func sweepSelf() {
	before, err := unix.FcntlInt(3, unix.F_GETFD, 0)
	fmt.Println("before:", before&unix.FD_CLOEXEC, errno(err))
	fmt.Println("sweep:", errno(CloseInheritedOnExec()))

	after, err := unix.FcntlInt(3, unix.F_GETFD, 0)
	fmt.Println("after:", after&unix.FD_CLOEXEC, errno(err))
}

// THE FIRST DESCRIPTOR HANDED OVER IS SWEPT: a child given one at 3, as ExtraFiles places the
// agent's first listener, finds it inheritable before the sweep and close-on-exec after.
func TestTheFirstDescriptorHandedOverIsSwept(t *testing.T) {
	t.Parallel()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = r.Close(); _ = w.Close() }()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), self)
	cmd.Env = append(os.Environ(), sweepChild+"=1")
	cmd.ExtraFiles = []*os.File{w}

	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the child: %v\n%s", err, out)
	}

	want := fmt.Sprintf("before: 0 ok\nsweep: ok\nafter: %d ok", unix.FD_CLOEXEC)
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("%q, want %q", got, want)
	}
}
