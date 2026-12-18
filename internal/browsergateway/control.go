package browsergateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/egressprobe"
	"github.com/billet-dev/billet/internal/peercred"
)

// The control channel's bounds: one request and one answer a connection, within controlWait; a
// request of at most maxControl bytes, and an answer of at most maxAnswer, which holds a read-back
// of some 60,000 sessions.
const (
	maxControl  = 64 << 10
	maxAnswer   = 4 << 20
	controlWait = 10 * time.Second
)

// The control channel's operations.
const (
	opRegister   = "register"
	opForget     = "forget"
	opRegistered = "registered"
	opIdentity   = "identity"
	// opRefusals asks the gateway to prove, from inside its own unit, what it cannot reach: the
	// metadata service, loopback, this host's own addresses and the public ones the node names,
	// and billet's state. Read-only, and asked by `billet check`.
	opRefusals = "refusals"
	// opProbe asks the gateway to present a session's egress probe at its edge (#1565), dialled
	// from its own unit as the session's traffic leaves, so the edge records the address it saw.
	opProbe = "probe"
	// opHeld asks how many sessions the gateway holds, every registrant's: on its own socket alone,
	// for its host's converge, which restarts it only while it holds none (#2200). A remote node is
	// refused it, as it is told nothing of another's.
	opHeld = "held"
	// opApplied asks the digests of the file the gateway runs, whole and without what a reload
	// takes up (config.GatewayConfig.Digests): its start's, its nodes and public addresses its last
	// reload's. On its own socket alone, for its host's converge, which reloads it until it says it
	// took its file (#2200).
	opApplied = "applied"
)

// maxRefusalAddresses bounds the public addresses a refusals request names.
const maxRefusalAddresses = 8

// controlRequest is one request on the control channel. A registration names its session's digest
// and either Open (every public host) or Hosts (its list), never both and never neither.
type controlRequest struct {
	Op     string   `json:"op"`
	Digest string   `json:"digest,omitempty"`
	Open   bool     `json:"open,omitempty"`
	Hosts  []string `json:"hosts,omitempty"`
	// Addresses is a refusals request's: this host's public addresses, which the gateway cannot
	// see on its own interfaces, to prove it cannot dial.
	Addresses []string `json:"addresses,omitempty"`
	// URL and Probe are a probe request's: the edge's probe URL and the session's probe.
	URL   string `json:"url,omitempty"`
	Probe string `json:"probe,omitempty"`
}

// controlAnswer is the gateway's answer: an error's kind, or what was asked.
type controlAnswer struct {
	Error string `json:"error,omitempty"`
	// Node is the name a remote peer is admitted under, answered to its identity request (#2200).
	Node     string    `json:"node,omitempty"`
	Digests  []string  `json:"digests,omitempty"`
	Identity string    `json:"identity,omitempty"`
	Refusals []Refusal `json:"refusals,omitempty"`
	// Held is a held request's answer, set whatever it counts, so an answer without it is none.
	Held *int `json:"held,omitempty"`
	// Applied and Restart are an applied request's answer: the digests of the file the gateway runs,
	// whole and without what a reload takes up, in lower-case hex.
	Applied string `json:"applied,omitempty"`
	Restart string `json:"restart,omitempty"`
}

// The kinds of a refusal on the control channel.
const (
	controlRefusedRequest    = "request"
	controlRefusedRule       = "rule"
	controlRefusedRegistrant = "registrant"
	// controlRefusedPeer is a remote peer whose key the gateway's file does not list (#2200), or a
	// local one whose account its node_uid does not name (#2273).
	controlRefusedPeer = "peer"
	// controlRefusedBusy is an admitted node holding as many of the gateway's slots as one node may.
	controlRefusedBusy = "busy"
	// controlProbeRefused is a probe the edge recorded nothing for, and controlProbeFailed one the
	// gateway could not present.
	controlProbeRefused = "probe_refused"
	controlProbeFailed  = "probe_failed"
	// controlProbeEdge is a probe at an edge the gateway does not name: another's, or none, its
	// file naming no edge_origin.
	controlProbeEdge = "probe_edge"
	// controlProbeMismatch is a strict context's session the edge saw from an address that is not
	// its context's pin (#1565).
	controlProbeMismatch = "probe_mismatch"
)

// probeFailures is each kind of a probe the gateway could not present, as its answer says it
// (#2113): "probe_" and the kind egressprobe names it by, which the node says back as that kind.
// A gateway older than these answers controlProbeFailed for all of them, which a node still reads.
var probeFailures = map[string]error{
	"probe_" + egressprobe.KindAnswer:     fmt.Errorf("%w: at the gateway, another status", egressprobe.ErrAnswer),
	"probe_" + egressprobe.KindKept:       fmt.Errorf("%w: at the gateway", egressprobe.ErrKept),
	"probe_" + egressprobe.KindUnresolved: fmt.Errorf("%w: at the gateway", egressprobe.ErrUnresolved),
	"probe_" + egressprobe.KindUnreached:  fmt.Errorf("%w: at the gateway", egressprobe.ErrUnreached),
	"probe_" + egressprobe.KindUnverified: fmt.Errorf("%w: at the gateway", egressprobe.ErrUnverified),
	"probe_" + egressprobe.KindUnread:     fmt.Errorf("%w: at the gateway", egressprobe.ErrUnread),
	"probe_" + egressprobe.KindBound: fmt.Errorf("egressprobe: the gateway's probe passed its bound: %w",
		context.DeadlineExceeded),
	// A PROBE THE GATEWAY ENDED (its stop), never said as a timeout.
	"probe_" + egressprobe.KindEnded: fmt.Errorf("egressprobe: the gateway's probe ended before the edge answered: %w",
		context.Canceled),
}

// ErrControl is a request the gateway refused, or an answer the client could not read.
var ErrControl = errors.New("browsergateway: the control channel refused")

// ErrAccountNotAdmitted is a local gateway's answer that the account asking is not the one its file
// admits (its node_uid), which its node runs as (#2273).
var ErrAccountNotAdmitted = errors.New("browsergateway: the gateway does not admit this account")

// ControlServer serves a gateway's control channel on a Unix socket: a node registers, forgets and
// reads back its sessions, and asks the gateway's identity (the SHA-256 of its key's public key,
// which a session's grant pins). Each connection's peer is the registrant, by its uid as the
// kernel recorded it, and a uid admit does not admit is answered only that it is not.
type ControlServer struct {
	Registry *Registry
	Identity [32]byte
	Admit    func(uid int) bool
	Log      *slog.Logger
	// Refusals proves, from inside the gateway's own unit, what it cannot reach, beside public, the
	// host's public addresses its node named; nil refuses the request.
	Refusals func(ctx context.Context, public []netip.Addr) []Refusal
	// Probe presents a session's egress probe at its edge (#1565, Gateway.ProbeEgress); nil, for a
	// gateway configured with no edge, answers that it names none (controlProbeEdge).
	Probe func(ctx context.Context, url string, probe *egressprobe.Secret) error
	// Applied is the digests of the file the gateway runs, whole and without what a reload takes up
	// (#2200); nil refuses an applied request.
	Applied func() ([32]byte, [32]byte)
	// Remote admits ServeTLS's peers (#2200): each node by its key, and this host's public addresses,
	// which a remote node's refusals request is proved against, since it cannot name them.
	Remote *Admission

	// openMu and openBy count each admitted node's open remote requests, which maxRemoteConnsPerNode
	// bounds whatever the node's own client does.
	openMu sync.Mutex
	openBy map[string]int

	// read, judged and answered, a test's alone, run once a remote peer's request is read and before
	// its admission is judged, once it is judged and a registration made with the lock still held,
	// and once the lock is let go.
	read     func()
	judged   func()
	answered func()
}

// Serve serves l until ctx ends.
func (s *ControlServer) Serve(ctx context.Context, l *net.UnixListener) error {
	if s.Registry == nil || s.Admit == nil || s.Log == nil {
		return errors.New("browsergateway: a control server needs its registry, its admission and its log")
	}

	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}

			s.Log.Warn("the gateway's control channel could not accept", "error", err)
			time.Sleep(10 * time.Millisecond)

			continue
		}

		wg.Go(func() { s.handle(ctx, conn) })
	}
}

// handle is one control connection: its peer proved and admitted, then one request answered.
func (s *ControlServer) handle(ctx context.Context, conn *net.UnixConn) {
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(controlWait)); err != nil {
		return
	}

	// THE PEER AS THE KERNEL RECORDED IT, never as a request names itself: it is the registrant.
	uid, err := peercred.UID(conn)
	if err != nil {
		s.Log.Info("the gateway's control channel could not tell who a peer is, so refused it")

		return
	}

	// A PEER IT DOES NOT ADMIT IS TOLD SO (#2273), as a remote one is, and nothing else: a node's
	// check run as another account then says which, not that the channel said nothing.
	if !s.Admit(uid) {
		s.Log.Info("the gateway's control channel refused a peer it does not admit", "uid", uid)
		writeControl(conn, controlAnswer{Error: controlRefusedPeer})

		return
	}

	s.serve(ctx, conn, "uid:"+strconv.Itoa(uid), nil, false)
}

// serve answers one request on conn, whose peer is already proved registrant.
func (s *ControlServer) serve(ctx context.Context, conn net.Conn, registrant string, public []netip.Addr,
	remote bool,
) {
	req, err := readControl[controlRequest](conn)
	if err != nil {
		s.Log.Info("the gateway's control channel refused a request", "why", controlRefusedRequest)
		writeControl(conn, controlAnswer{Error: controlRefusedRequest})

		return
	}

	s.respond(ctx, conn, req, s.answer(registrant, req), public, remote)
}

// respond finishes ans, what answer said of req, and writes it: a refusals proof and a probe, which
// change nothing, made here within their own bounds. remote says req came over the TLS channel from
// a node on another host (#2200), which names no public address of the gateway's host, since it
// cannot know them, its refusals proved against public instead.
func (s *ControlServer) respond(ctx context.Context, conn net.Conn, req controlRequest, ans controlAnswer,
	public []netip.Addr, remote bool,
) {
	// A REFUSALS REQUEST WITHIN THE CONNECTION'S OWN BOUND, its dials made under ctx; a remote node's
	// names no address, and is proved against the host's own, as its file names them.
	if remote && req.Op == opRefusals && req.Addresses != nil {
		ans = controlAnswer{Error: controlRefusedRequest}
	}

	// HOW MANY SESSIONS THE GATEWAY HOLDS, AND THE FILE IT RUNS, are its own host's to ask, never a
	// remote node's.
	if remote && (req.Op == opHeld || req.Op == opApplied) {
		ans = controlAnswer{Error: controlRefusedRequest}
	}

	if req.Op == opRefusals && ans.Error == "" {
		proveCtx, cancel := context.WithTimeout(ctx, controlWait-time.Second)

		if remote {
			ans = controlAnswer{Refusals: s.Refusals(proveCtx, public)}
		} else {
			ans = s.refusals(proveCtx, req)
		}

		cancel()
	}

	// A PROBE WITHIN ITS OWN BOUND, which is the node's less a margin for the channel, so it
	// normally answers before its node gives up.
	if req.Op == opProbe && ans.Error == "" {
		probeCtx, cancel := context.WithTimeout(ctx, probeWithin)

		switch err := s.Probe(probeCtx, req.URL, egressprobe.NewSecret(req.Probe)); {
		case err == nil:
		case errors.Is(err, egressprobe.ErrRefused):
			ans = controlAnswer{Error: controlProbeRefused}
		case errors.Is(err, egressprobe.ErrMismatch):
			ans = controlAnswer{Error: controlProbeMismatch}
		case errors.Is(err, errProbeURL):
			// AN EDGE ITS FILE DOES NOT NAME is said apart, never as a failed probe.
			ans = controlAnswer{Error: controlProbeEdge}
		default:
			// BY ITS KIND (#2113), which the refusal's log line below says too: a lasting
			// misconfiguration is told from a passing fault, and nothing the edge wrote is said.
			ans = controlAnswer{Error: controlProbeFailed}
			if _, ok := probeFailures["probe_"+egressprobe.Kind(err)]; ok {
				ans = controlAnswer{Error: "probe_" + egressprobe.Kind(err)}
			}
		}

		cancel()
	}
	if ans.Error != "" {
		s.Log.Info("the gateway's control channel refused a request", "op", opName(req.Op), "why", ans.Error)
	}

	writeControl(conn, ans)
}

// probeWithin bounds the gateway's presentation of a probe below the node's own bound
// (egressprobe.Within), which began before the node reached the channel, so the node normally hears
// what became of it rather than giving up first while the edge may still record it.
const probeWithin = egressprobe.Within - 750*time.Millisecond

// opName is op as a log may say it: one of the operations, or "other", never a peer's words.
func opName(op string) string {
	switch op {
	case opRegister, opForget, opRegistered, opIdentity, opRefusals, opProbe, opHeld, opApplied:
		return op
	}

	return "other"
}

// answer carries out req for registrant.
func (s *ControlServer) answer(registrant string, req controlRequest) controlAnswer {
	if req.Op != opRefusals && req.Addresses != nil || req.Op != opProbe && (req.URL != "" || req.Probe != "") {
		return controlAnswer{Error: controlRefusedRequest}
	}

	switch req.Op {
	case opProbe:
		// ITS PRESENTATION IS MADE BY handle, under the connection's context.
		if req.Digest != "" || req.Open || req.Hosts != nil || req.URL == "" || req.Probe == "" {
			return controlAnswer{Error: controlRefusedRequest}
		}

		if s.Probe == nil {
			return controlAnswer{Error: controlProbeEdge}
		}

		return controlAnswer{}
	case opRefusals:
		// ITS PROOF IS MADE BY handle, under the connection's context, once nothing here refuses it.
		if req.Digest != "" || req.Open || req.Hosts != nil || len(req.Addresses) > maxRefusalAddresses ||
			s.Refusals == nil {
			return controlAnswer{Error: controlRefusedRequest}
		}

		return controlAnswer{}
	case opIdentity:
		if req.Digest != "" || req.Open || req.Hosts != nil {
			return controlAnswer{Error: controlRefusedRequest}
		}

		return controlAnswer{Identity: hex.EncodeToString(s.Identity[:])}
	case opHeld:
		// A REMOTE NODE'S IS REFUSED BY respond, which knows where it came from.
		if req.Digest != "" || req.Open || req.Hosts != nil {
			return controlAnswer{Error: controlRefusedRequest}
		}

		held := s.Registry.Held()

		return controlAnswer{Held: &held}
	case opApplied:
		// A REMOTE NODE'S IS REFUSED BY respond, which knows where it came from.
		if req.Digest != "" || req.Open || req.Hosts != nil || s.Applied == nil {
			return controlAnswer{Error: controlRefusedRequest}
		}

		full, restart := s.Applied()

		return controlAnswer{Applied: hex.EncodeToString(full[:]), Restart: hex.EncodeToString(restart[:])}
	case opRegistered:
		if req.Digest != "" || req.Open || req.Hosts != nil {
			return controlAnswer{Error: controlRefusedRequest}
		}

		ds := s.Registry.Registered(registrant)
		out := make([]string, 0, len(ds))

		for _, d := range ds {
			out = append(out, hex.EncodeToString(d[:]))
		}

		return controlAnswer{Digests: out}
	}

	d, ok := parseDigest(req.Digest)
	if !ok {
		return controlAnswer{Error: controlRefusedRequest}
	}

	switch req.Op {
	case opForget:
		if req.Open || req.Hosts != nil {
			return controlAnswer{Error: controlRefusedRequest}
		}

		s.Registry.Forget(registrant, d)

		return controlAnswer{}
	case opRegister:
		// OPEN OR A LIST, NEVER BOTH AND NEVER NEITHER: a list naming nothing is no rule.
		if req.Open == (req.Hosts != nil) {
			return controlAnswer{Error: controlRefusedRule}
		}

		rule := Rule{Hosts: req.Hosts}

		switch err := s.Registry.Register(registrant, d, rule); {
		case errors.Is(err, ErrRule):
			return controlAnswer{Error: controlRefusedRule}
		case errors.Is(err, ErrRegistrant):
			return controlAnswer{Error: controlRefusedRegistrant}
		case err != nil:
			return controlAnswer{Error: controlRefusedRequest}
		}

		return controlAnswer{}
	}

	return controlAnswer{Error: controlRefusedRequest}
}

// parseDigest is a digest in lower-case hex, exactly.
func parseDigest(s string) (Digest, bool) {
	var d Digest

	if len(s) != 2*len(d) {
		return d, false
	}

	b, err := hex.DecodeString(s)
	if err != nil || hex.EncodeToString(b) != s {
		return d, false
	}

	copy(d[:], b)

	return d, true
}

// readControl reads one control request from r: one JSON value on one line, at most maxControl
// bytes, with no field its type lacks and nothing after it.
func readControl[T any](r io.Reader) (T, error) { return readControlWithin[T](r, maxControl) }

// readControlWithin is readControl for a message of at most limit bytes.
func readControlWithin[T any](r io.Reader, limit int) (T, error) {
	var v T

	line, err := bufio.NewReaderSize(io.LimitReader(r, int64(limit)+1), 4096).ReadBytes('\n')
	// NOTHING READ BEFORE THE END: a close, or the reset Linux gives a Unix socket whose peer closed
	// with what it was sent unread (a gateway older than #2273 refusing a peer), is no message.
	if len(line) == 0 && (errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)) {
		return v, fmt.Errorf("%w: the peer closed without a message", ErrControl)
	}

	if err != nil || len(line) > limit {
		return v, fmt.Errorf("%w: a message that is not one line within its bound", ErrControl)
	}

	// ONE OBJECT: a null or any other value decodes to a zero message, which reads as success.
	if trimmed := bytes.TrimLeft(line, " \t\r"); len(trimmed) == 0 || trimmed[0] != '{' {
		return v, fmt.Errorf("%w: a message that is not one JSON object", ErrControl)
	}

	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()

	// THE DECODER'S WORDS NEVER QUOTED: they can carry what the peer wrote.
	if err := dec.Decode(&v); err != nil {
		return v, fmt.Errorf("%w: a message that is not one", ErrControl)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return v, fmt.Errorf("%w: something after a message", ErrControl)
	}

	return v, nil
}

// writeControl writes v as one line. A connection that cannot take it ends either way.
func writeControl(w io.Writer, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}

	_, _ = w.Write(append(b, '\n')) //nolint:errcheck // the connection ends after it whatever it answered
}

// Control is a node's end of a gateway's control channel: the socket at Path, which root or the
// gateway's account (GatewayUID) holds, in a directory root's or the gateway's that no other account
// may write. Every call proves both before it asks, and the listening end it reaches after, so what
// the node learns (the identity its grants pin) is the gateway's own. It reads mode bits, not
// macOS's ACLs: the gateway is Linux's.
type Control struct {
	Path       string
	GatewayUID int
	// dirOwner is whom, besides root, the socket's directory and every one above it may belong to:
	// root alone in production, and the test's own account in tests.
	dirOwner int
}

// NewControl is the control channel at path, held by the gateway's account gatewayUID.
func NewControl(path string, gatewayUID int) *Control {
	return &Control{Path: path, GatewayUID: gatewayUID}
}

// ErrNotTheGateway is a socket, its directory, or its peer that is not proved the gateway's.
var ErrNotTheGateway = errors.New("browsergateway: the control socket is not proved the gateway's")

// ask sends req and reads its answer.
func (c *Control) ask(ctx context.Context, req controlRequest) (controlAnswer, error) {
	if err := c.prove(); err != nil {
		return controlAnswer{}, err
	}

	cctx, cancel := context.WithTimeout(ctx, controlWait)
	defer cancel()

	raw, err := (&net.Dialer{}).DialContext(cctx, "unix", c.Path)
	if err != nil {
		return controlAnswer{}, fmt.Errorf("browsergateway: reach the gateway's control channel: %w", err)
	}
	defer raw.Close()

	conn, ok := raw.(*net.UnixConn)
	if !ok {
		return controlAnswer{}, ErrNotTheGateway
	}

	if d, ok := cctx.Deadline(); ok {
		if err := conn.SetDeadline(d); err != nil {
			return controlAnswer{}, err
		}
	}

	// THE LISTENING END IS ROOT'S OR THE GATEWAY'S, as the kernel recorded it (whoever called
	// listen: systemd for a socket-activated gateway, else the gateway).
	if uid, err := peercred.UID(conn); err != nil || !c.trusted(uid) {
		return controlAnswer{}, fmt.Errorf("%w: its peer", ErrNotTheGateway)
	}

	b, err := json.Marshal(req)
	if err != nil {
		return controlAnswer{}, err
	}

	return askOn(conn, b)
}

// askOn writes the request b as one line on conn and reads the local gateway's answer.
func askOn(conn io.ReadWriter, b []byte) (controlAnswer, error) {
	// A GATEWAY THAT REFUSES THE PEER answers and closes before it reads the request, so a write that
	// failed may have left that answer to read; any other failed write is the write's.
	if _, werr := conn.Write(append(b, '\n')); werr != nil {
		if ans, err := readControlWithin[controlAnswer](conn, maxAnswer); err == nil && ans.Error == controlRefusedPeer {
			return ans, accountNotAdmitted()
		}

		return controlAnswer{}, fmt.Errorf("browsergateway: ask the gateway: %w", werr)
	}

	ans, err := readControlWithin[controlAnswer](conn, maxAnswer)
	if err != nil {
		return controlAnswer{}, err
	}

	// THIS SOCKET'S PEER REFUSAL IS AN ACCOUNT'S, never a node's key, which only a remote one names.
	if ans.Error == controlRefusedPeer {
		return ans, accountNotAdmitted()
	}

	return controlAnswerErr(ans)
}

// accountNotAdmitted is a local gateway's peer refusal, naming the account the kernel records for
// this process's end.
func accountNotAdmitted() error {
	return fmt.Errorf("%w (uid %d): its file's node_uid names the account it admits", ErrAccountNotAdmitted,
		os.Geteuid())
}

// controlAnswerErr is ans, or the error its kind says: A REFUSAL IS ONE OF ITS KINDS, never the
// gateway's words quoted.
func controlAnswerErr(ans controlAnswer) (controlAnswer, error) {
	switch ans.Error {
	case "":
		return ans, nil
	case controlRefusedRule:
		return ans, fmt.Errorf("%w: the gateway refused the rule", ErrRule)
	case controlRefusedRegistrant:
		return ans, fmt.Errorf("%w: the gateway says another holds the session", ErrRegistrant)
	case controlRefusedRequest:
		return ans, fmt.Errorf("%w: the request", ErrControl)
	case controlRefusedPeer:
		return ans, ErrNotAdmitted
	case controlRefusedBusy:
		return ans, fmt.Errorf("%w: the gateway holds as many of this node's requests as it takes", ErrControl)
	case controlProbeRefused:
		return ans, egressprobe.ErrRefused
	case controlProbeFailed:
		return ans, fmt.Errorf("%w: the gateway could not present the probe", ErrControl)
	case controlProbeMismatch:
		return ans, egressprobe.ErrMismatch
	case controlProbeEdge:
		return ans, fmt.Errorf("%w: the gateway names another edge, or none (its edge_origin)", ErrControl)
	default:
		if err, ok := probeFailures[ans.Error]; ok {
			return ans, err
		}

		return ans, fmt.Errorf("%w: an answer of no kind it speaks", ErrControl)
	}
}

// trusted is whether uid may hold the gateway's socket, its directory, or its listening end: root
// (systemd, making it for a socket-activated gateway) or the gateway's account (binding it itself,
// in a directory of its own), both of whom the node trusts.
func (c *Control) trusted(uid int) bool { return uid == 0 || uid == c.GatewayUID }

// prove holds the socket, and its directory, to root's or the gateway's account's alone and
// writable by no other account, and every directory above to root's (or one the test's in tests)
// and writable by no other unless sticky: only root or the gateway could have made what the node
// is about to believe.
func (c *Control) prove() error {
	switch {
	case c.GatewayUID <= 0:
		// ZERO IS NO GATEWAY: an account of its own, never root's.
		return fmt.Errorf("%w: no gateway account named", ErrNotTheGateway)
	case !filepath.IsAbs(c.Path) || filepath.Clean(c.Path) != c.Path:
		return fmt.Errorf("%w: not an absolute, clean path", ErrNotTheGateway)
	}

	info, err := os.Lstat(c.Path)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotTheGateway, err)
	}

	if st, ok := info.Sys().(*syscall.Stat_t); !ok || info.Mode()&fs.ModeSocket == 0 || !c.trusted(int(st.Uid)) {
		return fmt.Errorf("%w: the socket", ErrNotTheGateway)
	}

	parent := filepath.Dir(c.Path)

	for dir := parent; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrNotTheGateway, err)
		}

		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !info.IsDir() {
			return fmt.Errorf("%w: %s is no directory", ErrNotTheGateway, dir)
		}

		uid, perm, sticky := int(st.Uid), info.Mode().Perm(), info.Mode()&fs.ModeSticky != 0

		switch {
		case dir == parent && (!c.trusted(uid) || perm&0o022 != 0):
			// THE SOCKET'S OWN DIRECTORY, root's or the gateway's, writable by no one else, sticky
			// or not: a name in it is only theirs to make.
			return fmt.Errorf("%w: the socket's directory", ErrNotTheGateway)
		case dir != parent && ((uid != 0 && (c.dirOwner == 0 || uid != c.dirOwner)) || (perm&0o022 != 0 && !sticky)):
			return fmt.Errorf("%w: a directory above the socket's", ErrNotTheGateway)
		}

		if dir == "/" {
			return nil
		}
	}
}

// asker sends one request on a control channel and reads its answer: a Control's or a
// RemoteControl's.
type asker func(ctx context.Context, req controlRequest) (controlAnswer, error)

// Register registers the session d names with the gateway: every public host when hosts is nil,
// or exactly the hosts listed.
func (c *Control) Register(ctx context.Context, d Digest, hosts []string) error {
	return register(ctx, c.ask, d, hosts)
}

func register(ctx context.Context, ask asker, d Digest, hosts []string) error {
	req := controlRequest{Op: opRegister, Digest: hex.EncodeToString(d[:]), Open: hosts == nil, Hosts: hosts}
	if hosts != nil && len(hosts) == 0 {
		return fmt.Errorf("%w: a list naming no host", ErrRule)
	}

	_, err := ask(ctx, req)

	return err
}

// Probe has the gateway present a session's egress probe at its edge, from its own unit (#1565):
// egressprobe.ErrRefused for a probe the edge records nothing for.
func (c *Control) Probe(ctx context.Context, url string, probe *egressprobe.Secret) error {
	return presentProbe(ctx, c.ask, url, probe)
}

func presentProbe(ctx context.Context, ask asker, url string, probe *egressprobe.Secret) error {
	if url == "" || probe == nil || *probe == "" {
		return fmt.Errorf("%w: a probe with no URL or none to present", ErrControl)
	}

	_, err := ask(ctx, controlRequest{Op: opProbe, URL: url, Probe: probe.Reveal()})

	return err
}

// Forget has the gateway forget the session d names, ending what it holds open.
func (c *Control) Forget(ctx context.Context, d Digest) error {
	_, err := c.ask(ctx, controlRequest{Op: opForget, Digest: hex.EncodeToString(d[:])})

	return err
}

// Held is how many sessions the gateway holds, every registrant's, as it answers on its own socket:
// what a restart of it would end. An answer that does not say is an error, never none.
func (c *Control) Held(ctx context.Context) (int, error) {
	ans, err := c.ask(ctx, controlRequest{Op: opHeld})
	if err != nil {
		return 0, err
	}

	if ans.Held == nil || *ans.Held < 0 {
		return 0, fmt.Errorf("%w: an answer that does not say how many sessions it holds", ErrControl)
	}

	return *ans.Held, nil
}

// Applied is the digests of the file the gateway runs, whole and without what a reload takes up, as
// it answers on its own socket (#2200). An answer that does not say both is an error.
func (c *Control) Applied(ctx context.Context) ([32]byte, [32]byte, error) {
	var full, restart [32]byte

	ans, err := c.ask(ctx, controlRequest{Op: opApplied})
	if err != nil {
		return full, restart, err
	}

	f, errF := hex.DecodeString(ans.Applied)
	r, errR := hex.DecodeString(ans.Restart)

	if errF != nil || errR != nil || len(f) != len(full) || len(r) != len(restart) {
		return full, restart, fmt.Errorf("%w: an answer that does not say the file the gateway runs", ErrControl)
	}

	copy(full[:], f)
	copy(restart[:], r)

	return full, restart, nil
}

// Registered is every session this node holds at the gateway.
func (c *Control) Registered(ctx context.Context) ([]Digest, error) {
	return registered(ctx, c.ask)
}

func registered(ctx context.Context, ask asker) ([]Digest, error) {
	ans, err := ask(ctx, controlRequest{Op: opRegistered})
	if err != nil {
		return nil, err
	}

	out := make([]Digest, 0, len(ans.Digests))

	for _, s := range ans.Digests {
		d, ok := parseDigest(s)
		if !ok {
			return nil, fmt.Errorf("%w: a digest that is not one", ErrControl)
		}

		out = append(out, d)
	}

	return out, nil
}

// refusals answers a refusals request answer admitted: each public address parsed exactly, and the
// proof made from inside this process's own unit, under ctx.
func (s *ControlServer) refusals(ctx context.Context, req controlRequest) controlAnswer {
	public := make([]netip.Addr, 0, len(req.Addresses))

	for _, a := range req.Addresses {
		addr, err := netip.ParseAddr(a)
		if err != nil || addr.String() != a || addr.Zone() != "" {
			return controlAnswer{Error: controlRefusedRequest}
		}

		public = append(public, addr)
	}

	return controlAnswer{Refusals: s.Refusals(ctx, public)}
}

// Refusals asks the gateway to prove what it cannot reach from inside its own unit, public among
// it: this host's public addresses, which it cannot see itself. An answer with a verdict outside
// the closed set is refused whole.
func (c *Control) Refusals(ctx context.Context, public []netip.Addr) ([]Refusal, error) {
	addrs := make([]string, 0, len(public))
	for _, a := range public {
		addrs = append(addrs, a.String())
	}

	return askRefusals(ctx, c.ask, controlRequest{Op: opRefusals, Addresses: addrs})
}

func askRefusals(ctx context.Context, ask asker, req controlRequest) ([]Refusal, error) {
	ans, err := ask(ctx, req)
	if err != nil {
		return nil, err
	}

	if len(ans.Refusals) == 0 {
		return nil, fmt.Errorf("%w: a refusals answer that proves nothing", ErrControl)
	}

	for _, r := range ans.Refusals {
		switch r.Verdict {
		case RefusalRefused, RefusalNoAnswer, RefusalUnreachable, RefusalOpen, RefusalCouldNotTell:
		default:
			return nil, fmt.Errorf("%w: a refusal's verdict that is not one", ErrControl)
		}
	}

	return ans.Refusals, nil
}

// Identity is the SHA-256 of the gateway's key's public key, which a session's grant pins.
func (c *Control) Identity(ctx context.Context) ([32]byte, error) {
	return identity(ctx, c.ask)
}

func identity(ctx context.Context, ask asker) ([32]byte, error) {
	var id [32]byte

	ans, err := ask(ctx, controlRequest{Op: opIdentity})
	if err != nil {
		return id, err
	}

	d, ok := parseDigest(ans.Identity)
	if !ok {
		return id, fmt.Errorf("%w: an identity that is not one", ErrControl)
	}

	return d, nil
}
