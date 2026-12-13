package guestmicrovm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// HooksPath is where Lambda calls a MicroVM's lifecycle hooks, on the hooks' port
// (measured 2026-12-07: POST /aws/lambda-microvms/runtime/v1/<hook>).
const HooksPath = "/aws/lambda-microvms/runtime/v1/"

// The bounds a hook holds what it reads and what it waits on to.
const (
	// maxRunBody bounds /run's body: Lambda's envelope around a payload of at most 4096
	// bytes (the service's model).
	maxRunBody = 16 << 10
	// bodyWait bounds how long a hook's body may take to arrive: Lambda sends it whole,
	// and a process in the guest sending one slowly holds nothing of the agent's.
	bodyWait = 5 * time.Second
	// proofWait bounds how long /run waits for the kernel to deliver its proof.
	proofWait = 10 * time.Second
	// proofPoll is how often it reads again meanwhile.
	proofPoll = 50 * time.Millisecond
	// startWait bounds a session's stop, and a validation's.
	startWait = time.Minute
	// runStartWait bounds /run's start of its session, the engine's among it, so /run answers
	// within RunWithin: Lambda gives /run at most 60 s (measured 2026-12-12: CreateMicrovmImage
	// refused 120), and a session's start took about 5 s on a real MicroVM.
	runStartWait = 35 * time.Second
	// validateWait bounds /validate's one start of Chrome (Session.Validate), whose first start
	// on pages not yet fetched took about 31 s (ADR-057's record, 2026-12-07).
	validateWait = 5 * time.Minute
	// clockBound is how far the guest's clock may be from the node's time on the run's
	// payload, the run's start and its delivery among it: a restore's clock was within
	// 91 to 105 ms of the node's (measured 2026-12-08), and a run is delivered within its
	// MicroVM's start.
	clockBound = time.Minute
)

// RunPayload is what the node hands a session's /run, as the run's runHookPayload: the
// SHA-256 of the session's bridge secret, which every connection to the bridge presents
// the secret of; 32 random bytes of the node's, which every value of the fork's own is
// derived with; and the node's time when it asked for the run.
type RunPayload struct {
	Digest   string `json:"digest"`
	Nonce    string `json:"nonce"`
	NodeTime int64  `json:"node_time_ns"`
}

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Started is what a session is started with once its fork is proved: the bridge's digest,
// the fork's own machine id and key, and the proof. The key is the root every secret of
// the fork's is derived from.
type Started struct {
	Digest    string
	MachineID string
	Key       [32]byte
	Proof     Proof
}

// Session is what /run starts once its fork is proved, and /suspend and /resume end: the
// bridge, the engine and everything of the session's. Stop ends whatever Start began,
// whether or not Start returned, and whatever it answered. Each is called with a context
// that bounds that call alone, and must return by its deadline: the agent waits on it.
type Session interface {
	Start(ctx context.Context, s Started) error
	Validate(ctx context.Context, v Validation) error
	Stop(ctx context.Context) error
}

// Validation is what /validate hands its session once its fork is proved: the fork's machine id,
// drawn from the kernel alone (no node names a validation), and the proof.
type Validation struct {
	MachineID string
	Proof     Proof
}

// RunWithin is the longest /run takes to answer: its body, its proof (its wait and one last read
// of the kernel's log after it) and its session's start. A start that fails is answered first and
// stopped after, so its stop is not in it; nor is a wait for another hook under way, which a run's
// MicroVM, restored, has none of. A MicroVM image's runTimeoutInSeconds is held above it.
const RunWithin = bodyWait + proofWait + proofLastRead + runStartWait

// proofLastRead bounds the proof's last read of the kernel's log after its wait (proof_linux.go's
// logBound, which a test holds within it).
const proofLastRead = 2 * time.Second

// ValidateWithin is the longest /validate takes: its proof, its one start of Chrome, and its
// session's end. A MicroVM image's validateTimeoutInSeconds is held above it.
const ValidateWithin = proofWait + validateWait + startWait

// Agent is billet's agent in a MicroVM's guest: its lifecycle hooks.
//
// IT ACTS ONCE. A MicroVM runs one session, so /run proves its fork from the look /ready
// took and spends the look, whatever the proof answered: a second /run (after a resume,
// which adds no fork a guest can read, measured) never proves again from it, and one
// carrying the first's digest is answered as the first was. /validate marks the MicroVM
// validation-only for good. /suspend and /resume end the session and answer an error,
// which Lambda answers by terminating the MicroVM (measured 2026-12-08). Any process in
// the guest can call a hook, so no hook does anything a second caller could turn to its
// own use, and none holds the agent while it reads what its caller sends.
//
// There is no state of not being ready: the agent serves its hooks only once it is. A
// /ready refused fails the image's build, deliberately, rather than asking Lambda to wait.
type Agent struct {
	src     Source
	dir     string
	session Session
	logger  *slog.Logger
	now     func() time.Time
	procs   func() ([]int, error)
	remove  func(string) error
	mix     func([]byte) error
	draw    func([]byte) error
	wait    time.Duration
	poll    time.Duration
	selfPID int

	mu      sync.Mutex
	phase   phase
	look    *Look
	ranWith string
	ranCode int
	// validated is what /validate answered, which a second /validate is answered again.
	validated int
	started   bool
}

type phase int

const (
	phaseBuilt phase = iota
	phaseReady
	phaseValidating
	phaseRan
	phaseEnded
)

// NewAgent is the agent over src, keeping the fork's own state under dir, starting
// session once a run's fork is proved.
func NewAgent(src Source, dir string, session Session, logger *slog.Logger) *Agent {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return &Agent{src: src, dir: dir, session: session, logger: logger, now: time.Now, procs: processes,
		remove: os.RemoveAll, mix: mixIntoPool, draw: drawKernel, wait: proofWait, poll: proofPoll,
		selfPID: os.Getpid()}
}

// Server is the http.Server a caller serves the hooks on, its bounds set: a hook's request
// is small and whole, and its answer waits at most on a proof and a start.
func (a *Agent) Server(addr string) *http.Server {
	return &http.Server{Addr: addr, Handler: a.Handler(), ReadHeaderTimeout: bodyWait, ReadTimeout: bodyWait,
		WriteTimeout: max(proofWait+2*startWait, ValidateWithin) + bodyWait + 10*time.Second, IdleTimeout: time.Minute,
		MaxHeaderBytes: 8 << 10}
}

// Handler serves the hooks.
func (a *Agent) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+HooksPath+"ready", a.ready)
	mux.HandleFunc("POST "+HooksPath+"validate", a.validate)
	mux.HandleFunc("POST "+HooksPath+"run", a.run)
	mux.HandleFunc("POST "+HooksPath+"suspend", a.end("suspend"))
	mux.HandleFunc("POST "+HooksPath+"resume", a.end("resume"))
	mux.HandleFunc("POST "+HooksPath+"terminate", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	return mux
}

// MakeStateDir makes the agent's own state directory, root's alone (0700), under parents any
// account may search (0755): the session's engine reaches its forwarder's socket through those
// parents (/run/billet), and a parent MkdirAll made with the directory's own mode refused it every
// dial (measured in a MicroVM, 2026-12-13: the relay's dial denied, its session's every page
// ERR_CONNECTION_RESET, nothing reaching the gateway).
func MakeStateDir(dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}

	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}

	return os.Chmod(dir, 0o700)
}

// marker is the file that says a session runs on this fork, which nothing at the capture
// holds.
func (a *Agent) marker() string { return filepath.Join(a.dir, "session") }

// ready is /ready: the capture comes after it. Only the agent runs; nothing of a session
// is there; and the look a session's proof counts from is taken last. A refusal leaves no
// look standing, an earlier /ready's included.
func (a *Agent) ready(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.phase != phaseBuilt && a.phase != phaseReady {
		a.refuse(w, http.StatusConflict, "ready", errors.New("this MicroVM ran, validated or ended"))

		return
	}

	a.look = nil

	if err := a.onlyTheAgentRuns(); err != nil {
		a.refuse(w, http.StatusInternalServerError, "ready", err)

		return
	}

	if err := a.remove(a.dir); err != nil {
		a.refuse(w, http.StatusInternalServerError, "ready", fmt.Errorf("remove the fork's state: %w", err))

		return
	}

	look, err := TakeLook(a.src)
	if err != nil {
		a.refuse(w, http.StatusInternalServerError, "ready", err)

		return
	}

	a.phase, a.look = phaseReady, &look
	w.WriteHeader(http.StatusOK)
}

// onlyTheAgentRuns refuses any process in the guest but the agent: a capture holds every
// process alive at it, the same in every MicroVM (measured: at /ready, the agent alone).
func (a *Agent) onlyTheAgentRuns() error {
	pids, err := a.procs()
	if err != nil {
		return fmt.Errorf("could not list the guest's processes: %w", err)
	}

	for _, pid := range pids {
		if pid != a.selfPID {
			return fmt.Errorf("process %d runs beside the agent at the capture", pid)
		}
	}

	return nil
}

// validate is /validate, on a MicroVM restored from the capture for Lambda to watch what it
// touches, so that what it touches is fetched before a session's restore needs it (measured:
// Lambda calls no /run there, and nothing of it reaches a session, ADR-057's record): it marks
// this MicroVM validation-only for good, spends the look, proves the fork from it, and has the
// session start Chrome once (Session.Validate), answering 500 for anything short of that. A
// second /validate is answered as the first was, and starts nothing.
//
// A FORK NOT PROVED HERE IS NEVER LOOSENED INTO ONE: that a validation's MicroVM shows the counter
// one past its look is not yet measured, and should it not, the image's build fails, and the
// answer is ADR-057's other branch (the files a start opens read with no browser), never a
// weaker proof.
func (a *Agent) validate(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	switch {
	case a.phase == phaseValidating && a.validated != 0:
		a.answer(w, a.validated, "validate", errors.New("this validation was answered so before"))

		return
	case a.phase != phaseReady || a.look == nil:
		a.refuse(w, http.StatusConflict, "validate", errors.New("this MicroVM ran, ended or took no look"))

		return
	}

	// SPENT BEFORE ANYTHING ELSE: whatever follows, this look proves nothing again.
	look := *a.look
	a.phase, a.look, a.validated = phaseValidating, nil, http.StatusInternalServerError

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), proofWait+validateWait)
	defer cancel()

	v, err := a.proveValidation(ctx, look)
	if err == nil {
		err = a.session.Validate(ctx, v)
	}

	if err != nil {
		a.refuse(w, http.StatusInternalServerError, "validate", err)

		return
	}

	a.validated = http.StatusOK
	w.WriteHeader(http.StatusOK)
}

// proveValidation is a validation's barrier: the fork proved from the look, as a run's is, and
// its machine id drawn from the kernel alone, since no node names a validation.
func (a *Agent) proveValidation(ctx context.Context, look Look) (Validation, error) {
	proof, err := Prove(ctx, a.src, look, a.wait, a.poll)
	if err != nil {
		return Validation{}, err
	}

	drawn := make([]byte, 32)
	if err := a.draw(drawn); err != nil {
		return Validation{}, fmt.Errorf("draw from the kernel: %w", err)
	}

	id := sha256.Sum256(append([]byte("billet microvm validation machine id\x00"), drawn...))

	return Validation{MachineID: hex.EncodeToString(id[:16]), Proof: proof}, nil
}

// run is /run: once, on the look /ready took, it proves the fork, derives the fork's own
// with the node's nonce, and starts the session.
func (a *Agent) run(w http.ResponseWriter, r *http.Request) {
	// THE BODY IS READ BEFORE THE AGENT IS HELD, within the server's bound (Agent.Server's
	// ReadTimeout): a caller sending it slowly holds nothing, and /suspend is never kept
	// waiting on it.
	payload, err := readRun(r)

	a.mu.Lock()
	defer a.mu.Unlock()

	switch {
	case a.phase == phaseRan && err == nil && payload.Digest == a.ranWith:
		// THE SAME RUN ASKED AGAIN is answered as it was.
		a.answer(w, a.ranCode, "run", errors.New("this run was answered so before"))

		return
	case a.phase == phaseRan && err != nil && a.ranWith == "":
		// A REFUSED PAYLOAD AGAIN, after one that was, is answered as that was.
		a.refuse(w, a.ranCode, "run", err)

		return
	case a.look == nil:
		// THE LOOK IS THE ONE GATE: a run spends it, and a validation or an end clears it.
		a.refuse(w, http.StatusConflict, "run", errors.New("this MicroVM ran, validated or ended, or took no look"))

		return
	}

	// THE LOOK IS SPENT HERE, whatever follows: nothing proves from it again.
	look := *a.look
	a.look, a.phase = nil, phaseRan

	if err != nil {
		a.ranCode = http.StatusBadRequest
		a.refuse(w, a.ranCode, "run", err)

		return
	}

	a.ranWith, a.ranCode = payload.Digest, http.StatusInternalServerError

	// UNDER A CONTEXT THE CONNECTION CANNOT END: the server's read bound ends a request's
	// own once its body is read, and the proof is bounded by its own wait.
	started, err := a.prove(context.WithoutCancel(r.Context()), look, payload)
	if err != nil {
		// NOTHING OF THE FORK'S IS LEFT by a run that could not prove it.
		a.refuse(w, a.ranCode, "run", errors.Join(err, a.remove(a.dir)))

		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), runStartWait)
	defer cancel()

	a.started = true

	if err := a.session.Start(ctx, started); err != nil {
		// A START THAT FAILED IS ANSWERED AT ONCE, within Lambda's bound on /run, and ended
		// after: the marker first, then the session stopped within its own bound.
		// WHOLE BEFORE THE STOP: a length, so it is not chunked and ended only as the handler
		// returns, and no next request on its connection is kept behind the stop.
		a.logger.Warn("refused a hook", "hook", "run", "status", a.ranCode, "error", fmt.Errorf("start the session: %w", err))
		w.Header().Set("Content-Length", "0")
		w.Header().Set("Connection", "close")
		w.WriteHeader(a.ranCode)
		_ = http.NewResponseController(w).Flush() // an answer not flushed is sent as the handler returns

		if err := errors.Join(a.stop(r.Context()), a.remove(a.dir)); err != nil {
			a.logger.Warn("a failed start's end", "error", err)
		}

		return
	}

	a.ranCode = http.StatusOK
	w.WriteHeader(http.StatusOK)
}

// prove is a run's barrier: the fork proved, the clock the node's, and the fork's own
// derived from the kernel's draw and the node's nonce together, kept under the agent's
// directory only once all of it is.
func (a *Agent) prove(ctx context.Context, look Look, payload RunPayload) (Started, error) {
	proof, err := Prove(ctx, a.src, look, a.wait, a.poll)
	if err != nil {
		return Started{}, err
	}

	if d := a.now().Sub(time.Unix(0, payload.NodeTime)); d > clockBound || d < -clockBound {
		return Started{}, fmt.Errorf("the guest's clock is %s from the node's", d.Round(time.Millisecond))
	}

	nonce, err := hex.DecodeString(payload.Nonce)
	if err != nil {
		return Started{}, fmt.Errorf("the nonce: %w", err)
	}

	// THE NONCE INTO THE KERNEL'S POOL, for what the guest draws after its next reseed (a
	// write mixes into the input pool, and the generator reseeds from it only later, about
	// a minute on, so no draw right after it depends on it).
	if err := a.mix(nonce); err != nil {
		return Started{}, fmt.Errorf("mix the node's nonce into the pool: %w", err)
	}

	// THE FORK'S OWN, DERIVED FROM THE KERNEL'S DRAW AND THE NODE'S NONCE TOGETHER: unique to
	// this fork if either is, the kernel's reseed missed or not.
	drawn := make([]byte, 32)
	if err := a.draw(drawn); err != nil {
		return Started{}, fmt.Errorf("draw from the kernel: %w", err)
	}

	started := Started{Digest: payload.Digest, Key: forkKey(drawn, nonce), Proof: proof}
	id := sha256.Sum256(append([]byte("billet microvm machine id\x00"), started.Key[:]...))
	started.MachineID = hex.EncodeToString(id[:16])

	if err := MakeStateDir(a.dir); err != nil {
		return Started{}, fmt.Errorf("make the fork's state: %w", err)
	}

	if err := os.WriteFile(filepath.Join(a.dir, "machine-id"), []byte(started.MachineID+"\n"), 0o600); err != nil {
		return Started{}, fmt.Errorf("write the fork's machine id: %w", err)
	}

	if err := os.WriteFile(a.marker(), []byte(payload.Digest+"\n"), 0o600); err != nil {
		return Started{}, fmt.Errorf("write the session's marker: %w", err)
	}

	return started, nil
}

// forkKey is the fork's key: SHA-256 over a label, the kernel's draw and the node's nonce.
func forkKey(drawn, nonce []byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("billet microvm fork key\x00"))
	h.Write(drawn)
	h.Write(nonce)

	var k [32]byte

	copy(k[:], h.Sum(nil))

	return k
}

// readRun reads /run's body: Lambda's envelope (its microvmId and the
// run's payload as a string, measured 2026-12-08), and the payload in it strictly: one
// object of the payload's three fields exactly, each once, a digest and a nonce of 32
// bytes each in lower-case hex, and a time.
func readRun(r *http.Request) (RunPayload, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRunBody+1))
	if err != nil {
		return RunPayload{}, fmt.Errorf("read the run: %w", err)
	}

	if len(raw) > maxRunBody {
		return RunPayload{}, errors.New("the run's body is too long")
	}

	var envelope struct {
		Payload *string `json:"runHookPayload"`
	}

	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Payload == nil {
		return RunPayload{}, errors.New("the run carries no payload")
	}

	fields, err := exactObject([]byte(*envelope.Payload), "digest", "nonce", "node_time_ns")
	if err != nil {
		return RunPayload{}, fmt.Errorf("the run's payload: %w", err)
	}

	var p RunPayload

	if json.Unmarshal(fields["digest"], &p.Digest) != nil || json.Unmarshal(fields["nonce"], &p.Nonce) != nil ||
		json.Unmarshal(fields["node_time_ns"], &p.NodeTime) != nil {
		return RunPayload{}, errors.New("the run's payload has a field of another type")
	}

	switch {
	case !hex64.MatchString(p.Digest):
		return RunPayload{}, errors.New("the run carries no bridge digest")
	case !hex64.MatchString(p.Nonce):
		return RunPayload{}, errors.New("the run carries no nonce")
	case p.NodeTime <= 0:
		return RunPayload{}, errors.New("the run carries no node time")
	}

	return p, nil
}

// exactObject reads raw as one JSON object whose keys are exactly names, each once, as
// written (encoding/json would take a key of another case, and the last of two): its values
// by key, or an error.
func exactObject(raw []byte, names ...string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))

	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("not one object")
	}

	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}

	fields := map[string]json.RawMessage{}

	for dec.More() {
		t, err := dec.Token()

		key, ok := t.(string)
		if err != nil || !ok {
			return nil, errors.New("not one object")
		}

		if !want[key] {
			return nil, fmt.Errorf("a field %q the payload does not have", key)
		}

		if _, seen := fields[key]; seen {
			return nil, fmt.Errorf("the field %q twice", key)
		}

		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, errors.New("not one object")
		}

		fields[key] = v
	}

	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, errors.New("not one object")
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one object")
	}

	// A FIELD MISSING is refused where it is decoded: an absent value decodes as nothing.
	return fields, nil
}

// end is /suspend and /resume: the session is over, whoever asked. A suspend's capture would
// hold a session a resume could not prove a fork of, so the session is stopped and the hook
// answers an error, which Lambda answers by terminating the MicroVM.
func (a *Agent) end(hook string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()

		a.phase, a.look = phaseEnded, nil

		a.refuse(w, http.StatusInternalServerError, hook, errors.Join(errors.New("a MicroVM's session ends at "+hook),
			a.stop(r.Context())))
	}
}

// End ends the agent for good, as its own process's stop: it waits for a hook under way (a
// /validate's whole, up to ValidateWithin), ends the session whatever it reached (within the
// session's own bound, whatever ctx allows), and takes no hook after.
func (a *Agent) End(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.phase, a.look = phaseEnded, nil

	return a.stop(ctx)
}

// stop ends a session: the marker removed first, so nothing says a session runs once its
// end began, then, once and if one was started, the session stopped within its bound.
func (a *Agent) stop(ctx context.Context) error {
	err := os.Remove(a.marker())
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}

	if a.started {
		a.started = false

		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startWait)
		defer cancel()

		err = errors.Join(err, a.session.Stop(sctx))
	}

	return err
}

// answer answers a hook with status: OK, or an error logged with why.
func (a *Agent) answer(w http.ResponseWriter, status int, hook string, why error) {
	if status == http.StatusOK {
		w.WriteHeader(status)

		return
	}

	a.refuse(w, status, hook, why)
}

// refuse answers a hook with an error, logging why: Lambda reads only the status.
func (a *Agent) refuse(w http.ResponseWriter, status int, hook string, err error) {
	a.logger.Warn("refused a hook", "hook", hook, "status", status, "error", err)
	http.Error(w, http.StatusText(status), status)
}
