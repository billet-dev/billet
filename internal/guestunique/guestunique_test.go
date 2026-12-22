package guestunique

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/guesthold"
)

// aGuest is a fork's guest under a directory of its own, as the reference image holds
// it at its hold: the golden's machine id, host keys of two types, hostname and Docker
// identity, and the units it runs, with every outside effect recorded in one sequence.
type aGuest struct {
	b *Barrier

	mu       sync.Mutex
	ran      []string
	bounds   map[string]time.Duration
	clock    time.Time
	setTo    []time.Time
	hostname string
	slept    time.Duration
	// keyTypes is what `ssh-keygen -t` makes, by its algorithm and type, and keygens how often it ran.
	keyTypes []string
	keygens  int
	// state is what `systemctl is-system-running --wait` prints, and stateErr its error.
	state    string
	stateErr error
	// appear is units that run once the clock is read, after the second mark, and
	// startedAt when systemd
	// says each was started, in microseconds since boot; during is units that run once
	// the barrier has judged what runs until each is stopped, unless endless.
	appear    []string
	startedAt map[string]uint64
	during    []string
	endless   bool
	judged    bool
	stepped   bool
	// sockets is each on-demand socket's state, stopped unless named, and jobsLeft how
	// many commands systemd's jobs go on for; a unit of during runs only once they end.
	sockets  map[string]string
	jobsLeft int
	// holdJobs keeps a job queued until a unit of during is stopped, as a oneshot's start
	// job lasts as long as it does; stopped is every golden unit stopped and not started
	// again, which runs no more.
	holdJobs bool
	stopped  map[string]bool
	// killed is every pid the barrier killed, and kill a test's own kill, if it has one.
	killed []int
	kill   func(pid int, same func() bool) error
	// pids is each unit's main process as systemd says it until its cgroup is killed, 1000 for a unit
	// not named, as every running service has one, and none for a unit named with 0; unnoticed is how many more times, once it is killed, systemd still says so;
	// never a unit it always says so of; and restartedAs the main process its own Restart= gave it
	// at once, once killed.
	pids        map[string]string
	unnoticed   map[string]int
	never       map[string]bool
	restartedAs map[string]string
	// activeAt is each unit's ActiveEnterTimestampMonotonic as systemd shows it, in microseconds, 0 for
	// a unit not named; batch is every unit a restart of more than one named, once one has run (#2293).
	activeAt map[string]uint64
	batch    []string
	// first is the first such restart's units.
	first []string
	// activeShort answers that read one start short, as a systemd that left a unit out would.
	activeShort bool
}

// markBatch records the units a restart of more than one named, after any before it, and answers false, so the restart
// itself is answered as it always is.
func (g *aGuest) markBatch(units []string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.batch == nil {
		g.first = slices.Clone(units)
	}

	g.batch = append(g.batch, units...)

	return false
}

// stat is a process's /proc stat with the start given, its name holding the ')' and
// spaces a real one may.
func stat(pid int, start uint64) string {
	return statWith(pid, start, 0x400040)
}

// statWith is a process's /proc stat with its start and flags.
func statWith(pid int, start, flags uint64) string {
	fields := []string{strconv.Itoa(pid), "(a) (b c)", "S"}
	for i := 4; i <= 52; i++ {
		fields = append(fields, "0")
	}

	fields[8] = strconv.FormatUint(flags, 10)
	fields[21] = strconv.FormatUint(start, 10)

	return strings.Join(fields, " ") + "\n"
}

// cgroup makes a cgroup of the guest's, and every one above it, each with its control
// files, as the kernel does.
func (g *aGuest) cgroup(t *testing.T, group string) {
	t.Helper()

	dir := g.b.path(cgroupRoot)

	for _, part := range append([]string{""}, strings.Split(group, "/")...) {
		dir = filepath.Join(dir, part)

		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		for control, content := range map[string]string{"cgroup.procs": "", "cgroup.kill": "",
			"cgroup.events": "populated 1\n"} {
			if _, err := os.Stat(filepath.Join(dir, control)); errors.Is(err, os.ErrNotExist) {
				if err := os.WriteFile(filepath.Join(dir, control), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// process puts a process with the start given in a cgroup of the guest's.
func (g *aGuest) process(t *testing.T, group string, pid int, start uint64) {
	t.Helper()

	dir := g.b.path(cgroupRoot + "/" + group)
	g.cgroup(t, group)

	procs, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	if err := errors.Join(
		os.WriteFile(filepath.Join(dir, "cgroup.procs"), append(procs, []byte(strconv.Itoa(pid)+"\n")...), 0o644),
		os.MkdirAll(g.b.path("/proc/"+strconv.Itoa(pid)), 0o755),
		os.WriteFile(g.b.path("/proc/"+strconv.Itoa(pid)+"/stat"), []byte(stat(pid, start)), 0o644),
	); err != nil {
		t.Fatal(err)
	}
}

const goldenMachineID = "c013a321eb004c4b8c75472e12f28d93"

// goldenUnits is what the reference image runs at its hold, as the cgroup walk finds
// it.
var goldenUnits = []string{"init.scope", "system.slice/billet-agent.service", "system.slice/cron.service",
	"system.slice/dbus.service", "system.slice/rsyslog.service", "system.slice/snapd.service",
	"system.slice/systemd-journald.service", "system.slice/systemd-networkd.service",
	"system.slice/systemd-timesyncd.service"}

func newGuest(t *testing.T) *aGuest {
	t.Helper()

	root := t.TempDir()

	for path, content := range map[string]string{
		"/etc/machine-id":                   goldenMachineID + "\n",
		"/etc/hostname":                     "billet-guest\n",
		"/etc/hosts":                        "127.0.0.1 localhost\n127.0.1.1 billet-guest billet-guest.local\n# billet-guest\n",
		"/etc/ssh/ssh_host_ed25519_key":     "ssh-ed25519 GOLDEN-ED",
		"/etc/ssh/ssh_host_ed25519_key.pub": "ssh-ed25519 GOLDEN-ED root@billet-guest",
		"/etc/ssh/ssh_host_ecdsa_key":       "ecdsa-sha2-nistp256 GOLDEN-EC",
		"/etc/ssh/ssh_host_ecdsa_key.pub":   "ecdsa-sha2-nistp256 GOLDEN-EC root@billet-guest",
		"/var/lib/docker/engine-id":         "d52c27d7-5785-4951-b241-bc877981adea",
		"/usr/sbin/sshd":                    "",
		"/proc/uptime":                      "1000.00 3900.00\n",
		"/etc/docker/daemon.json":           "{}",
	} {
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// EVERY UNIT'S CGROUP, which the barrier kills by writing its cgroup.kill, and the
	// root's, which holds a thread of the kernel's.
	for _, unit := range goldenUnits {
		for _, dir := range []string{filepath.Dir(filepath.Join(root, cgroupRoot, unit)), filepath.Join(root, cgroupRoot, unit)} {
			if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, "cgroup.kill"), nil, 0o644),
				os.WriteFile(filepath.Join(dir, "cgroup.procs"), nil, 0o644),
				os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 1\n"), 0o644)); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := errors.Join(
		os.WriteFile(filepath.Join(root, cgroupRoot, "cgroup.procs"), []byte("2\n"), 0o644),
		os.MkdirAll(filepath.Join(root, "proc", "2"), 0o755),
		os.WriteFile(filepath.Join(root, "proc", "2", "stat"), []byte(statWith(2, 0, kernelThread|0x8040)), 0o644),
	); err != nil {
		t.Fatal(err)
	}

	// THE REFERENCE IMAGE'S LAYOUT: D-Bus's machine id a link to /etc/machine-id, here
	// relative, so it stays under the test's root.
	if err := os.MkdirAll(filepath.Join(root, "var", "lib", "dbus"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("../../../etc/machine-id", filepath.Join(root, dbusMachineID)); err != nil {
		t.Fatal(err)
	}

	g := &aGuest{
		clock:    time.Unix(1_800_000_000, 0),
		hostname: "billet-guest",
		keyTypes: []string{"ecdsa-sha2-nistp256:ecdsa", "ssh-ed25519:ed25519"},
		state:    "running\n",
		bounds:   map[string]time.Duration{},
	}

	g.b = &Barrier{
		root:    root,
		heldSeq: 373,
		held:    true,
		settled: true,
		log: func() ([]Record, error) {
			return []Record{{Seq: 372, Message: "earlier"}, {Seq: 373, Message: "at the hold"},
				{Seq: 374, Message: reseedMessage}}, nil
		},
		// THE CLOCK IS READ ONLY ONCE THE SECOND MARK IS TAKEN (clockCurrent).
		now: func() time.Time {
			g.mu.Lock()
			defer g.mu.Unlock()

			g.stepped = true

			return g.clock
		},
		since: func(time.Time) time.Duration { return 0 },
		setClock: func(t time.Time) error {
			g.mu.Lock()
			defer g.mu.Unlock()

			g.ran = append(g.ran, "set the clock")
			g.setTo = append(g.setTo, t)
			g.clock = t

			return nil
		},
		hostname: func() (string, error) {
			g.mu.Lock()
			defer g.mu.Unlock()

			return g.hostname, nil
		},
		setHost: func(name string) error {
			g.mu.Lock()
			defer g.mu.Unlock()

			g.hostname = name

			return nil
		},
		random: bytes.NewReader(bytes.Repeat([]byte{0xa5, 0x3c, 0x17, 0x99}, 64)),
		output: g.output,
		running: func(context.Context) ([]string, error) {
			g.mu.Lock()
			defer g.mu.Unlock()

			if !g.judged {
				g.judged = true

				return slices.Clone(goldenUnits), nil
			}

			now := slices.DeleteFunc(slices.Clone(goldenUnits), func(p string) bool { return g.stopped[filepath.Base(p)] })
			if g.jobsLeft == 0 {
				now = append(now, g.during...)
			}

			if g.stepped {
				now = append(now, g.appear...)
			}

			return now, nil
		},
		// A KILLED PROCESS IS GONE: its stat is removed, as the kernel's is.
		kill: func(pid int, same func() bool) error {
			if !same() {
				return nil
			}

			g.killed = append(g.killed, pid)

			return os.Remove(g.b.path("/proc/" + strconv.Itoa(pid) + "/stat"))
		},
		// A SLEEP PASSES ON THE GUEST'S UPTIME, as it does in a guest.
		sleep: func(d time.Duration) {
			g.slept += d

			if err := g.advance(d); err != nil {
				t.Error(err)
			}
		},
		logger: slog.New(slog.DiscardHandler),
	}

	return g
}

// output is the guest's commands: `ssh-keygen -t` makes a key pair of the type asked where keyTypes
// names it, new every time as the real one's are; `ssh-keygen -y` derives a public key
// from a private one, which here holds it; and the boot's state is what the test set.
func (g *aGuest) output(_ context.Context, bound time.Duration, name string, args ...string) (string, error) {
	line := strings.Join(append([]string{name}, args...), " ")

	g.mu.Lock()
	g.ran = append(g.ran, line)
	g.bounds[line] = bound
	jobs := g.jobsLeft
	g.jobsLeft = max(0, g.jobsLeft-1)
	g.mu.Unlock()

	switch {
	case name == "ssh-keygen" && args[0] == "-q":
		g.keygens++

		kind, private := args[4], args[6]

		for _, kt := range g.keyTypes {
			algorithm, short, _ := strings.Cut(kt, ":")
			if short != kind {
				continue
			}

			key := fmt.Sprintf("%s FORK-%s-%d", algorithm, short, g.keygens)

			if err := os.WriteFile(private, []byte(key), 0o600); err != nil {
				return "", err
			}

			if err := os.WriteFile(private+".pub", []byte(key+" root@fork"), 0o644); err != nil {
				return "", err
			}
		}

		return "", nil
	case name == "ssh-keygen" && args[0] == "-y":
		raw, err := os.ReadFile(args[2])
		if err != nil {
			return "", err
		}

		return string(raw) + "\n", nil
	case line == "systemctl is-system-running --wait":
		return g.state, g.stateErr
	case name == "systemctl" && args[0] == "show" && args[1] == "--property=ControlGroup":
		unit := args[len(args)-1]

		g.mu.Lock()
		defer g.mu.Unlock()

		for _, p := range slices.Concat(g.appear, g.during) {
			if filepath.Base(p) == unit {
				return "/" + p + "\n", nil
			}
		}

		return "/system.slice/" + unit + "\n", nil
	case line == "systemctl show --property=ExecStart --value docker.service":
		return "{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd -H fd:// " +
			"--containerd=/run/containerd/containerd.sock ; ignore_errors=no }\n", nil
	case line == "systemctl show --property=ExecStart --value ssh.service":
		return "{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D $SSHD_OPTS ; ignore_errors=no }\n", nil
	case line == "systemctl show --property=EnvironmentFiles --value ssh.service":
		return "/etc/default/ssh (ignore_errors=yes)\n", nil
	case name == "systemctl" && args[0] == "show" && args[1] == "--property=ActiveState":
		g.mu.Lock()
		defer g.mu.Unlock()

		if state, ok := g.sockets[args[3]]; ok {
			return state + "\n", nil
		}

		return "inactive\n", nil
	case name == "systemctl" && len(args) == 2 && strings.HasSuffix(args[1], ".socket") &&
		(args[0] == "stop" || args[0] == "start"):
		g.mu.Lock()
		defer g.mu.Unlock()

		if g.sockets == nil {
			g.sockets = map[string]string{}
		}

		g.sockets[args[1]] = map[string]string{"stop": "inactive", "start": "active"}[args[0]]
	case line == "systemctl show --property=Accept --property=Triggers ssh.socket":
		return "Accept=no\nTriggers=ssh.service\n", nil
	case name == "systemctl" && len(args) > 6 && args[0] == "show" && args[1] == "--property=Id" &&
		args[2] == "--property=After" && args[3] == "--property=KillMode" && args[4] == "--property=SendSIGKILL" &&
		args[5] == "--property=FinalKillSignal" && len(args) > 7 && args[6] == "--property=Requisite":
		// EVERY UNIT ASKED, BY NAME, with its After= as unitsAfter gives it and its KillMode as
		// unitsKillMode does.
		blocks := make([]string, 0, len(args)-7)
		for _, unit := range args[7:] {
			after, ok := unitsAfter[unit]
			if !ok {
				after = "sysinit.target system.slice"
			}

			mode, ok := unitsKillMode[unit]
			if !ok {
				mode = "control-group"
			}

			blocks = append(blocks, "Id="+unit+"\nAfter="+after+"\nKillMode="+mode+"\nSendSIGKILL=yes\nFinalKillSignal=9\nRequisite=\n")
		}

		return strings.Join(blocks, "\n"), nil
	case name == "systemctl" && len(args) > 8 && args[0] == "show" && args[1] == "--property=Id":
		// EVERY UNIT ASKED, every property empty, as systemd answers a unit with no files
		// of its own.
		blocks := make([]string, 0, len(args)-8)
		for _, unit := range args[8:] {
			blocks = append(blocks, "Id="+unit+"\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\n"+
				"TemporaryFileSystem=\nMountImages=\n")
		}

		return strings.Join(blocks, "\n"), nil
	case line == "systemctl list-jobs --no-legend --no-pager":
		g.mu.Lock()
		held := g.holdJobs
		g.mu.Unlock()

		if jobs > 0 || held {
			return "7 systemd-networkd-wait-online.service start running\n", nil
		}
	case name == "systemctl" && len(args) == 3 && args[0] == "stop" && args[1] == "--no-block":
		g.mu.Lock()
		if slices.ContainsFunc(g.during, func(p string) bool { return filepath.Base(p) == args[2] }) {
			g.holdJobs = false
		}
		g.mu.Unlock()
	case line == "/usr/sbin/sshd -T":
		// THE KEYS IT WOULD LOAD, its defaults, each named whether or not its file is there, as the
		// real one names them.
		var shown strings.Builder

		for _, kind := range []string{"rsa", "ecdsa", "ed25519"} {
			shown.WriteString("hostkey /etc/ssh/ssh_host_" + kind + "_key\n")
		}

		return "port 22\n" + shown.String(), nil
	case line == "systemctl show --property=TriggeredBy --value snapd.service":
		return "snapd.socket\n", nil
	case name == "systemctl" && len(args) > 3 && args[0] == "show" && args[1] == "--property=MainPID" &&
		args[2] == "--value":
		// EACH UNIT'S MAIN PROCESS AS SYSTEMD HAS SEEN IT: its own until its cgroup is killed and for as
		// long as systemd goes on saying so after, then 0, or the one its Restart= gave it; one value a
		// unit, a blank line between units, as systemd 255 prints them.
		g.mu.Lock()
		defer g.mu.Unlock()

		values := make([]string, 0, len(args)-3)
		for _, unit := range args[3:] {
			pid, ok := g.pids[unit]
			if !ok {
				pid = "1000"
			}

			if pid == "0" {
				values = append(values, "0")

				continue
			}

			// NO FILE IS NO KILL: a unit whose cgroup the guest never made was never killed.
			killed, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/" + unit + "/cgroup.kill"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}

			switch {
			case string(killed) != "1", g.never[unit]:
				values = append(values, pid)
			case g.unnoticed[unit] > 0:
				g.unnoticed[unit]--
				values = append(values, pid)
			case g.restartedAs[unit] != "":
				values = append(values, g.restartedAs[unit])
			default:
				values = append(values, "0")
			}
		}

		return strings.Join(values, "\n\n") + "\n", nil
	case name == "systemctl" && len(args) > 3 && args[0] == "show" &&
		args[1] == "--property=ActiveEnterTimestampMonotonic" && args[2] == "--value":
		g.mu.Lock()
		defer g.mu.Unlock()

		values := make([]string, 0, len(args)-3)
		for _, unit := range args[3:] {
			values = append(values, strconv.FormatUint(g.activeAt[unit], 10))
		}

		if g.activeShort {
			values = values[:len(values)-1]
		}

		return strings.Join(values, "\n\n") + "\n", nil
	case name == "systemctl" && args[0] == "show" && args[1] == "--property=InactiveExitTimestampMonotonic":
		g.mu.Lock()
		defer g.mu.Unlock()

		return strconv.FormatUint(g.startedAt[args[3]], 10) + "\n", nil
	case name == "systemctl" && args[0] == "restart" && len(args) > 2 && g.markBatch(args[1:]):
		return "", nil
	case name == "systemctl" && args[0] == "restart":
		// EVERY UNIT A RESTART NAMES IS KILLED WHOLE BEFORE IT STARTS AGAIN, where it holds anything.
		for _, unit := range args[1:] {
			dir := g.b.path(cgroupRoot + "/system.slice/" + unit)
			killed, kerr := os.ReadFile(filepath.Join(dir, "cgroup.kill"))
			events, eerr := os.ReadFile(filepath.Join(dir, "cgroup.events"))

			if kerr == nil && eerr == nil && strings.Contains(string(events), "populated 1") && string(killed) != "1" {
				return "", fmt.Errorf("%s restarted before it was killed", unit)
			}
		}
	case name == "busctl":
		id, err := os.ReadFile(g.b.path("/etc/machine-id"))

		return `s "` + strings.TrimSpace(string(id)) + `"` + "\n", err
	case name == "systemctl" && args[0] == "stop" && len(args) == 2:
		g.mu.Lock()
		if !g.endless {
			g.during = slices.DeleteFunc(g.during, func(p string) bool { return filepath.Base(p) == args[1] })
		}

		if g.stopped == nil {
			g.stopped = map[string]bool{}
		}

		g.stopped[args[1]] = true
		g.mu.Unlock()

		// THE WAITED STOP IS WHAT HANGS on the golden's work, so the kill comes first.
		killed, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/" + args[1] + "/cgroup.kill"))
		if err == nil && string(killed) != "1" {
			return "", errors.New("the stop was waited for before the kill")
		}
	}

	return "", nil
}

func (g *aGuest) read(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(g.b.path(path))
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

// remake makes `ssh-keygen -t` write the key given for the type asked, commented with the fork's
// hostname, and nothing for a type keys does not name.
func (g *aGuest) remake(t *testing.T, keys map[string]string) {
	t.Helper()

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		if name != "ssh-keygen" || args[0] != "-q" {
			return output(ctx, bound, name, args...)
		}

		key, ok := keys[args[4]]
		if !ok {
			return "", nil
		}

		private := args[6]
		if err := errors.Join(os.WriteFile(private, []byte(key), 0o600),
			os.WriteFile(private+".pub", []byte(key+" root@"+g.hostname), 0o644)); err != nil {
			return "", err
		}

		return "", nil
	}
}

// advance moves the guest's uptime on by d.
func (g *aGuest) advance(d time.Duration) error {
	raw, err := os.ReadFile(g.b.path("/proc/uptime"))
	if err != nil {
		return err
	}

	first, rest, _ := strings.Cut(strings.TrimSpace(string(raw)), " ")
	whole, frac, _ := strings.Cut(first, ".")

	seconds, serr := strconv.ParseUint(whole, 10, 64)
	hundredths, herr := strconv.ParseUint(frac, 10, 64)

	if err := errors.Join(serr, herr); err != nil {
		return err
	}

	ticks := seconds*clockTicks + hundredths + uint64(d/tick)

	return os.WriteFile(g.b.path("/proc/uptime"),
		[]byte(fmt.Sprintf("%d.%02d %s\n", ticks/clockTicks, ticks%clockTicks, rest)), 0o644)
}

// prove runs the barrier against a node whose time is the guest's own.
func (g *aGuest) prove(t *testing.T) string {
	t.Helper()

	_, refusal := g.b.Prove(t.Context(), g.clock, time.Now())

	return refusal
}

func (g *aGuest) assertUntouched(t *testing.T, what string) {
	t.Helper()

	if got := strings.TrimSpace(g.read(t, "/etc/machine-id")); got != goldenMachineID {
		t.Errorf("%s: a refused fork's machine id was changed", what)
	}

	if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
		t.Errorf("%s: a refused fork was marked unique", what)
	}
}

// A FORK THAT PASSES IS ITS OWN: a new machine id wherever it is read, host keys of
// every type it held, each a whole pair, a hostname, a Docker identity, each differing
// from the golden's; then the clock; then every unit but the agent started again, the
// bus first and systemd re-executed next; and the marker last.
func TestAForkThatPassesHoldsNothingOfItsGoldens(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	before, err := g.b.identity()
	if err != nil {
		t.Fatal(err)
	}

	host := g.clock.Add(34 * time.Second)

	id, refusal := g.b.Prove(t.Context(), host, time.Now())
	if refusal != "" {
		t.Fatalf("Prove refused: %s", refusal)
	}

	for what, pair := range map[string][2]string{
		"machine id": {before.MachineID, id.MachineID}, "host keys": {before.HostKeys, id.HostKeys},
		"hostname": {before.Hostname, id.Hostname}, "Docker identity": {before.Docker, id.Docker},
	} {
		if pair[0] == pair[1] {
			t.Errorf("the %s is still the golden's", what)
		}
	}

	machineID := strings.TrimSpace(g.read(t, "/etc/machine-id"))
	if machineID == goldenMachineID || len(machineID) != 32 {
		t.Errorf("the machine id is %q", machineID)
	}

	if got := strings.TrimSpace(g.read(t, dbusMachineID)); got != machineID {
		t.Errorf("D-Bus reads the machine id %q, want %q", got, machineID)
	}

	want := "billet-" + machineID[:12]
	if g.hostname != want || strings.TrimSpace(g.read(t, "/etc/hostname")) != want {
		t.Errorf("the hostname is %q, /etc/hostname %q; want %s", g.hostname, g.read(t, "/etc/hostname"), want)
	}

	if hosts, wantHosts := g.read(t, "/etc/hosts"),
		"127.0.0.1 localhost\n127.0.1.1 "+want+" billet-guest.local\n# billet-guest\n"; hosts != wantHosts {
		t.Errorf("/etc/hosts is %q, want %q: the old name replaced, every other name and comment kept", hosts,
			wantHosts)
	}

	if engine := g.read(t, "/var/lib/docker/engine-id"); engine == "d52c27d7-5785-4951-b241-bc877981adea" ||
		len(engine) != 36 || engine[14] != '4' {
		t.Errorf("Docker's engine id is %q, want a fresh version 4 UUID", engine)
	}

	for _, short := range []string{"ed25519", "ecdsa"} {
		if private := g.read(t, "/etc/ssh/ssh_host_"+short+"_key"); strings.Contains(private, "GOLDEN") {
			t.Errorf("the golden's private %s host key is still there", short)
		}
	}

	keygen := func(short string) string { return "ssh-keygen -y -f " + g.b.path("/etc/ssh/ssh_host_"+short+"_key") }
	generate := func(short string) string {
		return "ssh-keygen -q -N  -t " + short + " -f " + g.b.path("/etc/ssh/ssh_host_"+short+"_key")
	}
	show := func(unit string) string { return "systemctl show --property=ControlGroup --value " + unit }
	mainPIDs := func(units ...string) string {
		return "systemctl show --property=MainPID --value " + strings.Join(units, " ")
	}
	again := func(unit string) []string {
		return []string{show(unit), mainPIDs(unit), mainPIDs(unit), "systemctl restart " + unit,
			"systemctl is-active --quiet " + unit}
	}
	// EVERY UNIT KILLED BEFORE ANY STARTS AGAIN (#1063): every cgroup read, the main processes read
	// before the kills and once more as systemd notices them, then every one's failed state reset.
	quiesce := func(units ...string) []string {
		var ran []string
		for _, unit := range units {
			ran = append(ran, show(unit))
		}

		return append(ran, mainPIDs(units...), mainPIDs(units...), "systemctl reset-failed "+strings.Join(units, " "))
	}
	restarted := func(units ...string) []string {
		ran := []string{"systemctl restart " + strings.Join(units, " ")}
		for _, unit := range units {
			ran = append(ran, "systemctl is-active --quiet "+unit)
		}

		return ran
	}

	// IN THIS ORDER: the SSH server's and Docker engine's units judged, the golden's keys
	// read, the new ones made and proved; every service started again, the bus and systemd
	// first, then every other killed whole before any starts again, and snapd ended; then the clock; every one still
	// running, each on its own; the layouts, the keys the SSH server would load,
	// systemd's machine id and the keys proved again.
	busctl := "busctl call org.freedesktop.systemd1 /org/freedesktop/systemd1 org.freedesktop.DBus.Peer GetMachineId"
	execStart := func(unit string) string { return "systemctl show --property=ExecStart --value " + unit }
	active := func(unit string) string { return "systemctl is-active --quiet " + unit }

	files := func(unit string) string {
		return "systemctl show --property=RootDirectory --property=RootImage --property=BindPaths " +
			"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages --value " + unit
	}
	sshUnit := func(unit string) []string {
		return []string{execStart(unit), "systemctl show --property=Environment --property=PassEnvironment --value " + unit,
			files(unit), "systemctl show --property=EnvironmentFiles --value " + unit}
	}
	layouts := slices.Concat(sshUnit("ssh.service"), sshUnit("sshd.service"),
		[]string{"systemctl show-environment", "/usr/sbin/sshd -T", "systemctl show --property=Accept --property=Triggers ssh.socket",
			execStart("docker.service"), files("docker.service")})

	wantRan := slices.Concat(
		layouts,
		[]string{keygen("ecdsa"), keygen("ed25519"), generate("ecdsa"), generate("ed25519"), keygen("ecdsa"), keygen("ed25519")},
		again("dbus.service"),
		[]string{"systemctl daemon-reexec", busctl},
		// SNAPD ENDED FIRST, by end's own order; then the order of the units restarted together read, before
		// any is killed.
		[]string{"systemctl stop --no-block snapd.service", show("snapd.service"), "systemctl stop snapd.service",
			"systemctl reset-failed snapd.service"},
		// CRON AFTER JOURNALD, as its After= says, the rest as found; cron, whose KillMode leaves its
		// children, restarted alone at its place between the two runs restarted together.
		[]string{"systemctl show --property=Id --property=After --property=KillMode --property=SendSIGKILL --property=FinalKillSignal --property=Requisite cron.service rsyslog.service " +
			"systemd-journald.service systemd-networkd.service systemd-timesyncd.service"},
		quiesce("cron.service", "rsyslog.service", "systemd-journald.service", "systemd-networkd.service",
			"systemd-timesyncd.service"),
		restarted("rsyslog.service", "systemd-journald.service"),
		// CRON, RESTARTED ALONE, ASKED AT ITS PLACE whether anything started it since its kill: nothing did.
		[]string{mainPIDs("cron.service")},
		restarted("cron.service"),
		restarted("systemd-networkd.service", "systemd-timesyncd.service"),
		[]string{"systemctl list-jobs --no-legend --no-pager",
			"systemctl show --property=Id --property=RootDirectory --property=RootImage --property=BindPaths " +
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages cron.service " +
				"dbus.service rsyslog.service snapd.service systemd-journald.service systemd-networkd.service " +
				"systemd-timesyncd.service"},
		[]string{"set the clock", active("cron.service"), active("dbus.service"), active("rsyslog.service"),
			active("systemd-journald.service"), active("systemd-networkd.service"), active("systemd-timesyncd.service")},
		layouts,
		[]string{"/usr/sbin/sshd -T", busctl, keygen("ecdsa"), keygen("ed25519"),
			"systemctl show --property=ActiveState --value podman.socket",
			"systemctl show --property=ActiveState --value snapd.socket"},
	)
	if !slices.Equal(g.ran, wantRan) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(g.ran, "\n"), strings.Join(wantRan, "\n"))
	}

	// THE UNITS RESTARTED TOGETHER GIVEN AS LONG AS EACH ALONE WAS, one after another.
	for _, batch := range []string{"systemctl restart rsyslog.service systemd-journald.service",
		"systemctl restart systemd-networkd.service systemd-timesyncd.service"} {
		if bound := g.bounds[batch]; bound != 2*commandBound {
			t.Errorf("%q was bounded by %s, want %s", batch, bound, 2*commandBound)
		}
	}

	for _, unit := range []string{"cron.service", "dbus.service", "rsyslog.service", "snapd.service",
		"systemd-journald.service", "systemd-networkd.service", "systemd-timesyncd.service"} {
		if killed := g.read(t, cgroupRoot+"/system.slice/"+unit+"/cgroup.kill"); killed != "1" {
			t.Errorf("%s's cgroup.kill holds %q, want it written, every process in it killed", unit, killed)
		}
	}

	if marker := g.read(t, MarkerPath); marker != id.String()+"\n" {
		t.Errorf("the marker holds %q, want the identity", marker)
	}
}

// WHAT ELSE THE IDENTITY IS READ FROM IS PROVED, or refused: Docker's older key goes
// whether or not there is a root for the engine; D-Bus's link to the machine id must
// lead to it, not only name it; and a machine id that is not a regular file is never
// read, so it cannot hold the barrier.
func TestWhatElseTheIdentityIsReadFromIsProved(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := errors.Join(os.RemoveAll(g.b.path("/var/lib/docker")),
		os.WriteFile(g.b.path("/etc/docker/key.json"), []byte("{}"), 0o600)); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if _, err := os.Stat(g.b.path("/etc/docker/key.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Docker's older key with no engine root: %v, want it gone", err)
	}

	g = newGuest(t)

	// D-BUS'S DIRECTORY A LINK ELSEWHERE, so its relative link names /etc/machine-id and
	// leads to another file.
	elsewhere := g.b.path("/srv/a/b/c")
	if err := errors.Join(
		os.MkdirAll(elsewhere, 0o755),
		os.MkdirAll(g.b.path("/srv/etc"), 0o755),
		os.WriteFile(g.b.path("/srv/etc/machine-id"), []byte(goldenMachineID+"\n"), 0o444),
		os.Symlink("../../../etc/machine-id", filepath.Join(elsewhere, "machine-id")),
		os.RemoveAll(g.b.path("/var/lib/dbus")),
		os.Symlink(elsewhere, g.b.path("/var/lib/dbus")),
	); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
		t.Errorf("D-Bus's link leading elsewhere: Prove = %q, want %q", refusal, guesthold.RefusedIdentity)
	}

	g = newGuest(t)

	if err := errors.Join(os.Remove(g.b.path("/etc/machine-id")),
		syscall.Mkfifo(g.b.path("/etc/machine-id"), 0o644)); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
		t.Errorf("a machine id that is a FIFO: Prove = %q, want %q", refusal, guesthold.RefusedIdentity)
	}
}

// WHAT CHANGED WHILE THE BARRIER RAN IS JUDGED BEFORE THE MARKER: a device key snapd
// made meanwhile, and a barrier past its bound, pass nothing.
func TestWhatChangedWhileTheBarrierRanIsJudged(t *testing.T) {
	t.Parallel()

	for name, during := range map[string]func(g *aGuest, cancel context.CancelFunc){
		"a device key made": func(g *aGuest, _ context.CancelFunc) {
			if err := errors.Join(os.MkdirAll(g.b.path(snapdKeys), 0o700),
				os.WriteFile(g.b.path(snapdKeys+"/device-key"), []byte("key"), 0o600)); err != nil {
				t.Error(err)
			}
		},
		"the bound passed": func(_ *aGuest, cancel context.CancelFunc) { cancel() },
	} {
		g := newGuest(t)
		ctx, cancel := context.WithCancel(t.Context())

		output := g.b.output
		g.b.output = func(c context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if restarts(cmd, args, "cron.service") {
				during(g, cancel)
			}

			return output(c, bound, cmd, args...)
		}

		if _, refusal := g.b.Prove(ctx, g.clock, time.Now()); refusal == "" {
			t.Errorf("%s while the barrier ran: Prove passed", name)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s while the barrier ran: the fork was marked unique", name)
		}

		cancel()
	}
}

// THE BARRIER SEES THE GUEST OR REFUSES: a view of the cgroups that shows neither
// systemd nor the agent says nothing of what runs, and a hold that read no record of
// the kernel's makes a golden no fork of which could be released.
func TestTheBarrierSeesTheGuestOrRefuses(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.b.running = func(context.Context) ([]string, error) { return nil, nil }

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Errorf("an empty view: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("an empty view: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	g = newGuest(t)
	g.b.held = false

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedReseed {
		t.Errorf("a hold that read no record: Unfit = %q, want %q", why, guesthold.RefusedReseed)
	}

	// A HIERARCHY THAT IS READ, then one cgroup in it that says neither 0 nor 1.
	g = newGuest(t)

	events := g.b.path(cgroupRoot + "/init.scope/cgroup.events")
	if err := os.WriteFile(events, []byte("populated 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if units, err := Units(t.Context(), g.b.root); err != nil || !slices.Contains(units, systemdScope) {
		t.Fatalf("a hierarchy that says what it holds: Units = %v, %v", units, err)
	}

	if err := os.WriteFile(events, []byte("populated maybe\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if units, err := Units(t.Context(), g.b.root); err == nil {
		t.Errorf("a cgroup that says neither 0 nor 1: Units = %v, want it refused", units)
	}
}

// UPTIME IS COUNTED IN EXACT HUNDREDTHS, as the kernel writes it, never through a float
// that puts 256.03 at 25602.
func TestUptimeIsCountedInExactHundredths(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	for raw, want := range map[string]uint64{"256.03 1.00\n": 25603, "1000.00 3900.00\n": 100000, "0.29 0.01\n": 29} {
		if err := os.WriteFile(g.b.path("/proc/uptime"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}

		if got, err := g.b.uptimeTicks(); err != nil || got != want {
			t.Errorf("uptime %q = %d, %v; want %d", raw, got, err, want)
		}
	}

	for _, raw := range []string{"256.3 1.00\n", "256 1.00\n", "x.03 1\n"} {
		if err := os.WriteFile(g.b.path("/proc/uptime"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}

		if got, err := g.b.uptimeTicks(); err == nil {
			t.Errorf("uptime %q = %d, want it refused", raw, got)
		}
	}
}

// WHAT STARTED WHILE THE BUS AND SYSTEMD WERE STILL THE GOLDEN'S IS REFUSED: a unit a
// timer started between the mark and the bus's and systemd's start, outside the units
// started again, was told the golden's; one started after them is the fork's.
func TestWhatStartedBeforeTheBusWasTheForksIsRefused(t *testing.T) {
	t.Parallel()

	// SYSTEMD'S RE-EXECUTION TAKES FIVE TICKS; a process started during it, and one
	// started as the units after the clock start again.
	for name, c := range map[string]struct {
		at   string
		back uint64
		want string
	}{
		"while systemd re-executed":  {"systemctl daemon-reexec", 2, guesthold.RefusedServices},
		"while the services started": {restartsCron, 0, guesthold.RefusedServices},
		"after the second mark":      {"set the clock", 0, ""},
	} {
		g := newGuest(t)

		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			line := strings.Join(append([]string{cmd}, args...), " ")

			if line == "systemctl daemon-reexec" {
				if err := g.advance(5 * tick); err != nil {
					return "", err
				}
			}

			if line == c.at || c.at == restartsCron && restarts(cmd, args, "cron.service") {
				now, err := g.b.uptimeTicks()
				if err != nil {
					return "", err
				}

				g.process(t, "system.slice/apt-daily.service", 980, now-c.back)
			}

			return output(ctx, bound, cmd, args...)
		}

		// THE CLOCK'S STEP, after the second mark, fires a timer.
		setClock := g.b.setClock
		g.b.setClock = func(to time.Time) error {
			if c.at == "set the clock" {
				now, err := g.b.uptimeTicks()
				if err != nil {
					return err
				}

				g.process(t, "system.slice/apt-daily.service", 980, now)
			}

			return setClock(to)
		}

		if _, refusal := g.b.Prove(t.Context(), g.clock.Add(time.Minute), time.Now()); refusal != c.want {
			t.Errorf("a unit a timer started %s: Prove = %q, want %q", name, refusal, c.want)
		}
	}
}

// A UNIT THAT CAME WHILE THE BARRIER RAN IS THE FORK'S ONLY IF SYSTEMD SAYS IT CAME
// AFTER THE BUS AND SYSTEMD WERE: one started before, whose process may have left only
// a child, one systemd cannot date, and a cgroup no unit names, are refused.
func TestAUnitThatCameWhileTheBarrierRanIsDated(t *testing.T) {
	t.Parallel()

	// THE SECOND MARK IS 100001 TICKS, 1000.01 s: started after it, 1000.5 s.
	for name, c := range map[string]struct {
		unit    string
		started uint64
		want    string
	}{
		"after the bus and systemd": {"system.slice/apt-daily.service", 1_000_500_000, ""},
		"before them":               {"system.slice/apt-daily.service", 1_000_000_000, guesthold.RefusedServices},
		"when systemd cannot say":   {"system.slice/apt-daily.service", 0, guesthold.RefusedServices},
		"in a cgroup no unit names": {"a-container", 1_000_500_000, guesthold.RefusedServices},
		"a scope":                   {"user.slice/user-1000.slice/session-9.scope", 1_000_500_000, guesthold.RefusedServices},
		// THE SECOND MARK'S OWN TICK, 1000.01 s to 1000.02 s: in it is not after it.
		"in the second mark's tick": {"system.slice/apt-daily.service", 1_000_015_000, guesthold.RefusedServices},
	} {
		g := newGuest(t)
		g.appear = []string{c.unit}
		g.startedAt = map[string]uint64{filepath.Base(c.unit): c.started}

		if refusal := g.prove(t); refusal != c.want {
			t.Errorf("a unit that came %s: Prove = %q, want %q", name, refusal, c.want)
		}
	}

	// ONE WITH FILES OF ITS OWN sees an identity the barrier did not make.
	g := newGuest(t)
	g.appear = []string{"system.slice/apt-daily.service"}
	g.startedAt = map[string]uint64{"apt-daily.service": 1_000_500_000}

	own := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if len(args) > 8 && args[1] == "--property=Id" && args[8] == "apt-daily.service" {
			return "Id=apt-daily.service\nRootDirectory=\nRootImage=\nBindPaths=/srv/id:/etc/machine-id\n" +
				"BindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n", nil
		}

		return own(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a unit that came with files of its own: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	// ONE SYSTEMD PLACES ELSEWHERE is not the unit the barrier found.
	g = newGuest(t)
	g.appear = []string{"system.slice/apt-daily.service"}
	g.startedAt = map[string]uint64{"apt-daily.service": 1_000_500_000}

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl show --property=ControlGroup --value apt-daily.service" {
			return "/other.slice/apt-daily.service\n", nil
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a unit that came whose cgroup systemd places elsewhere: Prove = %q, want %q", refusal,
			guesthold.RefusedServices)
	}
}

// WHAT SYSTEMD STARTED WHILE THE SERVICES STARTED AGAIN IS ENDED WHOLE before the
// second mark, round by round: it started before every service was the fork's. One the
// barrier does not know, a scope, a cgroup no unit names and units that keep coming are
// refused.
func TestWhatCameWhileTheServicesStartedIsEnded(t *testing.T) {
	t.Parallel()

	const came = "system.slice/systemd-networkd-wait-online.service"

	g := newGuest(t)
	g.during = []string{came}
	g.cgroup(t, came)

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a fork whose networkd brought its wait-online back: Prove refused %q", refusal)
	}

	ended := slices.Index(g.ran, "systemctl stop --no-block systemd-networkd-wait-online.service")
	last := slices.IndexFunc(g.ran, func(line string) bool { return restartsLine(line, "systemd-timesyncd.service") })

	if ended < 0 || last < 0 || ended < last ||
		!slices.Contains(g.ran, "systemctl reset-failed systemd-networkd-wait-online.service") {
		t.Errorf("the barrier ran %v, want what came ended after the last restart", g.ran)
	}

	if killed, err := os.ReadFile(g.b.path(cgroupRoot + "/" + came + "/cgroup.kill")); err != nil || string(killed) != "1" {
		t.Errorf("what came was not killed whole: cgroup.kill holds %q (%v)", killed, err)
	}

	// A ONESHOT THAT CAME, ITS START JOB LASTING AS LONG AS IT DOES, is ended while the
	// job runs rather than waited for.
	g = newGuest(t)
	g.during = []string{came}
	g.holdJobs = true

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a oneshot that came, its job running: Prove refused %q", refusal)
	}

	if !slices.Contains(g.ran, "systemctl stop --no-block systemd-networkd-wait-online.service") {
		t.Errorf("a oneshot that came, its job running, was not ended: the barrier ran %v", g.ran)
	}

	// A UNIT THE BARRIER ENDED THAT A LATER RESTART BRINGS BACK is ended again.
	g = newGuest(t)

	again := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if restarts(cmd, args, "systemd-timesyncd.service") {
			g.mu.Lock()
			delete(g.stopped, "snapd.service")
			g.mu.Unlock()
		}

		return again(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a fork whose ended snapd came back: Prove refused %q", refusal)
	}

	ends := 0

	for _, line := range g.ran {
		if line == "systemctl stop --no-block snapd.service" {
			ends++
		}
	}

	if ends != 2 {
		t.Errorf("an ended unit that came back was ended %d times, want 2", ends)
	}

	// A SERVICE THE BARRIER DOES NOT KNOW, a timer's, is ended as any other.
	g = newGuest(t)
	g.during = []string{"system.slice/podman-auto-update.service"}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a timer's service that came: Prove refused %q", refusal)
	}

	if !slices.Contains(g.ran, "systemctl stop --no-block podman-auto-update.service") {
		t.Errorf("a timer's service that came was not ended: the barrier ran %v", g.ran)
	}

	for name, unit := range map[string]string{
		"a scope":                    "user.slice/user-1000.slice/session-9.scope",
		"a cgroup no unit names":     "a-container",
		"a scope in system.slice":    "system.slice/run-r1.scope",
		"a service in another slice": "system.slice/system-getty.slice/getty@tty1.service",
	} {
		g := newGuest(t)
		g.during = []string{unit}

		if refusal := g.prove(t); refusal != guesthold.RefusedServices {
			t.Errorf("%s came while the services started again: Prove = %q, want %q", name, refusal,
				guesthold.RefusedServices)
		}

		if slices.ContainsFunc(g.ran, func(line string) bool {
			return strings.HasPrefix(line, "systemctl stop --no-block "+filepath.Base(unit))
		}) {
			t.Errorf("%s was ended rather than refused", name)
		}
	}

	// A UNIT SYSTEMD STARTS WITH A JOB IT GOES ON WITH after the restart that asked for it
	// returned is waited for, and ended.
	g = newGuest(t)
	g.during = []string{came}

	var (
		proved  bool
		pending = -1
		empty   = -1
	)

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		line := strings.Join(append([]string{cmd}, args...), " ")

		// THE LAST COMMAND OF THE RESTART, its last unit's proof: the job runs on past it.
		if line == "systemctl is-active --quiet systemd-timesyncd.service" && !proved {
			proved = true

			g.mu.Lock()
			g.jobsLeft = 2
			g.mu.Unlock()
		}

		answer, err := output(ctx, bound, cmd, args...)
		if line == "systemctl list-jobs --no-legend --no-pager" {
			g.mu.Lock()
			switch {
			case answer != "" && pending < 0:
				pending = len(g.ran)
			case answer == "" && pending >= 0 && empty < 0:
				empty = len(g.ran)
			}
			g.mu.Unlock()
		}

		return answer, err
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a unit whose job ran on past its restart: Prove refused %q", refusal)
	}

	// ENDED ONLY ONCE A POLL SAW ITS JOB PENDING, and a later one none.
	if stop := slices.Index(g.ran, "systemctl stop --no-block systemd-networkd-wait-online.service"); stop < 0 ||
		pending < 0 || empty < pending || stop < empty {
		t.Errorf("a unit whose job ran on past its restart: pending seen at %d, none at %d, stopped at %d: ran %v",
			pending, empty, stop, g.ran)
	}

	// JOBS THAT DO NOT END are a refusal at the wait's bound.
	g = newGuest(t)

	output = g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl list-jobs --no-legend --no-pager" {
			return "7 apt-daily.service start waiting\n", nil
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("jobs that do not end: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	if g.slept < jobsWait || g.slept > jobsWait+time.Second {
		t.Errorf("jobs that do not end were waited on for %s, want %s", g.slept, jobsWait)
	}

	// STARTED AFTER THE SECOND MARK by systemd's account, so nothing but the rounds'
	// bound refuses it.
	g = newGuest(t)
	g.during = []string{came}
	g.endless = true
	g.startedAt = map[string]uint64{filepath.Base(came): 1_000_500_000}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a unit that keeps coming: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	stops := 0

	for _, line := range g.ran {
		if line == "systemctl stop --no-block systemd-networkd-wait-online.service" {
			stops++
		}
	}

	if stops != cameRounds {
		t.Errorf("a unit that keeps coming was ended %d times, want %d", stops, cameRounds)
	}
}

// THE GOLDEN QUIETS THE ON-DEMAND SOCKETS ONCE IT SETTLES, and a fork opens them only
// once it is proved: nothing the golden queued on one is served in a fork. A socket not
// listening is left alone, and one in a state the barrier cannot tell makes the golden
// unfit.
func TestTheGoldenQuietsTheOnDemandSockets(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.b.settled = false
	g.sockets = map[string]string{"podman.socket": "inactive", "snapd.socket": "active"}

	g.b.Settle(t.Context())

	if why := g.b.Unfit(t.Context()); why != "" {
		t.Fatalf("a golden that quieted its sockets: Unfit = %q", why)
	}

	// STARTED AGAIN SINCE, by anything: a golden captured listening is unfit.
	g.mu.Lock()
	g.sockets["snapd.socket"] = "active"
	g.mu.Unlock()

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Errorf("a golden whose quieted socket listens again: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}

	g.mu.Lock()
	g.sockets["snapd.socket"] = "inactive"
	g.mu.Unlock()

	if !slices.Contains(g.ran, "systemctl stop snapd.socket") || slices.Contains(g.ran, "systemctl stop podman.socket") {
		t.Errorf("the golden stopped %v, want only the socket that was listening", g.ran)
	}

	g.ran = nil

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	start := slices.Index(g.ran, "systemctl start snapd.socket")
	if start < 0 || slices.Contains(g.ran, "systemctl start podman.socket") {
		t.Fatalf("the fork opened %v, want only the socket the golden quieted", g.ran)
	}

	// OPENED LAST, the fork proved: nothing the barrier runs after it.
	if rest := g.ran[start:]; len(rest) != 2 || rest[1] != "systemctl is-active --quiet snapd.socket" {
		t.Errorf("after the socket was opened the barrier ran %v, want only its proof", rest)
	}

	if _, err := os.Stat(g.b.path(MarkerPath)); err != nil {
		t.Fatalf("the fork was not marked unique: %v", err)
	}

	// A SOCKET SOMETHING STARTS WHILE THE BARRIER RUNS refuses the fork: it would listen
	// with nothing proved behind it.
	g = newGuest(t)

	listen := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if restarts(cmd, args, "cron.service") {
			g.mu.Lock()
			g.sockets = map[string]string{"snapd.socket": "active"}
			g.mu.Unlock()
		}

		return listen(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a socket started while the barrier ran: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	g = newGuest(t)
	g.b.settled = false
	g.sockets = map[string]string{"snapd.socket": "deactivating"}

	g.b.Settle(t.Context())

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Errorf("a socket in a state the barrier cannot tell: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}
}

// THE SSH SERVER'S AND DOCKER ENGINE'S CONFIGURATION ARE READ AS THEY READ THEM: a
// directive's "=", every Include operand, its options and its unit's arguments; and the
// engine started directly with only arguments the barrier knows.
func TestTheConfigurationIsReadAsTheServerReadsIt(t *testing.T) {
	t.Parallel()

	answer := func(g *aGuest, line, out string) {
		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if strings.Join(append([]string{cmd}, args...), " ") == line {
				return out, nil
			}

			return output(ctx, bound, cmd, args...)
		}
	}

	write := func(g *aGuest, file, content string) {
		if err := errors.Join(os.MkdirAll(filepath.Dir(g.b.path(file)), 0o755),
			os.WriteFile(g.b.path(file), []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}

	for name, change := range map[string]func(g *aGuest){
		"a host key given with =":        func(g *aGuest) { write(g, "/etc/ssh/sshd_config", "HostKey=/srv/key\n") },
		"a host key given with = spaced": func(g *aGuest) { write(g, "/etc/ssh/sshd_config", "HostKey = /srv/key\n") },
		"an Include's second operand": func(g *aGuest) {
			write(g, "/etc/ssh/sshd_config", "Include /etc/ssh/sshd_config.d/*.conf /srv/more.conf\n")
		},
		"a host certificate elsewhere": func(g *aGuest) {
			write(g, "/etc/ssh/sshd_config", "HostCertificate /srv/cert.pub\n")
		},
		"options in /etc/default/ssh": func(g *aGuest) {
			write(g, "/etc/default/ssh", "SSHD_OPTS=\"-h /srv/key\"\n")
		},
		"an argument in the SSH server's unit": func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value ssh.service",
				"{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D -f /srv/sshd_config ; }\n")
		},
		"a wrapper for the Docker engine": func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"{ path=/usr/local/bin/dockerd ; argv[]=/usr/local/bin/dockerd -H fd:// ; }\n")
		},
		"a variable for the Docker engine": func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd -H fd:// $DOCKER_OPTS ; }\n")
		},
	} {
		g := newGuest(t)
		change(g)

		if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedIdentity)
		}
	}

	// UBUNTU'S OWN PASS: its options empty, its unit's arguments, a comment naming a key.
	g := newGuest(t)
	write(g, "/etc/default/ssh", "# Default settings for openssh-server.\nSSHD_OPTS=\n")
	write(g, "/etc/ssh/sshd_config", "Include /etc/ssh/sshd_config.d/*.conf\n#HostKey /srv/key\nPort 22\n")

	if refusal := g.prove(t); refusal != "" {
		t.Errorf("Ubuntu's own configuration: Prove refused %q", refusal)
	}
}

// WHAT THE SSH SERVER AND DOCKER ENGINE WOULD LOAD IS ACCOUNTED FOR, as each would load
// it and as their units start them: a quoted directive, a program other than the one
// its arguments name, options from the unit or another file or in another form, a host
// key sshd itself would load from elsewhere, a start that cannot be read; and, last, a
// layout a service changed while it started again, or a key the barrier did not make.
func TestWhatTheDaemonsWouldLoadIsAccountedFor(t *testing.T) {
	t.Parallel()

	answer := func(g *aGuest, line, out string) {
		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if strings.Join(append([]string{cmd}, args...), " ") == line {
				return out, nil
			}

			return output(ctx, bound, cmd, args...)
		}
	}

	write := func(g *aGuest, file, content string) {
		if err := errors.Join(os.MkdirAll(filepath.Dir(g.b.path(file)), 0o755),
			os.WriteFile(g.b.path(file), []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}

	during := func(g *aGuest, do func()) {
		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if restarts(cmd, args, "cron.service") {
				do()
			}

			return output(ctx, bound, cmd, args...)
		}
	}

	for name, c := range map[string]struct {
		change func(g *aGuest)
		want   string
	}{
		"a quoted keyword": {func(g *aGuest) { write(g, "/etc/ssh/sshd_config", "\"HostKey\" /srv/key\n") }, guesthold.RefusedIdentity},
		"a quoted argument": {func(g *aGuest) {
			write(g, "/etc/ssh/sshd_config", "Include \"/srv/more.conf\"\n")
		}, guesthold.RefusedIdentity},
		"a program other than its argv[0]": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value ssh.service",
				"{ path=/srv/wrapper ; argv[]=/usr/sbin/sshd -D $SSHD_OPTS ; }\n")
		}, guesthold.RefusedIdentity},
		"a Docker program other than its argv[0]": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"{ path=/srv/wrapper ; argv[]=/usr/bin/dockerd -H fd:// ; }\n")
		}, guesthold.RefusedIdentity},
		"a start that cannot be read": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service", "{ argv[]=/usr/bin/dockerd ; }\n")
		}, guesthold.RefusedIdentity},
		"options in the unit": {func(g *aGuest) {
			answer(g, "systemctl show --property=Environment --property=PassEnvironment --value ssh.service",
				"SSHD_OPTS=-h/srv/key\n")
		}, guesthold.RefusedIdentity},
		"options from another file": {func(g *aGuest) {
			answer(g, "systemctl show --property=EnvironmentFiles --value ssh.service",
				"/etc/default/ssh (ignore_errors=yes)\n/srv/ssh.env (ignore_errors=no)\n")
		}, guesthold.RefusedIdentity},
		"options given with a space": {func(g *aGuest) { write(g, sshdOptions, "SSHD_OPTS =\"-h /srv/key\"\n") }, guesthold.RefusedIdentity},
		"a key sshd would load from elsewhere": {func(g *aGuest) {
			answer(g, "/usr/sbin/sshd -T", "hostkey /srv/key\n")
		}, guesthold.RefusedIdentity},
		"a layout changed while the services started": {func(g *aGuest) {
			during(g, func() { write(g, "/etc/ssh/sshd_config", "HostKey /srv/key\n") })
		}, guesthold.RefusedIdentity},
		"a key the barrier did not make": {func(g *aGuest) {
			during(g, func() { write(g, "/etc/ssh/ssh_host_dsa_key", "ssh-dss GOLDEN-DSA") })
		}, guesthold.RefusedIdentity},
		"a root of the SSH server's own": {func(g *aGuest) {
			answer(g, "systemctl show --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages --value ssh.service",
				"/srv/root\n")
		}, guesthold.RefusedIdentity},
		"paths bound over the Docker engine's": {func(g *aGuest) {
			answer(g, "systemctl show --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages --value docker.service",
				"/srv/docker:/var/lib/docker\n")
		}, guesthold.RefusedIdentity},
		"options passed from systemd": {func(g *aGuest) {
			answer(g, "systemctl show --property=Environment --property=PassEnvironment --value ssh.service",
				"\nSSHD_OPTS\n")
		}, guesthold.RefusedIdentity},
		"options in systemd's environment": {func(g *aGuest) {
			answer(g, "systemctl show-environment", "PATH=/usr/bin\nSSHD_OPTS=-h /srv/key\n")
		}, guesthold.RefusedIdentity},
		"a path in one record and its arguments in the next": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value ssh.service",
				"{ path=/usr/sbin/sshd ; ignore_errors=no } { argv[]=/usr/sbin/sshd -D ; }\n")
		}, guesthold.RefusedIdentity},
		"a start outside a record": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd -H fd:// }\n")
		}, guesthold.RefusedIdentity},
		"a start that is no record": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service", "/srv/wrapper\n")
		}, guesthold.RefusedIdentity},
		"Docker's older key put back": {func(g *aGuest) {
			during(g, func() { write(g, dockerKey, "{}") })
		}, guesthold.RefusedIdentity},
		"the golden's name put back in /etc/hosts": {func(g *aGuest) {
			during(g, func() { write(g, "/etc/hosts", "127.0.1.1 billet-guest\n") })
		}, guesthold.RefusedIdentity},
		"an SSH server started for each connection": {func(g *aGuest) {
			answer(g, "systemctl show --property=Accept --property=Triggers ssh.socket",
				"Accept=yes\nTriggers=ssh.service\n")
		}, guesthold.RefusedIdentity},
		"an SSH socket that starts another unit": {func(g *aGuest) {
			answer(g, "systemctl show --property=Accept --property=Triggers ssh.socket",
				"Accept=no\nTriggers=other-ssh.service\n")
		}, guesthold.RefusedIdentity},
		"no SSH socket": {func(g *aGuest) {
			answer(g, "systemctl show --property=Accept --property=Triggers ssh.socket", "Accept=no\nTriggers=\n")
		}, ""},
		"a unit started again with paths bound of its own": {func(g *aGuest) {
			answer(g, "systemctl show --property=Id --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages cron.service "+
				"dbus.service rsyslog.service snapd.service systemd-journald.service systemd-networkd.service "+
				"systemd-timesyncd.service", "Id=cron.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=dbus.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=rsyslog.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=snapd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-journald.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-networkd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=/srv/id:/etc/machine-id\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-timesyncd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n")
		}, guesthold.RefusedIdentity},
		"a unit started again that systemd does not answer for": {func(g *aGuest) {
			answer(g, "systemctl show --property=Id --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages cron.service "+
				"dbus.service rsyslog.service snapd.service systemd-journald.service systemd-networkd.service "+
				"systemd-timesyncd.service", "Id=cron.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=dbus.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=rsyslog.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=snapd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-journald.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-networkd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n")
		}, guesthold.RefusedIdentity},
		"an answer missing a property": {func(g *aGuest) {
			answer(g, "systemctl show --property=Id --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages cron.service "+
				"dbus.service rsyslog.service snapd.service systemd-journald.service systemd-networkd.service "+
				"systemd-timesyncd.service", "Id=cron.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=dbus.service\nRootDirectory=\nRootImage=\nDescription=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=rsyslog.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=snapd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-journald.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-networkd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-timesyncd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n")
		}, guesthold.RefusedIdentity},
		"an answer the barrier cannot read": {func(g *aGuest) {
			answer(g, "systemctl show --property=Id --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages cron.service "+
				"dbus.service rsyslog.service snapd.service systemd-journald.service systemd-networkd.service "+
				"systemd-timesyncd.service", "a line\n")
		}, guesthold.RefusedIdentity},
		"Docker's older key a link to another": {func(g *aGuest) {
			write(g, "/srv/key.json", "{}")

			if err := os.Symlink(g.b.path("/srv/key.json"), g.b.path(dockerKey)); err != nil {
				t.Fatal(err)
			}
		}, guesthold.RefusedIdentity},
		"Docker's older key one of two names": {func(g *aGuest) {
			write(g, dockerKey, "{}")

			if err := os.Link(g.b.path(dockerKey), g.b.path("/etc/docker/kept.json")); err != nil {
				t.Fatal(err)
			}
		}, guesthold.RefusedIdentity},
		"Docker's older key a file of its own": {func(g *aGuest) { write(g, dockerKey, "{}") }, ""},
		"the golden's name in another case put back in /etc/hosts": {func(g *aGuest) {
			during(g, func() { write(g, "/etc/hosts", "127.0.1.1 BILLET-GUEST\n") })
		}, guesthold.RefusedIdentity},
		"an empty option and a comment": {func(g *aGuest) {
			write(g, sshdOptions, "# SSHD_OPTS=-h /srv/key\nSSHD_OPTS=\"\"\n")
		}, ""},
	} {
		g := newGuest(t)
		c.change(g)

		if refusal := g.prove(t); refusal != c.want {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, c.want)
		}
	}
}

// A COMMENT IN /etc/hosts BEGINS AT ANY "#", one against a name among them: the name
// before it is replaced and the comment kept.
func TestACommentInHostsIsTheCommentsOwn(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := os.WriteFile(g.b.path("/etc/hosts"), []byte("127.0.1.1 billet-guest#the guest\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if hosts, want := g.read(t, "/etc/hosts"), "127.0.1.1 "+g.hostname+" #the guest\n"; hosts != want {
		t.Errorf("/etc/hosts is %q, want %q", hosts, want)
	}

	// A NAME IN ANOTHER CASE IS THE NAME: a lookup in /etc/hosts ignores case.
	g = newGuest(t)

	if err := os.WriteFile(g.b.path("/etc/hosts"), []byte("127.0.1.1 Billet-Guest localhost\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if hosts, want := g.read(t, "/etc/hosts"), "127.0.1.1 "+g.hostname+" localhost\n"; hosts != want {
		t.Errorf("/etc/hosts is %q, want %q", hosts, want)
	}
}

// THE LAST VIEW OF WHAT RUNS MUST BE THE GUEST'S TOO: one that shows neither systemd
// nor the agent says nothing of what came while the barrier ran.
func TestTheLastViewIsTheGuestsToo(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	running := g.b.running

	// EMPTY ONLY ONCE THE CLOCK IS READ, after the second mark: the view newcomers reads.
	g.b.running = func(ctx context.Context) ([]string, error) {
		g.mu.Lock()
		last := g.stepped
		g.mu.Unlock()

		if !last {
			return running(ctx)
		}

		return nil, nil
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("an empty last view: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}
}

// THE MARKER IS WHERE THE BROWSER ENGINE LOOKS FOR IT: the engine names the path itself,
// importing nothing of the barrier's, so the two are held equal here.
func TestTheMarkerIsWhereTheBrowserEngineReadsIt(t *testing.T) {
	t.Parallel()

	if MarkerPath != guestbrowser.UniqueMarker {
		t.Errorf("the barrier marks %s and the browser engine reads %s", MarkerPath, guestbrowser.UniqueMarker)
	}
}

// A GOLDEN'S JUDGEMENT PAST ITS BOUND JUDGED NOTHING.
func TestAJudgementPastItsBoundIsUnfit(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if why := g.b.Unfit(t.Context()); why != "" {
		t.Fatalf("a fit golden: Unfit = %q", why)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if why := g.b.Unfit(ctx); why != guesthold.RefusedServices {
		t.Errorf("a judgement past its bound: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}
}

// A WALK OF THE CGROUPS ENDS WITH THE BARRIER'S BOUND.
func TestAWalkOfTheCgroupsEndsWithTheBound(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if units, err := Units(ctx, g.b.root); !errors.Is(err, context.Canceled) {
		t.Errorf("Units past its bound = %v, %v; want the bound", units, err)
	}

	if found, err := g.b.survivors(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("survivors past its bound = %v, %v; want the bound", found, err)
	}
}

// SYSTEMD IS PROVED TO HOLD THE MACHINE ID THE BARRIER MADE, not whatever the file says
// when it is asked: a file that held the golden's id while systemd re-executed, and was
// put back after, leaves systemd with the golden's.
func TestSystemdHoldsTheIDTheBarrierMade(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	var made string

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		switch strings.Join(append([]string{cmd}, args...), " ") {
		case "systemctl daemon-reexec":
			raw, err := os.ReadFile(g.b.path("/etc/machine-id"))
			if err != nil {
				return "", err
			}

			made = string(raw)

			// REPLACED, as a read-only file is: written over it would fail.
			if err := writeFile(g.b.path("/etc/machine-id"), goldenMachineID+"\n", 0o444); err != nil {
				return "", err
			}
		case "systemctl show --property=ControlGroup --value cron.service":
			if err := writeFile(g.b.path("/etc/machine-id"), made, 0o444); err != nil {
				return "", err
			}
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("systemd re-executed on the golden's machine id: Prove = %q, want %q", refusal,
			guesthold.RefusedServices)
	}
}

// A UNIT SYSTEMD GIVES NO CGROUP IS PASSED ONLY IF THE ONE FOUND IS GONE OR EMPTY.
func TestAUnitWithNoCgroupOfSystemdsIsProvedEmpty(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		events string
		gone   bool
		want   string
	}{
		"its cgroup gone":   {"", true, ""},
		"its cgroup empty":  {"populated 0\n", false, ""},
		"its cgroup in use": {"populated 1\n", false, guesthold.RefusedServices},
	} {
		g := newGuest(t)
		dir := g.b.path(cgroupRoot + "/system.slice/cron.service")

		if c.gone {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte(c.events), 0o644); err != nil {
			t.Fatal(err)
		}

		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if strings.Join(append([]string{cmd}, args...), " ") == "systemctl show --property=ControlGroup --value cron.service" {
				return "\n", nil
			}

			return output(ctx, bound, cmd, args...)
		}

		if refusal := g.prove(t); refusal != c.want {
			t.Errorf("a unit systemd gives no cgroup, %s: Prove = %q, want %q", name, refusal, c.want)
		}

		// REFUSED BEFORE IT IS STARTED AGAIN, not by what a restart then found.
		if c.want != "" && slices.ContainsFunc(g.ran, func(line string) bool { return restartsLine(line, "cron.service") }) {
			t.Errorf("a unit systemd gives no cgroup, %s: it was started again", name)
		}
	}
}

// A GOLDEN'S RSA HOST KEY IS GONE FROM ITS FORK, AND NOT MADE AGAIN BEFORE THE RELEASE (#1986): its
// prime search was most of identity's time, and a unit of the image's makes the fork's own after the
// release, before the SSH server starts. One there once the barrier made its keys is refused.
func TestAGoldensRSAKeyIsGoneAndNotMadeBeforeTheRelease(t *testing.T) {
	t.Parallel()

	golden := func(t *testing.T) *aGuest {
		t.Helper()

		g := newGuest(t)
		g.keyTypes = append(g.keyTypes, "ssh-rsa:rsa")

		for path, body := range map[string]string{
			"/etc/ssh/ssh_host_rsa_key":     "ssh-rsa GOLDEN-RSA",
			"/etc/ssh/ssh_host_rsa_key.pub": "ssh-rsa GOLDEN-RSA root@billet-guest",
		} {
			if err := os.WriteFile(g.b.path(path), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		return g
	}

	g := golden(t)

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a golden carrying an RSA key: Prove refused %q", refusal)
	}

	for _, p := range []string{"/etc/ssh/ssh_host_rsa_key", "/etc/ssh/ssh_host_rsa_key.pub"} {
		if _, err := os.Lstat(g.b.path(p)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is there after the barrier (%v), want it gone until the release", p, err)
		}
	}

	if slices.ContainsFunc(g.ran, func(line string) bool { return strings.Contains(line, "-t rsa") }) {
		t.Error("the barrier made an RSA key")
	}

	// AN RSA KEY THERE ONCE THE KEYS ARE MADE, by whatever made it, is refused.
	g = golden(t)
	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		out, err := output(ctx, bound, name, args...)
		if name == "ssh-keygen" && args[0] == "-q" && args[4] == "ed25519" {
			// A WHOLE PAIR, as a keygen run early would leave.
			if werr := errors.Join(os.WriteFile(g.b.path("/etc/ssh/ssh_host_rsa_key"), []byte("ssh-rsa EARLY"), 0o600),
				os.WriteFile(g.b.path("/etc/ssh/ssh_host_rsa_key.pub"), []byte("ssh-rsa EARLY root@fork"), 0o644)); werr != nil {
				return "", werr
			}
		}

		return out, err
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
		t.Errorf("an RSA key made before the release: Prove = %q, want %q", refusal, guesthold.RefusedIdentity)
	}
}

// THE RESEED IS WAITED FOR NO LONGER THAN ITS BOUND, by what passed or by the barrier's
// own, however long each read of the log takes.
func TestTheReseedIsWaitedForNoLongerThanItsBound(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(g *aGuest) context.Context{
		"reads that took its bound": func(g *aGuest) context.Context {
			g.b.since = func(time.Time) time.Duration { return reseedWait }

			return t.Context()
		},
		"a barrier past its own": func(*aGuest) context.Context {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			return ctx
		},
	} {
		g := newGuest(t)
		g.b.log = func() ([]Record, error) { return []Record{{Seq: 374, Message: "something else"}}, nil }
		ctx := change(g)

		if _, refusal := g.b.Prove(ctx, g.clock, time.Now()); refusal != guesthold.RefusedReseed {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedReseed)
		}

		if g.slept != 0 {
			t.Errorf("%s: waited %s more for the reseed", name, g.slept)
		}
	}
}

// WHAT REGENERATE MADE IS PROVED AGAIN LAST, where each part is kept: a service started
// again that put back the golden's private key behind the fork's public half, the
// golden's id in D-Bus's own copy, or the golden's name in /etc/hostname, is caught.
func TestWhatRegenerateMadeIsProvedAgainLast(t *testing.T) {
	t.Parallel()

	for name, put := range map[string]func(g *aGuest) error{
		"the golden's private key": func(g *aGuest) error {
			return os.WriteFile(g.b.path("/etc/ssh/ssh_host_ed25519_key"), []byte("ssh-ed25519 GOLDEN-ED"), 0o600)
		},
		"the golden's machine id in D-Bus's copy": func(g *aGuest) error {
			return errors.Join(os.Remove(g.b.path(dbusMachineID)),
				os.WriteFile(g.b.path(dbusMachineID), []byte(goldenMachineID+"\n"), 0o444))
		},
		"the golden's name in /etc/hostname": func(g *aGuest) error {
			return os.WriteFile(g.b.path("/etc/hostname"), []byte("billet-guest\n"), 0o644)
		},
	} {
		g := newGuest(t)

		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if restarts(cmd, args, "cron.service") {
				if err := put(g); err != nil {
					return "", err
				}
			}

			return output(ctx, bound, cmd, args...)
		}

		if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
			t.Errorf("%s put back while the services started: Prove = %q, want %q", name, refusal,
				guesthold.RefusedIdentity)
		}
	}
}

// AN IDENTITY KEPT WHERE THE BARRIER DOES NOT MAKE IT NEW IS REFUSED: an SSH server
// told of a host key elsewhere or reading a configuration the barrier does not, a
// Docker engine whose unit names a root or configuration of its own, a unit whose
// cgroup systemd places elsewhere, a cgroup there without its control files, a service
// started again that is not running after the sweep, and a configuration too large to
// be one.
func TestAnIdentityKeptElsewhereIsRefused(t *testing.T) {
	t.Parallel()

	answer := func(g *aGuest, line, out string, err error) {
		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if strings.Join(append([]string{cmd}, args...), " ") == line {
				return out, err
			}

			return output(ctx, bound, cmd, args...)
		}
	}

	must := func(err error) {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}
	}

	for name, change := range map[string]func(g *aGuest){
		"a host key elsewhere": func(g *aGuest) {
			must(os.WriteFile(g.b.path("/etc/ssh/sshd_config"), []byte("Port 22\nHostKey /srv/keys/host\n"), 0o644))
		},
		"a host key elsewhere, in an included file": func(g *aGuest) {
			must(errors.Join(os.MkdirAll(g.b.path(sshdConfigDir), 0o755),
				os.WriteFile(g.b.path(sshdConfigDir+"/50-keys.conf"), []byte("hostkey /etc/ssh/keys/one\n"), 0o644)))
		},
		"a configuration the barrier does not read": func(g *aGuest) {
			must(os.WriteFile(g.b.path("/etc/ssh/sshd_config"), []byte("Include /srv/ssh/*.conf\n"), 0o644))
		},
		"a Docker root in its unit": func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd --data-root=/srv/docker ; }\n", nil)
		},
		"a Docker configuration in its unit": func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd --config-file /srv/daemon.json ; }\n", nil)
		},
		"a unit systemd places elsewhere": func(g *aGuest) {
			answer(g, "systemctl show --property=ControlGroup --value cron.service", "/other.slice/cron.service\n", nil)
		},
		"a cgroup there without its kill": func(g *aGuest) {
			must(os.Remove(g.b.path(cgroupRoot + "/system.slice/cron.service/cgroup.kill")))
		},
		"a cgroup there without its processes": func(g *aGuest) {
			must(os.Remove(g.b.path(cgroupRoot + "/system.slice/rsyslog.service/cgroup.procs")))
		},
		// RUNNING AFTER ITS RESTART, AND NOT AFTER THE SWEEP: the second time it is asked.
		"a service not running after the sweep": func(g *aGuest) {
			asked := 0
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
				if strings.Join(append([]string{cmd}, args...), " ") == "systemctl is-active --quiet rsyslog.service" {
					asked++
					if asked == 2 {
						return "", errors.New("exit status 3")
					}
				}

				return output(ctx, bound, cmd, args...)
			}
		},
		// VALID AS FAR AS IT IS READ, so only its size refuses it.
		"a configuration too large to be one": func(g *aGuest) {
			must(os.WriteFile(g.b.path(dockerConfig),
				append([]byte(`{"data-root": "/var/lib/docker"}`), bytes.Repeat([]byte(" "), maxFile)...), 0o644))
		},
	} {
		g := newGuest(t)

		change(g)

		if refusal := g.prove(t); refusal == "" {
			t.Errorf("%s: Prove passed", name)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s: the fork was marked unique", name)
		}

		// A UNIT SYSTEMD PLACES ELSEWHERE IS NEVER STARTED AGAIN: the barrier would kill
		// one cgroup and start another.
		if name == "a unit systemd places elsewhere" && slices.ContainsFunc(g.ran, func(line string) bool { return restartsLine(line, "cron.service") }) {
			t.Errorf("%s: cron was started again", name)
		}
	}

	// THE DEFAULTS PASS: the keys `ssh-keygen -A` makes, and the configuration
	// directory Ubuntu includes.
	g := newGuest(t)

	if err := errors.Join(os.MkdirAll(g.b.path(sshdConfigDir), 0o755),
		os.WriteFile(g.b.path("/etc/ssh/sshd_config"), []byte("Include /etc/ssh/sshd_config.d/*.conf\n"+
			"#HostKey /srv/not-read\nHostKey /etc/ssh/ssh_host_ed25519_key\n"), 0o644)); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Errorf("an SSH server told of the default keys: Prove refused %q", refusal)
	}
}

// A PROCESS STARTED WHILE THE IDENTITY WAS STILL THE GOLDEN'S IS THE GOLDEN'S: the mark
// is taken once the identity is the fork's, so one a socket started while the barrier
// made it is ended with what its unit's restart left.
func TestTheMarkIsTakenOnceTheIdentityIsTheForks(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.process(t, "system.slice/cron.service", 700, 100_050)

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		if name == "ssh-keygen" && args[0] == "-q" && args[4] == "ed25519" {
			if err := os.WriteFile(g.b.path("/proc/uptime"), []byte("1001.00 3900.00\n"), 0o644); err != nil {
				return "", err
			}
		}

		return output(ctx, bound, name, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if !slices.Equal(g.killed, []int{700}) {
		t.Errorf("killed %v, want the process started while the identity was the golden's", g.killed)
	}
}

// WHAT THE BARRIER CANNOT MAKE NEW IT REFUSES, and what it records is what the fork
// holds once its services ran: an SSH key with a second name, a Docker root its
// configuration names that is not absolute or a configuration it cannot read, systemd
// still holding the golden's machine id after its re-execution, and an identity that
// changed while the services started again.
func TestWhatTheBarrierCannotMakeNewItRefuses(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(g *aGuest){
		"an SSH key with a second name": func(g *aGuest) {
			if err := os.Link(g.b.path("/etc/ssh/ssh_host_ed25519_key"), g.b.path("/etc/ed25519-copy")); err != nil {
				t.Fatal(err)
			}
		},
		"an SSH key that is a link": func(g *aGuest) {
			if err := errors.Join(os.Rename(g.b.path("/etc/ssh/ssh_host_ed25519_key"), g.b.path("/etc/ed25519")),
				os.Symlink(g.b.path("/etc/ed25519"), g.b.path("/etc/ssh/ssh_host_ed25519_key"))); err != nil {
				t.Fatal(err)
			}
		},
		"a Docker root that is not absolute": func(g *aGuest) {
			if err := os.WriteFile(g.b.path(dockerConfig), []byte(`{"data-root": "docker"}`), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"a Docker configuration that cannot be read": func(g *aGuest) {
			if err := os.WriteFile(g.b.path(dockerConfig), []byte(`{"data-root": `), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"systemd still holding the golden's machine id": func(g *aGuest) {
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
				if cmd == "busctl" {
					return `s "` + goldenMachineID + `"` + "\n", nil
				}

				return output(ctx, bound, cmd, args...)
			}
		},
		"an identity changed while the services started": func(g *aGuest) {
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
				if restarts(cmd, args, "cron.service") {
					g.mu.Lock()
					g.hostname = "billet-guest"
					g.mu.Unlock()
				}

				return output(ctx, bound, cmd, args...)
			}
		},
	} {
		g := newGuest(t)
		change(g)

		if refusal := g.prove(t); refusal == "" {
			t.Errorf("%s: Prove passed", name)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s: the fork was marked unique", name)
		}
	}
}

// DOCKER'S IDENTITY IS WHERE ITS CONFIGURATION PUTS ITS ROOT, made new there.
func TestDockersIdentityIsWhereItsRootIs(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := errors.Join(
		os.WriteFile(g.b.path(dockerConfig), []byte(`{"data-root": "/srv/docker"}`), 0o644),
		os.MkdirAll(g.b.path("/srv/docker"), 0o755),
		os.WriteFile(g.b.path("/srv/docker/engine-id"), []byte("d52c27d7-5785-4951-b241-bc877981adea"), 0o600),
	); err != nil {
		t.Fatal(err)
	}

	before, err := g.b.identity()
	if err != nil {
		t.Fatal(err)
	}

	id, refusal := g.b.Prove(t.Context(), g.clock, time.Now())
	if refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if id.Docker == before.Docker || id.Docker == absent {
		t.Errorf("Docker's identity %s, before %s: want it made new under its configured root", id.Docker, before.Docker)
	}

	if engine := g.read(t, "/srv/docker/engine-id"); engine == "d52c27d7-5785-4951-b241-bc877981adea" {
		t.Error("the engine id under the configured root is still the golden's")
	}
}

// A MARKER FROM A BARRIER PASSED BEFORE IS GONE WHEN THE HOLD BEGINS: a guest captured
// after a release carries it in its memory, and a restore of that capture must find it
// only once its own barrier passed.
func TestAMarkerFromBeforeIsGoneWhenTheHoldBegins(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if err := g.b.Begin(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(g.b.path(MarkerPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the marker after the hold began: %v, want it gone", err)
	}

	if err := g.b.Begin(); err != nil {
		t.Errorf("a hold with no marker to remove: %v", err)
	}

	// A HOLD THAT CANNOT READ THE KERNEL'S LOG has removed the marker all the same.
	if err := writeFile(g.b.path(MarkerPath), "an earlier barrier's\n", 0o644); err != nil {
		t.Fatal(err)
	}

	err := g.b.start(func() ([]Record, error) { return nil, errors.New("no /dev/kmsg") })
	if err == nil {
		t.Fatal("a hold that could not read the kernel's log began")
	}

	if _, err := os.Stat(g.b.path(MarkerPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the marker after a hold that could not read the kernel's log: %v, want it gone", err)
	}
}

// A SERVICE STARTED ON DEMAND IS ENDED, whatever its cgroup says: one already gone
// holds nothing to kill, and one whose cgroup cannot be killed is a refusal.
func TestAServiceStartedOnDemandIsEnded(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := os.RemoveAll(g.b.path(cgroupRoot + "/system.slice/snapd.service")); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Errorf("snapd's cgroup already gone: Prove refused %q", refusal)
	}

	g = newGuest(t)

	kill := g.b.path(cgroupRoot + "/system.slice/snapd.service/cgroup.kill")
	if err := os.Remove(kill); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(kill, 0o755); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("snapd's cgroup cannot be killed: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}
}

// A RESEED NOT SEEN SINCE THE HOLD IS A REFUSAL, and nothing of the guest is touched:
// a record at or before the hold's is not one, and a hold that read no record has no
// point to be after.
func TestAReseedNotSeenSinceTheHoldIsRefused(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(b *Barrier){
		"no reseed": func(b *Barrier) {
			b.log = func() ([]Record, error) { return []Record{{Seq: 374, Message: "something else"}}, nil }
		},
		"a reseed before the hold": func(b *Barrier) {
			b.log = func() ([]Record, error) { return []Record{{Seq: 300, Message: reseedMessage}}, nil }
		},
		"a reseed that is the hold's own record": func(b *Barrier) {
			b.log = func() ([]Record, error) { return []Record{{Seq: 373, Message: reseedMessage}}, nil }
		},
		"no record at the hold": func(b *Barrier) { b.held = false },
		"an unreadable log": func(b *Barrier) {
			b.log = func() ([]Record, error) { return nil, errors.New("EIO") }
		},
	} {
		g := newGuest(t)
		change(g.b)

		if refusal := g.prove(t); refusal != guesthold.RefusedReseed {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedReseed)
		}

		g.assertUntouched(t, name)

		if name == "no reseed" && g.slept < reseedWait {
			t.Errorf("%s: waited %s for the reseed, want %s", name, g.slept, reseedWait)
		}
	}
}

// A CLOCK THAT IS NOT THE NODE'S IS MADE SO, the node's time carried forward by what
// passed on the guest's monotonic clock since it arrived; one that cannot be is a
// refusal.
func TestAClockIsMadeTheNodesOrRefused(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	host := g.clock.Add(34 * time.Second)
	received := time.Now()

	g.b.since = func(from time.Time) time.Duration {
		if !from.Equal(received) {
			t.Errorf("since was asked from %v, want the moment the node's time arrived", from)
		}

		return 3 * time.Second
	}

	if _, refusal := g.b.Prove(t.Context(), host, received); refusal != "" {
		t.Fatalf("a clock 37 s behind: Prove refused %q, want it set", refusal)
	}

	if want := host.Add(3 * time.Second); len(g.setTo) != 1 || !g.setTo[0].Equal(want) {
		t.Errorf("the clock was set to %v, want the node's carried forward, %v", g.setTo, want)
	}

	g = newGuest(t)

	if _, refusal := g.b.Prove(t.Context(), g.clock.Add(500*time.Millisecond), time.Now()); refusal != "" ||
		len(g.setTo) != 0 {
		t.Errorf("a clock within a second: refused %q, set %v; want it left alone", refusal, g.setTo)
	}

	g = newGuest(t)
	g.b.setClock = func(time.Time) error { return errors.New("EPERM") }

	if _, refusal := g.b.Prove(t.Context(), g.clock.Add(time.Minute), time.Now()); refusal != guesthold.RefusedClock {
		t.Errorf("a clock that cannot be set: Prove = %q, want %q", refusal, guesthold.RefusedClock)
	}

	if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
		t.Error("a fork whose clock could not be set was marked unique")
	}

	g = newGuest(t)
	g.b.setClock = func(time.Time) error { return nil }

	if _, refusal := g.b.Prove(t.Context(), g.clock.Add(time.Minute), time.Now()); refusal != guesthold.RefusedClock {
		t.Errorf("a clock still wrong after it was set: Prove = %q, want %q", refusal, guesthold.RefusedClock)
	}
}

// A UNIT THE BARRIER DOES NOT KNOW REFUSES: the golden is unfit, and a fork of one
// running it is never released; so does a list it cannot read, and a unit it starts
// again that does not come back.
func TestAUnitTheBarrierDoesNotKnowRefuses(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if why := g.b.Unfit(t.Context()); why != "" {
		t.Errorf("the reference image's units are unfit: %q", why)
	}

	for _, unknown := range []string{"system.slice/docker.service", "user.slice/user-1000.slice/session-1.scope",
		"user.slice/user-1000.slice/user@1000.service", "user.slice/cron.service", "cron.service"} {
		g.b.running = func(context.Context) ([]string, error) {
			return append(slices.Clone(goldenUnits), unknown), nil
		}

		if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
			t.Errorf("a golden running %s: Unfit = %q, want %q", unknown, why, guesthold.RefusedServices)
		}

		if refusal := g.prove(t); refusal != guesthold.RefusedServices {
			t.Errorf("a fork running %s: Prove = %q, want %q", unknown, refusal, guesthold.RefusedServices)
		}

		g.assertUntouched(t, unknown)
	}

	g = newGuest(t)
	g.b.running = func(context.Context) ([]string, error) { return nil, errors.New("no cgroup") }

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Errorf("an unreadable list: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("an unreadable list: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	for _, failing := range []string{"systemctl is-active --quiet systemd-journald.service",
		"systemctl restart dbus.service", "systemctl daemon-reexec", "systemctl stop --no-block snapd.service",
		"systemctl show --property=ControlGroup --value snapd.service", "systemctl stop snapd.service",
		// THE UNITS RESTARTED TOGETHER (#939): the first and the last of a run whose cgroup could not be
		// read, the last of the run after cron, their order, and a run's restart failing.
		"systemctl show --property=ControlGroup --value rsyslog.service",
		"systemctl show --property=ControlGroup --value systemd-journald.service",
		"systemctl show --property=ControlGroup --value systemd-timesyncd.service",
		"systemctl restart rsyslog.service systemd-journald.service",
		// CRON, RESTARTED ALONE: its restart, and its proof.
		"systemctl restart cron.service", "systemctl is-active --quiet cron.service",
		"systemctl show --property=Id --property=After --property=KillMode --property=SendSIGKILL --property=FinalKillSignal --property=Requisite cron.service rsyslog.service systemd-journald.service " +
			"systemd-networkd.service systemd-timesyncd.service"} {
		g = newGuest(t)
		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
			if strings.Join(append([]string{name}, args...), " ") == failing {
				return "", errors.New("failed")
			}

			return output(ctx, bound, name, args...)
		}

		if refusal := g.prove(t); refusal != guesthold.RefusedServices {
			t.Errorf("%s failing: Prove = %q, want %q", failing, refusal, guesthold.RefusedServices)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s failing: the fork was marked unique", failing)
		}

		// A CGROUP THAT COULD NOT BE READ KILLS NOTHING OF THE UNITS RESTARTED WITH IT, and restarts
		// none of them: every one of a run is read before any is killed.
		if first, ok := map[string]string{
			"systemctl show --property=ControlGroup --value rsyslog.service":           "rsyslog.service",
			"systemctl show --property=ControlGroup --value systemd-journald.service":  "rsyslog.service",
			"systemctl show --property=ControlGroup --value systemd-timesyncd.service": "systemd-networkd.service",
		}[failing]; ok {
			if slices.ContainsFunc(g.ran, func(line string) bool { return restartsLine(line, first) }) {
				t.Errorf("%s failing: the barrier restarted %s", failing, first)
			}

			if killed, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/" + first + "/cgroup.kill")); err != nil ||
				string(killed) == "1" {
				t.Errorf("%s failing: %s was killed (%q, %v) before every cgroup was read", failing, first, killed, err)
			}
		}

		// A UNIT NOT RUNNING AFTER ITS RESTART REFUSES THERE, before what came is looked for.
		if (failing == "systemctl is-active --quiet systemd-journald.service" ||
			failing == "systemctl restart cron.service" || failing == "systemctl is-active --quiet cron.service") &&
			slices.Contains(g.ran, "systemctl list-jobs --no-legend --no-pager") {
			t.Errorf("%s failing: the barrier went on past the restart", failing)
		}
	}
}

// A GOLDEN WHOSE BOOT WAS NOT PROVED FINISHED IS UNFIT: only a boot systemd says ended
// running or degraded has, and Settle waits for it under its own bound, not a
// command's.
func TestOnlyABootProvedFinishedIsFit(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		state   string
		err     error
		settled bool
	}{
		{"running\n", nil, true},
		{"degraded\n", errors.New("exit status 1"), true},
		{"starting\n", errors.New("signal: killed"), false},
		{"", errors.New("signal: killed"), false},
		{"maintenance\n", errors.New("exit status 1"), false},
		{"stopping\n", errors.New("exit status 1"), false},
	} {
		g := newGuest(t)
		g.b.settled = false
		g.state, g.stateErr = c.state, c.err

		g.b.Settle(t.Context())

		if g.b.settled != c.settled {
			t.Errorf("a boot that ended %q (%v): settled = %v, want %v", c.state, c.err, g.b.settled, c.settled)
		}

		if bound := g.bounds["systemctl is-system-running --wait"]; bound != settleBound {
			t.Errorf("Settle waited under %s, want its own bound %s", bound, settleBound)
		}

		if why := g.b.Unfit(t.Context()); c.settled != (why == "") || (!c.settled && why != guesthold.RefusedUnsettled) {
			t.Errorf("a boot that ended %q: Unfit = %q", c.state, why)
		}
	}
}

// A DEVICE KEY SNAPD MADE IN THE GOLDEN IS A REFUSAL, which no restart replaces: the
// golden is unfit and a fork of it is never released.
func TestADeviceKeySnapdMadeInTheGoldenIsRefused(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := os.MkdirAll(g.b.path(snapdKeys), 0o700); err != nil {
		t.Fatal(err)
	}

	if why := g.b.Unfit(t.Context()); why != "" {
		t.Errorf("an empty key directory: Unfit = %q, want fit", why)
	}

	if err := os.WriteFile(g.b.path(snapdKeys+"/device-key"), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedIdentity {
		t.Errorf("a golden with a device key: Unfit = %q, want %q", why, guesthold.RefusedIdentity)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
		t.Errorf("a fork of it: Prove = %q, want %q", refusal, guesthold.RefusedIdentity)
	}

	g.assertUntouched(t, "a device key")
}

// HOST KEYS ARE PROVED WHOLE: every type the golden held comes back as a private key
// whose public half is the one beside it, and not the golden's, or the fork is refused,
// whatever `ssh-keygen -A` exited with.
func TestHostKeysAreProvedWholeAndNew(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(g *aGuest){
		"a type not made again": func(g *aGuest) { g.keyTypes = g.keyTypes[1:] },
		"no type made again":    func(g *aGuest) { g.keyTypes = nil },
		"a private key that is not its public's": func(g *aGuest) {
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
				out, err := output(ctx, bound, name, args...)
				// THE NEW KEYS' ONLY: the golden's are read before any is made.
				if name == "ssh-keygen" && args[0] == "-y" && g.keygens > 0 {
					return "ssh-ed25519 SOMETHING-ELSE\n", err
				}

				return out, err
			}
		},
		"a private key that cannot be read": func(g *aGuest) {
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
				if name == "ssh-keygen" && args[0] == "-y" && g.keygens > 0 {
					return "", errors.New("exit status 255")
				}

				return output(ctx, bound, name, args...)
			}
		},
		"the golden's keys made again, under the fork's name": func(g *aGuest) {
			g.remake(t, map[string]string{"ed25519": "ssh-ed25519 GOLDEN-ED", "ecdsa": "ecdsa-sha2-nistp256 GOLDEN-EC"})
		},
		"one of the golden's keys made again": func(g *aGuest) {
			g.remake(t, map[string]string{"ed25519": "ssh-ed25519 FORK-NEW", "ecdsa": "ecdsa-sha2-nistp256 GOLDEN-EC"})
		},
		// A FILE WHERE THE DIRECTORY IS, which cannot be listed, even by root.
		"a key directory that cannot be listed": func(g *aGuest) {
			if err := errors.Join(os.RemoveAll(g.b.path("/etc/ssh")),
				os.WriteFile(g.b.path("/etc/ssh"), []byte("not a directory"), 0o644)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		g := newGuest(t)
		change(g)

		if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedIdentity)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s: the fork was marked unique", name)
		}
	}
}

// ONE MACHINE ID WHEREVER IT IS READ: D-Bus's own file is written too, and a layout the
// barrier cannot make one is refused.
func TestTheMachineIDIsTheForksWhereverItIsRead(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := os.Remove(g.b.path(dbusMachineID)); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(g.b.path(dbusMachineID), []byte(goldenMachineID+"\n"), 0o444); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("D-Bus's machine id a file of its own: Prove refused %q", refusal)
	}

	if etc, dbus := g.read(t, "/etc/machine-id"), g.read(t, dbusMachineID); etc != dbus ||
		strings.TrimSpace(etc) == goldenMachineID {
		t.Errorf("/etc/machine-id holds %q and D-Bus's %q, want one new id in both", etc, dbus)
	}

	g = newGuest(t)

	if err := os.Remove(g.b.path(dbusMachineID)); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Errorf("no D-Bus machine id: Prove refused %q", refusal)
	}

	for name, layout := range map[string]func(g *aGuest) error{
		"/etc/machine-id a link": func(g *aGuest) error {
			if err := os.Remove(g.b.path(dbusMachineID)); err != nil {
				return err
			}

			if err := os.WriteFile(g.b.path(dbusMachineID), []byte(goldenMachineID+"\n"), 0o444); err != nil {
				return err
			}

			if err := os.Remove(g.b.path("/etc/machine-id")); err != nil {
				return err
			}

			return os.Symlink(dbusMachineID, g.b.path("/etc/machine-id"))
		},
		"D-Bus's a link elsewhere": func(g *aGuest) error {
			if err := os.Remove(g.b.path(dbusMachineID)); err != nil {
				return err
			}

			return os.Symlink("/run/machine-id", g.b.path(dbusMachineID))
		},
	} {
		g := newGuest(t)

		if err := layout(g); err != nil {
			t.Fatal(err)
		}

		if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedIdentity)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s: the fork was marked unique", name)
		}
	}
}

// WHAT A GUEST NEVER HELD IT SHARES WITH NOTHING: no Docker root and no host keys pass,
// and none is made where there was none.
func TestWhatTheGuestNeverHeldIsNotMade(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	for _, path := range []string{"/var/lib/docker", "/etc/ssh"} {
		if err := os.RemoveAll(g.b.path(path)); err != nil {
			t.Fatal(err)
		}
	}

	id, refusal := g.b.Prove(t.Context(), g.clock, time.Now())
	if refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if id.Docker != absent || id.HostKeys != absent {
		t.Errorf("proved %+v, want no Docker identity and no host keys", id)
	}

	if slices.Contains(g.ran, "ssh-keygen -A") {
		t.Error("host keys were made where there were none")
	}

	if _, err := os.Stat(g.b.path("/var/lib/docker/engine-id")); err == nil {
		t.Error("a Docker identity was made where there was no Docker")
	}
}

// WHAT RUNS IS EVERY UNIT WITH A PROCESS IN ITS CGROUP, whatever systemd calls its
// state: a oneshot's daemon left behind among them, an empty unit not, a unit's own
// cgroups below it its own, and a slice only what is in it. A process in a cgroup no
// unit names, in a slice itself or in the root cgroup but for the kernel's threads, is
// reported by its path, which no table knows.
func TestWhatRunsIsEveryUnitWithAProcess(t *testing.T) {
	t.Parallel()

	guest := t.TempDir()
	root := filepath.Join(guest, cgroupRoot)

	// THE ROOT CGROUP holds a thread of the kernel's, which is not reported.
	if err := errors.Join(
		os.MkdirAll(root, 0o755),
		os.WriteFile(filepath.Join(root, "cgroup.procs"), []byte("2\n"), 0o644),
		os.MkdirAll(filepath.Join(guest, "proc", "2"), 0o755),
		os.WriteFile(filepath.Join(guest, "proc", "2", "stat"), []byte(statWith(2, 0, kernelThread)), 0o644),
		os.MkdirAll(filepath.Join(guest, "proc", "77"), 0o755),
		os.WriteFile(filepath.Join(guest, "proc", "77", "stat"), []byte(stat(77, 900)), 0o644),
	); err != nil {
		t.Fatal(err)
	}

	group := func(dir, populated, procs string) {
		t.Helper()

		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := errors.Join(
			os.WriteFile(filepath.Join(root, dir, "cgroup.events"), []byte("populated "+populated+"\nfrozen 0\n"),
				0o644),
			os.WriteFile(filepath.Join(root, dir, "cgroup.procs"), []byte(procs), 0o644),
		); err != nil {
			t.Fatal(err)
		}
	}

	for dir, populated := range map[string]string{
		"init.scope":                                         "1",
		"system.slice/dbus.service":                          "1",
		"system.slice/oneshot-left-a-daemon.service":         "1",
		"system.slice/finished.service":                      "0",
		"system.slice/containerd.service":                    "1",
		"system.slice/containerd.service/nested.scope":       "1",
		"system.slice/system-getty.slice/getty@tty1.service": "1",
		"user.slice/user-1000.slice/session-3.scope":         "1",
		"a-container":    "1",
		"an-empty-group": "0",
	} {
		group(dir, populated, "")
	}

	for _, slice := range []string{"system.slice", "user.slice", "user.slice/user-1000.slice",
		"system.slice/system-getty.slice"} {
		group(slice, "1", "")
	}

	got, err := Units(t.Context(), guest)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"a-container", "init.scope", "system.slice/containerd.service", "system.slice/dbus.service",
		"system.slice/oneshot-left-a-daemon.service", "system.slice/system-getty.slice/getty@tty1.service",
		"user.slice/user-1000.slice/session-3.scope"}
	if !slices.Equal(got, want) {
		t.Errorf("Units = %v, want %v", got, want)
	}

	group("system.slice", "1", "42\n")

	if got, err := Units(t.Context(), guest); err != nil || !slices.Contains(got, "system.slice") {
		t.Errorf("a process in a slice itself: Units = %v, %v; want the slice reported", got, err)
	}

	// A USERSPACE PROCESS IN THE ROOT CGROUP is reported, as "/".
	if err := os.WriteFile(filepath.Join(root, "cgroup.procs"), []byte("2\n77\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got, err := Units(t.Context(), guest); err != nil || !slices.Contains(got, "/") {
		t.Errorf("a process in the root cgroup: Units = %v, %v; want the root reported", got, err)
	}

	if err := os.Remove(filepath.Join(root, "system.slice", "dbus.service", "cgroup.events")); err != nil {
		t.Fatal(err)
	}

	if _, err := Units(t.Context(), guest); err == nil {
		t.Error("a unit whose cgroup cannot be read was left out, want the list refused")
	}
}

// WHAT THE GOLDEN STARTED DOES NOT RUN IN A RELEASED FORK: a process a unit's restart
// left behind is killed, and one anywhere else the barrier did not start again refuses
// the fork. systemd itself, the agent the barrier runs under, and anything started
// after the barrier began, are the fork's to keep.
func TestWhatTheGoldenStartedDoesNotRunInAFork(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	// THE MARK is 1000 s after boot: 100000 ticks.
	g.process(t, "system.slice/cron.service", 700, 5_000)
	g.process(t, "system.slice/cron.service", 900, 100_500)
	g.process(t, "init.scope", 1, 10)
	g.process(t, "system.slice/billet-agent.service", 650, 4_000)
	g.process(t, "system.slice/apt-daily.service", 950, 100_700)
	// THE MARK'S OWN TICK, which may have come before it.
	g.process(t, "system.slice/rsyslog.service", 960, 100_000)

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if !slices.Equal(g.killed, []int{700, 960}) {
		t.Errorf("killed %v, want cron's process the golden started and rsyslog's in the mark's tick", g.killed)
	}

	for name, place := range map[string]func(g *aGuest){
		"a unit the barrier did not start again": func(g *aGuest) {
			g.process(t, "system.slice/unjudged.service", 800, 6_000)
		},
		"a cgroup no unit names": func(g *aGuest) { g.process(t, "default/a-container", 810, 6_000) },
		"a process a kill does not end": func(g *aGuest) {
			g.process(t, "system.slice/cron.service", 820, 6_000)
			g.kill = func(int, func() bool) error { return nil }
		},
		"a kill that fails": func(g *aGuest) {
			g.process(t, "system.slice/cron.service", 830, 6_000)
			g.kill = func(int, func() bool) error { return errors.New("EPERM") }
		},
		"a userspace process in the root cgroup": func(g *aGuest) { g.process(t, "", 840, 6_000) },
		"an unreadable uptime": func(g *aGuest) {
			if err := os.Remove(g.b.path("/proc/uptime")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		g := newGuest(t)
		place(g)

		if g.kill != nil {
			g.b.kill = g.kill
		}

		if refusal := g.prove(t); refusal != guesthold.RefusedServices {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedServices)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s: the fork was marked unique", name)
		}

		// THE TWO MARKS' TICKS are waited out whatever the sweep does.
		if g.slept > 2*tick+sweepWait+sweepPoll {
			t.Errorf("%s: waited %s for what was killed to be gone, want at most %s", name, g.slept, sweepWait)
		}

		if name == "a kill that fails" && g.slept > 2*tick {
			t.Errorf("a kill that fails: waited %s before refusing, want it refused at once", g.slept-2*tick)
		}
	}
}

// A HOST KEY'S DIGEST IS ITS MATERIAL, not its comment: the same keys under another
// hostname are the same identity.
func TestAHostKeysDigestIsItsMaterial(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	before, err := g.b.identity()
	if err != nil {
		t.Fatal(err)
	}

	for _, pub := range []string{"/etc/ssh/ssh_host_ed25519_key.pub", "/etc/ssh/ssh_host_ecdsa_key.pub"} {
		raw := g.read(t, pub)
		if err := os.WriteFile(g.b.path(pub), []byte(strings.Replace(raw, "root@billet-guest", "root@another", 1)),
			0o644); err != nil {
			t.Fatal(err)
		}
	}

	after, err := g.b.identity()
	if err != nil {
		t.Fatal(err)
	}

	if after.HostKeys != before.HostKeys {
		t.Errorf("the same keys under another comment digest %s, want %s", after.HostKeys, before.HostKeys)
	}
}

// A PROCESS IS KILLED ONLY WHILE IT IS THE ONE FOUND: the kill asks whether the pid
// still started when it did, and a pid that now names another process is not signalled.
func TestAProcessIsKilledOnlyWhileItIsTheOneFound(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.process(t, "system.slice/cron.service", 700, 5_000)

	var asked []bool

	g.b.kill = func(pid int, same func() bool) error {
		// THE PID REUSED between the finding and the kill: another process, with a start
		// of its own, which the barrier's own question must tell apart.
		if err := os.WriteFile(g.b.path("/proc/700/stat"), []byte(stat(700, 100_900)), 0o644); err != nil {
			return err
		}

		asked = append(asked, same())

		return nil
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if !slices.Equal(asked, []bool{false}) {
		t.Errorf("same answered %v for a pid that now names another process, want false", asked)
	}
}

// A TIME SPAN IS READ AS SYSTEMCTL SHOW PRINTS IT, and one it does not print is refused,
// never read as no time at all.
func TestATimeSpanIsReadAsSystemctlPrintsIt(t *testing.T) {
	t.Parallel()

	for span, want := range map[string]time.Duration{
		"1min 30s": 90 * time.Second, "90s": 90 * time.Second, "100ms": 100 * time.Millisecond,
		"500us": 500 * time.Microsecond, "2d 3h": 51 * time.Hour, "0": 0, "1w": 7 * 24 * time.Hour,
	} {
		if got, bounded, err := systemdSpan(span); err != nil || !bounded || got != want {
			t.Errorf("systemdSpan(%q) = %s, %t, %v; want %s", span, got, bounded, err, want)
		}
	}

	if _, bounded, err := systemdSpan("infinity"); err != nil || bounded {
		t.Errorf("systemdSpan(infinity) = %t, %v; want unbounded", bounded, err)
	}

	for _, bad := range []string{"", "abc", "5x", "1min x", "-3s"} {
		if _, _, err := systemdSpan(bad); err == nil {
			t.Errorf("systemdSpan(%q) read as a time span", bad)
		}
	}
}

// A SOCKET'S STOP IS GIVEN WHAT SYSTEMD ITSELF GUARANTEES OF WHAT IT STARTS (#1110): twice
// the stop timeout of every unit it triggers, which systemd ends by its kill signal once
// that passes, so a stop slowed by load is waited for rather than refused at a bound of
// its own; a unit systemd never ends is given what is left of the quiet's bound, and one
// whose timeout cannot be read, or a stop that does not end in its bound, leaves the
// golden unfit, never assumed quiet.
func TestASocketsStopIsGivenWhatSystemdGuaranteesOfWhatItStarts(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		timeout   string
		timeoutOK bool
		stopFails bool
		bound     time.Duration
		fit       bool
	}{
		"ninety seconds":    {"1min 30s", true, false, commandBound + 3*time.Minute, true},
		"never ended":       {"infinity", true, false, quietBound, true},
		"unread":            {"", false, false, 0, false},
		"a stop that hangs": {"1min 30s", true, true, commandBound + 3*time.Minute, false},
	} {
		g := newGuest(t)
		g.b.settled = false
		g.sockets = map[string]string{"snapd.socket": "active"}

		var stopBound time.Duration

		inner := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			switch strings.Join(append([]string{cmd}, args...), " ") {
			case "systemctl show --property=Triggers --value snapd.socket":
				return "snapd.service\n", nil
			case "systemctl show --property=TimeoutStopUSec --value snapd.service":
				if !c.timeoutOK {
					return "", errors.New("the bus did not answer")
				}

				return c.timeout + "\n", nil
			case "systemctl stop snapd.socket":
				stopBound = bound

				if c.stopFails {
					return "", errors.New("signal: killed")
				}
			}

			return inner(ctx, bound, cmd, args...)
		}

		g.b.Settle(t.Context())

		why := g.b.Unfit(t.Context())

		switch {
		case c.fit && why != "":
			t.Errorf("%s: Unfit = %q, want fit", name, why)
		case !c.fit && why != guesthold.RefusedServices:
			t.Errorf("%s: Unfit = %q, want %q", name, why, guesthold.RefusedServices)
		}

		if stopBound != c.bound {
			t.Errorf("%s: the stop was given %s, want %s", name, stopBound, c.bound)
		}
	}
}

// A BARRIER THAT PASSES SAYS HOW LONG EACH OF ITS STEPS TOOK (#1910), every one of guesthold's steps
// in its order, and one refused at its first step says none.
func TestABarrierTimesEachOfItsSteps(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused: %s", refusal)
	}

	var names []string
	for _, s := range g.b.Steps() {
		if s.Took < 0 {
			t.Fatalf("step %s took %s", s.Name, s.Took)
		}

		names = append(names, s.Name)
	}

	if !slices.Equal(names, guesthold.StepNames) {
		t.Fatalf("a passing barrier timed %v, want every step in order %v", names, guesthold.StepNames)
	}

	// REFUSED AT ITS FIRST STEP, its kernel's reseed never logged: no step is said.
	g2 := newGuest(t)
	g2.b.log = func() ([]Record, error) { return []Record{{Seq: 374, Message: "something else"}}, nil }

	if _, refusal := g2.b.Prove(t.Context(), g2.clock, time.Now()); refusal != guesthold.RefusedReseed {
		t.Fatalf("Prove = %q, want %q", refusal, guesthold.RefusedReseed)
	}

	if steps := g2.b.Steps(); len(steps) != 0 {
		t.Fatalf("a barrier refused at its first step timed %v, want none", steps)
	}
}

// A BARRIER THAT PASSES SAYS HOW LONG EACH PART OF ITS SLOW STEPS TOOK (#1986): identity's parts in
// their order, and restart's systemd re-exec and every unit it started again, each by its name, every
// one a name the hold may say; one refused at its first step says none.
func TestABarrierTimesTheBarriersParts(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused: %s", refusal)
	}

	var identity, restart []string

	for _, p := range g.b.Parts() {
		if p.Took < 0 {
			t.Fatalf("part %s/%s took %s", p.Step, p.Name, p.Took)
		}

		switch p.Step {
		case "identity":
			identity = append(identity, p.Name)
		case "restart":
			restart = append(restart, p.Name)
		default:
			t.Fatalf("a part of step %q, which is no slow step", p.Step)
		}
	}

	if want := []string{"layouts", "machine-id", "hostname", "ssh-keys", "docker", "read-back"}; !slices.Equal(identity, want) {
		t.Errorf("identity's parts were %v, want %v", identity, want)
	}

	// THE BUS AND SYSTEMD'S RE-EXEC BY THEIR OWN NAMES, an ended unit by its own, the order read, then every
	// other unit killed (#1063) by its reads, its kills, systemd's notice and the reset, then the units
	// restarted together by their restart and their proofs, one restarted alone by its name, then what came.
	if want := []string{"dbus.service", "systemd-reexec", "snapd.service", "batch-order", "quiesce-read",
		"quiesce-kill", "quiesce-notice", "quiesce-reset", "batch-restart", "batch-prove", "cron.service",
		"batch-restart", "batch-prove", "what-came", "own-files"}; !slices.Equal(restart, want) {
		t.Errorf("restart's parts were %v, want %v", restart, want)
	}

	// EACH PART ITS OWN SPAN, never the step's from its start: identity's parts add to no more than the
	// step that holds them.
	var parts, step time.Duration

	for _, p := range g.b.Parts() {
		if p.Step == "identity" {
			parts += p.Took
		}
	}

	for _, s := range g.b.Steps() {
		if s.Name == "identity" {
			step = s.Took
		}
	}

	if parts > step {
		t.Errorf("identity's parts add to %s, past the step's %s", parts, step)
	}
}

// AND ONE REFUSED AT ITS FIRST STEP SAYS NO PART (#1986).
func TestABarrierRefusedAtItsFirstStepTimesNoPart(t *testing.T) {
	t.Parallel()

	// A BARRIER THAT PASSED, then refused: what the pass timed is forgotten.
	g := newGuest(t)

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused: %s", refusal)
	}

	if len(g.b.Parts()) == 0 {
		t.Fatal("a passing barrier timed no part")
	}

	g.b.log = func() ([]Record, error) { return []Record{{Seq: 374, Message: "something else"}}, nil }

	if _, refusal := g.b.Prove(t.Context(), g.clock, time.Now()); refusal != guesthold.RefusedReseed {
		t.Fatalf("Prove = %q, want %q", refusal, guesthold.RefusedReseed)
	}

	if parts := g.b.Parts(); len(parts) != 0 {
		t.Fatalf("a barrier refused at its first step timed %v, want none", parts)
	}
}

// restartsCron names, as a hook's point, the restart that names cron's unit, alone or among others.
const restartsCron = "a restart of cron.service"

// restarts says a command restarts unit, alone or among the units restarted together.
func restarts(name string, args []string, unit string) bool {
	return name == "systemctl" && len(args) > 1 && args[0] == "restart" && slices.Contains(args[1:], unit)
}

// restartsLine says a command line the guest ran restarts unit, alone or among others.
func restartsLine(line, unit string) bool {
	fields := strings.Fields(line)

	return len(fields) > 0 && restarts(fields[0], fields[1:], unit)
}

// unitsKillMode is the KillMode the guest's systemd answers for a unit, beside control-group: cron's
// and containerd's, as the reference image's units say.
var unitsKillMode = map[string]string{"cron.service": "process", "containerd.service": "process"}

// unitsAfter is the After= the guest's systemd answers for a unit, beside what any unit waits for: cron's
// names journald, which its name sorts before, and a target no unit restarted together is.
var unitsAfter = map[string]string{"cron.service": "network.target systemd-journald.service sysinit.target"}

// THE UNITS RESTARTED TOGETHER ARE NAMED IN THEIR OWN ORDER (#939): each after every one among them
// its After= names, and otherwise as found; a cycle after what is free; and an answer that is not
// whole, or none, refused, never taken as an order of nothing.
func TestTheUnitsRestartedTogetherAreNamedInTheirOwnOrder(t *testing.T) {
	t.Parallel()

	paths := []string{"system.slice/a.service", "system.slice/b.service", "system.slice/c.service"}
	answer := func(after ...string) string {
		var blocks []string
		for i, unit := range []string{"a.service", "b.service", "c.service"} {
			blocks = append(blocks, "Id="+unit+"\nAfter="+after[i]+"\nKillMode=control-group\nSendSIGKILL=yes\nFinalKillSignal=9\nRequisite=\n")
		}

		return strings.Join(blocks, "\n")
	}

	for name, c := range map[string]struct {
		shown   string
		err     error
		want    []string
		refused string
	}{
		"waiting for nothing among them": {shown: answer("sysinit.target", "", "basic.target"),
			want: []string{"a.service", "b.service", "c.service"}},
		"the first waiting for the last": {shown: answer("c.service sysinit.target", "", ""),
			want: []string{"b.service", "c.service", "a.service"}},
		"a chain against the names": {shown: answer("b.service", "c.service", ""),
			want: []string{"c.service", "b.service", "a.service"}},
		"a cycle, after what is free": {shown: answer("b.service", "a.service", ""),
			want: []string{"c.service", "a.service", "b.service"}},
		"a cycle what is first waits on": {shown: answer("b.service", "c.service", "b.service"),
			want: []string{"b.service", "a.service", "c.service"}},
		"one cycle through all three": {shown: answer("b.service", "a.service c.service", "b.service"),
			want: []string{"a.service", "b.service", "c.service"}},
		"one waiting for itself": {shown: answer("a.service", "", ""),
			want: []string{"a.service", "b.service", "c.service"}},
		"one waiting for two": {shown: answer("b.service c.service", "", ""),
			want: []string{"b.service", "c.service", "a.service"}},
		// A WHOLE ANSWER BESIDE AN ERROR is no order: systemctl answered it failing.
		"no answer": {shown: answer("", "", ""), err: errors.New("failed"), refused: "read the order"},
		"a unit missing": {shown: "Id=a.service\nAfter=\nKillMode=mixed\nSendSIGKILL=yes\nFinalKillSignal=9\nRequisite=\n\n" +
			"Id=b.service\nAfter=\nKillMode=mixed\nSendSIGKILL=yes\nFinalKillSignal=9\nRequisite=\n",
			refused: "did not answer the order of every unit"},
		"another unit": {shown: strings.Replace(answer("", "", ""), "Id=b.service", "Id=d.service", 1),
			refused: "is not whole"},
		"its After= gone": {shown: strings.Replace(answer("", "", ""), "Id=c.service\nAfter=\n", "Id=c.service\n", 1),
			refused: "is not whole"},
		"its KillMode gone": {shown: strings.Replace(answer("", "", ""), "KillMode=control-group\nSendSIGKILL=yes\nFinalKillSignal=9\nRequisite=\n\nId=b",
			"SendSIGKILL=yes\nFinalKillSignal=9\nRequisite=\n\nId=b", 1), refused: "is not whole"},
		"its SendSIGKILL gone": {shown: strings.Replace(answer("", "", ""), "SendSIGKILL=yes\nFinalKillSignal=9\nRequisite=\n\nId=b",
			"FinalKillSignal=9\nRequisite=\n\nId=b", 1), refused: "is not whole"},
		"its FinalKillSignal gone": {shown: strings.Replace(answer("", "", ""), "FinalKillSignal=9\nRequisite=\n\nId=b",
			"Requisite=\n\nId=b", 1), refused: "is not whole"},
		"its Requisite gone": {shown: strings.Replace(answer("", "", ""), "Requisite=\n\nId=b", "\nId=b", 1),
			refused: "is not whole"},
		"another property in its Requisite's place": {shown: strings.Replace(answer("", "", ""), "Requisite=\n\nId=b",
			"Before=\n\nId=b", 1), refused: "is not whole"},
		"a FinalKillSignal that is no signal": {shown: strings.Replace(answer("", "", ""), "FinalKillSignal=9",
			"FinalKillSignal=SIGKILL", 1), refused: "FinalKillSignal"},
		"a FinalKillSignal of nothing": {shown: strings.Replace(answer("", "", ""), "FinalKillSignal=9",
			"FinalKillSignal=0", 1), refused: "FinalKillSignal"},
		"a SendSIGKILL the barrier does not know": {shown: strings.Replace(answer("", "", ""), "SendSIGKILL=yes",
			"SendSIGKILL=maybe", 1), refused: "SendSIGKILL"},
		"a KillMode the barrier does not know": {shown: strings.Replace(answer("", "", ""), "KillMode=control-group",
			"KillMode=whatever", 1), refused: "kill mode"},
		"another property in its After='s place": {shown: strings.Replace(answer("", "", ""), "Id=c.service\nAfter=\n",
			"Id=c.service\nBefore=\n", 1), refused: "is not whole"},
		"something more": {shown: strings.Replace(answer("", "", ""), "Id=c.service\n",
			"Id=c.service\nBefore=a.service\n", 1), refused: "is not whole"},
		"what cannot be read": {shown: "Id=a.service\nnot a property\n", refused: "cannot read"},
	} {
		var asked []string

		b := &Barrier{output: func(_ context.Context, _ time.Duration, cmd string, args ...string) (string, error) {
			asked = append([]string{cmd}, args...)

			return c.shown, c.err
		}}

		got, err := b.inOrder(t.Context(), paths)
		if want := "systemctl show --property=Id --property=After --property=KillMode --property=SendSIGKILL --property=FinalKillSignal --property=Requisite a.service b.service c.service"; strings.Join(asked, " ") != want {
			t.Errorf("%s: asked %q, want %q", name, asked, want)
		}

		if c.want == nil {
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%s: ordered %v (%v), want a refusal saying %q", name, got, err, c.refused)
			}

			continue
		}

		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		var names []string
		for _, p := range got.paths {
			names = append(names, filepath.Base(p))
		}

		if !slices.Equal(names, c.want) {
			t.Errorf("%s: ordered %v, want %v", name, names, c.want)
		}

		// A CYCLE SAID, AND NONE WHERE THERE IS NONE: its units are restarted alone.
		if cyclic := strings.Contains(name, "cycle"); got.cyclic != cyclic {
			t.Errorf("%s: cyclic %t, want %t", name, got.cyclic, cyclic)
		}
	}
}

// WHAT A UNIT'S ORDER SAYS OF ITS RESTART (#939): one whose KillMode leaves its children restarted
// alone, by its place in the order.
func TestTheOrderSaysWhatIsRestartedAlone(t *testing.T) {
	t.Parallel()

	paths := []string{"system.slice/a.service", "system.slice/b.service", "system.slice/c.service",
		"system.slice/d.service"}

	for name, c := range map[string]struct {
		after, modes, kills, finals, requisites []string
		alone                                   []bool
	}{
		"none waiting, none leaving its children": {after: []string{"", "", "", ""},
			modes: []string{"control-group", "mixed", "control-group", "mixed"}, alone: []bool{false, false, false, false}},
		"process and none leave their children": {after: []string{"", "", "", ""},
			modes: []string{"process", "control-group", "none", "mixed"}, alone: []bool{true, false, true, false}},
		"a stop sending no SIGKILL leaves them too": {after: []string{"", "", "", ""},
			modes: []string{"mixed", "control-group", "control-group", "mixed"}, kills: []string{"no", "yes", "no", "yes"},
			alone: []bool{true, false, true, false}},
		"a last signal not SIGKILL leaves them too": {after: []string{"", "", "", ""},
			modes: []string{"mixed", "control-group", "control-group", "mixed"}, finals: []string{"9", "3", "9", "15"},
			alone: []bool{false, true, false, true}},
		// A AND B, WHICH IT REQUIRES; C AND D AS EACH REQUIRES THE OTHER.
		"requiring another among them active": {after: []string{"", "", "", ""},
			modes: []string{"mixed", "mixed", "mixed", "mixed"}, requisites: []string{"b.service", "", "d.service x.target", "c.service"},
			alone: []bool{true, true, true, true}},
		// B AND C, WHICH A REQUIRES, never down together, nor with a.
		"requiring two among them active": {after: []string{"", "", "", ""},
			modes: []string{"mixed", "mixed", "mixed", "mixed"}, requisites: []string{"b.service c.service", "", "", ""},
			alone: []bool{true, true, true, false}},
		"requiring only what is not among them, or itself": {after: []string{"", "", "", ""},
			modes: []string{"mixed", "mixed", "mixed", "mixed"}, requisites: []string{"x.service", "b.service", "", ""},
			alone: []bool{false, false, false, false}},
		// ORDERED b, c, a, d: a after c after b; the alone marks follow the units to their places.
		"a chain of three, against the names": {after: []string{"c.service", "", "b.service", ""},
			modes: []string{"process", "control-group", "control-group", "control-group"},
			alone: []bool{false, false, true, false}},
		"the end of a long chain waiting on its head too": {after: []string{"", "a.service", "b.service", "c.service a.service"},
			modes: []string{"mixed", "mixed", "mixed", "mixed"}, alone: []bool{false, false, false, false}},
		"two waiting on one": {after: []string{"", "a.service", "a.service", "b.service c.service"},
			modes: []string{"mixed", "mixed", "mixed", "mixed"}, alone: []bool{false, false, false, false}},
	} {
		var blocks []string
		for i, unit := range []string{"a.service", "b.service", "c.service", "d.service"} {
			kill, final := "yes", "9"
			if c.kills != nil {
				kill = c.kills[i]
			}

			if c.finals != nil {
				final = c.finals[i]
			}

			requisite := ""
			if c.requisites != nil {
				requisite = c.requisites[i]
			}

			blocks = append(blocks, "Id="+unit+"\nAfter="+c.after[i]+"\nKillMode="+c.modes[i]+"\nSendSIGKILL="+kill+
				"\nFinalKillSignal="+final+"\nRequisite="+requisite+"\n")
		}

		b := &Barrier{output: func(context.Context, time.Duration, string, ...string) (string, error) {
			return strings.Join(blocks, "\n"), nil
		}}

		got, err := b.inOrder(t.Context(), paths)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		if !slices.Equal(got.alone, c.alone) || got.cyclic {
			t.Errorf("%s: alone %v, cyclic %t; want alone %v, no cycle", name, got.alone, got.cyclic, c.alone)
		}
	}
}

// A CYCLE AMONG THE UNITS RESTARTS EVERY ONE ALONE (#939): their jobs pending at once could wait for
// each other for good, or be refused by systemd, where one after another they come back.
func TestACycleAmongTheUnitsRestartsEachAlone(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		answer, err := output(ctx, bound, cmd, args...)
		if len(args) > 3 && args[0] == "show" && args[3] == "--property=KillMode" {
			answer = strings.Replace(answer, "Id=rsyslog.service\nAfter=sysinit.target system.slice",
				"Id=rsyslog.service\nAfter=systemd-journald.service", 1)
			answer = strings.Replace(answer, "Id=systemd-journald.service\nAfter=sysinit.target system.slice",
				"Id=systemd-journald.service\nAfter=rsyslog.service", 1)
		}

		return answer, err
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a fork whose units' After= holds a cycle: Prove refused %q", refusal)
	}

	// EACH RESTARTED ALONE AND PROVED BEFORE THE NEXT RESTART, or what came is looked for.
	for _, unit := range []string{"cron.service", "rsyslog.service", "systemd-journald.service",
		"systemd-networkd.service", "systemd-timesyncd.service"} {
		restart := slices.Index(g.ran, "systemctl restart "+unit)
		next := len(g.ran)

		if restart >= 0 {
			if i := slices.IndexFunc(g.ran[restart+1:], func(line string) bool {
				return strings.HasPrefix(line, "systemctl restart ") || line == "systemctl list-jobs --no-legend --no-pager"
			}); i >= 0 {
				next = restart + 1 + i
			}
		}

		proved := slices.Index(g.ran, "systemctl is-active --quiet "+unit)
		if restart < 0 || proved < restart || proved > next {
			t.Errorf("%s restarted at %d, proved at %d, the next at %d: the barrier ran %v", unit, restart, proved,
				next, g.ran)
		}
	}

	if slices.ContainsFunc(g.ran, func(line string) bool {
		fields := strings.Fields(line)

		return len(fields) > 3 && fields[0] == "systemctl" && fields[1] == "restart"
	}) {
		t.Errorf("units of a cycle were restarted together: the barrier ran %v", g.ran)
	}
}

// A CYCLE IS BROKEN AT A UNIT OF ONE NO WAIT LEADS OUT OF, among the units not placed (#939): what
// is placed already waits for nothing, so a wait on it neither keeps a unit out of its cycle nor
// leads anywhere.
func TestACycleIsBrokenWhereNoWaitLeadsOut(t *testing.T) {
	t.Parallel()

	// c waits for a; a for b and for d, placed already; b for a.
	waits := [][]int{{1}, {2, 3}, {1}, nil}

	if got := sinkCycle(waits, []bool{false, false, false, true}); got != 1 {
		t.Errorf("broken at %d, want 1: a, whose cycle with b no wait leads out of", got)
	}
}

// EVERY UNIT IS KILLED BEFORE ANY STARTS AGAIN (#1063), one restarted alone among them: none started again
// can ask one still the golden's. Each still starts again at its place: cron, restarted alone, only once
// the run before it is proved running, and before the run after it is restarted.
func TestEveryUnitIsKilledBeforeAnyStartsAgain(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	killed := func(unit string) bool {
		raw, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/" + unit + "/cgroup.kill"))
		if err != nil {
			t.Errorf("read %s's cgroup.kill: %v", unit, err)
		}

		return string(raw) == "1"
	}

	units := []string{"cron.service", "rsyslog.service", "systemd-journald.service", "systemd-networkd.service",
		"systemd-timesyncd.service"}

	var (
		first                        = true
		allAtFirst                   bool
		runProvedAtCron, cronStarted bool
	)

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		line := strings.Join(append([]string{cmd}, args...), " ")

		switch {
		case strings.HasPrefix(line, "systemctl restart ") && line != "systemctl restart dbus.service" && first:
			first = false
			allAtFirst = !slices.ContainsFunc(units, func(u string) bool { return !killed(u) })
		case line == "systemctl restart cron.service":
			cronStarted = true
			runProvedAtCron = slices.Contains(g.ran, "systemctl is-active --quiet systemd-journald.service")
		case line == "systemctl restart systemd-networkd.service systemd-timesyncd.service" && !cronStarted:
			t.Error("the run after cron was restarted before cron")
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if first || !allAtFirst {
		t.Errorf("a unit started again before every one was killed whole (any restarted %t)", !first)
	}

	if !cronStarted || !runProvedAtCron {
		t.Errorf("cron was restarted before the run before it was proved running (restarted %t)", cronStarted)
	}
}

// killedSinceTheQuiesce sets each of units' cgroup.kill back to a time long past as the quiesce resets what it
// killed, after its kills, and answers whether each was written since by the time it is asked: a kill at
// its place. The fake reads a written cgroup.kill as its processes gone, so its content is left as it is.
// Only the quiesce's reset is noted, the first whose units the barrier does not end, and asking before
// one ran fails the test.
func killedSinceTheQuiesce(t *testing.T, g *aGuest, units ...string) func(unit string) bool {
	t.Helper()

	past := time.Unix(1, 0)

	kill := func(unit string) string {
		return g.b.path(cgroupRoot + "/" + unit + "/cgroup.kill")
	}

	var (
		mu    sync.Mutex
		noted bool
	)

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		mu.Lock()
		quiesce := !noted && cmd == "systemctl" && len(args) > 1 && args[0] == "reset-failed" && !ended[args[1]]
		if quiesce {
			noted = true

			for _, unit := range units {
				if err := os.Chtimes(kill(unit), past, past); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Errorf("set %s's cgroup.kill back: %v", unit, err)
				}
			}
		}
		mu.Unlock()

		return output(ctx, bound, cmd, args...)
	}

	return func(unit string) bool {
		mu.Lock()
		defer mu.Unlock()

		if !noted {
			t.Errorf("no quiesce reset was seen, so whether %s was killed since cannot be told", unit)

			return false
		}

		info, err := os.Stat(kill(unit))
		if errors.Is(err, os.ErrNotExist) {
			return false
		}

		if err != nil {
			t.Errorf("stat %s's cgroup.kill: %v", unit, err)

			return false
		}

		return info.ModTime().After(past)
	}
}

// A UNIT RESTARTED ALONE IS KILLED AGAIN AT ITS PLACE ONLY IF SOMETHING STARTED IT SINCE THE QUIESCE
// (#1063): a main process systemd names since, its own Restart='s or one a unit restarted earlier
// activated, would be stopped alone by the restart, its children left beside the new one; one systemd
// names none for, or the one it named before the kill, holds nothing to leave.
func TestAUnitRestartedAloneIsKilledAgainOnlyIfStartedSince(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		since  string
		killed bool
	}{
		"nothing started it since":          {},
		"its own Restart= started it since": {since: "404", killed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			g := newGuest(t)
			g.pids = map[string]string{"cron.service": "301"}

			if c.since != "" {
				g.restartedAs = map[string]string{"cron.service": c.since}
			}

			killed := killedSinceTheQuiesce(t, g, "system.slice/cron.service")

			if refusal := g.prove(t); refusal != "" {
				t.Fatalf("Prove refused %q", refusal)
			}

			if got := killed("system.slice/cron.service"); got != c.killed {
				t.Errorf("cron killed again at its place = %t, want %t: the barrier ran %v", got, c.killed, g.ran)
			}
		})
	}
}

// A RUN IS NAMED IN ITS OWN ORDER, NEVER BY NAME (#939): networkd ordered after timesyncd, whose name
// sorts after its, is named after it in the one call that restarts them.
func TestARunIsNamedInItsOwnOrder(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		answer, err := output(ctx, bound, cmd, args...)
		if len(args) > 3 && args[0] == "show" && args[3] == "--property=KillMode" {
			answer = strings.Replace(answer, "Id=systemd-networkd.service\nAfter=sysinit.target system.slice",
				"Id=systemd-networkd.service\nAfter=systemd-timesyncd.service", 1)
		}

		return answer, err
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if want := "systemctl restart systemd-timesyncd.service systemd-networkd.service"; !slices.Contains(g.ran, want) {
		t.Errorf("no %q: the barrier ran %v", want, g.ran)
	}

	if bound := g.bounds["systemctl restart systemd-timesyncd.service systemd-networkd.service"]; bound != 2*commandBound {
		t.Errorf("the run was bounded by %s, want %s", bound, 2*commandBound)
	}
}

// A UNIT SYSTEMD GAVE NO CGROUP IS ASKED AGAIN BEFORE ANY UNIT IS KILLED (#939, #1063): it may start at
// any moment, so its cgroup is the last read before the quiesce's kills, which follow one another with
// nothing between; one it has by then is killed with the rest, and its run is restarted in one call.
func TestAUnitWithNoCgroupIsReadAgainBeforeAnyKill(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	asked := 0
	rsyslogKilledAtReread := false

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl show --property=ControlGroup --value systemd-journald.service" {
			asked++
			if asked == 1 {
				return "\n", nil
			}

			raw, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/rsyslog.service/cgroup.kill"))
			if err != nil {
				return "", err
			}

			rsyslogKilledAtReread = string(raw) == "1"
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a batch whose unit had no cgroup when read: Prove refused %q", refusal)
	}

	if asked != 2 {
		t.Errorf("journald's cgroup was asked %d times, want twice: with its run, and again before the kills", asked)
	}

	if rsyslogKilledAtReread {
		t.Error("rsyslog, before journald in its batch, was killed before journald was asked again")
	}

	if !slices.Contains(g.ran, "systemctl restart rsyslog.service systemd-journald.service") {
		t.Errorf("the batch was not restarted together: the barrier ran %v", g.ran)
	}

	if raw, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/systemd-journald.service/cgroup.kill")); err != nil ||
		string(raw) != "1" {
		t.Errorf("journald, given its cgroup again, was not killed by it (%q, %v)", raw, err)
	}
}

// A BATCH WITH A UNIT READ WITH NO CGROUP REFUSES ON ITS UNITS' FAILURES (#939): a restart or a proof that
// fails refuses the fork, and nothing after it runs.
func TestABatchWithAnEmptyCgroupRefusesOnAFailure(t *testing.T) {
	t.Parallel()

	for _, failing := range []string{"systemctl restart rsyslog.service systemd-journald.service",
		"systemctl is-active --quiet rsyslog.service", "systemctl is-active --quiet systemd-journald.service"} {
		g := newGuest(t)
		asked, fired := 0, false

		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			line := strings.Join(append([]string{cmd}, args...), " ")
			if line == "systemctl show --property=ControlGroup --value systemd-journald.service" {
				asked++
				if asked == 1 {
					return "\n", nil
				}
			}

			if line == failing {
				fired = true

				return "", errors.New("failed")
			}

			return output(ctx, bound, cmd, args...)
		}

		if refusal := g.prove(t); refusal != guesthold.RefusedServices || !fired {
			t.Errorf("%s failing in a batch read with no cgroup: Prove = %q (fired %t), want %q", failing, refusal,
				fired, guesthold.RefusedServices)
		}

		if slices.Contains(g.ran, "systemctl list-jobs --no-legend --no-pager") {
			t.Errorf("%s failing: the barrier went on past the restart", failing)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s failing: the fork was marked unique", failing)
		}
	}
}

// A RUN OF EVERY UNIT IS GIVEN AS LONG AS ALL OF THEM ONE AFTER ANOTHER (#939): cron's KillMode as a
// control group's, the rank is one run of five.
func TestARunIsGivenAsLongAsItsUnitsAlone(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		answer, err := output(ctx, bound, cmd, args...)
		if len(args) > 3 && args[0] == "show" && args[3] == "--property=KillMode" {
			answer = strings.Replace(answer, "KillMode=process", "KillMode=control-group", 1)
		}

		return answer, err
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	run := "systemctl restart rsyslog.service systemd-journald.service cron.service systemd-networkd.service " +
		"systemd-timesyncd.service"
	if bound, ok := g.bounds[run]; !ok || bound != 5*commandBound {
		t.Errorf("the run of five was bounded by %s (asked %t), want %s", bound, ok, 5*commandBound)
	}
}

// A WRONG CGROUP IN THE QUIESCE'S READS REFUSES BEFORE ANY UNIT IS KILLED (#939, #1063), whatever else
// they held: an empty cgroup beside it never discards it.
func TestAWrongCgroupInARunRefusesBeforeItsKills(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	asked := 0

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		switch strings.Join(append([]string{cmd}, args...), " ") {
		case "systemctl show --property=ControlGroup --value rsyslog.service":
			asked++
			if asked == 1 {
				return "/other.slice/rsyslog.service\n", nil
			}
		case "systemctl show --property=ControlGroup --value systemd-journald.service":
			return "\n", nil
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a run whose unit systemd places elsewhere: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	for _, unit := range []string{"rsyslog.service", "systemd-journald.service"} {
		if raw, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/" + unit + "/cgroup.kill")); err != nil || string(raw) == "1" {
			t.Errorf("%s was killed (%q, %v) though its run's reads refused", unit, raw, err)
		}

		if slices.ContainsFunc(g.ran, func(line string) bool { return restartsLine(line, unit) }) {
			t.Errorf("%s was restarted though its run's reads refused", unit)
		}
	}
}

// A UNIT WHOSE KILL IN THE QUIESCE FAILS REFUSES BEFORE ANY UNIT STARTS AGAIN (#939, #1063).
func TestABatchedUnitsKillFailingRefuses(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	if err := os.Remove(g.b.path(cgroupRoot + "/system.slice/systemd-journald.service/cgroup.kill")); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a batched unit whose cgroup could not be killed: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	if slices.ContainsFunc(g.ran, func(line string) bool { return restartsLine(line, "rsyslog.service") }) {
		t.Error("the run was restarted though a kill of it failed")
	}

	if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
		t.Error("the fork was marked unique")
	}
}

// A UNIT REQUIRING ANOTHER OF ITS RANK ACTIVE IS RESTARTED ALONE, ONCE THAT ONE RUNS AGAIN (#939):
// journald's Requisite= on rsyslog, which its order puts before it.
func TestAUnitRequiringAnotherActiveIsRestartedAloneAfterIt(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	killed := killedSinceTheQuiesce(t, g, "system.slice/systemd-journald.service", "system.slice/rsyslog.service")

	// NAMED NO MAIN PROCESS, as a oneshot that left a daemon is: never quiesced, each is still the golden's
	// and is killed at its place all the same.
	g.pids = map[string]string{"systemd-journald.service": "0", "rsyslog.service": "0"}

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		answer, err := output(ctx, bound, cmd, args...)
		if len(args) > 3 && args[0] == "show" && args[3] == "--property=KillMode" {
			journald := strings.Index(answer, "Id=systemd-journald.service\n")
			if journald < 0 {
				return answer, errors.New("no journald in the order's answer")
			}

			answer = answer[:journald] + strings.Replace(answer[journald:], "Requisite=\n",
				"Requisite=rsyslog.service\n", 1)
		}

		return answer, err
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	restarted := slices.Index(g.ran, "systemctl restart systemd-journald.service")
	proved := slices.Index(g.ran, "systemctl is-active --quiet rsyslog.service")

	if restarted < 0 || proved < 0 || restarted < proved {
		t.Errorf("journald restarted alone at %d, rsyslog proved at %d: the barrier ran %v", restarted, proved, g.ran)
	}

	if slices.ContainsFunc(g.ran, func(line string) bool {
		return restartsLine(line, "systemd-journald.service") && restartsLine(line, "rsyslog.service")
	}) {
		t.Error("journald was restarted together with rsyslog, which it requires active")
	}

	// NEITHER KILLED IN THE QUIESCE (#1063): killed together, neither could start first; each is killed at
	// its place, while what it requires runs.
	quiesce := slices.IndexFunc(g.ran, func(line string) bool {
		return strings.HasPrefix(line, "systemctl reset-failed ") && strings.Contains(line, "cron.service")
	})
	if quiesce < 0 {
		t.Fatalf("no quiesce: the barrier ran %v", g.ran)
	}

	for _, unit := range []string{"systemd-journald.service", "rsyslog.service"} {
		if strings.Contains(g.ran[quiesce], unit) {
			t.Errorf("%s, of a Requisite=, was quiesced: %q", unit, g.ran[quiesce])
		}

		if !killed("system.slice/" + unit) {
			t.Errorf("%s, of a Requisite=, was not killed at its place: the barrier ran %v", unit, g.ran)
		}
	}
}

// A WRONG CGROUP AFTER AN EMPTY ONE IN A RUN'S READS STILL REFUSES BEFORE ANY KILL (#939): every read
// is finished before the run is restarted, together or one unit at a time.
func TestAWrongCgroupAfterAnEmptyOneRefusesBeforeAnyKill(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	asked := 0

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		switch strings.Join(append([]string{cmd}, args...), " ") {
		case "systemctl show --property=ControlGroup --value rsyslog.service":
			asked++
			if asked == 1 {
				return "\n", nil
			}
		case "systemctl show --property=ControlGroup --value systemd-journald.service":
			return "/other.slice/systemd-journald.service\n", nil
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	if asked != 1 {
		t.Errorf("rsyslog's cgroup was asked %d times, want once, the run refused at its reads", asked)
	}

	for _, unit := range []string{"rsyslog.service", "systemd-journald.service"} {
		if raw, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/" + unit + "/cgroup.kill")); err != nil || string(raw) == "1" {
			t.Errorf("%s was killed (%q, %v) though its run's reads refused", unit, raw, err)
		}

		if slices.ContainsFunc(g.ran, func(line string) bool { return restartsLine(line, unit) }) {
			t.Errorf("%s was restarted though its run's reads refused", unit)
		}
	}
}

// A NEWCOMER SYSTEMD NAMES NO CGROUP IS NOT JUDGED (#939): the cgroup found is not one systemd
// says is its unit's, so what runs in it is no unit's word; one placed elsewhere is in
// TestAUnitThatCameWhileTheBarrierRanIsDated.
func TestANewcomerSystemdNamesNoCgroupRefuses(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.appear = []string{"system.slice/apt-daily.service"}
	g.startedAt = map[string]uint64{"apt-daily.service": 1_000_500_000}

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl show --property=ControlGroup --value apt-daily.service" {
			return "\n", nil
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a unit that came with no cgroup of systemd's: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}
}

// batchedCron is a guest whose cron leaves no children (its KillMode control-group), so it is one of
// the run of five it sits in the middle of, and whose cron the bus's restart has ended: systemd names it
// no cgroup, and the cgroup the barrier found holds no process; again answers its second read of cron's
// cgroup, "" for none.
func batchedCron(t *testing.T, again string, populated bool) (*aGuest, *int, *[]string) {
	t.Helper()

	g := newGuest(t)
	asked := 0

	var reads []string

	events := "populated 0\n"
	if populated {
		events = "populated 1\n"
	}

	if err := os.WriteFile(g.b.path(cgroupRoot+"/system.slice/cron.service/cgroup.events"), []byte(events),
		0o644); err != nil {
		t.Fatal(err)
	}

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if len(args) == 4 && args[0] == "show" && args[1] == "--property=ControlGroup" {
			reads = append(reads, args[3])
		}

		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl show --property=ControlGroup --value cron.service" {
			asked++
			if asked == 1 || again == "" {
				return "\n", nil
			}

			return again + "\n", nil
		}

		answer, err := output(ctx, bound, cmd, args...)
		if len(args) > 3 && args[0] == "show" && args[3] == "--property=KillMode" {
			cron := strings.Index(answer, "Id=cron.service\n")
			if cron < 0 {
				return answer, errors.New("no cron in the order's answer")
			}

			answer = answer[:cron] + strings.Replace(answer[cron:], "KillMode=process\n", "KillMode=control-group\n", 1)
		}

		return answer, err
	}

	return g, &asked, &reads
}

// THE QUIESCE RESETS ONLY WHAT IT KILLED, AND A RESET THAT FAILS REFUSES NOTHING (#1063): reset-failed of a
// unit systemd has unloaded, as the bus's restart leaves units of every fork, answers "not loaded" and exits
// 1 (measured on systemd 255.4-1ubuntu8.18 on billet-testenv's Ubuntu 24.04 host, 2026-12-15).
func TestTheQuiesceResetsOnlyWhatItKilledAndAFailedResetRefusesNothing(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := os.WriteFile(g.b.path(cgroupRoot+"/system.slice/cron.service/cgroup.events"), []byte("populated 0\n"),
		0o644); err != nil {
		t.Fatal(err)
	}

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		line := strings.Join(append([]string{cmd}, args...), " ")

		switch {
		case line == "systemctl show --property=ControlGroup --value cron.service":
			return "\n", nil
		case strings.HasPrefix(line, "systemctl reset-failed ") && !slices.Contains(args, "snapd.service"):
			// RECORDED AS RUN, then answered as systemd answers an unloaded unit.
			if _, err := output(ctx, bound, cmd, args...); err != nil {
				return "", err
			}

			return "", errors.New("Failed to reset failed state of unit: Unit not loaded.")
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a failed reset refused the fork: %q", refusal)
	}

	reset := slices.IndexFunc(g.ran, func(line string) bool {
		return strings.HasPrefix(line, "systemctl reset-failed ") && strings.Contains(line, "rsyslog.service")
	})
	if reset < 0 {
		t.Fatalf("no reset of what the quiesce killed: the barrier ran %v", g.ran)
	}

	if strings.Contains(g.ran[reset], "cron.service") {
		t.Errorf("the reset named cron, which systemd named no cgroup and the quiesce never killed: %q", g.ran[reset])
	}
}

// A UNIT THE BUS ENDED JOINS ITS BATCH (#939): systemd names it no cgroup once the bus's restart has ended
// it, so the quiesce has nothing of it to kill; asked again before the kills, it is restarted with the
// rest of its run in one call. Measured on v0.74's image (2026-12-14): five such units cut every restore's run into four
// batches, which bought nothing over one unit at a time.
func TestAUnitTheBusEndedJoinsItsBatch(t *testing.T) {
	t.Parallel()

	g, asked, reads := batchedCron(t, "", false)

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	// CRON ASKED AGAIN ONLY ONCE THE WHOLE RUN WAS READ: after timesyncd, last in its run.
	again := -1

	for i, unit := range *reads {
		if unit == "cron.service" {
			again = i
		}
	}

	if first := slices.Index(*reads, "systemd-timesyncd.service"); first < 0 || again < first {
		t.Errorf("cron's cgroup was asked again before the run was read whole: %q", *reads)
	}

	var restarts []string

	for _, line := range g.ran {
		if strings.HasPrefix(line, "systemctl restart ") && !strings.Contains(line, "dbus.service") {
			restarts = append(restarts, strings.TrimPrefix(line, "systemctl restart "))
		}
	}

	if want := []string{"rsyslog.service systemd-journald.service cron.service systemd-networkd.service " +
		"systemd-timesyncd.service"}; !slices.Equal(restarts, want) {
		t.Errorf("the run was restarted as %q, want %q", restarts, want)
	}

	if *asked != 2 {
		t.Errorf("cron's cgroup was asked %d times, want twice: with its run, and again before the kills", *asked)
	}

	// NOTHING KILLED, NOTHING WAITED FOR: cron, with no cgroup, is never asked its main process.
	for _, line := range g.ran {
		if strings.HasPrefix(line, "systemctl show --property=MainPID ") && strings.Contains(line, "cron.service") {
			t.Errorf("cron, which its batch did not kill, was asked its main process: %q", line)
		}
	}

	var restart []string

	for _, p := range g.b.Parts() {
		if p.Step == "restart" {
			restart = append(restart, p.Name)
		}
	}

	if want := []string{"dbus.service", "systemd-reexec", "snapd.service", "batch-order", "quiesce-read",
		"quiesce-kill", "quiesce-notice", "quiesce-reset", "batch-restart", "batch-prove", "what-came",
		"own-files"}; !slices.Equal(restart, want) {
		t.Errorf("restart's parts were %v, want %v", restart, want)
	}
}

// A UNIT ASKED AGAIN IN ANOTHER CGROUP REFUSES BEFORE ANY OF ITS BATCH IS KILLED (#939): the cgroup systemd
// names it now is not the one the barrier found, and nothing of the batch was killed by a read before it.
func TestAUnitReadAgainInAnotherCgroupRefusesBeforeAnyKill(t *testing.T) {
	t.Parallel()

	g, _, _ := batchedCron(t, "/other.slice/cron.service", false)

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a unit read again in another cgroup: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	for _, unit := range []string{"rsyslog.service", "systemd-journald.service", "systemd-networkd.service",
		"systemd-timesyncd.service"} {
		if raw, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/" + unit + "/cgroup.kill")); err != nil ||
			string(raw) == "1" {
			t.Errorf("%s was killed (%q, %v) though its batch's reads refused", unit, raw, err)
		}
	}
}

// A REFUSED FORK RECORDS WHERE IT WAS REFUSED (#2065), by the step it was in, the check and the unit,
// for its hold to answer: a batched unit's kill that failed, a unit that did not stay active, a clock
// that cannot be set, and an unknown unit at the judgement; a fork that passed records nothing.
func TestARefusedForkRecordsWhereItWasRefused(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		setup func(t *testing.T, g *aGuest)
		want  guesthold.RefusalCheck
	}{
		"a batched unit's kill": {func(t *testing.T, g *aGuest) {
			t.Helper()

			if err := os.Remove(g.b.path(cgroupRoot + "/system.slice/systemd-journald.service/cgroup.kill")); err != nil {
				t.Fatal(err)
			}
		}, guesthold.RefusalCheck{Step: "restart", Check: "kill", Unit: "systemd-journald.service"}},
		"a unit that did not stay active": {func(t *testing.T, g *aGuest) {
			t.Helper()

			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
				if strings.Join(append([]string{cmd}, args...), " ") == "systemctl is-active --quiet cron.service" {
					return "", errors.New("inactive")
				}

				return output(ctx, bound, cmd, args...)
			}
		}, guesthold.RefusalCheck{Step: "restart", Check: "inactive", Unit: "cron.service"}},
		"a clock that cannot be set": {func(t *testing.T, g *aGuest) {
			t.Helper()

			g.b.setClock = func(time.Time) error { return errors.New("EPERM") }
		}, guesthold.RefusalCheck{Step: "sweep", Check: "clock"}},
		// THE INNERMOST CHECK, its unit with it: a kill that failed on a cgroup systemd places elsewhere.
		"a wrong cgroup at a kill": {func(t *testing.T, g *aGuest) {
			t.Helper()

			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
				if strings.Join(append([]string{cmd}, args...), " ") == "systemctl show --property=ControlGroup --value cron.service" {
					return "/other.slice/cron.service\n", nil
				}

				return output(ctx, bound, cmd, args...)
			}
		}, guesthold.RefusalCheck{Step: "restart", Check: "cgroup", Unit: "cron.service"}},
		// A NEWCOMER WHOSE START CANNOT BE TOLD, by its name.
		"a newcomer whose start cannot be told": {func(t *testing.T, g *aGuest) {
			t.Helper()

			g.appear = []string{"system.slice/apt-daily.service"}
			g.cgroup(t, "system.slice/apt-daily.service")

			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
				if strings.Join(append([]string{cmd}, args...), " ") ==
					"systemctl show --property=InactiveExitTimestampMonotonic --value apt-daily.service" {
					return "", errors.New("no bus")
				}

				return output(ctx, bound, cmd, args...)
			}
		}, guesthold.RefusalCheck{Step: "sweep", Check: "newcomer", Unit: "apt-daily.service"}},
		// A CGROUP NO UNIT NAMES is said with no unit: only a unit's name reaches the node.
		"an unknown cgroup no unit names": {func(t *testing.T, g *aGuest) {
			t.Helper()

			g.b.running = func(context.Context) ([]string, error) {
				return append(slices.Clone(goldenUnits), "system.slice/workers"), nil
			}
		}, guesthold.RefusalCheck{Step: "judge", Check: "unknown-unit"}},
		"an unknown unit": {func(t *testing.T, g *aGuest) {
			t.Helper()

			g.b.running = func(context.Context) ([]string, error) {
				return append(slices.Clone(goldenUnits), "system.slice/docker.service"), nil
			}
		}, guesthold.RefusalCheck{Step: "judge", Check: "unknown-unit", Unit: "docker.service"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			g := newGuest(t)
			c.setup(t, g)

			if _, refusal := g.b.Prove(t.Context(), g.clock.Add(time.Minute), time.Now()); refusal == "" {
				t.Fatal("Prove passed, want a refusal")
			}

			if got := g.b.Why(); got != c.want {
				t.Errorf("the refusal was recorded at %+v, want %+v", got, c.want)
			}
		})
	}

	g := newGuest(t)
	if refusal := g.prove(t); refusal != "" || g.b.Why() != (guesthold.RefusalCheck{}) {
		t.Errorf("a fork that passed (refused %q) recorded %+v, want nothing", refusal, g.b.Why())
	}
}

// EVERY REFUSAL OF PROVE'S GOES THROUGH refuse (#2065), so none leaves its fork unable to say where:
// no return in Prove answers a refusal word itself.
func TestEveryRefusalOfProvesIsRecorded(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	f, err := parser.ParseFile(fset, "guestunique.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	found := false

	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Prove" || fn.Recv == nil {
			continue
		}

		found = true

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ret, ok := n.(*ast.ReturnStmt)
			if !ok || len(ret.Results) != 2 {
				return true
			}

			// ONLY A PASS ANSWERS ITS OWN WORD, the empty one: any other, a refusal word or a variable that
			// may hold one, is answered through refuse, whose call is a return of one result.
			if lit, ok := ret.Results[1].(*ast.BasicLit); !ok || lit.Value != `""` {
				t.Errorf("%s: Prove answers a refusal without recording where", fset.Position(ret.Pos()))
			}

			return true
		})
	}

	if !found {
		t.Fatal("no Prove in guestunique.go")
	}
}

// A UNIT STILL WITH NO CGROUP WHOSE FOUND CGROUP HOLDS A PROCESS REFUSES BEFORE ANY OF ITS BATCH IS KILLED
// (#939): its emptiness is the last read before the kills, so no unit of the batch lies dead for it.
func TestAPopulatedUnitWithNoCgroupRefusesBeforeAnyKill(t *testing.T) {
	t.Parallel()

	g, _, _ := batchedCron(t, "", true)

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a unit with no cgroup whose found cgroup holds a process: Prove = %q, want %q", refusal,
			guesthold.RefusedServices)
	}

	for _, unit := range []string{"rsyslog.service", "systemd-journald.service", "systemd-networkd.service",
		"systemd-timesyncd.service"} {
		if raw, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/" + unit + "/cgroup.kill")); err != nil ||
			string(raw) == "1" {
			t.Errorf("%s was killed (%q, %v) though its batch's reads refused", unit, raw, err)
		}
	}
}

// TWO UNITS OF ONE BATCH WITH NO CGROUP ARE BOTH ASKED AGAIN BEFORE ANY KILL (#939): the second's read
// comes before anything of the batch is killed, and one call restarts all five.
func TestTwoUnitsWithNoCgroupAreAskedAgainBeforeAnyKill(t *testing.T) {
	t.Parallel()

	g, _, _ := batchedCron(t, "", false)

	if err := os.WriteFile(g.b.path(cgroupRoot+"/system.slice/systemd-networkd.service/cgroup.events"),
		[]byte("populated 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	asked, killedAtReread := 0, false

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl show --property=ControlGroup --value systemd-networkd.service" {
			asked++

			if asked == 2 {
				for _, unit := range []string{"rsyslog.service", "systemd-journald.service", "systemd-timesyncd.service"} {
					if raw, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/" + unit + "/cgroup.kill")); err == nil &&
						string(raw) == "1" {
						killedAtReread = true
					}
				}
			}

			return "\n", nil
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if asked != 2 || killedAtReread {
		t.Errorf("networkd's cgroup was asked %d times, a unit of its batch killed before its second read: %v", asked,
			killedAtReread)
	}

	if want := "systemctl restart rsyslog.service systemd-journald.service cron.service systemd-networkd.service " +
		"systemd-timesyncd.service"; !slices.Contains(g.ran, want) {
		t.Errorf("no %q: the barrier ran %v", want, g.ran)
	}
}

// A GOLDEN'S UNFIT SAYS WHERE IT REFUSED (#518): the unit the barrier does not know by name, its boot
// not settled, no record of the kernel's read, each by its check; and nothing once it is fit, so
// an earlier refusal is never said of a guest that passed.
func TestAGoldensUnfitSaysWhereItRefused(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.b.running = func(context.Context) ([]string, error) {
		return append(slices.Clone(goldenUnits), "system.slice/warp-svc.service"), nil
	}

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Fatalf("a golden running warp-svc: Unfit = %q", why)
	}

	if got := g.b.UnfitWhy(); got != (UnfitRefusal{Word: guesthold.RefusedServices, Check: "unknown-unit",
		Unit: "warp-svc.service"}) {
		t.Errorf("a golden running warp-svc: UnfitWhy = %+v", got)
	}

	g.b.running = func(context.Context) ([]string, error) { return slices.Clone(goldenUnits), nil }

	if why := g.b.Unfit(t.Context()); why != "" {
		t.Fatalf("a golden running what it should: Unfit = %q", why)
	}

	if got := g.b.UnfitWhy(); got != (UnfitRefusal{}) {
		t.Errorf("a golden that passed says it refused: %+v", got)
	}

	g = newGuest(t)
	g.b.settled = false

	g.b.Unfit(t.Context())

	if got := g.b.UnfitWhy(); got != (UnfitRefusal{Word: guesthold.RefusedUnsettled, Check: UnfitUnsettled}) {
		t.Errorf("an unsettled golden: UnfitWhy = %+v", got)
	}

	g = newGuest(t)
	g.b.held = false

	g.b.Unfit(t.Context())

	if got := g.b.UnfitWhy(); got != (UnfitRefusal{Word: guesthold.RefusedReseed, Check: UnfitNoRecord}) {
		t.Errorf("a golden that read no record: UnfitWhy = %+v", got)
	}

	for _, check := range []string{UnfitUnsettled, UnfitNotQuiet, UnfitListening, UnfitNoRecord, UnfitUnbound,
		"unknown-unit", "device-key"} {
		if !IsUnfitCheck(check) {
			t.Errorf("%q is not one of Unfit's checks", check)
		}
	}

	if IsUnfitCheck("made-up") {
		t.Error("a check Unfit never refuses at is one of its checks")
	}
}

// asksBefore is how often the barrier asked systemd unit's main process before the first restart
// naming it.
func asksBefore(t *testing.T, ran []string, unit string) int {
	t.Helper()

	restarted := slices.IndexFunc(ran, func(line string) bool {
		return strings.HasPrefix(line, "systemctl restart ") && slices.Contains(strings.Fields(line)[2:], unit)
	})
	if restarted < 0 {
		t.Fatalf("%s was never restarted: the barrier ran %v", unit, ran)
	}

	asked := 0

	for _, line := range ran[:restarted] {
		if strings.HasPrefix(line, "systemctl show --property=MainPID --value ") &&
			slices.Contains(strings.Fields(line)[4:], unit) {
			asked++
		}
	}

	return asked
}

// A KILLED UNIT IS RESTARTED ONLY ONCE SYSTEMD SAYS IT SAW ITS MAIN PROCESS END (#939): a restart asked
// before then waits out the unit's own RestartSec (containerd's 5 s). The bus, first and alone, is read
// before its kill and then goes on being said to hold that process for a while; every other unit is
// killed in one quiesce (#1063) and waited for together until each has changed, cron the last; journald,
// whose own Restart= gave it another at once, is seen at the first ask but waits with the rest; and a
// unit with no main process is never waited for.
func TestAKilledUnitIsRestartedOnlyOnceSystemdSawItEnd(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.pids = map[string]string{"cron.service": "301", "systemd-networkd.service": "302", "dbus.service": "303",
		"systemd-journald.service": "304", "rsyslog.service": "305", "systemd-timesyncd.service": "0"}
	g.unnoticed = map[string]int{"cron.service": 3, "systemd-networkd.service": 2, "dbus.service": 1,
		"rsyslog.service": 2}
	g.restartedAs = map[string]string{"systemd-journald.service": "404"}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	// ONCE BEFORE ITS KILL, THEN UNTIL EVERY ONE OF THE QUIESCE CHANGED, CRON THE LAST; CRON, RESTARTED
	// ALONE, ONCE MORE AT ITS PLACE, to tell whether anything started it since.
	for unit, want := range map[string]int{"cron.service": 6, "systemd-networkd.service": 5, "dbus.service": 3,
		"systemd-journald.service": 5, "rsyslog.service": 5, "systemd-timesyncd.service": 1} {
		if asked := asksBefore(t, g.ran, unit); asked != want {
			t.Errorf("%s was restarted after systemd was asked of its main process %d times, want %d: once "+
				"before its kill, then until it said it changed", unit, asked, want)
		}
	}
}

// A UNIT WHOSE END SYSTEMD NEVER SAYS IT SAW IS RESTARTED ALL THE SAME, past the bound (#939): the wait
// decides nothing, and costs noticeBound and no more.
func TestAKilledUnitSystemdNeverSaysEndedIsRestartedPastTheBound(t *testing.T) {
	t.Parallel()

	quick := newGuest(t)
	quick.pids = map[string]string{"cron.service": "301"}

	if refusal := quick.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	g := newGuest(t)
	g.pids = map[string]string{"cron.service": "301"}
	g.never = map[string]bool{"cron.service": true}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if !slices.Contains(g.ran, "systemctl restart cron.service") {
		t.Error("cron was not restarted once its bound passed")
	}

	if waited := g.slept - quick.slept; waited < noticeBound-noticePoll || waited > noticeBound {
		t.Errorf("a unit systemd never said ended held its restart %s longer than one it did, want its bound %s",
			waited, noticeBound)
	}
}

// THE WAIT IS BOUNDED ON THE BARRIER'S CLOCK AS WELL AS IN POLLS (#939): one whose clock passed its
// bound at the first ask after the kill asks no more, and restarts.
func TestAKilledUnitsWaitEndsOnTheBarriersClock(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.pids = map[string]string{"cron.service": "301"}
	g.never = map[string]bool{"cron.service": true}

	var late atomic.Bool

	g.b.since = func(time.Time) time.Duration {
		if late.Load() {
			return noticeBound
		}

		return 0
	}

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		line := strings.Join(append([]string{cmd}, args...), " ")

		switch {
		case strings.HasPrefix(line, "systemctl show --property=MainPID --value ") &&
			slices.Contains(args[3:], "cron.service"):
			late.Store(true)
		case line == "systemctl restart cron.service":
			late.Store(false)
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if asked := asksBefore(t, g.ran, "cron.service"); asked != 3 {
		t.Errorf("cron was asked its main process %d times before its restart, want three: before its kill, "+
			"once after it, when the clock said its bound had passed, and once at its place", asked)
	}
}

// A UNIT RESTARTED ALONE THAT HAD NO CGROUP AT THE QUIESCE AND RUNS AT ITS PLACE IS KILLED THERE (#1063):
// the quiesce killed nothing of it and named it no main process, so one systemd names now started since.
func TestAUnitWithNoCgroupAtTheQuiesceThatRunsAtItsPlaceIsKilledThere(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.pids = map[string]string{"cron.service": "777"}

	if err := os.WriteFile(g.b.path(cgroupRoot+"/system.slice/cron.service/cgroup.events"), []byte("populated 0\n"),
		0o644); err != nil {
		t.Fatal(err)
	}

	reads := 0

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl show --property=ControlGroup --value cron.service" {
			// NONE FOR THE QUIESCE'S READ AND ITS SECOND ASK, ITS OWN ONCE SYSTEMD STARTED IT AGAIN.
			reads++
			if reads <= 2 {
				return "\n", nil
			}
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	raw, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/cron.service/cgroup.kill"))
	if err != nil || string(raw) != "1" {
		t.Errorf("cron, with no cgroup at the quiesce and running at its place, was not killed there (%q, %v)", raw, err)
	}
}

// A UNIT RESTARTED ALONE THAT SYSTEMD NAMES NO CGROUP IS NOT WAITED FOR (#939): nothing of it was
// killed, so there is no end for systemd to see.
func TestAUnitRestartedAloneWithNoCgroupIsNotWaitedFor(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := os.WriteFile(g.b.path(cgroupRoot+"/system.slice/cron.service/cgroup.events"), []byte("populated 0\n"),
		0o644); err != nil {
		t.Fatal(err)
	}

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl show --property=ControlGroup --value cron.service" {
			return "\n", nil
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if !slices.Contains(g.ran, "systemctl restart cron.service") {
		t.Fatalf("cron was not restarted alone: the barrier ran %v", g.ran)
	}

	// ONCE, AT ITS PLACE, to tell whether anything started it since the quiesce (#1063); never waited for.
	if asked := asksBefore(t, g.ran, "cron.service"); asked != 1 {
		t.Errorf("cron, with no cgroup, was asked its main process %d times before its restart, want once", asked)
	}
}

// A SLOW BATCH NAMES THE UNIT THAT HELD IT (#2293): a batch's restart is one call, so a unit's
// RestartSec holdoff holds it whole and its one part cannot say whose. One that took slowBatch or
// longer reads each unit's start on systemd's clock against the moment the restart was asked, read
// before the call (the clock here moves 5.2 s across it, so a reading taken after names nothing),
// once every unit is proved and within slowReadBound, and names as a part each that became active
// slowUnit or more after, after every other part; a batch just quicker than slowBatch reads nothing.
func TestASlowBatchNamesTheUnitThatHeldIt(t *testing.T) {
	t.Parallel()

	const asked = 10 * time.Second

	for name, took := range map[string]time.Duration{"a slow batch": slowBatch, "a quick batch": slowBatch - 1} {
		slow := took == slowBatch
		g := newGuest(t)
		g.activeAt = map[string]uint64{
			"rsyslog.service":          uint64((asked + 5100*time.Millisecond) / time.Microsecond),
			"systemd-journald.service": uint64((asked + 300*time.Millisecond) / time.Microsecond),
		}

		// THE CLOCK MOVES ACROSS THE FIRST BATCH'S CALL, and that call takes took, said once, to the
		// look straight after it.
		var told bool

		g.b.monotonic = func() (time.Duration, error) {
			g.mu.Lock()
			defer g.mu.Unlock()

			if g.batch != nil {
				return asked + 5200*time.Millisecond, nil
			}

			return asked, nil
		}

		since := g.b.since
		g.b.since = func(t0 time.Time) time.Duration {
			g.mu.Lock()
			ran := g.batch != nil
			g.mu.Unlock()

			if ran && !told {
				told = true

				return took
			}

			return since(t0)
		}

		if refusal := g.prove(t); refusal != "" {
			t.Fatalf("%s: Prove refused %q", name, refusal)
		}

		if !told || !slices.Contains(g.batch, "rsyslog.service") {
			t.Fatalf("%s: the batch %v was never looked at (%v) or held no rsyslog, so the test stages nothing",
				name, g.batch, told)
		}

		parts := g.b.Parts()
		named := slowNames(parts)
		read := "systemctl show --property=ActiveEnterTimestampMonotonic --value " + strings.Join(g.first, " ")

		if !slow {
			if slices.Contains(g.ran, read) || len(named) > 0 {
				t.Errorf("%s read its units' starts %v and named %v; want nothing read or named",
					name, slices.Contains(g.ran, read), named)
			}

			continue
		}

		if !slices.Equal(named, []string{"slow:rsyslog.service=5100ms"}) {
			t.Errorf("%s named %v; want rsyslog alone, at 5100 ms", name, named)
		}

		if bound, ok := g.bounds[read]; !ok || bound != slowReadBound {
			t.Errorf("%s read its units' starts (%v) bounded by %s, want %s", name, ok, bound, slowReadBound)
		}

		// IN ORDER: the batch's restart, its proofs, then the read; every slow unit after all the rest.
		var restart []string

		for _, p := range parts {
			if p.Step == "restart" && strings.HasPrefix(p.Name, "batch-") {
				restart = append(restart, p.Name)
			}
		}

		at := slices.Index(restart, "batch-restart")
		if want := []string{"batch-restart", "batch-prove", "batch-slow-read"}; at < 0 || len(restart) < at+3 ||
			!slices.Equal(restart[at:at+3], want) {
			t.Errorf("%s timed its first batch as %v, want %v", name, restart, want)
		}

		if last := parts[len(parts)-1].Name; last != "slow:rsyslog.service" {
			t.Errorf("%s answered %q last, want its slow unit after every other part", name, last)
		}
	}
}

// A CASCADE NAMES ITS SLOWEST, slowest first (#2293): every unit ordered after a held one starts
// late with it, so only the slowNamed slowest of those slowUnit or more late are named, and the one
// that took longest comes first; an answer that does not give each unit its start names none.
func TestASlowBatchNamesOnlyItsSlowestUnits(t *testing.T) {
	t.Parallel()

	const asked = 10 * time.Second

	type late struct {
		unit string
		took time.Duration
	}

	cases := []struct {
		name  string
		after []late
		short bool
		want  []string
	}{
		{"a cascade", []late{
			{"a.service", 1200 * time.Millisecond}, {"b.service", 5100 * time.Millisecond},
			{"c.service", 300 * time.Millisecond}, {"d.service", 1400 * time.Millisecond},
			{"e.service", 2000 * time.Millisecond}, {"f.service", 1600 * time.Millisecond},
			{"g.service", 1800 * time.Millisecond},
		}, false, []string{"slow:b.service=5100ms", "slow:e.service=2000ms", "slow:g.service=1800ms",
			"slow:f.service=1600ms"}},
		{"a unit at the line", []late{
			{"a.service", slowUnit}, {"b.service", slowUnit - time.Millisecond},
		}, false, []string{"slow:a.service=1000ms"}},
		{"an answer short of a unit", []late{
			{"a.service", 5100 * time.Millisecond}, {"b.service", 1200 * time.Millisecond},
		}, true, nil},
	}

	for _, c := range cases {
		g := newGuest(t)
		g.activeAt = map[string]uint64{}
		g.activeShort = c.short

		var names []string

		for _, a := range c.after {
			names = append(names, a.unit)
			g.activeAt[a.unit] = uint64((asked + a.took) / time.Microsecond)
		}

		lap := time.Now()
		g.b.slowStarts(t.Context(), names, asked, &lap)

		parts := g.b.Parts()
		if named := slowNames(parts); !slices.Equal(named, c.want) {
			t.Errorf("%s named %v, want %v", c.name, named, c.want)
		}

		if !slices.ContainsFunc(parts, func(p guesthold.PartTime) bool { return p.Name == "batch-slow-read" }) {
			t.Errorf("%s timed no batch-slow-read: %v", c.name, parts)
		}
	}
}

// slowNames is each slow unit's part, as name=milliseconds, in the order the barrier timed them.
func slowNames(parts []guesthold.PartTime) []string {
	var named []string

	for _, p := range parts {
		if strings.HasPrefix(p.Name, "slow:") {
			named = append(named, fmt.Sprintf("%s=%dms", p.Name, p.Took.Milliseconds()))
		}
	}

	return named
}
