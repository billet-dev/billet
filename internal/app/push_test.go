package app

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/sealing"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/webpush"
	"github.com/billet-dev/billet/internal/workspace"
)

// THE NOTIFIER'S RULE (#519): a baseline first, could-not-tell never a push, a change into finished or
// waiting owed and any other change clearing it, at most one push a minute with the latest winning, and a
// new compute a new baseline.
func TestDecidePushFollowsTheAgentsStateOnceAMinute(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	ws := alloc.PushWorkspace{ID: "w1", OwnerID: 7, Name: "fix", CurrentCompute: "c1"}
	read := func(state, at string) api.AgentState {
		return api.AgentState{Read: apiwire.AgentRead, ReportedBy: apiwire.AgentReportedByGuest, State: apiwire.AgentActivity(state), At: at}
	}
	unknown := api.AgentState{Read: apiwire.AgentUnknown, Why: apiwire.AgentWhyUnreachable}

	type step struct {
		name  string
		st    api.AgentState
		after time.Duration
		push  string
	}
	run := func(t *testing.T, steps []step) {
		t.Helper()

		var (
			prev alloc.PushObservation
			have bool
		)
		for _, s := range steps {
			next, event, changed := decidePush(prev, have, ws, "r1", s.st, t0.Add(s.after))
			if event != s.push {
				t.Errorf("%s: pushed %q, want %q (kept %+v)", s.name, event, s.push, next)
			}
			if event != "" && !changed {
				t.Errorf("%s: pushed and kept nothing", s.name)
			}
			if changed {
				prev, have = next, true
			}
		}
	}

	run(t, []step{
		{"an agent already finished when first seen", read("finished", "a"), 0, ""},
		{"read again", read("finished", "a"), 30 * time.Second, ""},
		{"could not tell", unknown, time.Minute, ""},
		{"working", read("working", "b"), 90 * time.Second, ""},
		{"finished", read("finished", "c"), 2 * time.Minute, "finished"},
		{"finished, read again", read("finished", "c"), 150 * time.Second, ""},
		{"working, within the minute", read("working", "d"), 160 * time.Second, ""},
		{"waiting, within the minute: owed", read("waiting", "e"), 170 * time.Second, ""},
		{"still waiting, the minute passed: sent", read("waiting", "e"), 190 * time.Second, "waiting"},
		{"working", read("working", "f"), 200 * time.Second, ""},
		{"waiting again", read("waiting", "g"), 260 * time.Second, "waiting"},
		{"a second wait recorded at another time", read("waiting", "h"), 330 * time.Second, "waiting"},
	})

	run(t, []step{
		{"baseline", read("working", "a"), 0, ""},
		{"finished", read("finished", "b"), 10 * time.Second, "finished"},
		{"waiting within the minute: owed", read("waiting", "c"), 20 * time.Second, ""},
		{"working before the minute: the latest wins, nothing owed", read("working", "d"), 30 * time.Second, ""},
		{"working after the minute", read("working", "d"), 90 * time.Second, ""},
	})

	// THE GUEST SAYING IT COULD NOT READ ITS OWN RECORD IS NO CHANGE EITHER, in the shape the reader answers it.
	run(t, []step{
		{"baseline", read("working", "a"), 0, ""},
		{"finished", read("finished", "b"), 10 * time.Second, "finished"},
		{"the guest's record unread", read("unknown", ""), 80 * time.Second, ""},
		{"the same finish, read again", read("finished", "b"), 150 * time.Second, ""},
	})
	run(t, []step{
		{"baseline", read("working", "a"), 0, ""},
		{"finished", read("finished", "b"), 10 * time.Second, "finished"},
		{"waiting, within the minute: owed", read("waiting", "c"), 20 * time.Second, ""},
		{"the guest's record unread while it is owed", read("unknown", ""), 30 * time.Second, ""},
		{"still waiting after the minute: sent", read("waiting", "c"), 80 * time.Second, "waiting"},
	})

	// A NEW RUN OF THE NOTIFIER IS A NEW BASELINE that keeps the last push's time: a controller restarted
	// after the agent finished pushes nothing, and its next push still waits out the minute.
	var before alloc.PushObservation
	before, _, _ = decidePush(before, false, ws, "r1", read("working", "a"), t0)
	before, event, _ := decidePush(before, true, ws, "r1", read("finished", "b"), t0.Add(10*time.Second))
	if event != "finished" {
		t.Fatalf("the first run's finish pushed %q", event)
	}
	after, event, _ := decidePush(before, true, ws, "r2", read("finished", "b"), t0.Add(20*time.Second))
	if event != "" || !after.PushedAt.Equal(before.PushedAt) || after.Run != "r2" {
		t.Errorf("a new run's first read pushed %q and kept %+v", event, after)
	}
	after, _, _ = decidePush(after, true, ws, "r2", read("working", "c"), t0.Add(30*time.Second))
	if _, event, _ := decidePush(after, true, ws, "r2", read("waiting", "d"), t0.Add(40*time.Second)); event != "" {
		t.Errorf("a new run pushed %q within the minute of the last push", event)
	}

	// COULD-NOT-TELL IS NO CHANGE: the same finish read after it is the finish already pushed.
	run(t, []step{
		{"baseline", read("working", "a"), 0, ""},
		{"finished", read("finished", "b"), 10 * time.Second, "finished"},
		{"could not tell", unknown, 80 * time.Second, ""},
		{"the same finish, read again", read("finished", "b"), 150 * time.Second, ""},
	})

	// A NEW COMPUTE IS A NEW BASELINE: a resumed workspace's agent is not pushed for what it says first.
	var prev alloc.PushObservation
	prev, _, _ = decidePush(prev, false, ws, "r1", read("working", "a"), t0)
	moved := ws
	moved.CurrentCompute = "c2"
	if _, event, _ := decidePush(prev, true, moved, "r1", read("finished", "b"), t0.Add(time.Hour)); event != "" {
		t.Errorf("a new compute's first read pushed %q", event)
	}
}

// pushRig is a ledger with a sealing key, a signed-in session, a running workspace, and the push service
// over them on a clock the test moves, sending to a push service the test scripts.
type pushRig struct {
	db   *state.DB
	a    *alloc.Allocator
	svc  *pushService
	mu   sync.Mutex
	now  time.Time
	sent []*http.Request
	// status is what the push service answers.
	status int
	// agent is what the workspace's guest says.
	agent api.AgentState
	// device is the device's key, which reads what it was sent.
	device *ecdh.PrivateKey
	auth   []byte
	// onSend, when set, runs as each request is sent, before it is answered.
	onSend func(*http.Request)
}

const (
	pushOwner   = int64(583231)
	pushSession = "session-1"
	pushWS      = "0123456789abcdef0123456789abcdef"
)

func newPushRig(t *testing.T) *pushRig {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	r := &pushRig{db: db, now: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC), status: http.StatusCreated}
	tier := config.Tier{Label: "t", Provider: config.ProviderDocker, GuestOS: config.GuestLinux, VCPU: 2,
		Memory: 8 * config.GiB, Image: "ubuntu:24.04"}
	if r.a, err = alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{tier},
		alloc.WithClock(r.clock)); err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}
	if _, _, _, err := MintSealingKey(t.Context(), r.a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}
	ring := SealingRing(t.Context(), cfg, kmsDeployment, r.a)

	r.svc = &pushService{a: r.a, ring: func(context.Context) (sealing.Ring, error) { return ring, nil },
		services: webpush.Services{"push.example.com"}, subject: "mailto:ops@example.com", now: r.clock,
		log: slog.New(slog.DiscardHandler), send: r.send, run: "rig"}

	if r.device, err = ecdh.P256().GenerateKey(nil); err != nil {
		t.Fatal(err)
	}
	r.auth = bytes.Repeat([]byte{5}, 16)

	r.exec(t, `INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind, issuer, subject, subject_id,
		created_at, expires_at) VALUES ($1, 'th', 'ch', 'github', 'github', 'octocat', '583231', $2, $3)`,
		pushSession, pushStamp(r.now.Add(-time.Hour)), pushStamp(r.now.Add(24*time.Hour)))
	r.exec(t, `INSERT INTO workspaces (id, owner, organisation, repository, name, golden_id, volume, state,
		current_compute, owner_id, created_at, updated_at)
		VALUES ($1, 'octocat', 'acme', 'acme/api', 'fix-login', 'g', 'v', 'running', 'c1', $2, $3, $3)`,
		pushWS, pushOwner, pushStamp(r.now))

	return r
}

func pushStamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00") }

func (r *pushRig) exec(t *testing.T, query string, args ...any) {
	t.Helper()

	if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), query, args...)

		return err
	}); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func (r *pushRig) clock() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.now
}

func (r *pushRig) advance(d time.Duration) {
	r.mu.Lock()
	r.now = r.now.Add(d)
	r.mu.Unlock()
}

func (r *pushRig) send(req *http.Request) (int, error) {
	r.mu.Lock()
	hook := r.onSend
	r.mu.Unlock()
	if hook != nil {
		hook(req)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.sent = append(r.sent, req)

	return r.status, nil
}

func (r *pushRig) says(agentState, at string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.agent = api.AgentState{Read: apiwire.AgentRead, ReportedBy: apiwire.AgentReportedByGuest, State: apiwire.AgentActivity(agentState),
		At: at}
}

func (r *pushRig) read(_ context.Context, ws workspace.Workspace) api.AgentState {
	r.mu.Lock()
	defer r.mu.Unlock()

	if ws.ID != pushWS || ws.CurrentCompute != "c1" || ws.State != workspace.StateRunning {
		return api.AgentState{Read: apiwire.AgentUnknown}
	}

	return r.agent
}

func (r *pushRig) subscribe(t *testing.T, endpoint string) string {
	t.Helper()

	id, err := r.svc.Subscribe(t.Context(), pushOwner, pushSession, endpoint, r.device.PublicKey().Bytes(), r.auth)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	return id
}

// taken is what was sent since the last call.
func (r *pushRig) taken() []*http.Request {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := r.sent
	r.sent = nil

	return out
}

// open is what the device reads of a message sent to it (RFC 8291), as its browser would.
func (r *pushRig) open(t *testing.T, req *http.Request) map[string]any {
	t.Helper()

	body, err := io.ReadAll(req.Body)
	if err != nil || len(body) < 86 {
		t.Fatalf("the body is %d bytes (%v)", len(body), err)
	}
	salt, rs, idlen := body[:16], binary.BigEndian.Uint32(body[16:20]), body[20]
	if rs != webpush.RecordSize || idlen != 65 {
		t.Fatalf("the header says rs %d and a key of %d bytes", rs, idlen)
	}
	sender, err := ecdh.P256().NewPublicKey(body[21:86])
	if err != nil {
		t.Fatal(err)
	}
	shared, err := r.device.ECDH(sender)
	if err != nil {
		t.Fatal(err)
	}
	info := append(append([]byte("WebPush: info\x00"), r.device.PublicKey().Bytes()...), body[21:86]...)
	ikm, err := hkdf.Key(sha256.New, shared, r.auth, string(info), 32)
	if err != nil {
		t.Fatal(err)
	}
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := aead.Open(nil, nonce, body[86:], nil)
	if err != nil || len(plain) == 0 || plain[len(plain)-1] != 2 {
		t.Fatalf("the device could not read the message: %v", err)
	}

	var out map[string]any
	if err := json.Unmarshal(plain[:len(plain)-1], &out); err != nil {
		t.Fatalf("the message is %q: %v", plain, err)
	}

	return out
}

// A WORKSPACE'S OWNER'S DEVICE IS TOLD ONCE WHEN ITS AGENT FINISHES, and only what billet says: the device
// reads the workspace, its name and the event, encrypted for its own key, through the allowed service, with
// the deployment's VAPID key; an agent already finished when first seen tells it nothing.
func TestADeviceIsToldOnceWhenTheAgentFinishes(t *testing.T) {
	r := newPushRig(t)
	r.subscribe(t, "https://push.example.com/send/abc")

	r.says("finished", "1")
	r.svc.pass(t.Context(), r.read)
	if sent := r.taken(); len(sent) != 0 {
		t.Fatalf("an agent finished when first seen was pushed %d times", len(sent))
	}

	r.advance(30 * time.Second)
	r.says("working", "2")
	r.svc.pass(t.Context(), r.read)
	r.advance(30 * time.Second)
	r.says("finished", "3")

	// WHAT IS SENT WAS KEPT FIRST: by the time the push service is asked, the ledger records the push.
	var committed bool
	r.onSend = func(*http.Request) {
		got, found, err := r.a.PushObserved(t.Context(), pushWS)
		committed = err == nil && found && got.PushedAt.Equal(r.clock()) && got.Pending == ""
	}
	r.svc.pass(t.Context(), r.read)
	r.onSend = nil
	if !committed {
		t.Error("the push was sent before what it pushed was kept")
	}

	sent := r.taken()
	if len(sent) != 1 {
		t.Fatalf("a finish was pushed %d times, want once", len(sent))
	}
	req := sent[0]
	// NO TOPIC: it would carry the workspace's id to the push service in the clear.
	if req.URL.String() != "https://push.example.com/send/abc" || req.Header.Get("Content-Encoding") != "aes128gcm" ||
		!strings.HasPrefix(req.Header.Get("Authorization"), "vapid t=") || req.Header.Get("Topic") != "" ||
		req.Header.Get("TTL") != "600" {
		t.Errorf("the push was %s %v", req.URL, req.Header)
	}
	// THE WORKSPACE'S ID, THE EVENT AND ITS OWNER BY GITHUB'S ID, which the app's service worker shows it only to,
	// and nothing else: no name, which a notification left on a shared browser would tell the next person.
	if got := r.open(t, req); got["workspace"] != pushWS || got["event"] != "finished" ||
		got["owner"] != float64(pushOwner) || len(got) != 3 {
		t.Errorf("the device read %v", got)
	}

	// THE VAPID KEY IT SIGNED WITH IS THE ONE A PAGE SUBSCRIBES WITH.
	public, err := r.svc.PublicKey(t.Context())
	if err != nil || !strings.Contains(req.Header.Get("Authorization"), ", k="+public) {
		t.Errorf("the push named another key than %q (%v)", public, err)
	}

	r.advance(30 * time.Second)
	r.svc.pass(t.Context(), r.read)
	if sent := r.taken(); len(sent) != 0 {
		t.Errorf("a finish read again was pushed %d more times", len(sent))
	}
}

// A SUBSCRIPTION ITS SERVICE SAYS IS GONE IS FORGOTTEN; ONE IT REFUSED IS KEPT, since a refused message or
// key is not a device that left.
func TestAGoneSubscriptionIsForgottenAndARefusedOneKept(t *testing.T) {
	for status, kept := range map[int]bool{http.StatusGone: false, http.StatusNotFound: false,
		http.StatusForbidden: true, http.StatusTooManyRequests: true, http.StatusInternalServerError: true} {
		r := newPushRig(t)
		r.subscribe(t, "https://push.example.com/send/abc")
		r.says("working", "1")
		r.svc.pass(t.Context(), r.read)

		r.mu.Lock()
		r.status = status
		r.mu.Unlock()
		r.advance(time.Minute)
		r.says("waiting", "2")
		r.svc.pass(t.Context(), r.read)
		if n := len(r.taken()); n != 1 {
			t.Fatalf("%d: pushed %d times", status, n)
		}

		devices, err := r.svc.Devices(t.Context(), pushOwner)
		if err != nil || (len(devices) == 1) != kept {
			t.Errorf("%d: devices after are %v (%v), want kept %t", status, devices, err, kept)
		}
	}
}

// A SIGNED-OUT SESSION'S DEVICES HEAR NOTHING MORE, AND ARE REMOVED (#519): the session ended, the next pass
// sends nothing and sweeps them.
func TestASignedOutSessionsDevicesHearNothing(t *testing.T) {
	r := newPushRig(t)
	r.subscribe(t, "https://push.example.com/send/abc")
	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)

	r.exec(t, `UPDATE edge_sessions SET ended_at = $1, ended_reason = 'signed_out' WHERE session_id = $2`,
		pushStamp(r.clock()), pushSession)
	r.advance(time.Minute)
	r.says("finished", "2")
	r.svc.pass(t.Context(), r.read)

	if n := len(r.taken()); n != 0 {
		t.Errorf("a signed-out session's device was pushed %d times", n)
	}
	if devices, err := r.svc.Devices(t.Context(), pushOwner); err != nil || len(devices) != 0 {
		t.Errorf("a signed-out session's devices are %v (%v), want none", devices, err)
	}
}

// ONE DEVICE IS ONE ROW, A PERSON HOLDS AT MOST TEN, AND ONLY AN ALLOWED SERVICE'S HTTPS ENDPOINT WITH A
// P-256 KEY AND A 16-BYTE SECRET IS KEPT.
func TestSubscriptionsAreOneADeviceAndBounded(t *testing.T) {
	r := newPushRig(t)

	first := r.subscribe(t, "https://push.example.com/send/a")
	if again := r.subscribe(t, "https://push.example.com/send/a"); again != first {
		t.Errorf("the same device subscribing again is %q, want its row %q", again, first)
	}
	for i := 1; i < alloc.MaxPushSubscriptions; i++ {
		r.subscribe(t, fmt.Sprintf("https://push.example.com/send/%d", i))
	}
	_, err := r.svc.Subscribe(t.Context(), pushOwner, pushSession, "https://push.example.com/send/eleven",
		r.device.PublicKey().Bytes(), r.auth)
	if !errors.Is(err, api.ErrTooManyPushDevices) {
		t.Errorf("an eleventh device: %v", err)
	}

	for name, c := range map[string]struct {
		endpoint string
		key      []byte
		auth     []byte
	}{
		"another service": {"https://evil.example.com/x", r.device.PublicKey().Bytes(), r.auth},
		"http":            {"http://push.example.com/x", r.device.PublicKey().Bytes(), r.auth},
		"no key":          {"https://push.example.com/x", []byte{4, 1}, r.auth},
		"a short secret":  {"https://push.example.com/x", r.device.PublicKey().Bytes(), r.auth[:8]},
	} {
		if _, err := r.svc.Subscribe(t.Context(), pushOwner, pushSession, c.endpoint, c.key, c.auth); !errors.Is(err,
			api.ErrPushSubscription) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := r.svc.Subscribe(t.Context(), 0, pushSession, "https://push.example.com/x", r.device.PublicKey().Bytes(),
		r.auth); err == nil {
		t.Error("a subscription for nobody was kept")
	}
}

// THE DEPLOYMENT HAS ONE VAPID KEY, made once: a second controller over the same ledger opens the same one.
func TestTheVAPIDKeyIsMadeOnceAndOpensForAnotherController(t *testing.T) {
	r := newPushRig(t)

	first, err := r.svc.PublicKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	other := &pushService{a: r.svc.a, ring: r.svc.ring, services: r.svc.services, subject: r.svc.subject,
		now: r.svc.now, log: r.svc.log, send: r.svc.send}
	second, err := other.PublicKey(t.Context())
	if err != nil || second != first {
		t.Errorf("another controller's key is %q (%v), want %q", second, err, first)
	}
	if key, err := r.a.PushVAPIDKey(t.Context()); err != nil || key.Public != first {
		t.Errorf("the ledger keeps %+v (%v)", key, err)
	}

	// A KEY WHOSE PUBLIC HALF IS NOT ITS ROW'S IS NOT SENT WITH: the row names another key than it opens to.
	r.exec(t, `UPDATE push_vapid_keys SET public_key = 'another' WHERE id = 1`)
	third := &pushService{a: r.svc.a, ring: r.svc.ring, services: r.svc.services, subject: r.svc.subject,
		now: r.svc.now, log: r.svc.log, send: r.svc.send}
	if key, err := third.PublicKey(t.Context()); err == nil {
		t.Errorf("a key whose row names another public half was opened: %q", key)
	}
}

// A DEVICE SIGNED OUT WHILE A PUSH IS UNDER WAY IS NOT SENT TO: each subscription is asked again just before
// its send, so the first device's send ending the second's session keeps the second from hearing it.
func TestADeviceSignedOutMidPushIsNotSentTo(t *testing.T) {
	r := newPushRig(t)
	r.exec(t, `INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind, issuer, subject, subject_id,
		created_at, expires_at) VALUES ('session-2', 'th2', 'ch', 'github', 'github', 'octocat', '583231', $1, $2)`,
		pushStamp(r.now.Add(-time.Hour)), pushStamp(r.now.Add(24*time.Hour)))
	r.subscribe(t, "https://push.example.com/send/one")
	if _, err := r.svc.Subscribe(t.Context(), pushOwner, "session-2", "https://push.example.com/send/two",
		r.device.PublicKey().Bytes(), r.auth); err != nil {
		t.Fatal(err)
	}

	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)
	r.advance(time.Minute)
	r.says("finished", "2")

	var once sync.Once
	r.onSend = func(*http.Request) {
		once.Do(func() {
			r.exec(t, `UPDATE edge_sessions SET ended_at = $1 WHERE session_id IN ('session-1', 'session-2')
				AND session_id <> (SELECT session_id FROM push_subscriptions WHERE endpoint_hash = (
				SELECT endpoint_hash FROM push_subscriptions ORDER BY subscription_id LIMIT 1))`, pushStamp(r.clock()))
		})
	}
	r.svc.pass(t.Context(), r.read)

	if sent := r.taken(); len(sent) != 1 {
		t.Errorf("sent %d pushes, want the first device's alone", len(sent))
	}
}

// A WORKSPACE THAT MOVED WHILE ITS AGENT WAS READ IS NOT PUSHED: what was read is kept only while the
// workspace still runs on the compute it was read on, and nothing is sent of a read not kept.
func TestAReadOfAWorkspaceThatMovedIsNotPushed(t *testing.T) {
	r := newPushRig(t)
	r.subscribe(t, "https://push.example.com/send/abc")
	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)
	r.advance(time.Minute)
	r.says("finished", "2")

	moving := func(ctx context.Context, ws workspace.Workspace) api.AgentState {
		st := r.read(ctx, ws)
		r.exec(t, `UPDATE workspaces SET current_compute = 'c-moved' WHERE id = $1`, ws.ID)

		return st
	}
	r.svc.pass(t.Context(), moving)
	if n := len(r.taken()); n != 0 {
		t.Errorf("a read of a workspace that moved while it was read pushed %d times", n)
	}
}

// A PASS RESUMES WHERE THE LAST STOPPED: past one pass's bound, the next reads the workspaces after it, and
// then starts again from the first, so none goes unread.
func TestAPassResumesWhereTheLastStopped(t *testing.T) {
	r := newPushRig(t)
	r.subscribe(t, "https://push.example.com/send/abc")
	r.exec(t, `INSERT INTO workspaces (id, owner, organisation, repository, name, golden_id, volume, state,
		current_compute, owner_id, created_at, updated_at)
		VALUES ('ffffffffffffffffffffffffffffffff', 'octocat', 'acme', 'acme/api', 'other', 'g', 'v', 'running', 'c9', $1, $2, $2)`,
		pushOwner, pushStamp(r.now))
	r.svc.limit = 1

	var seen []string
	read := func(_ context.Context, ws workspace.Workspace) api.AgentState {
		seen = append(seen, ws.ID)

		return api.AgentState{Read: apiwire.AgentUnknown}
	}
	for range 3 {
		r.svc.pass(t.Context(), read)
	}
	if want := []string{pushWS, "ffffffffffffffffffffffffffffffff", pushWS}; !slices.Equal(seen, want) {
		t.Errorf("the passes read %v, want %v", seen, want)
	}
}

// A CONTROLLER STARTED AGAIN PUSHES NOTHING FOR WHAT HAPPENED WHILE IT WAS DOWN: its first read is a baseline.
func TestARestartedControllerTakesABaseline(t *testing.T) {
	r := newPushRig(t)
	r.subscribe(t, "https://push.example.com/send/abc")
	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)

	restarted := &pushService{a: r.svc.a, ring: r.svc.ring, services: r.svc.services, subject: r.svc.subject,
		now: r.svc.now, log: r.svc.log, send: r.svc.send, run: "a new run"}
	r.advance(time.Hour)
	r.says("finished", "2")
	restarted.pass(t.Context(), r.read)
	if n := len(r.taken()); n != 0 {
		t.Errorf("a restarted controller pushed %d times for a finish it did not see happen", n)
	}
}

// ONE DEVICE IS ONE ROW HOWEVER ITS ENDPOINT IS SPELLED, and the row is sealed for its own id, so it opens
// and is sent to.
func TestOneDeviceIsOneRowHoweverItsEndpointIsSpelled(t *testing.T) {
	r := newPushRig(t)
	first := r.subscribe(t, "https://push.example.com/send/abc")
	if again := r.subscribe(t, "https://PUSH.Example.com:443/send/abc"); again != first {
		t.Fatalf("the same device spelled otherwise is row %q, want %q", again, first)
	}
	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)
	r.advance(time.Minute)
	r.says("finished", "2")
	r.svc.pass(t.Context(), r.read)
	sent := r.taken()
	if len(sent) != 1 || sent[0].URL.String() != "https://push.example.com/send/abc" {
		t.Fatalf("sent %d pushes, want one to the device's one spelling", len(sent))
	}
	if got := r.open(t, sent[0]); got["event"] != "finished" {
		t.Errorf("the device read %v", got)
	}
}

// A LINK THE EDGE NO LONGER READS SENDS NOTHING: an issuer's person linked to the owner is sent to only while
// the edge's configuration lets that issuer's people link (#519, ADR-063).
func TestALinkTheEdgeNoLongerReadsSendsNothing(t *testing.T) {
	r := newPushRig(t)
	r.exec(t, `INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind, issuer, subject, created_at,
		expires_at, linked_id, linked_login) VALUES ('oidc-1', 'th-oidc', 'ch', 'oidc', 'https://corp.example',
		'someone', $1, $2, $3, 'octocat')`,
		pushStamp(r.now.Add(-time.Hour)), pushStamp(r.now.Add(24*time.Hour)), pushOwner)
	if _, err := r.svc.Subscribe(t.Context(), pushOwner, "oidc-1", "https://push.example.com/send/oidc",
		r.device.PublicKey().Bytes(), r.auth); err != nil {
		t.Fatal(err)
	}

	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)
	r.advance(time.Minute)
	r.says("finished", "2")
	r.svc.pass(t.Context(), r.read)
	if n := len(r.taken()); n != 0 {
		t.Errorf("an issuer whose links the edge does not read was sent %d pushes", n)
	}

	r.svc.linking = map[string]bool{"https://corp.example": true}
	r.advance(time.Minute)
	r.says("waiting", "3")
	r.svc.pass(t.Context(), r.read)
	if sent := r.taken(); len(sent) != 1 || sent[0].URL.String() != "https://push.example.com/send/oidc" {
		t.Errorf("an issuer whose links the edge reads was sent %d pushes", len(sent))
	}

	// ASKED AGAIN AT EACH SEND: linking turned off while a push is under way reaches no further device.
	if _, err := r.svc.Subscribe(t.Context(), pushOwner, "oidc-1", "https://push.example.com/send/oidc-two",
		r.device.PublicKey().Bytes(), r.auth); err != nil {
		t.Fatal(err)
	}
	r.advance(time.Minute)
	r.says("working", "4")
	r.svc.pass(t.Context(), r.read)
	r.advance(time.Minute)
	r.says("finished", "5")
	r.onSend = func(*http.Request) { r.svc.linking = nil }
	r.svc.pass(t.Context(), r.read)
	r.onSend = nil
	if n := len(r.taken()); n != 1 {
		t.Errorf("linking turned off mid-push still reached %d devices, want the first alone", n)
	}
}

// A KEY SERVICE THAT COULD NOT ANSWER LEAVES THE PUSH OWED: nothing is kept of a read whose devices could not
// be opened, so the next pass sends it.
func TestAKeyServiceThatCouldNotAnswerLeavesThePushOwed(t *testing.T) {
	r := newPushRig(t)
	r.subscribe(t, "https://push.example.com/send/abc")
	if _, err := r.svc.PublicKey(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)

	// A RING WHOSE KEY-ENCRYPTION KEY IS NOT THERE: the person's data key does not unwrap.
	good := r.svc.ring
	elsewhere := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}
	r.svc.ring = func(ctx context.Context) (sealing.Ring, error) {
		return SealingRing(ctx, elsewhere, kmsDeployment, r.a), nil
	}
	r.advance(time.Minute)
	r.says("finished", "2")
	r.svc.pass(t.Context(), r.read)
	if n := len(r.taken()); n != 0 {
		t.Fatalf("a push was sent with the key unopened: %d", n)
	}

	r.svc.ring = good
	r.svc.pass(t.Context(), r.read)
	sent := r.taken()
	if len(sent) != 1 {
		t.Fatalf("the push owed was sent %d times once the key opened", len(sent))
	}
	if got := r.open(t, sent[0]); got["event"] != "finished" {
		t.Errorf("the device read %v", got)
	}
}

// A MESSAGE IS NEVER HELD PAST ITS SESSION'S EXPIRY, counted as each device is sent to: a send that took time
// leaves the next device less.
func TestATTLIsCountedAsEachDeviceIsSentTo(t *testing.T) {
	r := newPushRig(t)
	r.exec(t, `UPDATE edge_sessions SET expires_at = $1 WHERE session_id = $2`,
		pushStamp(r.now.Add(time.Minute+5*time.Minute)), pushSession)
	r.subscribe(t, "https://push.example.com/send/one")
	r.subscribe(t, "https://push.example.com/send/two")
	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)
	r.advance(time.Minute)
	r.says("finished", "2")

	var (
		deadlines []time.Duration
		earlier   []*http.Request
		live      []bool
	)
	r.onSend = func(req *http.Request) {
		if deadline, ok := req.Context().Deadline(); ok && req.Context().Err() == nil {
			deadlines = append(deadlines, time.Until(deadline))
		}
		for _, e := range earlier {
			live = append(live, e.Context().Err() == nil)
		}
		earlier = append(earlier, req)
		r.advance(2 * time.Minute)
	}
	r.svc.pass(t.Context(), r.read)
	r.onSend = nil
	// EACH SEND HAS A DEADLINE OF ITS OWN, live as it is sent, no longer than the time its TTL leaves out,
	// and over once its send is.
	if len(deadlines) != 2 || deadlines[0] <= 0 || deadlines[0] > 10*time.Second || deadlines[1] <= 0 ||
		deadlines[1] > 10*time.Second {
		t.Errorf("the sends' deadlines are %v, want two live ones of at most ten seconds", deadlines)
	}
	if len(live) != 1 || live[0] {
		t.Errorf("the first send's context was still live as the second was sent: %v", live)
	}

	sent := r.taken()
	// EACH LESS THE TEN SECONDS ITS SEND MAY TAKE.
	if len(sent) != 2 || sent[0].Header.Get("TTL") != "290" || sent[1].Header.Get("TTL") != "170" {
		ttls := make([]string, 0, len(sent))
		for _, req := range sent {
			ttls = append(ttls, req.Header.Get("TTL"))
		}
		t.Errorf("the TTLs sent are %v, want 290 then 170", ttls)
	}
}

// EACH RUN OF THE NOTIFIER IS ITS OWN, and the edge's linking is what the service holds a link to.
func TestEachNotifierIsARunOfItsOwn(t *testing.T) {
	r := newPushRig(t)
	cfg := &config.Config{Server: &config.ServerConfig{Edge: &config.EdgeConfig{
		Push: &config.EdgePushConfig{Enabled: true},
		OIDC: []config.EdgeOIDCIssuer{{Name: "corp", Issuer: "https://corp.example", LinkGitHub: true},
			{Name: "other", Issuer: "https://other.example"}}}}}
	one, two := newPushService(cfg, r.a), newPushService(cfg, r.a)
	if one == nil || two == nil || one.run == "" || one.run == two.run {
		t.Fatalf("two notifiers' runs are %q and %q", one.run, two.run)
	}
	if !maps.Equal(one.linking, map[string]bool{"https://corp.example": true}) {
		t.Errorf("the issuers whose links count are %v", one.linking)
	}
}

// THE MINUTE COUNTS FROM THE PUSH, NOT THE READ: a preparation that waited on a key service records the time
// it was sent, so the next push still waits a whole minute after it.
func TestTheMinuteCountsFromThePush(t *testing.T) {
	r := newPushRig(t)
	r.subscribe(t, "https://push.example.com/send/abc")
	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)
	r.advance(time.Minute)
	r.says("finished", "2")

	ring := r.svc.ring
	r.svc.ring = func(ctx context.Context) (sealing.Ring, error) {
		r.advance(50 * time.Second)

		return ring(ctx)
	}
	r.svc.pass(t.Context(), r.read)
	r.svc.ring = ring
	if n := len(r.taken()); n != 1 {
		t.Fatalf("sent %d pushes, want the finish", n)
	}

	got, found, err := r.a.PushObserved(t.Context(), pushWS)
	if err != nil || !found || !got.PushedAt.Equal(r.clock()) {
		t.Errorf("the push is recorded at %v (%t, %v), want %v, when it was sent", got.PushedAt, found, err, r.clock())
	}
}

// A DEVICE THAT DOES NOT COUNT LEAVES THE NEXT A FRESH LOOK: an issuer's device whose link the edge does not
// read is no standing device of its owner's, so the first one that is starts from a baseline and is not sent
// what was owed before it.
func TestADeviceThatDoesNotCountLeavesTheNextAFreshLook(t *testing.T) {
	r := newPushRig(t)
	r.exec(t, `INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind, issuer, subject, created_at,
		expires_at, linked_id, linked_login) VALUES ('oidc-1', 'th-oidc', 'ch', 'oidc', 'https://corp.example',
		'someone', $1, $2, $3, 'octocat')`,
		pushStamp(r.now.Add(-time.Hour)), pushStamp(r.now.Add(24*time.Hour)), pushOwner)
	if _, err := r.svc.Subscribe(t.Context(), pushOwner, "oidc-1", "https://push.example.com/send/oidc",
		r.device.PublicKey().Bytes(), r.auth); err != nil {
		t.Fatal(err)
	}
	first := r.subscribe(t, "https://push.example.com/send/first")

	// A PUSH TO THE DEVICE THAT COUNTS starts the minute; that device is then removed.
	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)
	r.advance(time.Minute)
	r.says("finished", "2")
	r.svc.pass(t.Context(), r.read)
	if n := len(r.taken()); n != 1 {
		t.Fatalf("the first push reached %d devices, want the one that counts", n)
	}
	if removed, err := r.a.DeletePushSubscription(t.Context(), pushOwner, pushSession, first); err != nil || !removed {
		t.Fatalf("remove the first device: %t, %v", removed, err)
	}

	// WITHIN THE MINUTE, A WAIT IS OWED, and the owner holds only a device that does not count.
	r.advance(10 * time.Second)
	r.says("waiting", "3")
	r.svc.pass(t.Context(), r.read)
	if got, _, err := r.a.PushObserved(t.Context(), pushWS); err != nil || got.Pending != "waiting" {
		t.Fatalf("what is owed is %+v (%v), want the wait", got, err)
	}

	r.subscribe(t, "https://push.example.com/send/github")
	r.advance(2 * time.Minute)
	r.svc.pass(t.Context(), r.read)
	if n := len(r.taken()); n != 0 {
		t.Errorf("the first device that counts was sent %d pushes owed before it subscribed", n)
	}
}

// A PUSH NOBODY WOULD HEAR IS NOT SENT AND SPENDS NO MINUTE: an owner whose only device's link the edge does
// not read is sent nothing, and the minute stays where it was.
func TestAPushNobodyWouldHearSpendsNoMinute(t *testing.T) {
	r := newPushRig(t)
	r.exec(t, `INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind, issuer, subject, created_at,
		expires_at, linked_id, linked_login) VALUES ('oidc-1', 'th-oidc', 'ch', 'oidc', 'https://corp.example',
		'someone', $1, $2, $3, 'octocat')`,
		pushStamp(r.now.Add(-time.Hour)), pushStamp(r.now.Add(24*time.Hour)), pushOwner)
	if _, err := r.svc.Subscribe(t.Context(), pushOwner, "oidc-1", "https://push.example.com/send/oidc",
		r.device.PublicKey().Bytes(), r.auth); err != nil {
		t.Fatal(err)
	}

	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)
	r.advance(time.Minute)
	r.says("finished", "2")
	r.svc.pass(t.Context(), r.read)

	got, found, err := r.a.PushObserved(t.Context(), pushWS)
	if err != nil || !found || !got.PushedAt.IsZero() || got.Pending != "" || got.Observed != "finished@2" {
		t.Errorf("after a push nobody would hear, what was observed is %+v (%t, %v)", got, found, err)
	}
	if n := len(r.taken()); n != 0 {
		t.Errorf("sent %d pushes", n)
	}
}

// A DEVICE'S SEAL IS ITS ROW'S: one device's sealed subscription put in another's row does not open there,
// and the device whose own row is intact is still told.
func TestASealMovedToAnotherRowDoesNotOpen(t *testing.T) {
	r := newPushRig(t)
	one := r.subscribe(t, "https://push.example.com/send/one")
	two := r.subscribe(t, "https://push.example.com/send/two")
	r.exec(t, `UPDATE push_subscriptions SET sealed = (SELECT sealed FROM push_subscriptions WHERE subscription_id = $1)
		WHERE subscription_id = $2`, one, two)

	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)
	r.advance(time.Minute)
	r.says("finished", "2")
	r.svc.pass(t.Context(), r.read)

	sent := r.taken()
	if len(sent) != 1 || sent[0].URL.String() != "https://push.example.com/send/one" {
		urls := make([]string, 0, len(sent))
		for _, req := range sent {
			urls = append(urls, req.URL.String())
		}
		t.Errorf("sent to %v, want the intact device alone", urls)
	}
}

// A DEVICE TOO NEAR ITS SESSION'S END TO BE SENT TO IS NO RECIPIENT: a push to it alone is not sent and spends
// no minute.
func TestADeviceTooNearItsEndSpendsNoMinute(t *testing.T) {
	r := newPushRig(t)
	r.exec(t, `UPDATE edge_sessions SET expires_at = $1 WHERE session_id = $2`,
		pushStamp(r.now.Add(time.Minute+5*time.Second)), pushSession)
	r.subscribe(t, "https://push.example.com/send/abc")
	r.says("working", "1")
	r.svc.pass(t.Context(), r.read)
	r.advance(time.Minute)
	r.says("finished", "2")
	r.svc.pass(t.Context(), r.read)

	if n := len(r.taken()); n != 0 {
		t.Errorf("sent %d pushes to a device with five seconds left", n)
	}
	if got, _, err := r.a.PushObserved(t.Context(), pushWS); err != nil || !got.PushedAt.IsZero() {
		t.Errorf("a push nobody could be sent spent the minute: %+v (%v)", got, err)
	}
}

// A DEPLOYMENT WITH NO SEALING KEY YET IS TOLD WHAT TO DO: its push key and a subscription are refused as the
// API's no-sealing-key refusal, which names the command, never as a read that failed.
func TestNoSealingKeyIsSaidAsWhatToDo(t *testing.T) {
	r := newPushRig(t)
	bare := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}
	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tier := config.Tier{Label: "t", Provider: config.ProviderDocker, GuestOS: config.GuestLinux, VCPU: 2,
		Memory: 8 * config.GiB, Image: "ubuntu:24.04"}
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatal(err)
	}
	svc := &pushService{a: a, ring: func(ctx context.Context) (sealing.Ring, error) {
		return SealingRing(ctx, bare, kmsDeployment, a), nil
	}, services: r.svc.services, subject: r.svc.subject, now: r.clock, log: r.svc.log, send: r.send, run: "rig"}

	if _, err := svc.PublicKey(t.Context()); !errors.Is(err, api.ErrPushNoSealingKey) {
		t.Errorf("the push key with no sealing key: %v", err)
	}
	if err := noSealingKey(errors.New("another")); errors.Is(err, api.ErrPushNoSealingKey) {
		t.Error("another failure was said as no sealing key")
	}
}

// A DEVICE'S SERVICE IS WORDED BY ITS ENDPOINT'S HOST (ADR-063): Chrome's FCM and the host open-source Chromium
// builds subscribe at are both Google's (measured 2026-12-15), and a host no rule names is other.
func TestADevicesServiceIsWordedByItsHost(t *testing.T) {
	t.Parallel()

	for endpoint, want := range map[string]string{
		"https://fcm.googleapis.com/fcm/send/abc":                PushServiceGoogle,
		"https://jmt17.google.com/fcm/send/abc":                  PushServiceGoogle,
		"https://updates.push.services.mozilla.com/wpush/v2/abc": PushServiceMozilla,
		"https://web.push.apple.com/abc":                         PushServiceApple,
		"https://wns2-par02p.notify.windows.com/w/?token=abc":    PushServiceMicrosoft,
		"https://jmt17.google.com.example.com/fcm/send/abc":      PushServiceOther,
		"https://push.example.com/abc":                           PushServiceOther,
	} {
		if got := serviceOf(endpoint); got != want {
			t.Errorf("serviceOf(%q) = %q, want %q", endpoint, got, want)
		}
	}
}

// THE DEFAULT SERVICES ADMIT WHERE BROWSERS WERE MEASURED SUBSCRIBING, AND NO NEIGHBOUR (ADR-063): Chrome's FCM,
// open-source Chromium's jmt17.google.com and Firefox's autopush, each by its exact host; never a host below
// jmt17.google.com, another of google.com's, or one that only ends in its name.
func TestTheDefaultServicesAdmitWhereBrowsersSubscribe(t *testing.T) {
	t.Parallel()

	services := webpush.Services(config.DefaultPushServices)
	for _, endpoint := range []string{
		"https://fcm.googleapis.com/fcm/send/abc",
		"https://jmt17.google.com/fcm/send/abc",
		"https://updates.push.services.mozilla.com/wpush/v2/abc",
	} {
		if err := services.Check(endpoint); err != nil {
			t.Errorf("the defaults refuse %s: %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{
		"https://a.jmt17.google.com/fcm/send/abc",
		"https://jmt18.google.com/fcm/send/abc",
		"https://jmt17.google.com.example.com/fcm/send/abc",
		"http://jmt17.google.com/fcm/send/abc",
	} {
		if err := services.Check(endpoint); err == nil {
			t.Errorf("the defaults admit %s", endpoint)
		}
	}
}
