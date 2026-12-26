package lambdamicrovm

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
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/egressprobe"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/guestmicrovm"
	"github.com/billet-dev/billet/internal/microvmbridge"
	"github.com/billet-dev/billet/internal/microvmegress"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/relay/mux"
)

const testImage = "arn:aws:lambda:us-west-2:111122223333:microvm-image:browser"

// testGolden is the plane's name for the golden, and testEvidence what its capture recorded: the
// image and version a launch runs are the evidence's disk, never the golden's name.
const testGolden = "golden-0123"

var testEvidence = provider.SnapshotEvidence{Disk: testImage + "@1.0", Fingerprint: Fingerprint}

// A RUN NAMES ONLY A GOLDEN OF THIS BACKEND'S FINGERPRINT.
func TestARunNamesOnlyAGoldenOfThisBackend(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	other := testEvidence
	other.Fingerprint = "firecracker/x86_64"

	if _, err := r.p.LaunchBrowser(t.Context(), browserSpec(t, "billet-ws-other", nil), testGolden, other); err == nil {
		t.Error("a golden of another backend was run")
	}

	if len(r.order) != 0 {
		t.Errorf("a golden of another backend asked %v", r.order)
	}
}

// fakeLambda is Lambda as measured on 2026-12-12: a token names its MicroVM for good, its
// replayed answer the first one; a token in flight answers ErrConflict; another request's
// parameters under a token answer ErrValidation. Each MicroVM it makes serves a real bridge.
type fakeLambda struct {
	// guestLog is what a MicroVM run since it was set answers on its log stream, and holdLog makes
	// its log stream answer nothing and never end.
	guestLog []byte
	holdLog  chan struct{}
	// connector, when set, is every read of the connector; versions each version's own read;
	// latest the version an unqualified read names (3 unless set); connectorErr its refusal.
	connector    *awsmicrovm.Connector
	versions     map[string]awsmicrovm.Connector
	latest       int64
	connectorErr error
	t            *testing.T
	mu           sync.Mutex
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
	// images is its image calls', when a test builds one; listErr fails a listing of MicroVMs.
	images  *fakeImages
	listErr error
	// stuck keeps a terminated MicroVM TERMINATING, never TERMINATED; terminateErr fails the next
	// terminate.
	stuck        bool
	terminateErr error
	// invalid refuses every run as never sent; conflicts answers a new token's first runs
	// ErrConflict, its MicroVM still being made; terminating, when set, is closed once a terminate
	// is asked, and the terminate waits for release.
	invalid   bool
	conflicts int
	// getErrFor answers Get of one MicroVM with an error; onGet is called before a Get is answered.
	getErrFor   map[string]error
	onGet       func(id string)
	terminating chan struct{}
	release     chan struct{}
}

type fakeVM struct {
	state    awsmicrovm.State
	srv      *httptest.Server
	payload  guestmicrovm.RunPayload
	granted  chan microvmegress.Grant
	grants   int
	runAfter int
}

// GetConnector answers the deployment's connector as the proof admits it, or what a test set.
func (l *fakeLambda) GetConnector(_ context.Context, arn string) (awsmicrovm.Connector, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.connectorErr != nil {
		return awsmicrovm.Connector{}, l.connectorErr
	}

	if l.connector != nil {
		return *l.connector, nil
	}

	if c, ok := l.versions[arn]; ok {
		return c, nil
	}

	latest := l.latest
	if latest == 0 {
		latest = 3
	}

	base, version := arn, strconv.FormatInt(latest, 10)
	if b, v, ok := strings.Cut(strings.TrimPrefix(arn, testConnector), ":"); ok && b == "" {
		base, version = testConnector, v
	}

	n, err := strconv.ParseInt(version, 10, 64)
	if err != nil {
		return awsmicrovm.Connector{}, awsmicrovm.ErrBadAnswer
	}

	return awsmicrovm.Connector{ARN: base, Version: n, VersionARN: base + ":" + version,
		State: awsmicrovm.ConnectorActive, Protocol: "IPv4", Subnets: []string{"subnet-a", "subnet-b"},
		Groups: []string{"sg-a"}}, nil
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

	if l.invalid {
		return awsmicrovm.MicroVM{}, fmt.Errorf("%w: refused", awsmicrovm.ErrInvalidRun)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if id, ok := l.byToken[in.ClientToken]; ok {
		if l.conflicts > 0 {
			l.conflicts--

			return awsmicrovm.MicroVM{}, awsmicrovm.ErrConflict
		}

		prev := l.inputs[in.ClientToken]
		if prev.Image != in.Image || prev.ImageVersion != in.ImageVersion || prev.MaximumDuration != in.MaximumDuration ||
			prev.Payload.Reveal() != in.Payload.Reveal() || strings.Join(prev.Ingress, ",") != strings.Join(in.Ingress, ",") ||
			strings.Join(prev.Egress, ",") != strings.Join(in.Egress, ",") {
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
	guestLog, holdLog := l.guestLog, l.holdLog
	bridge := microvmbridge.NewBridge(digest, func(_ context.Context, s microvmbridge.Stream) (io.ReadWriteCloser, error) {
		ours, theirs := net.Pipe()

		go func() {
			defer ours.Close()

			// THE AGENT'S LOG, written whole and ended, as the real one answers it.
			if s == microvmbridge.StreamLog {
				if holdLog != nil {
					holdLog <- struct{}{}

					_, _ = io.Copy(io.Discard, ours) //nolint:errcheck // until the node lets go

					return
				}

				if _, err := ours.Write(guestLog); err != nil {
					return
				}

				return
			}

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
	if l.onGet != nil {
		l.onGet(id)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.getErr != nil {
		return awsmicrovm.MicroVM{}, l.getErr
	}

	if err := l.getErrFor[id]; err != nil {
		return awsmicrovm.MicroVM{}, err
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
	if l.terminating != nil {
		close(l.terminating)

		// BOUNDED, so a keeper that blocks on the name this terminate holds fails its test rather than
		// hanging it.
		select {
		case <-l.release:
		case <-time.After(30 * time.Second):
			return errors.New("the fake's terminate was never let go")
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if err := l.terminateErr; err != nil {
		l.terminateErr = nil

		return err
	}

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
	// forgets counts every forget asked, answered or not.
	forgets  int
	order    *[]string
	identity [32]byte
	// probes is each probe the gateway was asked to present, as "url probe", probeErr what it
	// answers, and probeBlock whether it answers only once its context ends (or the test's own
	// guard passes), probeLeft how long that context had when it was asked.
	probes     []string
	probeErr   error
	probeBlock bool
	probeLeft  time.Duration
	// onRegister, if set, runs at each registration, outside the gateway's lock.
	onRegister func()
}

func (g *fakeGateway) Probe(ctx context.Context, url string, probe *egressprobe.Secret) error {
	g.mu.Lock()
	g.probes = append(g.probes, url+" "+probe.Reveal())
	*g.order = append(*g.order, "probe")

	g.probeLeft = -1
	if d, ok := ctx.Deadline(); ok {
		g.probeLeft = time.Until(d)
	}

	block, err := g.probeBlock, g.probeErr
	g.mu.Unlock()

	if block {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * provider.EgressProbeWithin):
			return errors.New("the probe's context never ended")
		}
	}

	return err
}

func (g *fakeGateway) Register(_ context.Context, d browsergateway.Digest, hosts []string) error {
	g.mu.Lock()
	g.held[d] = hosts
	*g.order = append(*g.order, "register")
	hook := g.onRegister
	g.mu.Unlock()

	if hook != nil {
		hook()
	}

	return nil
}

func (g *fakeGateway) Forget(_ context.Context, d browsergateway.Digest) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.forgets++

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
	// logs is what the provider logged.
	logs *lockedLog
}

// lockedLog is a log a provider writes from its own goroutines and a test reads.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.String()
}

func newRig(t *testing.T) *rig {
	t.Helper()

	return newRigGateway(t, nil)
}

// newRigGateway is newRig whose node reaches gw, or the rig's fake gateway when gw is nil.
func newRigGateway(t *testing.T, gw Gateway) *rig {
	t.Helper()

	r := &rig{logs: &lockedLog{}}
	r.l = newFakeLambda(t, &r.order)
	r.g = &fakeGateway{held: map[browsergateway.Digest][]string{}, order: &r.order, identity: sha256.Sum256([]byte("gw"))}

	if gw == nil {
		gw = r.g
	}

	p, err := New(Config{
		StateDir: t.TempDir(), Region: "us-west-2", Ingress: []string{"ingress"}, Egress: []string{testConnector},
		Network:        newFakeNetwork(),
		MaxDuration:    time.Hour,
		GatewayAddress: netip.MustParseAddrPort("203.0.113.10:3128"), Lambda: r.l, Gateway: gw,
		Account: func(context.Context) (string, error) { return "111122223333", nil },
		Dial: func(ctx context.Context, url string, _ awsmicrovm.Token, class microvmbridge.Class,
			secret [microvmbridge.SecretSize]byte,
		) (*mux.Session, error) {
			host := strings.TrimSuffix(strings.TrimPrefix(url, "wss://"), microvmbridge.Path)

			var client = r.l.clientFor(host)

			return microvmbridge.Dial(ctx, url, nil, client, class, secret, microvmbridge.Options{})
		},
		Log: slog.New(slog.NewTextHandler(r.logs, nil)),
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

// launchStepNames names inst's launch's steps, in their order.
func launchStepNames(inst *provider.Instance) string {
	if inst == nil {
		return ""
	}

	names := make([]string, 0, len(inst.LaunchSteps))
	for _, s := range inst.LaunchSteps {
		names = append(names, s.Name)
	}

	return strings.Join(names, " ")
}

func (r *rig) launch(t *testing.T, spec provider.Spec) (*provider.Instance, error) {
	t.Helper()

	return r.p.LaunchBrowser(t.Context(), spec, testGolden, testEvidence)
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

	// EACH OF ITS STEPS IS SAID, in their order, and a launch asked again says no run's.
	if got := launchStepNames(inst); got != "egress_probe connector run running bridge grant register" {
		t.Errorf("the launch said the steps %q", got)
	}

	if again, err := r.launch(t, spec); err != nil ||
		launchStepNames(again) != "egress_probe running bridge grant register" || !again.Reused || inst.Reused {
		t.Errorf("the launch asked again said %+v, %v", again, err)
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

// A RUN RECORDED AND NOT KNOWN TO BE SENT IS ASKED AGAIN AS A STEP OF ITS OWN, and is no reused guest.
func TestARunAskedAgainIsAStepOfItsOwn(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-unsent", nil)

	unsent, err := r.p.newRecord(spec, testImage, "1.0", testConnector+":3")
	if err != nil {
		t.Fatal(err)
	}

	if err := r.p.rs.put(unsent); err != nil {
		t.Fatal(err)
	}

	inst, err := r.launch(t, spec)
	if err != nil {
		t.Fatal(err)
	}

	if got := launchStepNames(inst); got != "egress_probe replay running bridge grant register" || inst.Reused {
		t.Errorf("the launch said the steps %q, reused %v", got, inst.Reused)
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

	inst, err := r.launch(t, spec)
	if err != nil {
		t.Fatalf("a launch after its run ended: %v", err)
	}

	if got := launchStepNames(inst); got != "egress_probe settle connector run running bridge grant register" ||
		inst.Reused {
		t.Errorf("a launch after its run ended said the steps %q, reused %v", got, inst.Reused)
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

	unsent, err := r.p.newRecord(spec, testImage, "1.0", testConnector+":3")
	if err != nil || r.p.rs.put(unsent) != nil {
		t.Fatal(err)
	}

	if inst, found, err := r.p.Find(t.Context(), spec.Name); !found || err != nil || inst.Running {
		t.Fatalf("a run with no MicroVM answered: %+v %v %v, want there and not running", inst, found, err)
	}

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	r.l.getErr = awsmicrovm.ErrThrottled

	if _, found, err := r.p.Find(t.Context(), spec.Name); err == nil {
		t.Fatalf("a read AWS throttled answered %v, want an error, never absent", found)
	}

	if list, err := r.p.List(t.Context()); err == nil {
		t.Fatalf("a read AWS throttled listed %v, want an error", list)
	}

	// NOT FOUND IS COULD-NOT-TELL AS PRESENCE, never an error that holds a node's whole inventory.
	r.l.getErr = awsmicrovm.ErrNotFound

	if inst, found, err := r.p.Find(t.Context(), spec.Name); err != nil || !found || inst.Running || inst.Ended {
		t.Fatalf("AWS's not found: %+v %v %v, want there, not running and not proved ended", inst, found, err)
	}

	if list, err := r.p.List(t.Context()); err != nil || len(list) != 1 {
		t.Fatalf("a listing with AWS's not found: %v %v, want it there", list, err)
	}

	r.l.getErr = nil
	rec := mustRecord(t, r.p, spec.Name)
	r.l.vms[rec.ID].state = awsmicrovm.StateTerminated

	// ENDED ON ITS OWN, IT IS THERE, ENDED AND TERMINAL, UNTIL A DESTROY SETTLES IT: the node's
	// destroy of an ended instance is what forgets it at the gateway and removes its record.
	inst, found, err := r.p.Find(t.Context(), spec.Name)
	if err != nil || !found || inst.Running || !inst.Ended || !inst.Terminal {
		t.Fatalf("a TERMINATED run: %+v %v %v, want there, ended and terminal", inst, found, err)
	}

	// AND ONCE SEEN, NEVER READ AGAIN: AWS's answer for an old MicroVM is not had for good.
	r.l.getErr = awsmicrovm.ErrNotFound

	if inst, found, err := r.p.Find(t.Context(), spec.Name); err != nil || !found || !inst.Ended {
		t.Fatalf("a run seen TERMINATED, read again: %+v %v %v", inst, found, err)
	}

	r.order = nil

	if td, err := r.p.Destroy(t.Context(), spec.Name); err != nil || td != provider.TeardownStopped {
		t.Fatalf("the destroy of an ended run: %v %v", td, err)
	}

	if got := strings.Join(r.order, " "); got != "forget" {
		t.Errorf("the destroy of an ended run asked %q, want the gateway's forget alone", got)
	}

	if _, found, err := r.p.Find(t.Context(), spec.Name); found || err != nil {
		t.Errorf("a settled run: %v %v, want absent", found, err)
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

	rec, err := r.p.newRecord(spec, testImage, "1.0", testConnector+":3")
	if err != nil || r.p.rs.put(rec) != nil {
		t.Fatal(err)
	}

	if td, err := r.p.Destroy(t.Context(), spec.Name); err != nil || td != provider.TeardownStopped {
		t.Fatalf("destroy: %v, %v", td, err)
	}

	// NEVER REGISTERED, IT HAS NOTHING AT THE GATEWAY TO FORGET: its token asked, its MicroVM ended.
	if r.l.runs != 1 || strings.Join(r.order, " ") != "run terminate" {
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

	pending, err := r.p.newRecord(browserSpec(t, "billet-ws-pending", nil), testImage, "1.0", testConnector+":3")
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

		// A NET.CONN TAKING A DEADLINE, which the node's engine calls refuse to run without.
		if c, ok := s.(net.Conn); !ok || c.SetDeadline(time.Now().Add(time.Minute)) != nil {
			t.Errorf("port %d's stream takes no deadline", port)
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

// A NODE'S NEXT PROCESS ADOPTS A SESSION ITS LAST ONE LEFT RUNNING (#2255): a restart, drained or
// not, leaves a session's MicroVM running, and a provider made anew over the same state lists it
// running, reaches its engine on a bridge it dials again from the run's record, and settles it on
// TERMINATED.
func TestANodesNextProcessAdoptsASessionItsLastLeftRunning(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-adopted", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	// THE LAST PROCESS EXITS: its bridge connections end with it, and nothing of its MicroVM does.
	r.p.dropConns(spec.Name)

	next, err := New(r.p.cfg)
	if err != nil {
		t.Fatalf("the next process: %v", err)
	}

	t.Cleanup(func() { next.dropConns(spec.Name) })

	insts, err := next.List(t.Context())
	if err != nil || len(insts) != 1 || insts[0].Name != spec.Name || !insts[0].Running {
		t.Fatalf("the next process listed %+v, %v; want the session it adopts running", insts, err)
	}

	s, err := next.DialBrowser(t.Context(), spec.Name, spec.Browser.SessionID, guestbrowser.ControlPort)
	if err != nil {
		t.Fatalf("the next process could not reach the adopted session's engine: %v", err)
	}

	if _, err := s.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}

	got := make([]byte, 4)
	if _, err := io.ReadFull(s, got); err != nil || string(got) != "ping" {
		t.Errorf("the adopted session's engine answered %q, %v", got, err)
	}

	_ = s.Close()

	if td, err := next.Destroy(t.Context(), spec.Name); err != nil || td != provider.TeardownStopped {
		t.Errorf("the next process settled the adopted session: %v, %v; want stopped", td, err)
	}

	if _, found, err := next.rs.get(spec.Name); err != nil || found {
		t.Errorf("the adopted session's record after its settle: found %v, %v; want gone", found, err)
	}
}

// A SESSION'S GUEST LOG IS READ WHOLE ON ITS OWN BRIDGE, and one longer than its bound refused.
func TestASessionsGuestLogIsReadWholeAndBounded(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	want := []byte("level=WARN msg=\"the forwarder could not reach the gateway\" why=refused\n")
	r.l.mu.Lock()
	r.l.guestLog = want
	r.l.mu.Unlock()

	spec := browserSpec(t, "billet-ws-log", nil)
	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	if got, err := r.p.GuestLog(ctx, spec.Name, spec.Browser.SessionID); err != nil || !bytes.Equal(got, want) {
		t.Errorf("the guest's log: %q, %v; want %q", got, err, want)
	}

	if _, err := r.p.GuestLog(ctx, spec.Name, strings.Repeat("c", 32)); err == nil {
		t.Error("another session's log was read")
	}

	r.l.mu.Lock()
	r.l.guestLog = bytes.Repeat([]byte("x"), microvmbridge.MaxLog+1)
	r.l.mu.Unlock()

	long := browserSpec(t, "billet-ws-log-long", nil)
	if _, err := r.launch(t, long); err != nil {
		t.Fatal(err)
	}

	if got, err := r.p.GuestLog(ctx, long.Name, long.Browser.SessionID); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Errorf("a log past its bound: %d bytes, %v; want it refused", len(got), err)
	}
}

// A GUEST LOG'S READ ENDS WITH ITS CONTEXT, deadline or none, and as an error, never a short log.
func TestAGuestLogsReadEndsWithItsContext(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	held := make(chan struct{}, 1)

	r.l.mu.Lock()
	r.l.holdLog = held
	r.l.mu.Unlock()

	spec := browserSpec(t, "billet-ws-log-held", nil)
	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())

	done := make(chan error, 1)

	go func() {
		_, err := r.p.GuestLog(ctx, spec.Name, spec.Browser.SessionID)
		done <- err
	}()

	// ENDED ONLY ONCE THE STREAM IS OPEN AND HELD, so it is the read the context ends.
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("the read ended before its stream was held: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the log stream was never opened")
	}

	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Error("a read its context ended answered a log")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a read outlived its context")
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

// A RUN REFUSED BEFORE IT WAS SENT NEVER WAS: its record goes, and nothing is there.
func TestARunRefusedBeforeItWasSentLeavesNoRecord(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	r.l.invalid = true
	spec := browserSpec(t, "billet-ws-invalid", nil)

	if _, err := r.launch(t, spec); !errors.Is(err, awsmicrovm.ErrInvalidRun) {
		t.Fatalf("a run refused before it was sent: %v", err)
	}

	if hasRecord(t, r.p, spec.Name) {
		t.Error("a run never sent left its record")
	}
}

// A RUN STILL BEING MADE IS ASKED AGAIN, and its one MicroVM is the session's.
func TestARunStillBeingMadeIsAskedAgain(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	r.l.loseAnswers, r.l.conflicts = 1, 1

	if _, err := r.launch(t, browserSpec(t, "billet-ws-conflict", nil)); err != nil {
		t.Fatalf("a launch whose replay met a run still being made: %v", err)
	}

	if r.l.runs != 1 {
		t.Errorf("%d MicroVMs made, want one", r.l.runs)
	}
}

// THE KEEPER NEVER REGISTERS WHAT A DESTROY HAS FORGOTTEN: a tick while a destroy terminates waits
// for its name, and finds no record to register.
func TestTheKeeperNeverRegistersWhatADestroyForgot(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-race", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	d := mustDigest(t, mustRecord(t, r.p, spec.Name))
	r.l.terminating, r.l.release = make(chan struct{}), make(chan struct{})

	// EVERY REGISTRATION FROM HERE ON IS COUNTED: a later pass forgetting one would hide it.
	var registered atomic.Int32

	r.g.mu.Lock()
	r.g.onRegister = func() { registered.Add(1) }
	r.g.mu.Unlock()

	destroyed := make(chan error, 1)

	go func() {
		_, err := r.p.Destroy(context.WithoutCancel(t.Context()), spec.Name)
		destroyed <- err
	}()

	var once sync.Once

	release := func() { once.Do(func() { close(r.l.release) }) }

	t.Cleanup(func() {
		release()
		<-destroyed
	})

	// TERMINATING, or a destroy that ended before it, put back for the cleanup's read.
	select {
	case <-r.l.terminating:
	case err := <-destroyed:
		destroyed <- err
		t.Fatalf("the destroy ended before it terminated: %v", err)
	}

	// FORGOTTEN, AND STILL TERMINATING: the keeper's tick now leaves the name to its next pass.
	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	r.g.mu.Lock()
	_, held := r.g.held[d]
	r.g.mu.Unlock()

	if held || registered.Load() != 0 {
		t.Errorf("the keeper registered a session its destroy forgot, while it terminated: held %v, %d registrations",
			held, registered.Load())
	}

	release()

	// PUT BACK for the cleanup's read, whatever it answered.
	err := <-destroyed
	destroyed <- nil

	if err != nil {
		t.Fatal(err)
	}

	// AND ITS NEXT PASS FINDS NO RECORD TO REGISTER.
	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	if n := registered.Load(); n != 0 {
		t.Errorf("the keeper registered %d times after the destroy forgot the session", n)
	}
}

// A BRIDGE'S DIAL IS BOUNDED BY ITS CALLER: an endpoint that never answers holds a launch no longer
// than its context, and the launch says so.
func TestABridgesDialIsBoundedByItsCaller(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	var entered atomic.Bool

	r.p.cfg.Dial = func(ctx context.Context, _ string, _ awsmicrovm.Token, _ microvmbridge.Class,
		_ [microvmbridge.SecretSize]byte,
	) (*mux.Session, error) {
		entered.Store(true)
		<-ctx.Done()

		return nil, ctx.Err()
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)

	go func() {
		_, err := r.p.LaunchBrowser(ctx, browserSpec(t, "billet-ws-hang", nil), testGolden, testEvidence)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) || !entered.Load() {
			t.Errorf("a launch whose bridge never answered: %v (dialled %v), want its deadline", err, entered.Load())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a launch whose bridge never answered outlived its context")
	}
}

// A CONNECTION OUTLIVES THE CALL THAT OPENED IT: the launch's context ends, and its session's
// streams are still opened on the connection it dialled.
func TestAConnectionOutlivesTheCallThatOpenedIt(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-outlive", nil)

	var dials atomic.Int32

	dial := r.p.cfg.Dial
	r.p.cfg.Dial = func(ctx context.Context, url string, tok awsmicrovm.Token, class microvmbridge.Class,
		secret [microvmbridge.SecretSize]byte,
	) (*mux.Session, error) {
		dials.Add(1)

		return dial(ctx, url, tok, class, secret)
	}

	ctx, cancel := context.WithCancel(t.Context())

	if _, err := r.p.LaunchBrowser(ctx, spec, testGolden, testEvidence); err != nil {
		t.Fatal(err)
	}

	cancel()

	// THE LAUNCH'S OWN CONNECTION, never a second dial: a stream opened on it after its caller's end.
	defer func() {
		if n := dials.Load(); n != 1 {
			t.Errorf("%d connections dialled, want the launch's one", n)
		}
	}()

	s, err := r.p.DialBrowser(t.Context(), spec.Name, spec.Browser.SessionID, guestbrowser.ControlPort)
	if err != nil {
		t.Fatalf("a dial after the launch's context ended: %v", err)
	}

	defer s.Close()

	if _, err := s.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}

	got := make([]byte, 4)
	if _, err := io.ReadFull(s, got); err != nil || string(got) != "ping" {
		t.Errorf("a stream on the launch's connection answered %q, %v", got, err)
	}
}

// THE KEEPER NEVER REGISTERS A SESSION WHOSE RUN ENDED: its release is what is owed, not its egress.
func TestTheKeeperNeverRegistersAnEndedSession(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-gone", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	rec := mustRecord(t, r.p, spec.Name)
	r.l.vms[rec.ID].state = awsmicrovm.StateTerminated

	if _, _, err := r.p.Find(t.Context(), spec.Name); err != nil {
		t.Fatal(err)
	}

	r.g.held = map[browsergateway.Digest][]string{}
	r.order = nil

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	if len(r.order) != 0 {
		t.Errorf("the keeper asked %v for a session whose run ended", r.order)
	}
}

// TWO DIALS OF A CLASS AT ONCE SHARE ONE CONNECTION: a live view opens its view and its input
// together, and a second connection would end the first's streams at the bridge.
func TestTwoDialsOfAClassAtOnceShareOneConnection(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-pair", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	// A SLOW DIAL, so two meet, and counted.
	var dials atomic.Int32

	dial := r.p.cfg.Dial
	r.p.cfg.Dial = func(ctx context.Context, url string, tok awsmicrovm.Token, class microvmbridge.Class,
		secret [microvmbridge.SecretSize]byte,
	) (*mux.Session, error) {
		dials.Add(1)

		if err := sleepCtx(ctx, 300*time.Millisecond); err != nil {
			return nil, err
		}

		return dial(ctx, url, tok, class, secret)
	}

	r.p.dropConns(spec.Name)

	var wg sync.WaitGroup

	streams := make([]io.ReadWriteCloser, 2)
	errs := make([]error, 2)

	for i, port := range []int{guestbrowser.ViewPort, guestbrowser.InputPort} {
		wg.Go(func() { streams[i], errs[i] = r.p.DialBrowser(t.Context(), spec.Name, spec.Browser.SessionID, port) })
	}

	wg.Wait()

	if n := dials.Load(); n != 1 {
		t.Errorf("two dials of a class at once dialled %d connections, want one", n)
	}

	for i := range streams {
		if errs[i] != nil {
			t.Fatalf("dial %d: %v", i, errs[i])
		}
	}

	t.Cleanup(func() {
		for _, s := range streams {
			_ = s.Close()
		}
	})

	for i, s := range streams {
		if _, err := s.Write([]byte("ping")); err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}

		got := make([]byte, 4)
		if _, err := io.ReadFull(s, got); err != nil || string(got) != "ping" {
			t.Errorf("stream %d, dialled beside another of its class, answered %q, %v", i, got, err)
		}
	}
}

// A SESSION GRANTED IS FORGOTTEN BY ITS DESTROY WHATEVER ITS RECORD SAYS OF ITS REGISTRATION: a
// crash between the gateway's registration and the record's leaves the gateway holding it.
func TestAGrantedSessionIsForgottenWhateverItsRecordSaysOfItsRegistration(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-crash", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	rec := mustRecord(t, r.p, spec.Name)
	rec.Registered = false

	if err := r.p.rs.put(rec); err != nil {
		t.Fatal(err)
	}

	r.order = nil

	if td, err := r.p.Destroy(t.Context(), spec.Name); err != nil || td != provider.TeardownStopped {
		t.Fatalf("destroy: %v %v", td, err)
	}

	if got := strings.Join(r.order, " "); got != "forget terminate" {
		t.Errorf("the destroy of a granted session its record says was not registered asked %q", got)
	}
}

// A RELAUNCH OVER A RUN SEEN ENDED READS NOTHING OF ITS OLD MICROVM: it is settled from its record,
// and a new run follows.
func TestARelaunchOverARunSeenEndedSettlesItFromItsRecord(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-old", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	old := mustRecord(t, r.p, spec.Name)
	r.l.vms[old.ID].state = awsmicrovm.StateTerminated

	if _, _, err := r.p.Find(t.Context(), spec.Name); err != nil {
		t.Fatal(err)
	}

	// AWS NO LONGER ANSWERS FOR THE OLD ONE.
	r.l.getErrFor = map[string]error{old.ID: awsmicrovm.ErrNotFound}

	if _, err := r.launch(t, spec); err != nil {
		t.Fatalf("a relaunch over a run seen ended: %v", err)
	}

	if now := mustRecord(t, r.p, spec.Name); now.ID == old.ID || now.Token == old.Token {
		t.Errorf("the relaunch kept the old run: %s %s", now.ID, now.Token)
	}
}

// A RUN FOUND ENDED IS ANSWERED BY THE RECORD AS READ AGAIN: a relaunch that replaced it between the
// read and the mark is the run Find answers for, not the one that ended.
func TestARunFoundEndedIsAnsweredByItsRecordReadAgain(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-swap", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	old := mustRecord(t, r.p, spec.Name)
	r.l.vms[old.ID].state = awsmicrovm.StateTerminated

	// A RELAUNCH HOLDS THE NAME AND REPLACES THE RECORD while Find reads the old MicroVM.
	var unlock func()

	defer func() {
		if unlock != nil {
			unlock()
		}
	}()

	r.l.onGet = func(id string) {
		if id != old.ID {
			return
		}

		r.l.onGet = nil
		unlock = r.p.lock(spec.Name)

		fresh, err := r.p.newRecord(spec, testImage, "1.0", testConnector+":3")
		if err != nil {
			t.Error(err)

			return
		}

		fresh.ID = "microvm-ffffffff-0000-0000-0000-000000000000"

		if err := r.p.rs.put(fresh); err != nil {
			t.Error(err)
		}
	}

	inst, found, err := r.p.Find(t.Context(), spec.Name)
	if err != nil || !found || inst.Ended {
		t.Errorf("a run replaced while its old MicroVM was read: %+v %v %v, want there and not ended", inst, found, err)
	}
}

// A RELEASE THE GATEWAY WAS TOLD OF STAYS RELEASED: a destroy whose terminate failed after its forget
// keeps its record, which the keeper never registers again and a relaunch finishes releasing.
func TestAReleaseTheGatewayWasToldOfStaysReleased(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-release", []string{"example.com"})

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	d := mustDigest(t, mustRecord(t, r.p, spec.Name))
	r.l.terminateErr = errors.New("terminate refused")

	if td, err := r.p.Destroy(t.Context(), spec.Name); err == nil || td != provider.TeardownRequested {
		t.Fatalf("a destroy whose terminate failed: %v %v", td, err)
	}

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	r.g.mu.Lock()
	_, held := r.g.held[d]
	r.g.mu.Unlock()

	if held {
		t.Fatal("the keeper registered again a session whose release the gateway was told of")
	}

	// A LATE REGISTRATION, a cancelled launch's landing after the release's forget, is forgotten by
	// the keeper while the release stands, its MicroVM not yet proved ended.
	forgets := func() int {
		r.g.mu.Lock()
		defer r.g.mu.Unlock()

		return r.g.forgets
	}

	r.g.mu.Lock()
	r.g.held[d] = []string{"example.com"}
	r.g.mu.Unlock()

	before := forgets()

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	r.g.mu.Lock()
	_, held = r.g.held[d]
	r.g.mu.Unlock()

	if held {
		t.Fatal("the keeper left a releasing session's late registration held")
	}

	// ONE FORGET A PASS, its record and the released set naming it both; and one asked whatever its
	// answer, a failed one asked again at the next pass.
	if n := forgets() - before; n != 1 {
		t.Errorf("a pass asked %d forgets of one released session, want 1", n)
	}

	r.g.mu.Lock()
	r.g.held[d] = []string{"example.com"}
	r.g.forgetErr = errors.New("the gateway did not answer")
	r.g.mu.Unlock()

	before = forgets()

	if err := r.p.keepOnce(t.Context()); err == nil {
		t.Error("a pass whose forget failed answered no error")
	}

	if n := forgets() - before; n != 1 {
		t.Errorf("a pass whose forget failed asked %d forgets, want 1", n)
	}

	r.g.mu.Lock()
	r.g.forgetErr = nil
	r.g.mu.Unlock()

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	r.g.mu.Lock()
	_, held = r.g.held[d]
	r.g.mu.Unlock()

	if held {
		t.Fatal("the next pass did not forget what a failed one could not")
	}

	// A LAUNCH ASKED OF ITS NAME FINISHES THE RELEASE, and is a new run of a new token.
	old := mustRecord(t, r.p, spec.Name)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatalf("a launch over a release under way: %v", err)
	}

	if now := mustRecord(t, r.p, spec.Name); now.Token == old.Token || now.Releasing {
		t.Errorf("a launch over a release under way handed back the released run: %+v", now)
	}

	if st := r.l.vms[old.ID].state; st != awsmicrovm.StateTerminated {
		t.Errorf("the released run's MicroVM is %s, want it ended before the new run", st)
	}
}

// AWS'S NOT FOUND IS SAID ONCE A RUN, never at every listing.
func TestAnUnansweredRunIsSaidOnce(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	var warns atomic.Int32

	r.p.cfg.Log = slog.New(countingHandler{n: &warns})
	spec := browserSpec(t, "billet-ws-quiet", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	r.l.getErr = awsmicrovm.ErrNotFound

	for range 3 {
		if _, err := r.p.List(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	if n := warns.Load(); n != 1 {
		t.Errorf("an unanswered run was said %d times over three listings, want once", n)
	}
}

// countingHandler counts the warnings it is given.
type countingHandler struct{ n *atomic.Int32 }

func (h countingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h countingHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		h.n.Add(1)
	}

	return nil
}

func (h countingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h countingHandler) WithGroup(string) slog.Handler      { return h }

// A RUN REPLACED WHOLE BETWEEN FIND'S READ AND ITS MARK IS ANSWERED BY THE RECORD READ AGAIN: a
// relaunch that finished and let go of the name before the mark took it is the run answered, and
// its record is never marked ended for the old one's end.
func TestARunReplacedBeforeItsMarkIsNeverMarkedEnded(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-swapped", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	old := mustRecord(t, r.p, spec.Name)
	r.l.vms[old.ID].state = awsmicrovm.StateTerminated

	fresh, err := r.p.newRecord(spec, testImage, "1.0", testConnector+":3")
	if err != nil {
		t.Fatal(err)
	}

	fresh.ID = "microvm-eeeeeeee-0000-0000-0000-000000000000"

	r.l.onGet = func(id string) {
		if id != old.ID {
			return
		}

		r.l.onGet = nil

		if err := r.p.rs.put(fresh); err != nil {
			t.Error(err)
		}
	}

	inst, found, err := r.p.Find(t.Context(), spec.Name)
	if err != nil || !found || inst.Ended {
		t.Errorf("a run replaced before its mark: %+v %v %v, want there and not ended", inst, found, err)
	}

	if now := mustRecord(t, r.p, spec.Name); now.Ended {
		t.Error("the new run's record was marked ended for the old run's end")
	}
}

// A LAUNCH RUNS THE IMAGE ITS GOLDEN'S EVIDENCE NAMES, never one its snapshot's name could be read as:
// the plane names a golden by its own id.
func TestALaunchRunsTheImageItsEvidenceNames(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-evidence", nil)

	if _, err := r.p.LaunchBrowser(t.Context(), spec, testImage+"@1.0", provider.SnapshotEvidence{}); err == nil {
		t.Error("a launch whose evidence names no image ran one its snapshot's name could be read as")
	}

	if _, err := r.p.LaunchBrowser(t.Context(), spec, testGolden, testEvidence); err != nil {
		t.Fatal(err)
	}

	if rec := mustRecord(t, r.p, spec.Name); rec.Image != testImage || rec.ImageVersion != "1.0" {
		t.Errorf("the run is of %s@%s, want the evidence's", rec.Image, rec.ImageVersion)
	}
}

func (l *fakeLambda) CreateImage(ctx context.Context, in awsmicrovm.ImageInput) (awsmicrovm.ImageVersion, error) {
	if l.images == nil {
		return awsmicrovm.ImageVersion{}, errors.New("no image in this test")
	}

	return l.images.CreateImage(ctx, in)
}

func (l *fakeLambda) GetImageVersion(ctx context.Context, image, version string) (awsmicrovm.ImageVersion, error) {
	if l.images == nil {
		return awsmicrovm.ImageVersion{}, awsmicrovm.ErrNotFound
	}

	return l.images.GetImageVersion(ctx, image, version)
}

func (l *fakeLambda) DeleteImage(ctx context.Context, image string) error {
	if l.images == nil {
		return awsmicrovm.ErrNotFound
	}

	return l.images.DeleteImage(ctx, image)
}

// THE STORE IS THE NODE'S ACCOUNT AND REGION, the account asked once answered and held to an
// account's id; could-not-tell is no store.
func TestTheStoreIsTheAccountAndRegion(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	var asked int

	r.p.cfg.Account = func(context.Context) (string, error) {
		asked++

		return "111122223333", nil
	}

	for range 2 {
		if id, err := r.p.StoreID(t.Context()); err != nil || id != "lambda-microvm:111122223333:us-west-2" {
			t.Errorf("the store: %q %v", id, err)
		}
	}

	if asked != 1 {
		t.Errorf("the account was asked %d times, want once", asked)
	}

	for name, answer := range map[string]func(context.Context) (string, error){
		"not an id":      func(context.Context) (string, error) { return "arn:aws:iam::111122223333:root", nil },
		"could not tell": func(context.Context) (string, error) { return "", errors.New("no credentials") },
	} {
		other := newRig(t)
		other.p.cfg.Account = answer

		if id, err := other.p.StoreID(t.Context()); err == nil {
			t.Errorf("an account %s is the store %q", name, id)
		}
	}
}

// A SESSION'S EGRESS IS MEASURED BY ITS GATEWAY BEFORE ITS MICROVM RUNS (#1565): the gateway presents
// the session's probe once, before the run is sent; a probe the gateway could not present leaves
// the launch to go on; and a launch with no probe asks the gateway for none.
func TestASessionsEgressIsProbedByItsGatewayBeforeItsRun(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-probed", nil)
	spec.Browser.EgressProbe = &provider.EgressProbe{URL: "https://edge.example/browser/egress-probe",
		Probe: provider.NewProbeSecret("the-probe")}
	r.g.probeErr = fmt.Errorf("%w: at the gateway", egressprobe.ErrUnreached)

	if inst, err := r.launch(t, spec); err != nil || !inst.Running {
		t.Fatalf("a launch whose probe failed: %+v, %v", inst, err)
	}

	// SAID BY ITS KIND (#2113).
	if logs := r.logs.String(); !strings.Contains(logs, "kind="+egressprobe.KindUnreached) {
		t.Errorf("a probe the gateway could not reach the edge for logged %q, want its kind", logs)
	}

	r.g.mu.Lock()
	probes, order := slices.Clone(r.g.probes), slices.Clone(r.order)
	r.g.mu.Unlock()

	if len(probes) != 1 || probes[0] != "https://edge.example/browser/egress-probe the-probe" {
		t.Errorf("the gateway was asked to present %q", probes)
	}

	probe, run := slices.Index(order, "probe"), slices.Index(order, "run")
	if probe < 0 || run < 0 || probe > run {
		t.Errorf("the order was %q, want the probe before the run", order)
	}

	none := newRig(t)

	if _, err := none.launch(t, browserSpec(t, "billet-ws-none", nil)); err != nil {
		t.Fatal(err)
	}

	if len(none.g.probes) != 0 {
		t.Errorf("a launch with no probe asked the gateway for %q", none.g.probes)
	}
}

// A SESSION'S PROBE HOLDS ITS LAUNCH NO LONGER THAN ITS BOUND (#1565): a gateway that never answers
// is given a context ending within provider.EgressProbeWithin, and the launch goes on once it ends.
func TestASessionsProbeHoldsItsLaunchNoLongerThanItsBound(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	r.g.probeBlock = true

	spec := browserSpec(t, "billet-ws-slow", nil)
	spec.Browser.EgressProbe = &provider.EgressProbe{URL: "https://edge.example/browser/egress-probe",
		Probe: provider.NewProbeSecret("the-probe")}

	if inst, err := r.launch(t, spec); err != nil || !inst.Running {
		t.Fatalf("a launch whose gateway never answered its probe: %+v, %v", inst, err)
	}

	r.g.mu.Lock()
	left := r.g.probeLeft
	r.g.mu.Unlock()

	if left <= 0 || left > provider.EgressProbeWithin {
		t.Errorf("the gateway was asked with %v left, want a deadline within %v", left, provider.EgressProbeWithin)
	}

	if logs := r.logs.String(); !strings.Contains(logs, "did not answer its probe within its bound") {
		t.Errorf("a probe whose bound passed logged %q", logs)
	}
}

// A START WHOSE PROBE HOLDS NO PROBE SAYS SO, AND ASKS ITS GATEWAY NOTHING (#1565).
func TestAStartWhoseProbeHoldsNoProbeSaysSo(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	spec := browserSpec(t, "billet-ws-empty", nil)
	spec.Browser.EgressProbe = &provider.EgressProbe{URL: "https://edge.example/browser/egress-probe"}

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	if logs := r.logs.String(); !strings.Contains(logs, "its start's probe holds no probe") || len(r.g.probes) != 0 {
		t.Errorf("a start with no probe logged %q and asked the gateway %q", logs, r.g.probes)
	}
}

// A LAUNCH THAT ENDS BEFORE ITS PROBE IS ANSWERED SAYS SO, never that its gateway's bound passed
// (#1565): its own context's deadline, shorter than the probe's bound, ends the probe.
func TestALaunchThatEndsBeforeItsProbeIsAnsweredSaysSo(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	r.g.probeBlock = true

	spec := browserSpec(t, "billet-ws-ended", nil)
	spec.Browser.EgressProbe = &provider.EgressProbe{URL: "https://edge.example/browser/egress-probe",
		Probe: provider.NewProbeSecret("the-probe")}

	ctx, cancel := context.WithTimeout(t.Context(), provider.EgressProbeWithin/10)
	defer cancel()

	if err := r.p.probeEgress(ctx, spec); err != nil {
		t.Errorf("a probe that is not strict, its launch ended, answered %v", err)
	}

	if logs := r.logs.String(); !strings.Contains(logs, "launch ended before its egress probe was answered") ||
		strings.Contains(logs, "within its bound") {
		t.Errorf("a launch that ended before its probe logged %q", logs)
	}
}

// A STRICT SESSION'S LAUNCH IS REFUSED BEFORE ANY RUN IS SENT UNLESS ITS GATEWAY'S PROBE WAS RECORDED
// MATCHING ITS PIN (#1565): the edge's mismatch, a gateway that could not present it and a start with
// none to present each refuse it in billet's closed words and send no run; a launch its caller ended
// answers that end; one recorded matching runs.
func TestAStrictSessionsLaunchIsRefusedForItsEgress(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		probeErr error
		noProbe  bool
		want     string
	}{
		"a mismatch":                 {probeErr: egressprobe.ErrMismatch, want: provider.EgressMismatch},
		"a gateway that could not":   {probeErr: errors.New("the gateway did not answer"), want: provider.EgressUnmeasured},
		"refused by the edge":        {probeErr: egressprobe.ErrRefused, want: provider.EgressUnmeasured},
		"none to present":            {noProbe: true, want: provider.EgressUnmeasured},
		"recorded matching, it runs": {},
	} {
		r := newRig(t)
		r.g.probeErr = tc.probeErr

		spec := browserSpec(t, "billet-ws-strict", nil)
		spec.Browser.StrictEgress = true

		if !tc.noProbe {
			spec.Browser.EgressProbe = &provider.EgressProbe{URL: "https://edge.example/browser/egress-probe",
				Probe: provider.NewProbeSecret("the-probe")}
		}

		_, err := r.launch(t, spec)

		r.g.mu.Lock()
		order := slices.Clone(r.order)
		r.g.mu.Unlock()

		if tc.want == "" {
			if err != nil || !slices.Contains(order, "run") {
				t.Errorf("%s: answered %v having done %v; want it run", name, err, order)
			}

			continue
		}

		if refusal, ok := errors.AsType[*provider.EgressRefusal](err); !ok || refusal.Reason != tc.want {
			t.Errorf("%s: answered %v; want refused %s", name, err, tc.want)
		}

		if slices.Contains(order, "run") {
			t.Errorf("%s: a refused strict launch sent its run: %v", name, order)
		}
	}

	// ITS CALLER ENDED: that end, never a refusal.
	r := newRig(t)
	r.g.probeBlock = true

	spec := browserSpec(t, "billet-ws-strict-ended", nil)
	spec.Browser.StrictEgress = true
	spec.Browser.EgressProbe = &provider.EgressProbe{URL: "https://edge.example/browser/egress-probe",
		Probe: provider.NewProbeSecret("the-probe")}

	ctx, cancel := context.WithTimeout(t.Context(), provider.EgressProbeWithin/10)
	defer cancel()

	if err := r.p.probeEgress(ctx, spec); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a strict probe whose launch was ended answered %v; want the launch's own end", err)
	}
}
