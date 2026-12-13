package guest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/guestcgroup"
	"github.com/billet-dev/billet/internal/guestmicrovm"
	"github.com/billet-dev/billet/internal/microvmbridge"
)

// defaultMicroVMLayout is where a MicroVM's session lives.
var defaultMicroVMLayout = microvmLayout{
	Sockets:       "/run/billet/engine",
	State:         "/var/lib/billet/engine",
	BrowserDir:    defaultMicroVMBrowserDir,
	Policy:        "/etc/opt/chrome/policies/managed",
	Egress:        "/run/billet/egress",
	MachineID:     "/etc/machine-id",
	Scratch:       []string{"/tmp", "/var/tmp", "/dev/shm"},
	Chrome:        defaultBrowserChrome,
	Xvfb:          defaultBrowserXvfb,
	Marker:        "/run/billet/browser-path",
	Fonts:         guestbrowser.FontDirs,
	DmesgRestrict: "/proc/sys/kernel/dmesg_restrict",
	CgroupMount:   "/sys/fs/cgroup",
	AgentLeaf:     "billet-agent",
	Subtree:       "billet-browser",
	ForwarderLeaf: "billet-egress",
}

// The agent's own bounds and limits: how often it reaps orphans besides on SIGCHLD; the
// descriptors every process it starts may hold (the relay and the forwarder each hold up to six
// a connection, read from Go's splice); how long its hooks' server has to close; the engine's
// headroom; the memory held back for the agent, the kernel and what neither cgroup counts; and the
// least memory a session's launches are worth starting with.
const (
	agentReapEvery     = time.Second
	agentNoFile        = 65536
	agentHooksClose    = 5 * time.Second
	agentEnginePids    = 64
	agentEngineBytes   = 256 << 20
	agentLaunchPids    = 400
	agentReserveBytes  = 192 << 20
	agentLaunchesFloor = 256 << 20
)

// agentLogTail bounds the agent's and its engine's output a session's log stream answers.
const agentLogTail = microvmbridge.MaxLog

// agentOutput is where the agent and what it starts write: its own log, the engine's and the
// forwarder's standard streams, each written to stderr and kept in a tail the node reads on the
// session's log stream (microvmbridge.StreamLog), since a MicroVM's run writes nothing a node
// can read otherwise.
type agentOutput struct {
	logs *logTail
	log  *slog.Logger
	// engine is the pipe's write end the engine and the forwarder are handed: a file, so a wait for
	// either never waits on what its children hold of it.
	engine *os.File
}

// newAgentOutput makes the agent's output, its pipe drained for the agent's life whatever stderr
// does, so nothing that writes to it ever blocks on it.
func newAgentOutput(stderr io.Writer) (agentOutput, error) {
	logs := newLogTail(agentLogTail)
	both := logs.Beside(stderr)

	r, w, err := os.Pipe()
	if err != nil {
		return agentOutput{}, fmt.Errorf("billet guest microvm agent: the engine's output: %w", err)
	}

	go func() {
		defer func() { _ = r.Close() }()

		_, _ = io.Copy(both, r) //nolint:errcheck // its writer never fails, and the pipe ends with the agent
	}()

	return agentOutput{logs: logs, log: slog.New(slog.NewTextHandler(both, nil)), engine: w}, nil
}

// agentMicroVM is `billet guest microvm agent`: billet's agent in a Lambda MicroVM's guest, its
// image's entrypoint, PID 1 (ADR-057). It holds its descriptors' limit for every process it
// starts, serves the lifecycle hooks on hooksAddr (guestmicrovm.Agent), and the bridge on
// bridgeAddr once /run has proved its fork and started the session (microvmSession), reaps every
// orphan the kernel hands it but never a process the session started, and on SIGTERM stops the
// session.
func agentMicroVM(ctx context.Context, env cli.Env, hooksAddr, bridgeAddr, dir string) error {
	if os.Getpid() != 1 {
		return errors.New("billet guest microvm agent: runs as PID 1, its MicroVM's init")
	}

	if err := holdNoFile(agentNoFile); err != nil {
		return err
	}

	limits, err := agentLimits("/proc/meminfo")
	if err != nil {
		return err
	}

	out, err := newAgentOutput(env.Stderr)
	if err != nil {
		return err
	}

	log := out.log

	bridge, err := (&net.ListenConfig{}).Listen(ctx, "tcp", bridgeAddr)
	if err != nil {
		return fmt.Errorf("billet guest microvm agent: listen for the bridge: %w", err)
	}

	session, err := newMicroVMSession(defaultMicroVMLayout, "/proc/self/exe", limits, bridge, out.engine, log)
	if err != nil {
		_ = bridge.Close()

		return err
	}

	session.logs = out.logs

	agent := guestmicrovm.NewAgent(guestmicrovm.KernelSource(), dir, session, log)
	srv := agent.Server(hooksAddr)

	// THE REAPER OUTLIVES THE STOP, which may leave orphans of its own.
	reapCtx, endReap := context.WithCancel(context.WithoutCancel(ctx))
	defer endReap()

	go reapAsInit(reapCtx, session.procs, log)

	// ITS STOP IS ctx's END, which the command line gives on the first SIGTERM or SIGINT.
	served := make(chan error, 1)

	go func() { served <- srv.ListenAndServe() }()

	var serveErr error

	select {
	case <-ctx.Done():
	case err := <-served:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = fmt.Errorf("billet guest microvm agent: the hooks stopped serving: %w", err)
		}
	}

	// NO HOOK IS TAKEN FROM HERE, and a hook under way ends with the session: the agent's end waits
	// for it under the agent's own lock (a /validate's whole, which ends its own session), then
	// stops the session within the session's own bound.
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentHooksClose)
	defer cancel()

	if err := srv.Shutdown(closeCtx); err != nil {
		_ = srv.Close()
	}

	return errors.Join(serveErr, agent.End(context.WithoutCancel(ctx)))
}

// reapAsInit reaps the orphans the kernel hands PID 1, on every SIGCHLD and every agentReapEvery
// besides, until ctx ends.
func reapAsInit(ctx context.Context, procs *procSet, log *slog.Logger) {
	chld := make(chan os.Signal, 1)
	signal.Notify(chld, syscall.SIGCHLD)

	defer signal.Stop(chld)

	tick := time.NewTicker(agentReapEvery)
	defer tick.Stop()

	for {
		if _, err := procs.reap(); err != nil {
			log.Warn("the agent could not reap", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-chld:
		case <-tick.C:
		}
	}
}

// holdNoFile sets the descriptors' limit every process the agent starts inherits, soft and hard
// alike, and reads it back.
func holdNoFile(n uint64) error {
	want := unix.Rlimit{Cur: n, Max: n}

	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &want); err != nil {
		return fmt.Errorf("billet guest microvm agent: set the descriptors' limit: %w", err)
	}

	var got unix.Rlimit

	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &got); err != nil || got != want {
		return fmt.Errorf("billet guest microvm agent: the descriptors' limit reads %+v, not %+v", got, want)
	}

	return nil
}

// agentLimits are the session's limits on a guest whose memory meminfo says, every limit within
// it: the engine's headroom, the forwarder's leaf and the agent's reserve held back, the launches
// the rest, a multiple of the kernel's page; a guest whose launches would be worth less than their
// floor starts no session.
func agentLimits(meminfo string) (guestcgroup.Limits, error) {
	f, err := os.Open(meminfo)
	if err != nil {
		return guestcgroup.Limits{}, fmt.Errorf("billet guest microvm agent: the guest's memory: %w", err)
	}

	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)

	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "MemTotal:")
		if !ok {
			continue
		}

		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			break
		}

		kb, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || kb <= 0 {
			break
		}

		page := int64(os.Getpagesize())

		launches := (kb*1024 - agentReserveBytes - forwarderMemoryBytes - agentEngineBytes) / page * page
		if launches < agentLaunchesFloor {
			return guestcgroup.Limits{}, fmt.Errorf("billet guest microvm agent: %d kB is too little memory for a session", kb)
		}

		return guestcgroup.Limits{Pids: agentLaunchPids, MemoryBytes: launches, EnginePids: agentEnginePids,
			EngineMemoryBytes: agentEngineBytes}, nil
	}

	return guestcgroup.Limits{}, errors.New("billet guest microvm agent: the guest's memory reads as nothing it can bound")
}
