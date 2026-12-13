package guestmicrovm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/kmsg"
)

const (
	testDigest = "aa" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"
	testNonce  = "bb" + "fedcba9876543210fedcba9876543210fedcba9876543210fedcba98765432"
)

// session records what the agent asked of it.
type session struct {
	mu      sync.Mutex
	started []Started
	stops   int
	fail    error
	// marker is the file Stop looks for, and markedAtStop whether it was there.
	marker       string
	markedAtStop []bool
	// stopLive is whether each Stop's context was live, with a deadline, when it was asked.
	stopLive []bool
	// startBound is how long the last Start's context had left when it was asked, and stopGate,
	// when set, what Stop waits on before it stops.
	startBound time.Duration
	stopGate   chan struct{}
	// validated is each Validate's, and validateFail what Validate answers.
	validated    []Validation
	validateFail error
}

func (s *session) Validate(_ context.Context, v Validation) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.validated = append(s.validated, v)

	return s.validateFail
}

func (s *session) Start(ctx context.Context, st Started) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.started = append(s.started, st)

	if d, ok := ctx.Deadline(); ok {
		s.startBound = time.Until(d)
	}

	return s.fail
}

func (s *session) Stop(ctx context.Context) error {
	if s.stopGate != nil {
		<-s.stopGate
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.stops++

	_, bounded := ctx.Deadline()
	s.stopLive = append(s.stopLive, ctx.Err() == nil && bounded)

	_, err := os.Stat(s.marker)
	s.markedAtStop = append(s.markedAtStop, err == nil)

	return nil
}

// harness is an agent over a kernel a test moves from the capture to its restore, with the
// pool's writes and draws recorded in order.
type harness struct {
	a       *Agent
	k       *kernel
	s       *session
	dir     string
	events  []string
	clock   time.Time
	others  []int
	mixFail error
	procErr error
	rmErr   error
}

func newHooks(t *testing.T) *harness {
	t.Helper()

	h := &harness{k: atLook(), s: &session{}, dir: filepath.Join(t.TempDir(), "fork"),
		clock: time.Unix(1_796_718_000, 0)}

	h.a = NewAgent(h.k.source(), h.dir, h.s, nil)
	h.s.marker = h.a.marker()
	h.a.selfPID = 1
	h.a.procs = func() ([]int, error) { return append([]int{1}, h.others...), h.procErr }
	h.a.remove = func(dir string) error {
		if h.rmErr != nil {
			return h.rmErr
		}

		return os.RemoveAll(dir)
	}
	h.a.now = func() time.Time { return h.clock }
	h.a.wait, h.a.poll = short, tick
	h.a.mix = func(b []byte) error {
		h.events = append(h.events, "mix "+hex.EncodeToString(b))

		return h.mixFail
	}
	h.a.draw = func(b []byte) error {
		h.events = append(h.events, "draw")

		for i := range b {
			b[i] = byte(i)
		}

		return nil
	}

	return h
}

// restore moves the kernel to its restore's: the counter one past, the restore's reseed.
func (h *harness) restore() {
	r := restoredKernel()
	h.k.records = r.records
	h.k.gen.Store(r.gen.Load())
}

func (h *harness) call(t *testing.T, hook, body string) int {
	t.Helper()

	rec := httptest.NewRecorder()
	h.a.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, HooksPath+hook,
		strings.NewReader(body)))

	return rec.Code
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// runBody is /run's body as Lambda sends it, around payload.
func runBody(t *testing.T, payload any) string {
	t.Helper()

	inner, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	outer, err := json.Marshal(map[string]string{"microvmId": "microvm-0770a514-4e9f-3f6b-84f4-a2f57bab3762",
		"runHookPayload": string(inner)})
	if err != nil {
		t.Fatal(err)
	}

	return string(outer)
}

func (h *harness) payload() RunPayload {
	return RunPayload{Digest: testDigest, Nonce: testNonce, NodeTime: h.clock.Add(-2 * time.Second).UnixNano()}
}

// A SESSION'S RUN: /ready takes the look on a guest where the agent alone runs; the restore's
// /run proves its fork, mixes the node's nonce into the pool before the fork's own is drawn,
// writes them, and starts the session once.
func TestARunProvesItsForkThenStartsTheSession(t *testing.T) {
	t.Parallel()

	h := newHooks(t)

	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(h.dir, "session"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	if code := h.call(t, "ready", ""); code != http.StatusOK {
		t.Fatalf("/ready = %d", code)
	}

	if _, err := os.Stat(h.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("/ready left the fork's state: %v", err)
	}

	h.restore()

	if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusOK {
		t.Fatalf("/run = %d", code)
	}

	if len(h.s.started) != 1 {
		t.Fatalf("the session was started %d times", len(h.s.started))
	}

	st := h.s.started[0]
	drawn := make([]byte, 32)
	for i := range drawn {
		drawn[i] = byte(i)
	}

	nonce, err := hex.DecodeString(testNonce)
	if err != nil {
		t.Fatal(err)
	}

	if st.Digest != testDigest || st.Key != forkKey(drawn, nonce) || len(st.MachineID) != 32 ||
		st.Proof.Fork != restored()[1] {
		t.Errorf("started %+v", st)
	}

	if want := []string{"mix " + testNonce, "draw"}; strings.Join(h.events, ",") != strings.Join(want, ",") {
		t.Errorf("the pool was used %v, want the nonce mixed before anything was drawn", h.events)
	}

	for file, want := range map[string]string{"session": testDigest + "\n", "machine-id": st.MachineID + "\n"} {
		if got, err := os.ReadFile(filepath.Join(h.dir, file)); err != nil || string(got) != want {
			t.Errorf("%s holds %q, %v", file, got, err)
		}
	}
}

// THE FORK'S STATE IS ROOT'S ALONE, UNDER PARENTS ANY ACCOUNT MAY SEARCH: the engine reaches its
// forwarder's socket through the same parents, which a directory made with its own mode closed.
func TestTheForksStateIsRootsUnderParentsAnyAccountMaySearch(t *testing.T) {
	t.Parallel()

	parent := filepath.Join(t.TempDir(), "run", "billet")
	dir := filepath.Join(parent, "agent")

	if err := MakeStateDir(dir); err != nil {
		t.Fatal(err)
	}

	want := map[string]os.FileMode{parent: 0o755, filepath.Dir(parent): 0o755, dir: 0o700}
	for path, mode := range want {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v; want %v", path, err, mode)
		}
	}

	// ONE THERE ALREADY, OPEN TO ANY ACCOUNT, IS MADE ROOT'S ALONE again.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := MakeStateDir(dir); err != nil {
		t.Fatalf("made again: %v", err)
	}

	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("made again over an open one: %v; want 0700", err)
	}
}

// /RUN ACTS ONCE: the same run asked again is answered as it was, never started again; another
// digest, a run with none, or any run after one that carried none, is refused, and none proves
// again from the look.
func TestARunActsOnce(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.call(t, "ready", "")
	h.restore()

	if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusOK {
		t.Fatalf("/run = %d", code)
	}

	if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusOK || len(h.s.started) != 1 {
		t.Errorf("the same run again = %d, the session started %d times", code, len(h.s.started))
	}

	other := h.payload()
	other.Digest = strings.Repeat("c", 64)

	if code := h.call(t, "run", runBody(t, other)); code != http.StatusConflict || len(h.s.started) != 1 {
		t.Errorf("another digest = %d, the session started %d times", code, len(h.s.started))
	}

	none := newHooks(t)
	none.call(t, "ready", "")
	none.restore()

	bare := none.payload()
	bare.Digest = ""

	if code := none.call(t, "run", runBody(t, bare)); code != http.StatusBadRequest {
		t.Errorf("a run with no digest = %d", code)
	}

	if code := none.call(t, "run", runBody(t, none.payload())); code != http.StatusConflict || len(none.s.started) != 0 {
		t.Errorf("a run with a digest after one without = %d, started %d", code, len(none.s.started))
	}
}

// A RUN THAT CANNOT PROVE ITS FORK STARTS NOTHING, writes nothing of the fork's, and is
// answered so again: no fork since the look, the clock far from the node's, the nonce not
// mixed.
func TestARunThatCannotProveStartsNothing(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		set func(h *harness, p *RunPayload)
	}{
		"no fork since the look": {set: func(h *harness, _ *RunPayload) { h.k.records = captured }},
		"the clock past its bound": {set: func(h *harness, p *RunPayload) {
			p.NodeTime = h.clock.Add(-clockBound - time.Second).UnixNano()
		}},
		"the clock ahead past its bound": {set: func(h *harness, p *RunPayload) {
			p.NodeTime = h.clock.Add(clockBound + time.Second).UnixNano()
		}},
		"the nonce not mixed": {set: func(h *harness, _ *RunPayload) { h.mixFail = errors.New("EPERM") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHooks(t)
			h.call(t, "ready", "")
			h.restore()

			p := h.payload()
			tc.set(h, &p)

			if code := h.call(t, "run", runBody(t, p)); code != http.StatusInternalServerError {
				t.Errorf("/run = %d", code)
			}

			if len(h.s.started) != 0 {
				t.Errorf("the session was started")
			}

			// NOTHING OF THE FORK'S, AND NOTHING DRAWN.
			if _, err := os.Stat(h.dir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the fork's state was made: %v", err)
			}

			for _, e := range h.events {
				if e == "draw" {
					t.Errorf("a refused run drew from the kernel: %v", h.events)
				}
			}

			// THE LOOK IS SPENT, whatever follows: with the cause gone, the same run is answered
			// as it was and another is refused, and neither proves again.
			h.restore()
			h.mixFail = nil
			p.NodeTime = h.payload().NodeTime

			if code := h.call(t, "run", runBody(t, p)); code != http.StatusInternalServerError || len(h.s.started) != 0 {
				t.Errorf("the same run again = %d, started %d", code, len(h.s.started))
			}

			other := p
			other.Digest = strings.Repeat("c", 64)

			if code := h.call(t, "run", runBody(t, other)); code != http.StatusConflict || len(h.s.started) != 0 {
				t.Errorf("another run after = %d, started %d", code, len(h.s.started))
			}
		})
	}
}

// A CAPTURE HOLDS ONLY THE AGENT: /ready refuses a guest where anything else runs, and takes
// no look, so no run proves from it.
func TestReadyRefusesAnythingButTheAgent(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.others = []int{42}

	if code := h.call(t, "ready", ""); code != http.StatusInternalServerError {
		t.Errorf("/ready with another process = %d", code)
	}

	h.restore()

	if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusConflict || len(h.s.started) != 0 {
		t.Errorf("a run with no look = %d, started %d", code, len(h.s.started))
	}
}

// /VALIDATE NEVER ACTS AS A SESSION: after it, no run is taken; after a run, it and /ready
// are shut.
func TestValidateNeverActsAsASession(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.call(t, "ready", "")
	h.restore()

	if code := h.call(t, "validate", ""); code != http.StatusOK {
		t.Fatalf("/validate = %d", code)
	}

	if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusConflict || len(h.s.started) != 0 {
		t.Errorf("a run after /validate = %d, started %d", code, len(h.s.started))
	}

	if code := h.call(t, "ready", ""); code != http.StatusConflict {
		t.Errorf("/ready after /validate = %d", code)
	}

	ran := newHooks(t)
	ran.call(t, "ready", "")
	ran.restore()
	ran.call(t, "run", runBody(t, ran.payload()))

	for _, hook := range []string{"validate", "ready"} {
		if code := ran.call(t, hook, ""); code != http.StatusConflict {
			t.Errorf("/%s after a run = %d", hook, code)
		}
	}
}

// A SUSPEND OR A RESUME ENDS THE SESSION, whoever asked: the marker goes first, the session is
// stopped, and the hook answers an error, which Lambda answers by terminating the MicroVM;
// nothing runs again after it.
func TestASuspendOrAResumeEndsTheSession(t *testing.T) {
	t.Parallel()

	for _, hook := range []string{"suspend", "resume"} {
		h := newHooks(t)
		h.call(t, "ready", "")
		h.restore()
		h.call(t, "run", runBody(t, h.payload()))

		if code := h.call(t, hook, ""); code != http.StatusInternalServerError || h.s.stops != 1 {
			t.Errorf("/%s = %d, the session stopped %d times", hook, code, h.s.stops)
		}

		if _, err := os.Stat(filepath.Join(h.dir, "session")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("/%s left the marker: %v", hook, err)
		}

		if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusConflict {
			t.Errorf("a run after /%s = %d", hook, code)
		}

		if code := h.call(t, "resume", ""); code != http.StatusInternalServerError || h.s.stops != 1 {
			t.Errorf("a resume after /%s = %d, the session stopped %d times", hook, code, h.s.stops)
		}

		for _, after := range []string{"ready", "validate"} {
			if code := h.call(t, after, ""); code != http.StatusConflict {
				t.Errorf("/%s after /%s = %d", after, hook, code)
			}
		}
	}

	// BEFORE A RUN there is no session to stop, and the MicroVM still ends.
	early := newHooks(t)
	early.call(t, "ready", "")

	if code := early.call(t, "suspend", ""); code != http.StatusInternalServerError || early.s.stops != 0 {
		t.Errorf("a suspend before a run = %d, stopped %d", code, early.s.stops)
	}

	early.restore()

	if code := early.call(t, "run", runBody(t, early.payload())); code != http.StatusConflict ||
		len(early.s.started) != 0 {
		t.Errorf("a run after a suspend before any = %d, started %d", code, len(early.s.started))
	}

	if code := early.call(t, "terminate", ""); code != http.StatusOK {
		t.Errorf("/terminate = %d", code)
	}
}

// A RUN'S PAYLOAD IS READ STRICTLY: one object of its fields alone, each in its shape, inside
// Lambda's envelope; anything else is refused before the look is proved from, and spends it.
func TestARunsPayloadIsReadStrictly(t *testing.T) {
	t.Parallel()

	good := func(h *harness) map[string]any {
		return map[string]any{"digest": testDigest, "nonce": testNonce, "node_time_ns": h.payload().NodeTime}
	}

	for name, body := range map[string]func(t *testing.T, h *harness) string{
		"no envelope":        func(*testing.T, *harness) string { return `{}` },
		"not JSON":           func(*testing.T, *harness) string { return `<html>` },
		"a payload not JSON": func(*testing.T, *harness) string { return `{"runHookPayload":"x"}` },
		"an unknown field": func(t *testing.T, h *harness) string {
			t.Helper()

			p := good(h)
			p["extra"] = 1

			return runBody(t, p)
		},
		"two objects": func(t *testing.T, h *harness) string {
			t.Helper()

			return string(marshal(t, map[string]string{"runHookPayload": string(marshal(t, good(h))) + " {}"}))
		},
		"an upper-case digest": func(t *testing.T, h *harness) string {
			t.Helper()

			p := good(h)
			p["digest"] = strings.ToUpper(testDigest)

			return runBody(t, p)
		},
		"a short nonce": func(t *testing.T, h *harness) string {
			t.Helper()

			p := good(h)
			p["nonce"] = testNonce[:62]

			return runBody(t, p)
		},
		"no time": func(t *testing.T, h *harness) string {
			t.Helper()

			p := good(h)
			delete(p, "node_time_ns")

			return runBody(t, p)
		},
		"a key of another case": func(t *testing.T, _ *harness) string {
			t.Helper()

			return string(marshal(t, map[string]string{"runHookPayload": `{"DIGEST":"` + testDigest + `","nonce":"` +
				testNonce + `","node_time_ns":1}`}))
		},
		"a key twice": func(t *testing.T, _ *harness) string {
			t.Helper()

			return string(marshal(t, map[string]string{"runHookPayload": `{"digest":"` + strings.Repeat("e", 64) +
				`","digest":"` + testDigest + `","nonce":"` + testNonce + `","node_time_ns":1}`}))
		},
		"a time of another type": func(t *testing.T, _ *harness) string {
			t.Helper()

			return string(marshal(t, map[string]string{"runHookPayload": `{"digest":"` + testDigest + `","nonce":"` +
				testNonce + `","node_time_ns":"1"}`}))
		},
		"too long": func(t *testing.T, h *harness) string {
			t.Helper()

			// A GOOD ENVELOPE PADDED PAST THE BOUND WITH SPACE: its first bytes are still one
			// whole envelope, so only the bound refuses it.
			return string(marshal(t, map[string]string{"runHookPayload": string(marshal(t, good(h)))})) +
				strings.Repeat(" ", maxRunBody)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHooks(t)
			h.call(t, "ready", "")
			h.restore()

			if code := h.call(t, "run", body(t, h)); code != http.StatusBadRequest || len(h.s.started) != 0 {
				t.Errorf("/run = %d, started %d", code, len(h.s.started))
			}

			if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusConflict {
				t.Errorf("a good run after a refused payload = %d", code)
			}
		})
	}
}

// THE FORK'S OWN IS ITS DRAW'S AND THE NODE'S NONCE'S TOGETHER: the same kernel draw under
// another nonce is another key and machine id, so a reseed missed still gives each fork its own.
func TestTheForksOwnIsDerivedWithTheNonce(t *testing.T) {
	t.Parallel()

	started := func(nonce string) Started {
		h := newHooks(t)
		h.call(t, "ready", "")
		h.restore()

		p := h.payload()
		p.Nonce = nonce

		if code := h.call(t, "run", runBody(t, p)); code != http.StatusOK {
			t.Fatalf("/run = %d", code)
		}

		return h.s.started[0]
	}

	a, b := started(testNonce), started(strings.Repeat("d", 64))
	if a.Key == b.Key || a.MachineID == b.MachineID || a.Key == ([32]byte{}) {
		t.Errorf("two nonces over one draw gave %x/%s and %x/%s", a.Key, a.MachineID, b.Key, b.MachineID)
	}
}

// A START THAT FAILED IS ENDED: the marker removed before the session is stopped, the run
// answered an error, and so again; a suspend after it stops nothing twice.
func TestAStartThatFailedIsEnded(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.s.fail = errors.New("the engine did not start")
	h.call(t, "ready", "")
	h.restore()

	if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusInternalServerError {
		t.Errorf("/run with a failed start = %d", code)
	}

	if h.s.stops != 1 || len(h.s.markedAtStop) != 1 || h.s.markedAtStop[0] {
		t.Errorf("the failed start stopped %d times, marked %v at its stop", h.s.stops, h.s.markedAtStop)
	}

	if _, err := os.Stat(h.a.marker()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a failed start left the marker: %v", err)
	}

	if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusInternalServerError {
		t.Errorf("the failed run asked again = %d, want it answered as it was", code)
	}

	if code := h.call(t, "suspend", ""); code != http.StatusInternalServerError || h.s.stops != 1 {
		t.Errorf("a suspend after a failed start = %d, stopped %d", code, h.s.stops)
	}
}

// A SESSION'S END REMOVES ITS MARKER BEFORE IT STOPS IT, so nothing says a session runs once
// its end began.
func TestTheMarkerGoesBeforeTheSessionStops(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.call(t, "ready", "")
	h.restore()
	h.call(t, "run", runBody(t, h.payload()))
	h.call(t, "suspend", "")

	if len(h.s.markedAtStop) != 1 || h.s.markedAtStop[0] {
		t.Errorf("the session was stopped with its marker %v", h.s.markedAtStop)
	}
}

// A REFUSED /READY LEAVES NO LOOK, an earlier one's included: the processes unlisted, the
// fork's state not removed, the look not taken.
func TestARefusedReadyLeavesNoLook(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(h *harness){
		"processes unlisted": func(h *harness) { h.procErr = errors.New("EACCES") },
		"state not removed":  func(h *harness) { h.rmErr = errors.New("EBUSY") },
		"look not taken":     func(h *harness) { h.k.genErr = errors.New("ENOENT") },
	} {
		h := newHooks(t)

		if code := h.call(t, "ready", ""); code != http.StatusOK {
			t.Fatalf("%s: the first /ready = %d", name, code)
		}

		set(h)

		if code := h.call(t, "ready", ""); code != http.StatusInternalServerError || h.a.look != nil {
			t.Errorf("%s: /ready = %d, look %+v", name, code, h.a.look)
		}

		h.k.genErr = nil
		h.restore()

		if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusConflict {
			t.Errorf("%s: a run after the refused /ready = %d", name, code)
		}
	}
}

// A RUN THAT CANNOT PROVE WRITES NOTHING OF THE FORK'S and draws nothing: neither its
// directory nor a draw from the kernel comes before the proof and the clock.
func TestARefusedRunWritesAndDrawsNothing(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.call(t, "ready", "")
	h.k.records = captured

	if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusInternalServerError {
		t.Fatalf("/run = %d", code)
	}

	if _, err := os.Stat(h.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused run made the fork's state: %v", err)
	}

	for _, e := range h.events {
		if e == "draw" || strings.HasPrefix(e, "mix") {
			t.Errorf("a refused run used the pool: %v", h.events)
		}
	}
}

// slowBody is a body that sends nothing until it is let go, and says when it is first read.
type slowBody struct {
	let     chan struct{}
	entered chan struct{}
	once    *sync.Once
}

func (b slowBody) Read([]byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.let

	return 0, io.EOF
}

// A RUN'S BODY SENT SLOWLY HOLDS NOTHING: a suspend meanwhile is answered at once, and the run
// then finds the session over.
func TestASlowRunBodyHoldsNothing(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.call(t, "ready", "")
	h.restore()

	body := slowBody{let: make(chan struct{}), entered: make(chan struct{}), once: &sync.Once{}}
	done := make(chan int)

	go func() {
		rec := httptest.NewRecorder()
		h.a.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, HooksPath+"run", body))
		done <- rec.Code
	}()

	// THE RUN IS IN ITS BODY'S READ before the suspend is asked.
	<-body.entered

	answered := make(chan int)

	go func() { answered <- h.call(t, "suspend", "") }()

	select {
	case code := <-answered:
		if code != http.StatusInternalServerError {
			t.Errorf("/suspend = %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Error("/suspend waited on a run's body")
	}

	close(body.let)

	if code := <-done; code != http.StatusConflict || len(h.s.started) != 0 {
		t.Errorf("the slow run = %d, started %d", code, len(h.s.started))
	}
}

// A RUN REFUSED AFTER IT BEGAN WRITING THE FORK'S STATE LEAVES NONE OF IT: its machine id
// written and its marker refused (a directory in the marker's place), the fork's state is
// removed whole.
func TestARunRefusedMidWriteLeavesNoState(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.call(t, "ready", "")
	h.restore()

	if err := os.MkdirAll(h.a.marker(), 0o700); err != nil {
		t.Fatal(err)
	}

	if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusInternalServerError ||
		len(h.s.started) != 0 {
		t.Fatalf("/run with its marker refused = %d, started %d", code, len(h.s.started))
	}

	if _, err := os.Stat(h.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a run refused mid-write left the fork's state: %v", err)
	}
}

// A REFUSED PAYLOAD ASKED AGAIN IS ANSWERED AS IT WAS, and a second refused payload too.
func TestARefusedPayloadIsAnsweredAsItWas(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.call(t, "ready", "")
	h.restore()

	for range 2 {
		if code := h.call(t, "run", `{"runHookPayload":"{}"}`); code != http.StatusBadRequest {
			t.Errorf("a refused payload = %d", code)
		}
	}
}

// THE FORK'S KEY IS ITS KERNEL DRAW'S TOO: two draws under one nonce are two keys.
func TestTheForksKeyIsItsDrawsToo(t *testing.T) {
	t.Parallel()

	nonce := []byte("the node's nonce of thirty-two b")
	a, b := forkKey(make([]byte, 32), nonce), forkKey(append(make([]byte, 31), 1), nonce)

	if a == b {
		t.Errorf("two draws under one nonce gave one key %x", a)
	}
}

// A RUN'S BODY THAT STALLS IS CUT AT ITS BOUND by the server the agent's hooks are served on,
// and the run refused, never waited on.
func TestAStalledRunBodyIsCutAtItsBound(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.call(t, "ready", "")
	h.restore()

	srv := httptest.NewUnstartedServer(h.a.Handler())
	srv.Config = h.a.Server("")
	srv.Start()
	t.Cleanup(srv.Close)

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	began := time.Now()

	if _, err := io.WriteString(conn, "POST "+HooksPath+"run HTTP/1.1\r\nHost: x\r\nContent-Length: 200\r\n\r\n{"); err != nil {
		t.Fatal(err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(bodyWait + 10*time.Second)); err != nil {
		t.Fatal(err)
	}

	// WHAT WAS ANSWERED BEFORE THE CLOSE is the assertion: the read ends at the close or the
	// deadline, either of which is its error.
	answer, err := io.ReadAll(conn)
	t.Logf("the read ended with %v", err)

	if elapsed := time.Since(began); elapsed > bodyWait+5*time.Second {
		t.Errorf("a stalled body was waited on for %s", elapsed)
	}

	if !strings.Contains(string(answer), "400") || len(h.s.started) != 0 {
		t.Errorf("a stalled body was answered %q, started %d", answer, len(h.s.started))
	}
}

// A PROOF THE KERNEL DELIVERS PAST THE SERVER'S READ BOUND IS WAITED FOR, within its own: the
// connection's context, which that bound ends once the body is read, does not end the proof.
func TestAProofPastTheReadBoundIsWaitedFor(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.call(t, "ready", "")
	h.a.wait = bodyWait + 5*time.Second

	deliverAt := time.Now().Add(bodyWait + time.Second)
	h.k.records = func() []kmsg.Record {
		if time.Now().Before(deliverAt) {
			return captured()
		}

		h.k.gen.Store(2)

		return append(captured(), restored()...)
	}

	srv := httptest.NewUnstartedServer(h.a.Handler())
	srv.Config = h.a.Server("")
	srv.Start()
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+HooksPath+"run",
		strings.NewReader(runBody(t, h.payload())))
	if err != nil {
		t.Fatal(err)
	}

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK || len(h.s.started) != 1 {
		t.Errorf("a proof delivered past the read bound = %d, started %d", resp.StatusCode, len(h.s.started))
	}
}

// A START THAT FAILED LEAVES NOTHING OF THE FORK'S: its machine id and marker are removed with
// its state.
func TestAFailedStartLeavesNoState(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.s.fail = errors.New("the engine did not start")
	h.call(t, "ready", "")
	h.restore()

	if code := h.call(t, "run", runBody(t, h.payload())); code != http.StatusInternalServerError {
		t.Fatalf("/run with a failed start = %d", code)
	}

	if _, err := os.Stat(h.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a failed start left the fork's state: %v", err)
	}
}

// A HOOK IS A POST: any other method is refused and changes nothing.
func TestAHookIsAPost(t *testing.T) {
	t.Parallel()

	h := newHooks(t)

	rec := httptest.NewRecorder()
	h.a.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, HooksPath+"ready", nil))

	if rec.Code != http.StatusMethodNotAllowed || h.a.look != nil {
		t.Errorf("GET /ready = %d, look %+v", rec.Code, h.a.look)
	}
}

// THE AGENT'S OWN END ENDS THE SESSION AND TAKES NO HOOK AFTER: a started session is stopped once,
// its marker removed first, whatever the context it was asked with allows, and a hook after it is
// refused as one after an end.
func TestTheAgentsEndEndsTheSessionForGood(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.call(t, "ready", "")
	h.restore()
	h.call(t, "run", runBody(t, h.payload()))

	spent, cancel := context.WithCancel(t.Context())
	cancel()

	if err := h.a.End(spent); err != nil || h.s.stops != 1 || len(h.s.markedAtStop) != 1 || h.s.markedAtStop[0] {
		t.Errorf("the end: %v, stopped %d times, marked at its stop %v", err, h.s.stops, h.s.markedAtStop)
	}

	// ITS OWN BOUND, whatever the context it was asked with: live, with a deadline.
	if len(h.s.stopLive) != 1 || !h.s.stopLive[0] {
		t.Errorf("the session was stopped on a context live and bounded %v, want so", h.s.stopLive)
	}

	if err := h.a.End(t.Context()); err != nil || h.s.stops != 1 {
		t.Errorf("a second end: %v, stopped %d times", err, h.s.stops)
	}

	for _, after := range []string{"ready", "validate", "run"} {
		if code := h.call(t, after, runBody(t, h.payload())); code != http.StatusConflict {
			t.Errorf("/%s after the end = %d", after, code)
		}
	}
}

// /VALIDATE PROVES ITS OWN FORK, THEN STARTS CHROME ONCE: on a restore of the capture, the look
// spent, the fork proved and given a machine id drawn from the kernel alone, the session asked to
// validate once; a second /validate answers as the first and asks nothing again. On the capture
// itself (no fork), or with a session that fails, it answers 500 and the look is spent all the
// same.
func TestValidateProvesItsForkThenStartsChromeOnce(t *testing.T) {
	t.Parallel()

	h := newHooks(t)
	h.call(t, "ready", "")
	h.restore()

	if code := h.call(t, "validate", ""); code != http.StatusOK || len(h.s.validated) != 1 {
		t.Fatalf("/validate on a restore = %d, validated %d times", code, len(h.s.validated))
	}

	v := h.s.validated[0]
	if !machineIDShape(v.MachineID) || v.Proof == (Proof{}) {
		t.Errorf("the validation: machine id %q, proof %+v", v.MachineID, v.Proof)
	}

	// ITS MACHINE ID IS THE KERNEL'S DRAW'S, and nothing of a node's: drawn once, nothing mixed,
	// and the id made of what was drawn (the harness draws 0, 1, 2 and on).
	if strings.Join(h.events, ",") != "draw" {
		t.Errorf("a validation asked the kernel %v, want one draw", h.events)
	}

	drawn := make([]byte, 32)
	for i := range drawn {
		drawn[i] = byte(i)
	}

	if want := sha256.Sum256(append([]byte("billet microvm validation machine id\x00"), drawn...)); v.MachineID != hex.EncodeToString(want[:16]) {
		t.Errorf("the validation's machine id %s is not made of what the kernel drew", v.MachineID)
	}

	if code := h.call(t, "validate", ""); code != http.StatusOK || len(h.s.validated) != 1 {
		t.Errorf("a second /validate = %d, validated %d times", code, len(h.s.validated))
	}

	if len(h.s.started) != 0 || h.s.stops != 0 {
		t.Errorf("a validation started a session %d times, stopped one %d", len(h.s.started), h.s.stops)
	}

	// NO FORK, NO CHROME: on the capture itself the proof fails, and the look is spent.
	capture := newHooks(t)
	capture.call(t, "ready", "")

	if code := capture.call(t, "validate", ""); code != http.StatusInternalServerError || len(capture.s.validated) != 0 {
		t.Errorf("/validate on the capture = %d, validated %d times", code, len(capture.s.validated))
	}

	capture.restore()

	if code := capture.call(t, "validate", ""); code != http.StatusInternalServerError || len(capture.s.validated) != 0 {
		t.Errorf("/validate again after a refused proof = %d, validated %d times", code, len(capture.s.validated))
	}

	// A SESSION THAT FAILS ITS VALIDATION fails it, and is answered so again.
	failing := newHooks(t)
	failing.s.validateFail = errors.New("chrome did not come up")
	failing.call(t, "ready", "")
	failing.restore()

	for range 2 {
		if code := failing.call(t, "validate", ""); code != http.StatusInternalServerError || len(failing.s.validated) != 1 {
			t.Errorf("/validate with a failing session = %d, validated %d times", code, len(failing.s.validated))
		}
	}

	// WITH NO LOOK TAKEN there is nothing to prove from.
	early := newHooks(t)
	if code := early.call(t, "validate", ""); code != http.StatusConflict || len(early.s.validated) != 0 {
		t.Errorf("/validate with no look = %d, validated %d times", code, len(early.s.validated))
	}
}

// machineIDShape is whether id is a machine id as systemd writes it.
func machineIDShape(id string) bool {
	if len(id) != 32 {
		return false
	}

	_, err := hex.DecodeString(id)

	return err == nil && strings.ToLower(id) == id
}

// /RUN ANSWERS WITHIN LAMBDA'S BOUND ON IT: its session's start is bounded by its own wait, and a
// start that fails is answered 500 while its stop has still to end, the stop finishing after.
func TestARunAnswersWithinLambdasBound(t *testing.T) {
	t.Parallel()

	if RunWithin >= 60*time.Second {
		t.Fatalf("/run may take %s, past Lambda's 60 s", RunWithin)
	}

	h := newHooks(t)
	h.call(t, "ready", "")
	h.restore()
	h.call(t, "run", runBody(t, h.payload()))

	if h.s.startBound <= 0 || h.s.startBound > runStartWait {
		t.Errorf("the session's start was bounded by %s, want within %s", h.s.startBound, runStartWait)
	}

	// A FAILED START, ITS STOP HELD: the answer arrives while the stop waits.
	failing := newHooks(t)
	failing.s.fail = errors.New("the engine did not serve")
	failing.s.stopGate = make(chan struct{})
	failing.call(t, "ready", "")
	failing.restore()

	srv := httptest.NewServer(failing.a.Handler())
	t.Cleanup(srv.Close)

	answered := make(chan int, 1)
	body := runBody(t, failing.payload())

	// THE ANSWER WHOLE, its body read to its end, not only its head: one ended only as the handler
	// returns would arrive only after the stop.
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+HooksPath+"run", strings.NewReader(body))
		if err != nil {
			answered <- 0

			return
		}

		resp, err := srv.Client().Do(req)
		if err != nil {
			answered <- 0

			return
		}
		defer resp.Body.Close()

		if _, err := io.ReadAll(resp.Body); err != nil {
			answered <- 0

			return
		}

		answered <- resp.StatusCode
	}()

	select {
	case code := <-answered:
		if code != http.StatusInternalServerError {
			t.Errorf("a failed start was answered %d, want 500", code)
		}
	case <-time.After(10 * time.Second):
		t.Error("a failed start was not answered while its stop waited")
	}

	close(failing.s.stopGate)
}
