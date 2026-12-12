package lambdamicrovm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/guestmicrovm"
	"github.com/billet-dev/billet/internal/microvmbridge"
	"github.com/billet-dev/billet/internal/microvmegress"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/relay/mux"
)

const testImage = "arn:aws:lambda:us-west-2:111122223333:microvm-image:browser"

// fakeLambda is Lambda as measured on 2026-12-12: a token names its MicroVM for good, its
// replayed answer the first one; a token in flight answers ErrConflict; another request's
// parameters under a token answer ErrValidation. Each MicroVM it makes serves a real bridge.
type fakeLambda struct {
	t  *testing.T
	mu sync.Mutex
	// byToken is each token's MicroVM, and runs every run's input as asked.
	byToken map[string]string
	inputs  map[string]awsmicrovm.RunInput
	vms     map[string]*fakeVM
	runs    int
	// loseAnswers is how many runs' answers are lost after the MicroVM is made.
	loseAnswers int
	// beforeRun is asked before a run is made, with its token.
	beforeRun func(token string)
	getErr    error
	order     *[]string
	// stuck keeps a terminated MicroVM TERMINATING, never TERMINATED.
	stuck bool
}

type fakeVM struct {
	state    awsmicrovm.State
	srv      *httptest.Server
	payload  guestmicrovm.RunPayload
	granted  chan microvmegress.Grant
	grants   int
	runAfter int
}

func newFakeLambda(t *testing.T, order *[]string) *fakeLambda {
	t.Helper()

	return &fakeLambda{t: t, byToken: map[string]string{}, inputs: map[string]awsmicrovm.RunInput{},
		vms: map[string]*fakeVM{}, order: order}
}

func (l *fakeLambda) Run(_ context.Context, in awsmicrovm.RunInput) (awsmicrovm.MicroVM, error) {
	if l.beforeRun != nil {
		l.beforeRun(in.ClientToken)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if id, ok := l.byToken[in.ClientToken]; ok {
		prev := l.inputs[in.ClientToken]
		if prev.ImageVersion != in.ImageVersion || prev.MaximumDuration != in.MaximumDuration {
			return awsmicrovm.MicroVM{}, awsmicrovm.ErrValidation
		}

		return awsmicrovm.MicroVM{ID: id, State: awsmicrovm.StatePending}, nil
	}

	l.runs++
	id := fmt.Sprintf("microvm-%08x-0000-0000-0000-000000000000", l.runs)
	vm := l.newVM(in)
	l.vms[id] = vm
	l.byToken[in.ClientToken] = id
	l.inputs[in.ClientToken] = in
	*l.order = append(*l.order, "run")

	if l.loseAnswers > 0 {
		l.loseAnswers--

		return awsmicrovm.MicroVM{}, errors.New("an answer lost on the way back")
	}

	return awsmicrovm.MicroVM{ID: id, State: awsmicrovm.StatePending}, nil
}

// newVM is a MicroVM serving a real bridge admitting the secret its payload's digest names: its
// egress stream is a fake agent that reads the grant and answers ok; every engine stream echoes.
func (l *fakeLambda) newVM(in awsmicrovm.RunInput) *fakeVM {
	var payload guestmicrovm.RunPayload
	if err := json.Unmarshal([]byte(in.Payload.Reveal()), &payload); err != nil {
		l.t.Errorf("a run's payload is not the guest's: %v", err)
	}

	var digest [32]byte

	b, err := hex.DecodeString(payload.Digest)
	if err != nil || len(b) != 32 {
		l.t.Errorf("a run's payload names no secret's digest: %q", payload.Digest)
	}

	copy(digest[:], b)

	vm := &fakeVM{state: awsmicrovm.StatePending, payload: payload, granted: make(chan microvmegress.Grant, 4), runAfter: 1}
	bridge := microvmbridge.NewBridge(digest, func(_ context.Context, s microvmbridge.Stream) (io.ReadWriteCloser, error) {
		ours, theirs := net.Pipe()

		go func() {
			defer ours.Close()

			if s == microvmbridge.StreamEgress {
				g, err := microvmegress.ReadGrant(ours)

				// THE AGENT TAKES ONE GRANT, as the real one does: a second is refused.
				vm.grants++
				answer := "ok\n"
				if err != nil || vm.grants > 1 {
					answer = "refused\n"
				} else {
					vm.granted <- g
				}

				if _, err := io.WriteString(ours, answer); err != nil {
					return
				}

				return
			}

			if _, err := io.Copy(ours, ours); err != nil {
				return
			}
		}()

		return theirs, nil
	}, microvmbridge.Options{})
	vm.srv = httptest.NewTLSServer(bridge)
	l.t.Cleanup(vm.srv.Close)

	return vm
}

func (l *fakeLambda) Get(_ context.Context, id string) (awsmicrovm.MicroVM, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.getErr != nil {
		return awsmicrovm.MicroVM{}, l.getErr
	}

	vm, ok := l.vms[id]
	if !ok {
		return awsmicrovm.MicroVM{}, awsmicrovm.ErrNotFound
	}

	// PENDING for its first read, then RUNNING, as a run's start does.
	if vm.state == awsmicrovm.StatePending {
		if vm.runAfter > 0 {
			vm.runAfter--
		} else {
			vm.state = awsmicrovm.StateRunning
		}
	}

	if vm.state == awsmicrovm.StateTerminating && !l.stuck {
		vm.state = awsmicrovm.StateTerminated
	}

	out := awsmicrovm.MicroVM{ID: id, State: vm.state}
	if vm.state == awsmicrovm.StateRunning {
		out.Endpoint = strings.TrimPrefix(vm.srv.URL, "https://")
	}

	return out, nil
}

func (l *fakeLambda) Terminate(_ context.Context, id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	vm, ok := l.vms[id]
	if !ok {
		return awsmicrovm.ErrNotFound
	}

	*l.order = append(*l.order, "terminate")

	if vm.state != awsmicrovm.StateTerminated {
		vm.state = awsmicrovm.StateTerminating
	}

	return nil
}

func (l *fakeLambda) AuthToken(context.Context, string, int, time.Duration) (awsmicrovm.Token, error) {
	return awsmicrovm.Token{}, nil
}

// fakeGateway is the gateway's registry over its control channel.
type fakeGateway struct {
	mu        sync.Mutex
	held      map[browsergateway.Digest][]string
	forgetErr error
	order     *[]string
	identity  [32]byte
}

func (g *fakeGateway) Register(_ context.Context, d browsergateway.Digest, hosts []string) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.held[d] = hosts
	*g.order = append(*g.order, "register")

	return nil
}

func (g *fakeGateway) Forget(_ context.Context, d browsergateway.Digest) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.forgetErr != nil {
		return g.forgetErr
	}

	delete(g.held, d)
	*g.order = append(*g.order, "forget")

	return nil
}

func (g *fakeGateway) Registered(context.Context) ([]browsergateway.Digest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	var out []browsergateway.Digest
	for d := range g.held {
		out = append(out, d)
	}

	return out, nil
}

func (g *fakeGateway) Identity(context.Context) ([32]byte, error) { return g.identity, nil }

type rig struct {
	p     *Provider
	l     *fakeLambda
	g     *fakeGateway
	order []string
}

func newRig(t *testing.T) *rig {
	t.Helper()

	r := &rig{}
	r.l = newFakeLambda(t, &r.order)
	r.g = &fakeGateway{held: map[browsergateway.Digest][]string{}, order: &r.order, identity: sha256.Sum256([]byte("gw"))}

	p, err := New(Config{
		StateDir: t.TempDir(), Ingress: []string{"ingress"}, Egress: []string{"egress"}, MaxDuration: time.Hour,
		GatewayAddress: netip.MustParseAddrPort("203.0.113.10:3128"), Lambda: r.l, Gateway: r.g,
		Dial: func(ctx context.Context, url string, _ awsmicrovm.Token, class microvmbridge.Class,
			secret [microvmbridge.SecretSize]byte,
		) (*mux.Session, error) {
			host := strings.TrimSuffix(strings.TrimPrefix(url, "wss://"), microvmbridge.Path)

			var client = r.l.clientFor(host)

			return microvmbridge.Dial(ctx, url, nil, client, class, secret, microvmbridge.Options{})
		},
		Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}

	r.p = p

	return r
}

func (l *fakeLambda) clientFor(host string) *http.Client {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, vm := range l.vms {
		if strings.TrimPrefix(vm.srv.URL, "https://") == host {
			return vm.srv.Client()
		}
	}

	return nil
}

func browserSpec(t *testing.T, name string, hosts []string) provider.Spec {
	t.Helper()

	session := strings.Repeat("b", 32)

	var pol *egress.Policy
	if hosts != nil {
		var err error

		pol, err = egress.CompileHosts(hosts)
		if err != nil {
			t.Fatal(err)
		}
	} else {
		pol = egress.Public()
	}

	return provider.Spec{
		Name: name, Workload: provider.WorkloadBrowser, Browser: &provider.BrowserSpec{SessionID: session},
		Workspace: &provider.WorkspaceSpec{WorkspaceID: session}, Egress: pol,
	}
}

func (r *rig) launch(t *testing.T, spec provider.Spec) (*provider.Instance, error) {
	t.Helper()

	return r.p.LaunchBrowser(t.Context(), spec, testImage+"@1.0", provider.SnapshotEvidence{})
}

// A SESSION'S LAUNCH RECORDS ITS RUN BEFORE IT IS SENT, PROVES ITS FORK BY ITS BRIDGE, HANDS ITS
// GRANT, AND ONLY THEN REGISTERS IT AT THE GATEWAY: what the guest was given is the session's own.
func TestALaunchRecordsItsRunBeforeItIsSentAndRegistersItLast(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-one", []string{"example.com"})

	r.l.beforeRun = func(token string) {
		rec, found, err := r.p.rs.get(spec.Name)
		if err != nil || !found || rec.Token != token {
			t.Errorf("a run was sent before its record named its token: %+v, %v, %v", rec, found, err)
		}
	}

	inst, err := r.launch(t, spec)
	if err != nil || !inst.Running {
		t.Fatalf("launch: %+v, %v", inst, err)
	}

	if got := strings.Join(r.order, " "); got != "run register" {
		t.Errorf("the launch asked %q, want a run and, last, the gateway's registration", got)
	}

	rec, _, err := r.p.rs.get(spec.Name)
	if err != nil || !rec.Granted || !rec.Registered || rec.ID == "" {
		t.Fatalf("the record after a launch: %+v, %v", rec, err)
	}

	vm := r.l.vms[rec.ID]

	select {
	case g := <-vm.granted:
		cred, err := rec.credential()
		if err != nil {
			t.Fatal(err)
		}

		if !g.Credential.Equal(cred) || g.Gateway != r.p.cfg.GatewayAddress || g.Identity != r.g.identity {
			t.Errorf("the guest was granted %v %v %x, not the session's own", g.Credential, g.Gateway, g.Identity)
		}
	default:
		t.Fatal("the guest's forwarder was never granted")
	}

	d := mustDigest(t, rec)
	if hosts, ok := r.g.held[d]; !ok || strings.Join(hosts, ",") != "example.com" {
		t.Errorf("the gateway holds %v for the session, want its list", r.g.held)
	}

	secret, err := rec.secret()
	if err != nil {
		t.Fatal(err)
	}

	if want := sha256.Sum256(secret[:]); vm.payload.Digest != hex.EncodeToString(want[:]) {
		t.Error("the run's payload names another secret than the bridge's")
	}

	// AGAIN, THE SAME SESSION: nothing is run, granted or registered twice.
	if _, err := r.launch(t, spec); err != nil {
		t.Fatalf("a launch asked again: %v", err)
	}

	if got := strings.Join(r.order, " "); got != "run register" {
		t.Errorf("a launch asked again asked %q, want nothing more", got)
	}
}

// A LOST ANSWER IS ASKED AGAIN WITH ITS TOKEN, and the one MicroVM it made is the session's.
func TestALostRunAnswerIsAskedAgainWithItsToken(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	r.l.loseAnswers = 1

	if _, err := r.launch(t, browserSpec(t, "billet-ws-lost", nil)); err != nil {
		t.Fatalf("a launch whose first answer was lost: %v", err)
	}

	if r.l.runs != 1 {
		t.Errorf("a lost answer made %d MicroVMs, want one", r.l.runs)
	}
}

// A RUN THAT ENDED IS SETTLED, FORGOTTEN, AND FOLLOWED BY ONE OF A NEW TOKEN: its own is spent.
func TestARunThatEndedIsFollowedByOneOfANewToken(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-ended", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	first := mustRecord(t, r.p, spec.Name)
	r.l.vms[first.ID].state = awsmicrovm.StateTerminated

	if _, err := r.launch(t, spec); err != nil {
		t.Fatalf("a launch after its run ended: %v", err)
	}

	second := mustRecord(t, r.p, spec.Name)
	if second.Token == first.Token || second.ID == first.ID {
		t.Errorf("the run after an ended one kept its token or its MicroVM: %s %s", second.Token, second.ID)
	}

	if got := strings.Join(r.order, " "); got != "run register forget run register" {
		t.Errorf("an ended run's relaunch asked %q", got)
	}
}

// FIND IS ABSENT ONLY ON NO RECORD OR AWS'S TERMINATED: a run with no MicroVM answered is there
// and not running, and a read AWS did not answer is an error, which List never answers short of.
func TestFindIsAbsentOnlyOnNoRecordOrTerminated(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-find", nil)

	if _, found, err := r.p.Find(t.Context(), spec.Name); found || err != nil {
		t.Fatalf("no record: %v %v", found, err)
	}

	unsent, err := r.p.newRecord(spec, testImage, "1.0")
	if err != nil || r.p.rs.put(unsent) != nil {
		t.Fatal(err)
	}

	if inst, found, err := r.p.Find(t.Context(), spec.Name); !found || err != nil || inst.Running {
		t.Fatalf("a run with no MicroVM answered: %+v %v %v, want there and not running", inst, found, err)
	}

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	r.l.getErr = awsmicrovm.ErrNotFound

	if _, found, err := r.p.Find(t.Context(), spec.Name); err == nil {
		t.Fatalf("AWS's not found read as %v, want an error, never absent", found)
	}

	if list, err := r.p.List(t.Context()); err == nil {
		t.Fatalf("a read AWS did not answer listed %v, want an error", list)
	}

	r.l.getErr = nil
	rec := mustRecord(t, r.p, spec.Name)
	r.l.vms[rec.ID].state = awsmicrovm.StateTerminated

	if _, found, err := r.p.Find(t.Context(), spec.Name); found || err != nil {
		t.Fatalf("a TERMINATED run: %v %v, want absent", found, err)
	}
}

// A DESTROY FORGETS AT THE GATEWAY FIRST, TERMINATES, AND IS STOPPED ONLY ON TERMINATED; one the
// gateway could not be told of keeps its record and its MicroVM, and is asked again.
func TestADestroyForgetsFirstAndIsStoppedOnlyOnTerminated(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-end", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	r.g.forgetErr = errors.New("the gateway did not answer")

	if td, err := r.p.Destroy(t.Context(), spec.Name); err == nil || td != provider.TeardownRequested {
		t.Fatalf("a destroy the gateway could not be told of: %v, %v; want requested", td, err)
	}

	if !hasRecord(t, r.p, spec.Name) {
		t.Fatal("a destroy that failed removed its record")
	}

	r.g.forgetErr = nil
	r.order = nil

	if td, err := r.p.Destroy(t.Context(), spec.Name); err != nil || td != provider.TeardownStopped {
		t.Fatalf("destroy: %v, %v", td, err)
	}

	if got := strings.Join(r.order, " "); got != "forget terminate" {
		t.Errorf("a destroy asked %q, want the gateway's forget before the terminate", got)
	}

	if hasRecord(t, r.p, spec.Name) {
		t.Error("a destroy proved left its record")
	}
}

// A DESTROY OF A RUN WITH NO MICROVM ANSWERED ASKS ITS TOKEN, and ends what it answers.
func TestADestroyOfARunNeverAnsweredAsksItsToken(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-unsent", nil)

	rec, err := r.p.newRecord(spec, testImage, "1.0")
	if err != nil || r.p.rs.put(rec) != nil {
		t.Fatal(err)
	}

	if td, err := r.p.Destroy(t.Context(), spec.Name); err != nil || td != provider.TeardownStopped {
		t.Fatalf("destroy: %v, %v", td, err)
	}

	if r.l.runs != 1 || strings.Join(r.order, " ") != "forget run terminate" {
		t.Errorf("a destroy of an unanswered run asked %q over %d runs", strings.Join(r.order, " "), r.l.runs)
	}
}

// THE KEEPER REGISTERS AGAIN WHAT A RESTARTED GATEWAY LOST, and only sessions that were registered.
func TestTheKeeperRegistersAgainWhatARestartedGatewayLost(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-keep", []string{"example.com"})

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	pending, err := r.p.newRecord(browserSpec(t, "billet-ws-pending", nil), testImage, "1.0")
	if err != nil || r.p.rs.put(pending) != nil {
		t.Fatal(err)
	}

	// THE GATEWAY RESTARTED: it holds nothing.
	r.g.held = map[browsergateway.Digest][]string{}

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	rec := mustRecord(t, r.p, spec.Name)
	d := mustDigest(t, rec)
	pd := mustDigest(t, pending)

	if hosts, ok := r.g.held[d]; !ok || strings.Join(hosts, ",") != "example.com" {
		t.Errorf("the restarted gateway holds %v, want the session again with its list", r.g.held)
	}

	if _, ok := r.g.held[pd]; ok {
		t.Error("a session never registered was registered by the keeper")
	}
}

// A STREAM TO THE ENGINE IS OPENED ON THE SESSION'S BRIDGE, AND ONLY FOR ITS SESSION'S PORTS.
func TestADialReachesTheEngineOnlyThroughItsSessionsBridge(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-dial", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	for _, port := range []int{guestbrowser.ControlPort, guestbrowser.ViewPort} {
		s, err := r.p.DialBrowser(t.Context(), spec.Name, spec.Browser.SessionID, port)
		if err != nil {
			t.Fatalf("dial %d: %v", port, err)
		}

		if _, err := s.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}

		got := make([]byte, 4)
		if _, err := io.ReadFull(s, got); err != nil || string(got) != "ping" {
			t.Errorf("port %d's stream answered %q, %v", port, got, err)
		}

		_ = s.Close()
	}

	if _, err := r.p.DialBrowser(t.Context(), spec.Name, spec.Browser.SessionID, 22); err == nil {
		t.Error("a port that is no engine's was dialled")
	}

	if _, err := r.p.DialBrowser(t.Context(), spec.Name, strings.Repeat("c", 32), guestbrowser.ControlPort); err == nil {
		t.Error("another session's stream was dialled")
	}
}

// A JOB IS REFUSED: this backend runs browser sessions alone.
func TestALambdaMicroVMProviderRunsNoJob(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	if _, err := r.p.Launch(t.Context(), provider.Spec{Name: "billet-lease", Workload: provider.WorkloadJob}); err == nil {
		t.Error("a job was launched")
	}

	if err := r.p.Accepts(provider.TrustUnknown); err == nil {
		t.Error("work of unknown trust was accepted")
	}
}

// A DESTROY WHOSE MICROVM NEVER SAYS TERMINATED IS NOT STOPPED: its record stays, and it is asked
// again; nothing short of AWS's TERMINATED settles it.
func TestADestroyWithoutTerminatedKeepsItsRecord(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-stuck", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	r.l.stuck = true

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	if td, err := r.p.Destroy(ctx, spec.Name); err == nil || td != provider.TeardownRequested {
		t.Fatalf("a destroy whose MicroVM stayed TERMINATING: %v, %v; want requested", td, err)
	}

	if !hasRecord(t, r.p, spec.Name) {
		t.Error("a destroy without TERMINATED removed its record")
	}
}

// THE KEEPER ASKS NOTHING OF A GATEWAY THAT HOLDS EVERY SESSION.
func TestTheKeeperAsksNothingOfAGatewayThatHoldsEverySession(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	if _, err := r.launch(t, browserSpec(t, "billet-ws-held", nil)); err != nil {
		t.Fatal(err)
	}

	r.order = nil

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	if len(r.order) != 0 {
		t.Errorf("the keeper asked %v of a gateway holding every session", r.order)
	}
}

// A LAUNCH OVER ANOTHER SESSION'S RECORD IS REFUSED: a name's run is one session's.
func TestALaunchOverAnotherSessionsRecordIsRefused(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-mine", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	other := spec
	other.Browser = &provider.BrowserSpec{SessionID: strings.Repeat("d", 32)}
	other.Workspace = &provider.WorkspaceSpec{WorkspaceID: other.Browser.SessionID}

	if _, err := r.launch(t, other); err == nil || !strings.Contains(err.Error(), "another session's") {
		t.Errorf("a launch over another session's record: %v, want refused", err)
	}
}

func mustRecord(t *testing.T, p *Provider, name string) *record {
	t.Helper()

	r, found, err := p.rs.get(name)
	if err != nil || !found {
		t.Fatalf("%s's record: %v, %v", name, found, err)
	}

	return r
}

func hasRecord(t *testing.T, p *Provider, name string) bool {
	t.Helper()

	_, found, err := p.rs.get(name)
	if err != nil {
		t.Fatal(err)
	}

	return found
}

func mustDigest(t *testing.T, r *record) browsergateway.Digest {
	t.Helper()

	d, err := digestOf(r)
	if err != nil {
		t.Fatal(err)
	}

	return d
}
