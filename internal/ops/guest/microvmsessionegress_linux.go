package guest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/guestcgroup"
	"github.com/billet-dev/billet/internal/microvmegress"
)

// The egress stream's bounds: how long the node has to write the grant once it opened the stream,
// how long the forwarder has to say it serves, how long it has to end on a stop before its leaf
// is killed, and how long a killed leaf has to empty.
const (
	microvmGrantWait      = 10 * time.Second
	microvmForwarderReady = 10 * time.Second
	microvmForwarderStop  = 2 * time.Second
	microvmForwarderEmpty = 5 * time.Second
)

// The forwarder's leaf's limits, with no swap: its tasks are Go's threads (a few past GOMAXPROCS,
// whatever the connections it carries, which goroutines serve), and a thread Go cannot make ends
// it; its memory is its buffers, 32 KiB a direction for at most microvmegress's 256 connections.
const (
	forwarderPids        = 64
	forwarderMemoryBytes = 128 << 20
)

// The agent's one-line answers on the egress stream.
const (
	egressStarted = "ok\n"
	egressRefused = "refused\n"
)

// forwarder is a session's forwarder, started once, on the grant the node hands its agent.
type forwarder struct {
	mu    sync.Mutex
	asked bool
	// served is the grant whose forwarder said it serves: the same grant asked again (an answer
	// the node lost) is answered as it was, and any other is refused.
	served  []byte
	leaf    string
	cmd     *exec.Cmd
	done    chan struct{}
	socket  string
	started bool
}

// acceptGrant serves the node's egress stream: it reads the grant exactly, within its bound,
// starts the forwarder on it once (a second grant is refused, whatever it says), and answers the
// node one line. The stream's end is the node's to read.
func (m *microvmSession) acceptGrant(ctx context.Context, stream net.Conn) {
	defer func() { _ = stream.Close() }()

	_ = stream.SetReadDeadline(time.Now().Add(microvmGrantWait)) //nolint:errcheck // a pipe's deadline is always taken

	grant, err := microvmegress.ReadGrant(stream)
	if err == nil {
		err = m.startForwarder(ctx, grant)
	}

	answer := egressStarted
	if err != nil {
		m.log.Warn("the session's egress grant was refused", "error", err)

		answer = egressRefused
	}

	_ = stream.SetWriteDeadline(time.Now().Add(microvmGrantWait)) //nolint:errcheck // as above

	if _, err := io.WriteString(stream, answer); err != nil {
		m.log.Warn("the node was not answered on its egress stream", "error", err)
	}
}

var errGrantAgain = errors.New("billet guest microvm: a session's forwarder starts once")

// startForwarder starts the forwarder on grant, once: a leaf of its own beside the engine's
// subtree, its listener at the socket the engine's relay dials (root's, the engine's group's to
// connect to, nothing of the browser account's), and the grant on a pipe it reads whole.
func (m *microvmSession) startForwarder(ctx context.Context, grant microvmegress.Grant) error {
	f := &m.fwd

	f.mu.Lock()
	defer f.mu.Unlock()

	encoded, err := microvmegress.AppendGrant(nil, grant)
	if err != nil {
		return err
	}

	if f.asked {
		if f.served != nil && bytes.Equal(encoded, f.served) && f.started && !isClosed(f.done) {
			return nil
		}

		return errGrantAgain
	}

	f.asked = true

	// LIMITED, AS THE ENGINE'S SUBTREE IS: its tasks, its memory, and no swap.
	leafDir, err := guestcgroup.NewLimitedLeaf(m.layout.CgroupMount, m.layout.ForwarderLeaf, forwarderPids,
		forwarderMemoryBytes)
	if err != nil {
		return fmt.Errorf("billet guest microvm: the forwarder's leaf: %w", err)
	}

	f.leaf = leafDir

	f.socket = filepath.Join(m.layout.Egress, "forwarder.sock")

	listener, err := listenForEngine(ctx, f.socket, m.engineGID)
	if err != nil {
		return err
	}

	defer func() { _ = listener.Close() }()

	grantR, grantW, err := os.Pipe()
	if err != nil {
		return err
	}

	defer func() { _ = grantR.Close() }()

	readyR, readyW, err := os.Pipe()
	if err != nil {
		return err
	}

	defer func() { _ = readyR.Close() }()
	defer func() { _ = readyW.Close() }()

	// THE GRANT WHOLE AND ITS PIPE CLOSED before the forwarder starts, so it reads it to its end.
	if _, err := grantW.Write(encoded); err != nil {
		_ = grantW.Close()

		return fmt.Errorf("billet guest microvm: write the grant: %w", err)
	}

	if err := grantW.Close(); err != nil {
		return err
	}

	leaf, err := os.Open(f.leaf)
	if err != nil {
		return fmt.Errorf("billet guest microvm: the forwarder's leaf: %w", err)
	}

	defer func() { _ = leaf.Close() }()

	// ITS LIFE IS THE SESSION'S, which a stop ends, never the stream's that handed its grant.
	//nolint:gosec // G204: billet's own binary
	cmd := exec.CommandContext(context.WithoutCancel(ctx), m.bin, "guest", "microvm", "forward")
	// NO TRACEBACK of its goroutines, whose frames hold its credential's words, into the log the
	// node may read; a fatal error still says what it was.
	cmd.Env = []string{"GOTRACEBACK=none"}
	cmd.ExtraFiles = []*os.File{listener, grantR, readyW}
	cmd.Stdout, cmd.Stderr = m.engineLog, m.engineLog
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, UseCgroupFD: true, CgroupFD: int(leaf.Fd())}

	started := make(chan error, 1)
	done := make(chan struct{})

	go func() {
		if err := m.procs.start(cmd); err != nil {
			started <- err

			return
		}

		started <- nil

		err := m.procs.wait(cmd)
		m.log.Info("the forwarder ended", "error", err)
		close(done)
	}()

	if err := <-started; err != nil {
		return fmt.Errorf("billet guest microvm: start the forwarder: %w", err)
	}

	f.cmd, f.done, f.started = cmd, done, true

	// THE FORWARDER'S OWN WORD THAT IT SERVES, within its bound: its end of the pipe closed here so
	// a forwarder that ended without the word reads as the pipe's end, and the node is told the
	// session's egress is up only on it.
	_ = readyW.Close()

	if err := readyR.SetReadDeadline(time.Now().Add(microvmForwarderReady)); err != nil {
		return fmt.Errorf("billet guest microvm: wait for the forwarder: %w", err)
	}

	if n, err := readyR.Read(make([]byte, 1)); n != 1 {
		// NOTHING OF IT IS LEFT RUNNING on a refusal: its leaf is killed now, and removed at the stop.
		if kerr := os.WriteFile(filepath.Join(f.leaf, "cgroup.kill"), []byte("1"), 0); kerr != nil {
			m.log.Warn("the forwarder that did not serve could not be killed", "error", kerr)
		}

		return fmt.Errorf("billet guest microvm: the forwarder did not say it serves: %w", err)
	}

	f.served = encoded

	return nil
}

// listenForEngine makes the forwarder's listener at path, root's, connectable by the engine's group
// alone, and answers it as the descriptor the forwarder is handed.
func listenForEngine(ctx context.Context, path string, engineGID uint32) (*os.File, error) {
	l, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("billet guest microvm: listen for the engine's relay: %w", err)
	}

	ul, ok := l.(*net.UnixListener)
	if !ok {
		_ = l.Close()

		return nil, fmt.Errorf("billet guest microvm: the forwarder's listener is a %T", l)
	}

	ul.SetUnlinkOnClose(false)

	if err := errors.Join(os.Chown(path, 0, int(engineGID)), os.Chmod(path, 0o660)); err != nil {
		_ = ul.Close()

		return nil, fmt.Errorf("billet guest microvm: give the forwarder's socket to the engine's group: %w", err)
	}

	file, err := ul.File()
	_ = ul.Close()

	if err != nil {
		return nil, fmt.Errorf("billet guest microvm: the forwarder's listener: %w", err)
	}

	return file, nil
}

// stopForwarder ends the forwarder, if one started: asked to end, then past its bound its leaf
// killed, proved empty and removed.
func (m *microvmSession) stopForwarder() error {
	f := &m.fwd

	f.mu.Lock()
	defer f.mu.Unlock()

	// NO GRANT IS TAKEN AFTER A STOP, the one served neither.
	f.asked, f.served = true, nil

	if f.started {
		if err := f.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			m.log.Warn("the forwarder was not asked to end", "error", err)
		}

		waitFor(f.done, microvmForwarderStop)
	}

	if f.leaf == "" {
		return nil
	}

	deadline := time.Now().Add(microvmForwarderEmpty)

	for {
		if err := os.WriteFile(filepath.Join(f.leaf, "cgroup.kill"), []byte("1"), 0); err != nil {
			return fmt.Errorf("billet guest microvm: kill the forwarder's leaf: %w", err)
		}

		populated, err := guestcgroup.Populated(f.leaf)
		if err != nil {
			return fmt.Errorf("billet guest microvm: read the forwarder's leaf: %w", err)
		}

		if !populated {
			break
		}

		if time.Now().After(deadline) {
			return errors.New("billet guest microvm: the forwarder's leaf did not empty")
		}

		time.Sleep(20 * time.Millisecond)
	}

	if f.started && !waitFor(f.done, microvmForwarderEmpty) {
		return errors.New("billet guest microvm: the forwarder had not ended")
	}

	return removeCgroupTree(f.leaf)
}

// isClosed says whether c is closed now.
func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}
