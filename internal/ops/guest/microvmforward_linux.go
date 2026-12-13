package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestmicrovm"
	"github.com/billet-dev/billet/internal/microvmegress"
)

// microvmForwarderUser is the account a MicroVM's forwarder runs as (ADR-057): its own, holding
// nothing of the engine's or the browser's.
const microvmForwarderUser = "billet-egress"

// The descriptors the agent hands a MicroVM's forwarder: the listener the engine's relay reaches
// it on, a Unix stream socket the agent made; the read end of a pipe carrying the node's grant,
// which the agent writes whole and closes before the forwarder starts; and the write end of a
// pipe the forwarder writes one byte on once it serves, the agent's word to the node.
const (
	fdForwardListener = 3
	fdForwardGrant    = 4
	fdForwardReady    = 5
)

// forwardMicroVM is `billet guest microvm forward`, in two stages. The first, started as root by
// the agent, narrows itself to billet-egress keeping no capability and execs its second stage,
// which proves from the kernel's word that it is so narrowed, reads the grant whole, says on
// descriptor 5 that it serves, and forwards
// each connection the engine's relay hands it to the gateway the grant names, opened by the
// preamble naming the session (microvmegress.Serve, through microvmegress.PinnedDialer).
func forwardMicroVM(ctx context.Context, env cli.Env, narrowed bool) error {
	if !narrowed {
		account, err := lookupAccount(microvmForwarderUser)
		if err != nil {
			return err
		}

		// NO DEATH SIGNAL IS ASKED: its parent is the agent, PID 1, whose end ends every process
		// of its pid namespace, and the narrowing asks for a parent it can tell from PID 1. NO
		// TRACEBACK of the stage that holds the credential, whose frames carry its words, into the
		// output the agent keeps for the node: the runtime takes its level from the environment
		// alone, at its start.
		return guestmicrovm.NarrowAndExec(guestmicrovm.Credential{UID: account.UID, GID: account.GID}, nil,
			"/proc/self/exe", []string{"/proc/self/exe", "guest", "microvm", "forward", "--narrowed"},
			forwarderEnv, env.Stderr)
	}

	if err := guestmicrovm.CloseInheritedOnExec(); err != nil {
		return err
	}

	// NARROWED TO NOTHING, AS THE KERNEL SAYS, before anything handed to it is trusted.
	if err := guestmicrovm.ProveNarrowed(nil); err != nil {
		return err
	}

	grant, err := readGrant(fdForwardGrant)
	if err != nil {
		return err
	}

	if err := listeningUnixStream(fdForwardListener); err != nil {
		return fmt.Errorf("billet guest microvm forward: descriptor %d: %w", fdForwardListener, err)
	}

	f := os.NewFile(fdForwardListener, "listener")
	l, err := net.FileListener(f)
	_ = f.Close()

	if err != nil {
		return fmt.Errorf("billet guest microvm forward: descriptor %d is no listener: %w", fdForwardListener, err)
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// IT SERVES FROM HERE: said once, on the pipe the agent handed it, so the agent tells the node
	// the session's egress is up only once everything that could refuse has passed.
	var st unix.Stat_t
	if err := unix.Fstat(fdForwardReady, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO {
		_ = l.Close()

		return fmt.Errorf("billet guest microvm forward: descriptor %d is no pipe", fdForwardReady)
	}

	ready := os.NewFile(fdForwardReady, "ready")
	if _, err := ready.Write([]byte{1}); err != nil {
		_ = ready.Close()
		_ = l.Close()

		return fmt.Errorf("billet guest microvm forward: say it serves: %w", err)
	}

	_ = ready.Close()

	return microvmegress.Serve(ctx, l, microvmegress.PinnedDialer(grant), grant.Credential,
		slog.New(slog.NewTextHandler(env.Stderr, nil)))
}

// forwarderEnv is the narrowed forwarder's whole environment.
var forwarderEnv = []string{"GOTRACEBACK=none"}

// errNoGrant is a forwarder started without a grant the node wrote.
var errNoGrant = errors.New("billet guest microvm forward: no grant on its pipe")

// readGrant reads the grant from fd, a pipe, whole and nothing past it, the pipe then at its end.
func readGrant(fd uintptr) (microvmegress.Grant, error) {
	var st unix.Stat_t

	if err := unix.Fstat(int(fd), &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO {
		return microvmegress.Grant{}, fmt.Errorf("%w: descriptor %d is no pipe", errNoGrant, fd)
	}

	f := os.NewFile(fd, "grant")
	defer func() { _ = f.Close() }()

	g, err := microvmegress.ReadGrant(f)
	if err != nil {
		return microvmegress.Grant{}, fmt.Errorf("%w: %w", errNoGrant, err)
	}

	// THE GRANT ALONE: anything after it is no grant the agent wrote, and a pipe that cannot say
	// it ended is could-not-tell.
	extra, rerr := f.Read(make([]byte, 1))
	if extra != 0 || !errors.Is(rerr, io.EOF) {
		return microvmegress.Grant{}, fmt.Errorf("%w: something after it, or no end", errNoGrant)
	}

	return g, nil
}
