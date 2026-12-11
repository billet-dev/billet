package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/user"
	"regexp"
	"strconv"
	"syscall"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/guestmicrovm"
)

// The descriptors the agent hands a MicroVM's engine (ADR-057): its four listeners, Unix
// sockets the agent made in a directory only root enters, and the read end of a pipe carrying
// the agent's start word.
const (
	fdControl = 3 + iota
	fdCDP
	fdView
	fdInput
	fdStart
)

// maxStartWord bounds what the engine reads of the agent's start word.
const maxStartWord = 128

// startWord is the agent's word on why it started the engine: "session" and the bridge's
// digest, once /run proved its fork, or "validate", for /validate's one start of Chrome. It is
// the agent's word and no proof of its own; an engine started without it serves nothing, so one
// started at /ready, before anything was proved, cannot.
var startWord = regexp.MustCompile(`^(session [0-9a-f]{64}|validate)\n$`)

// microvmServe is a MicroVM's engine's start as the agent names it.
type microvmServe struct {
	chrome, xvfb, state, browserDir, launches, egressSocket string
	devtoolsPort, egressPort                                int
	browserUser                                             string
	narrowed                                                bool
	// args are the flags it was started with, which its narrowed stage is started with again.
	args []string
}

// serveMicroVM is `billet guest browser serve --microvm`, in two stages. The first runs as the
// agent started it, in a user namespace mapping the engine's account and the browser's and a
// network namespace of its own (guestmicrovm.NamespacedNetworkAttr): it raises its loopback and
// narrows itself (guestmicrovm.NarrowAndExec, with the browser account as its one switch),
// exec'ing its second stage, which marks every handed descriptor close-on-exec, sheds what a
// child would inherit, reads the agent's start word, and serves the engine on the four
// listeners it was handed.
func serveMicroVM(ctx context.Context, env cli.Env, o microvmServe) error {
	if !o.narrowed {
		if err := guestmicrovm.RaiseLoopback(); err != nil {
			return err
		}

		// THE ACCOUNT IT SWITCHES TO IS THE ONE ITS NAME IS, as the engine proves its namespace's
		// maps against it.
		u, err := user.Lookup(o.browserUser)
		if err != nil {
			return fmt.Errorf("billet guest browser serve: the browser account: %w", err)
		}

		uid, uerr := strconv.ParseUint(u.Uid, 10, 32)
		gid, gerr := strconv.ParseUint(u.Gid, 10, 32)

		if uerr != nil || gerr != nil {
			return fmt.Errorf("billet guest browser serve: the browser account's ids are not numbers")
		}

		argv := append([]string{"/proc/self/exe", "guest", "browser", "serve", "--narrowed"}, o.args...)
		cred := guestmicrovm.Credential{
			UID:         uint32(os.Getuid()),
			GID:         uint32(os.Getgid()),
			ParentDeath: syscall.SIGKILL,
			Parent:      os.Getppid(),
			Switch:      &guestmicrovm.Account{UID: uint32(uid), GID: uint32(gid)},
		}

		return guestmicrovm.NarrowAndExec(cred, guestmicrovm.SwitchCapabilities(), "/proc/self/exe", argv, []string{},
			env.Stderr)
	}

	// NO CHILD HOLDS WHAT THE AGENT HANDED IT, nor a capability, before anything starts.
	if err := guestmicrovm.CloseInheritedOnExec(); err != nil {
		return err
	}

	if err := guestmicrovm.ShedForChildren(); err != nil {
		return err
	}

	if err := readStartWord(os.NewFile(fdStart, "start")); err != nil {
		return err
	}

	ls, err := handedListeners([4]uintptr{fdControl, fdCDP, fdView, fdInput})
	if err != nil {
		return err
	}

	return guestbrowser.ServeOn(ctx, guestbrowser.NewEngine(guestbrowser.Config{
		Chrome:       o.chrome,
		Xvfb:         o.xvfb,
		User:         o.browserUser,
		State:        o.state,
		BrowserDir:   o.browserDir,
		Launches:     o.launches,
		Helper:       []string{"/proc/self/exe", "guest", "browser", "helper"},
		DevToolsPort: o.devtoolsPort,
		EgressPort:   o.egressPort,
		EgressSocket: o.egressSocket,
		Log:          slog.New(slog.NewTextHandler(env.Stderr, nil)),
	}), ls)
}

// errNoStartWord is an engine the agent did not start for a session or a validation.
var errNoStartWord = errors.New("billet guest browser serve: the agent's start word is not one it writes")

// readStartWord reads the agent's start word from f whole, to its end, and holds it to the one
// form the agent writes. Its error never quotes what it read.
func readStartWord(f *os.File) error {
	if f == nil {
		return fmt.Errorf("%w: no descriptor %d", errNoStartWord, fdStart)
	}

	defer func() { _ = f.Close() }()

	word, err := io.ReadAll(io.LimitReader(f, maxStartWord+1))
	if err != nil {
		return fmt.Errorf("%w: it could not be read: %w", errNoStartWord, err)
	}

	if len(word) > maxStartWord || !startWord.Match(word) {
		return errNoStartWord
	}

	return nil
}

// handedListeners are the four listeners the agent handed the engine at fds (control, CDP, view,
// input), each proved a listening Unix socket.
func handedListeners(fds [4]uintptr) (guestbrowser.Listeners, error) {
	var (
		ls  guestbrowser.Listeners
		got []net.Listener
	)

	for _, h := range []struct {
		fd   uintptr
		into *net.Listener
	}{{fds[0], &ls.Control}, {fds[1], &ls.CDP}, {fds[2], &ls.View}, {fds[3], &ls.Input}} {
		f := os.NewFile(h.fd, "listener")
		if f == nil {
			closeAll(got)

			return ls, fmt.Errorf("billet guest browser serve: no listener at descriptor %d", h.fd)
		}

		l, err := net.FileListener(f)
		_ = f.Close()

		if err != nil {
			closeAll(got)

			return ls, fmt.Errorf("billet guest browser serve: descriptor %d is no listener: %w", h.fd, err)
		}

		got = append(got, l)

		if _, ok := l.(*net.UnixListener); !ok {
			closeAll(got)

			return ls, fmt.Errorf("billet guest browser serve: descriptor %d is a %T, not a Unix listener", h.fd, l)
		}

		*h.into = l
	}

	return ls, nil
}

func closeAll(ls []net.Listener) {
	for _, l := range ls {
		_ = l.Close()
	}
}
