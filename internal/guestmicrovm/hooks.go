package guestmicrovm

import (
	"context"
	"crypto/rand"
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
	"strings"
	"sync"
	"time"
)

// HooksPath is where Lambda calls a MicroVM's lifecycle hooks, on the hooks' port
// (measured 2026-12-07: POST /aws/lambda-microvms/runtime/v1/<hook>).
const HooksPath = "/aws/lambda-microvms/runtime/v1/"

// The bounds a hook holds what it reads to.
const (
	// maxRunBody bounds /run's body: Lambda's envelope around a payload of at most 4096
	// bytes (the service's model).
	maxRunBody = 16 << 10
	// proofWait bounds how long /run waits for the kernel to deliver its proof.
	proofWait = 10 * time.Second
	// proofPoll is how often it reads again meanwhile.
	proofPoll = 50 * time.Millisecond
	// clockBound is how far the guest's clock may be from the node's time on the run's
	// payload, the run's start and its delivery among it: a restore's clock was within
	// 91 to 105 ms of the node's (measured 2026-12-08), and a run is delivered within its
	// MicroVM's start.
	clockBound = time.Minute
)

// RunPayload is what the node hands a session's /run, as the run's runHookPayload: the
// SHA-256 of the session's bridge secret, which every connection to the bridge presents
// the secret of; 32 random bytes of the node's, mixed into the guest's pool before
// anything of the fork's is drawn; and the node's time when it asked for the run.
type RunPayload struct {
	Digest   string `json:"digest"`
	Nonce    string `json:"nonce"`
	NodeTime int64  `json:"node_time_ns"`
}

var (
	digestRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	nonceRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Started is what a session is started with once its fork is proved: the bridge's digest,
// the fork's own machine id, drawn after the proof and the nonce, and the proof.
type Started struct {
	Digest    string
	MachineID string
	Proof     Proof
}

// Session is what /run starts once its fork is proved, and /suspend and /resume end: the
// bridge, the engine and everything of the session's.
type Session interface {
	Start(ctx context.Context, s Started) error
	Stop(ctx context.Context) error
}

// Agent is billet's agent in a MicroVM's guest: its lifecycle hooks.
//
// IT ACTS ONCE. A MicroVM runs one session, so /run proves its fork from the look /ready
// took and discards the look, whatever the proof answered: a second /run (after a resume,
// which adds no fork a guest can read, measured) never proves again from it, and one
// carrying the first's digest is answered as the first was. /validate marks the MicroVM
// validation-only for good. /suspend and /resume end the session and answer an error,
// which Lambda answers by terminating the MicroVM (measured 2026-12-08). Any process in
// the guest can call a hook, so no hook does anything a second caller could turn to its
// own use.
type Agent struct {
	src     Source
	dir     string
	session Session
	logger  *slog.Logger
	now     func() time.Time
	procs   func() ([]int, error)
	mix     func([]byte) error
	draw    func([]byte) error
	wait    time.Duration
	poll    time.Duration
	selfPID int
	mu      sync.Mutex
	phase   phase
	look    *Look
	ranWith string
	ranOK   bool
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
		mix: mixIntoPool, draw: func(b []byte) error { _, err := rand.Read(b); return err },
		wait: proofWait, poll: proofPoll, selfPID: os.Getpid()}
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

// marker is the file that says a session runs on this fork, which nothing at the capture
// holds.
func (a *Agent) marker() string { return filepath.Join(a.dir, "session") }

// ready is /ready: the capture comes after it. Only the agent runs; nothing of a session
// is there; and the look a session's proof counts from is taken last.
func (a *Agent) ready(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.phase != phaseBuilt && a.phase != phaseReady {
		a.refuse(w, http.StatusConflict, "ready", errors.New("this MicroVM ran or validated"))

		return
	}

	if err := a.onlyTheAgentRuns(); err != nil {
		a.refuse(w, http.StatusInternalServerError, "ready", err)

		return
	}

	if err := os.RemoveAll(a.dir); err != nil {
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
// touches (measured: Lambda calls no /run there, and nothing of it reaches a session): it
// marks this MicroVM validation-only for good.
func (a *Agent) validate(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.phase != phaseReady && a.phase != phaseValidating {
		a.refuse(w, http.StatusConflict, "validate", errors.New("this MicroVM ran"))

		return
	}

	a.phase, a.look = phaseValidating, nil
	w.WriteHeader(http.StatusOK)
}

// run is /run: once, on the look /ready took, it proves the fork, mixes the node's nonce
// into the pool, draws the fork's own, and starts the session.
func (a *Agent) run(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	payload, err := readRun(r.Body)

	switch {
	case a.phase == phaseRan && err == nil && payload.Digest == a.ranWith:
		// THE SAME RUN ASKED AGAIN is answered as it was.
		if a.ranOK {
			w.WriteHeader(http.StatusOK)
		} else {
			a.refuse(w, http.StatusConflict, "run", errors.New("this run was refused"))
		}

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
		a.refuse(w, http.StatusBadRequest, "run", err)

		return
	}

	a.ranWith = payload.Digest

	started, err := a.prove(r.Context(), look, payload)
	if err != nil {
		a.refuse(w, http.StatusInternalServerError, "run", err)

		return
	}

	if err := a.session.Start(r.Context(), started); err != nil {
		a.refuse(w, http.StatusInternalServerError, "run", fmt.Errorf("start the session: %w", err))

		return
	}

	a.ranOK = true
	w.WriteHeader(http.StatusOK)
}

// prove is a run's barrier: the fork proved, the clock the node's, the node's nonce in the
// pool, and the fork's own drawn after both and kept under the agent's directory.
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

	if err := a.mix(nonce); err != nil {
		return Started{}, fmt.Errorf("mix the node's nonce into the pool: %w", err)
	}

	id := make([]byte, 16)
	if err := a.draw(id); err != nil {
		return Started{}, fmt.Errorf("draw the fork's machine id: %w", err)
	}

	started := Started{Digest: payload.Digest, MachineID: hex.EncodeToString(id), Proof: proof}

	if err := os.MkdirAll(a.dir, 0o700); err != nil {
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

// readRun reads /run's body, Lambda's envelope (its microvmId and the run's payload as a
// string, measured 2026-12-08), and the payload in it strictly: one object of the payload's
// fields alone, a digest and a nonce of 32 bytes each in lower-case hex, and a time.
func readRun(body io.Reader) (RunPayload, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxRunBody+1))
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

	dec := json.NewDecoder(strings.NewReader(*envelope.Payload))
	dec.DisallowUnknownFields()

	var p RunPayload
	if err := dec.Decode(&p); err != nil {
		return RunPayload{}, fmt.Errorf("the run's payload: %w", err)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return RunPayload{}, errors.New("the run's payload is more than one object")
	}

	switch {
	case !digestRe.MatchString(p.Digest):
		return RunPayload{}, errors.New("the run carries no bridge digest")
	case !nonceRe.MatchString(p.Nonce):
		return RunPayload{}, errors.New("the run carries no nonce")
	case p.NodeTime <= 0:
		return RunPayload{}, errors.New("the run carries no node time")
	}

	return p, nil
}

// end is /suspend and /resume: the session is over, whoever asked. A suspend's capture would
// hold a session a resume could not prove a fork of, so the session is stopped and the hook
// answers an error, which Lambda answers by terminating the MicroVM.
func (a *Agent) end(hook string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()

		ran := a.phase == phaseRan && a.ranOK
		a.phase, a.look = phaseEnded, nil

		// THE MARKER FIRST, then the session: nothing says a session runs once its end began.
		err := os.Remove(a.marker())
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}

		if ran {
			err = errors.Join(err, a.session.Stop(r.Context()))
		}

		a.refuse(w, http.StatusInternalServerError, hook, errors.Join(errors.New("a MicroVM's session ends at "+hook),
			err))
	}
}

// refuse answers a hook with an error, logging why: Lambda reads only the status.
func (a *Agent) refuse(w http.ResponseWriter, status int, hook string, err error) {
	a.logger.Warn("refused a hook", "hook", hook, "status", status, "error", err)
	http.Error(w, http.StatusText(status), status)
}
