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
	"os/user"
	"regexp"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/guestmicrovm"
)

// The descriptors the agent hands a MicroVM's engine (ADR-057): its four listeners, listening
// Unix stream sockets the agent made in a directory only root enters, and the read end of a pipe
// carrying the agent's start word, which the agent writes and closes before the engine starts.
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
// the agent's word and no proof of its own, and the engine serves either alike (the bridge, not
// the engine, holds a connection to the digest); an engine started without it serves nothing, so
// one started at /ready, before anything was proved, cannot.
var startWord = regexp.MustCompile(`^(session [0-9a-f]{64}|validate)\n$`)

// microvmValidateWord is the start word of /validate's one start of Chrome.
const microvmValidateWord = "validate\n"

// microvmServe is a MicroVM's engine's start as the agent names it.
type microvmServe struct {
	chrome, xvfb, state, browserDir, launches, egressSocket string
	devtoolsPort, egressPort                                int
	narrowed                                                bool
}

// flags are the flags its narrowed stage is started with: its own values, never the strings it
// was handed.
func (o microvmServe) flags() []string {
	return []string{"--microvm", "--narrowed", "--chrome", o.chrome, "--xvfb", o.xvfb, "--state", o.state,
		"--browser-dir", o.browserDir, "--launches", o.launches, "--devtools-port", strconv.Itoa(o.devtoolsPort),
		"--egress-port", strconv.Itoa(o.egressPort), "--egress-socket", o.egressSocket}
}

// serveMicroVM is `billet guest browser serve --microvm`, in two stages. The first runs as the
// agent started it, in a user namespace mapping the engine's account and the browser's and a
// network namespace of its own (guestmicrovm.NamespacedNetworkAttr): it raises its loopback and
// narrows itself (guestmicrovm.NarrowAndExec, with the browser account as its one switch),
// exec'ing its second stage, which sheds what a child would inherit, proves from the kernel's own
// word that it is so narrowed, holds what it was handed to its kinds, reads the agent's start
// word, and serves the engine on the four listeners it was handed.
func serveMicroVM(ctx context.Context, env cli.Env, o microvmServe) error {
	if !o.narrowed {
		return narrowMicroVM(env, o)
	}

	// NO CHILD HOLDS WHAT THE AGENT HANDED IT, nor a capability, before anything starts.
	if err := guestmicrovm.CloseInheritedOnExec(); err != nil {
		return err
	}

	if err := guestmicrovm.ShedForChildren(); err != nil {
		return err
	}

	// NARROWED, AS THE KERNEL SAYS, and not as a flag does: a narrowed stage started by anything
	// but its first stage serves nothing.
	if err := guestmicrovm.ProveNarrowedToSwitch(); err != nil {
		return err
	}

	validating, err := readStartWord(fdStart)
	if err != nil {
		return err
	}

	// A VALIDATION'S CHROME COMES UP ON PAGES NOT YET FETCHED, so it is given longer.
	var firstStart time.Duration
	if validating {
		firstStart = microvmPrefetchStart
	}

	ls, err := handedListeners([4]uintptr{fdControl, fdCDP, fdView, fdInput})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	return guestbrowser.ServeOn(ctx, guestbrowser.NewEngine(guestbrowser.Config{
		Chrome:       o.chrome,
		FirstStart:   firstStart,
		Xvfb:         o.xvfb,
		User:         defaultBrowserUser,
		State:        o.state,
		BrowserDir:   o.browserDir,
		Launches:     o.launches,
		MicroVM:      true,
		Helper:       []string{"/proc/self/exe", "guest", "browser", "helper"},
		DevToolsPort: o.devtoolsPort,
		EgressPort:   o.egressPort,
		EgressSocket: o.egressSocket,
		Log:          slog.New(slog.NewTextHandler(env.Stderr, nil)),
	}), ls)
}

// narrowMicroVM is the engine's first stage: it raises its loopback and execs its second stage
// narrowed, and returns only a refusal from before anything changed.
func narrowMicroVM(env cli.Env, o microvmServe) error {
	if err := guestmicrovm.RaiseLoopback(); err != nil {
		return err
	}

	// THE ACCOUNT IT SWITCHES TO IS billet-browser, as the engine proves its namespace's maps
	// against that account too.
	u, err := user.Lookup(defaultBrowserUser)
	if err != nil {
		return fmt.Errorf("billet guest browser serve: the browser account: %w", err)
	}

	uid, uerr := strconv.ParseUint(u.Uid, 10, 32)
	gid, gerr := strconv.ParseUint(u.Gid, 10, 32)

	if uerr != nil || gerr != nil {
		return errors.New("billet guest browser serve: the browser account's ids are not numbers")
	}

	// NO DEATH SIGNAL IS ASKED AGAIN: the one NamespacedAttr's start set at the clone stands, since
	// neither exec gains a privilege and the narrowing changes no id, which are what clear it. And
	// the narrowing asks for a parent it can tell from PID 1, which the agent is as a MicroVM runs
	// it, and whose end ends every process of its pid namespace, this one with it.
	cred := guestmicrovm.Credential{
		UID:    uint32(os.Getuid()),
		GID:    uint32(os.Getgid()),
		Switch: &guestmicrovm.Account{UID: uint32(uid), GID: uint32(gid)},
	}

	argv := append([]string{"/proc/self/exe", "guest", "browser", "serve"}, o.flags()...)

	return guestmicrovm.NarrowAndExec(cred, guestmicrovm.SwitchCapabilities(), "/proc/self/exe", argv, []string{},
		env.Stderr)
}

// errNoStartWord is an engine the agent did not start for a session or a validation.
var errNoStartWord = errors.New("billet guest browser serve: the agent's start word is not one it writes")

// microvmPrefetchStart is the bound each step of a validation's start is given (guestbrowser's
// Config.FirstStart), four times the 31 s Chrome's first start took on a restore whose pages were
// not yet fetched; the agent's own bound on /validate (guestmicrovm's validateWait) ends the whole.
const microvmPrefetchStart = 2 * time.Minute

// readStartWord reads the agent's start word from fd, a pipe, whole, to its end, holds it to the
// one form the agent writes, and says whether it is a validation's. Its error never quotes what it
// read.
func readStartWord(fd uintptr) (bool, error) {
	var st unix.Stat_t

	if err := unix.Fstat(int(fd), &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO {
		return false, fmt.Errorf("%w: descriptor %d is no pipe", errNoStartWord, fd)
	}

	f := os.NewFile(fd, "start")
	defer func() { _ = f.Close() }()

	word, err := io.ReadAll(io.LimitReader(f, maxStartWord+1))
	if err != nil {
		return false, fmt.Errorf("%w: it could not be read: %w", errNoStartWord, err)
	}

	if len(word) > maxStartWord || !startWord.Match(word) {
		return false, errNoStartWord
	}

	return string(word) == microvmValidateWord, nil
}

// handedListeners are the four listeners the agent handed the engine at fds (control, CDP, view,
// input), each proved a listening Unix stream socket before it is taken.
func handedListeners(fds [4]uintptr) (guestbrowser.Listeners, error) {
	var (
		ls  guestbrowser.Listeners
		got []net.Listener
	)

	for _, h := range []struct {
		fd   uintptr
		into *net.Listener
	}{{fds[0], &ls.Control}, {fds[1], &ls.CDP}, {fds[2], &ls.View}, {fds[3], &ls.Input}} {
		if err := listeningUnixStream(int(h.fd)); err != nil {
			closeAll(got)

			return ls, fmt.Errorf("billet guest browser serve: descriptor %d: %w", h.fd, err)
		}

		f := os.NewFile(h.fd, "listener")
		l, err := net.FileListener(f)
		_ = f.Close()

		if err != nil {
			closeAll(got)

			return ls, fmt.Errorf("billet guest browser serve: descriptor %d is no listener: %w", h.fd, err)
		}

		got = append(got, l)
		*h.into = l
	}

	return ls, nil
}

// listeningUnixStream is whether fd is a Unix stream socket that listens, as the kernel says.
func listeningUnixStream(fd int) error {
	domain, derr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DOMAIN)
	typ, terr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	accepts, aerr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN)

	switch {
	case derr != nil || terr != nil || aerr != nil:
		return errors.Join(errors.New("no socket the kernel can describe"), derr, terr, aerr)
	case domain != unix.AF_UNIX || typ != unix.SOCK_STREAM:
		return fmt.Errorf("not a Unix listener: domain %d, type %d", domain, typ)
	case accepts != 1:
		return errors.New("not a Unix listener: a socket that does not listen")
	}

	return nil
}

func closeAll(ls []net.Listener) {
	for _, l := range ls {
		_ = l.Close()
	}
}
