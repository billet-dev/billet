// Package lambdamicrovm runs an application's browser sessions, each in an AWS Lambda MicroVM
// of its own (ADR-057): run from its golden's image version, reached through the MicroVM's
// HTTPS endpoint over billet's bridge, and leaving only through the deployment's gateway, at
// which its session is registered once its fork is proved and forgotten when its release is
// asked. It runs no job.
//
// A run is recorded before it is sent (record.go), and settled only on AWS's TERMINATED.
// Lambda answers a client token's run for good (measured 2026-12-12): asked again, it is the
// same MicroVM, its answer the first one's, so a lost answer is asked again with the same
// token, a state is read only with Get, and a run that ended is followed by one of a new token.
package lambdamicrovm

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egressprobe"
	"github.com/billet-dev/billet/internal/guestmicrovm"
	"github.com/billet-dev/billet/internal/microvmbridge"
	"github.com/billet-dev/billet/internal/microvmegress"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/relay/mux"
)

// Lambda is what the provider asks of Lambda MicroVMs; *awsmicrovm.Client is one.
type Lambda interface {
	Run(ctx context.Context, in awsmicrovm.RunInput) (awsmicrovm.MicroVM, error)
	Get(ctx context.Context, id string) (awsmicrovm.MicroVM, error)
	Terminate(ctx context.Context, id string) error
	AuthToken(ctx context.Context, id string, port int, ttl time.Duration) (awsmicrovm.Token, error)
	GetImageVersion(ctx context.Context, image, version string) (awsmicrovm.ImageVersion, error)
	DeleteImage(ctx context.Context, image string) error
	ListImages(ctx context.Context, prefix string) ([]awsmicrovm.Image, error)
	GetImage(ctx context.Context, image string) (awsmicrovm.Image, error)
	List(ctx context.Context, image, version string) ([]awsmicrovm.MicroVM, error)
	GetConnector(ctx context.Context, arn string) (awsmicrovm.Connector, error)
}

// Gateway is the node's end of the gateway's control channel; *browsergateway.Control is one.
type Gateway interface {
	Register(ctx context.Context, d browsergateway.Digest, hosts []string) error
	Forget(ctx context.Context, d browsergateway.Digest) error
	Registered(ctx context.Context) ([]browsergateway.Digest, error)
	Identity(ctx context.Context) ([32]byte, error)
	// Probe presents a session's egress probe at its edge from the gateway's own unit (#1565).
	Probe(ctx context.Context, url string, probe *egressprobe.Secret) error
}

// Dialer opens one bridge connection of class to a MicroVM's endpoint; microvmbridge.Dial,
// with the provider's HTTP client, is the one the node uses.
type Dialer func(ctx context.Context, url string, token awsmicrovm.Token, class microvmbridge.Class,
	secret [microvmbridge.SecretSize]byte) (*mux.Session, error)

// Config is a provider's.
type Config struct {
	// StateDir is the node's state directory; the run records are under it.
	StateDir string
	// Region is the AWS region its MicroVMs and images are in: the store its goldens are shared
	// through, every node of the deployment in it seeing them.
	Region string
	// Ingress and Egress are the network connectors every run names: the endpoint's ingress,
	// and the deployment's egress connector, which reaches only the gateway, a run naming the
	// version of it proved before its record (proveConnector).
	Ingress, Egress []string
	// Network reads the egress connector's network from EC2, for its proof.
	Network Network
	// MaxDuration is every run's maximum, which Lambda ends it at.
	MaxDuration time.Duration
	// GatewayAddress is where a session's forwarder reaches the gateway.
	GatewayAddress netip.AddrPort

	Lambda  Lambda
	Gateway Gateway
	// Account answers the AWS account the node's credentials act in, whose images it reads: a
	// MicroVM image is its account's alone.
	Account func(ctx context.Context) (string, error)
	Dial    Dialer
	Log     *slog.Logger
	// Now is the node's clock, which a run's payload carries to its guest.
	Now func() time.Time
	// Build is what a golden build needs; a node without it builds none.
	Build *BuildConfig
}

// Provider runs browser sessions in Lambda MicroVMs.
type Provider struct {
	cfg Config
	rs  records
	bs  builds

	mu    sync.Mutex
	conns map[string]map[microvmbridge.Class]*mux.Session
	// account is the node's account, once Account answered it.
	account string
	// ends ends each held connection's context; dialing holds a name's dials of a class.
	ends    map[*mux.Session]context.CancelFunc
	dialing map[string]*sync.Mutex
	// said is the MicroVM each name's unanswered read was said for.
	said map[string]string
	// released is each session this process asked the gateway to forget, by its digest, with when:
	// the keeper's one evidence that a registration the gateway holds is one to forget, a cancelled
	// launch's landing after its destroy's forget. A restart begins with none, so a node that lost
	// its records never reads their absence as permission to forget anything.
	released map[browsergateway.Digest]time.Time
	// launching holds a name whose launch is under way, which nothing else of the provider
	// acts on meanwhile.
	launching map[string]*sync.Mutex
	// failedLogs is each failed build whose log was asked, under mu.
	failedLogs map[string]*failedLog
}

var (
	_ provider.Provider            = (*Provider)(nil)
	_ provider.BrowserHost         = (*Provider)(nil)
	_ provider.GoldenStore         = (*Provider)(nil)
	_ provider.HostFingerprinter   = (*Provider)(nil)
	_ provider.GoldenFingerprinter = (*Provider)(nil)
	_ provider.GoldenSharer        = (*Provider)(nil)
	_ provider.GoldenFetcher       = (*Provider)(nil)
	_ provider.GoldenReclaimer     = (*Provider)(nil)
	_ provider.GoldenCapturer      = (*Provider)(nil)
	_ provider.GoldenBuildHolder   = (*Provider)(nil)
	_ provider.GoldenRemover       = (*Provider)(nil)
)

// Fingerprint is every lambda-microvm node's, whatever image it is asked of: a session runs on
// Lambda's x86_64 MicroVMs, not this host, so a golden built through one node of the deployment
// restores through any.
const Fingerprint = "lambda-microvm/x86_64"

// Fingerprint answers Fingerprint.
func (p *Provider) Fingerprint(context.Context, string) (string, error) { return Fingerprint, nil }

// GoldenFingerprint answers this node's fingerprint for a golden by its evidence, which is its
// record here: a disk naming an image and version a run reads. Every MicroVM in the region is the
// one machine, so the answer is the constant, asked of no one; a golden whose image is gone is
// refused by its run.
func (p *Provider) GoldenFingerprint(_ context.Context, _ string, want provider.SnapshotEvidence) (string, error) {
	if _, _, err := snapshotOf(want.Disk); err != nil {
		return "", err
	}

	return Fingerprint, nil
}

// ShareGolden shares nothing: a golden is its image, which every node of its region reads already.
func (p *Provider) ShareGolden(_ context.Context, _ string, want provider.SnapshotEvidence) error {
	_, _, err := snapshotOf(want.Disk)

	return err
}

// FetchGolden holds a golden another node of its region built to an image version that built, its
// evidence this backend's: a version gone, or never built, is absent here, and could-not-tell is
// an error.
func (p *Provider) FetchGolden(ctx context.Context, _ string, want provider.SnapshotEvidence) error {
	image, version, err := snapshotOf(want.Disk)
	if err != nil {
		return err
	}

	if want.Fingerprint != Fingerprint {
		return fmt.Errorf("lambdamicrovm: a golden of fingerprint %q is no image this backend runs", want.Fingerprint)
	}

	v, err := p.cfg.Lambda.GetImageVersion(ctx, image, version)

	switch {
	case errors.Is(err, awsmicrovm.ErrNotFound):
		return provider.ErrGoldenAbsent
	case err != nil:
		return fmt.Errorf("lambdamicrovm: read a golden's image: %w", err)
	case v.State != awsmicrovm.VersionSuccessful:
		return fmt.Errorf("%w: its image version is %s", provider.ErrGoldenAbsent, v.State)
	}

	return nil
}

// StoreID is the store a golden of this backend is shared through: its account and region, where
// its image is, which every node of the deployment acting there reads. The account is asked once
// answered; could-not-tell is an error, never a store.
func (p *Provider) StoreID(ctx context.Context) (string, error) {
	account, err := p.accountID(ctx)
	if err != nil {
		return "", err
	}

	return "lambda-microvm:" + account + ":" + p.cfg.Region, nil
}

// accountID is the account the node's credentials act in, asked once answered and held to an
// account's id.
func (p *Provider) accountID(ctx context.Context) (string, error) {
	p.mu.Lock()
	account := p.account
	p.mu.Unlock()

	if account != "" {
		return account, nil
	}

	got, err := p.cfg.Account(ctx)
	if err != nil {
		return "", fmt.Errorf("lambdamicrovm: which account this node acts in: %w", err)
	}

	if len(got) != 12 || strings.Trim(got, "0123456789") != "" {
		return "", errors.New("lambdamicrovm: the account this node acts in is not an account's id")
	}

	p.mu.Lock()
	p.account = got
	p.mu.Unlock()

	return got, nil
}

// The bounds the provider holds itself to.
const (
	// startWait is how long a run may take to be RUNNING with its endpoint.
	startWait = 90 * time.Second
	// terminateWait is how long a terminated run may take to be TERMINATED: 1.6 to 1.8 s
	// measured (2026-12-12, n=8).
	terminateWait = 30 * time.Second
	// pollEvery is how often a state is read while it is waited for.
	pollEvery = 500 * time.Millisecond
	// tokenTTL is a bridge connection's auth token's life: it needs only to open it.
	tokenTTL = 5 * time.Minute
	// grantWait bounds the egress stream's grant and its answer.
	grantWait = 20 * time.Second
	// replays bounds how often a lost answer is asked again with its token.
	replays = 5
)

// New is a provider over cfg, its records under cfg.StateDir.
func New(cfg Config) (*Provider, error) {
	switch {
	case cfg.StateDir == "" || !filepath.IsAbs(cfg.StateDir):
		return nil, errors.New("lambdamicrovm: the node's state directory is not absolute")
	case cfg.Region == "":
		return nil, errors.New("lambdamicrovm: no region")
	case len(cfg.Egress) == 0:
		return nil, errors.New("lambdamicrovm: no egress connector: a run without one would reach the internet around the gateway")
	case slices.ContainsFunc(cfg.Egress, func(c string) bool { return !awsmicrovm.ValidConnector(c) }):
		return nil, errors.New("lambdamicrovm: an egress connector is named by one connector's unqualified ARN")
	case cfg.MaxDuration <= 0 || cfg.MaxDuration > config.LambdaMicroVMMaxLifetime:
		return nil, fmt.Errorf("lambdamicrovm: a run's maximum of %s is not within Lambda's %s", cfg.MaxDuration,
			config.LambdaMicroVMMaxLifetime)
	case !cfg.GatewayAddress.IsValid() || cfg.GatewayAddress.Port() == 0:
		return nil, errors.New("lambdamicrovm: no gateway address for a session's forwarder")
	case cfg.Lambda == nil || cfg.Account == nil || cfg.Gateway == nil || cfg.Dial == nil || cfg.Network == nil:
		return nil, errors.New("lambdamicrovm: a provider without Lambda, its gateway, its dialer, its account or " +
			"its network's reader")
	case cfg.Build != nil && cfg.Build.Creator == nil:
		return nil, errors.New("lambdamicrovm: a node that builds goldens creates their images as its builder " +
			"role, and none is given")
	}

	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}

	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	p := &Provider{
		cfg: cfg, rs: records{dir: filepath.Join(cfg.StateDir, "lambda-microvm", "runs")},
		bs:    builds{dir: filepath.Join(cfg.StateDir, "lambda-microvm", "builds")},
		conns: map[string]map[microvmbridge.Class]*mux.Session{}, launching: map[string]*sync.Mutex{},
		ends: map[*mux.Session]context.CancelFunc{}, dialing: map[string]*sync.Mutex{}, said: map[string]string{},
	}

	if err := establish(cfg.StateDir, p.rs, records(p.bs)); err != nil {
		return nil, err
	}

	return p, nil
}

// Kind is lambda-microvm.
func (p *Provider) Kind() config.ProviderKind { return config.ProviderLambdaMicroVM }

// Accepts takes anything but unknown trust: a session's MicroVM is a VM of its own whose only
// way out is the gateway, and it runs no job.
func (p *Provider) Accepts(trust provider.TrustClass) error {
	if trust == provider.TrustUnknown {
		return errors.New("lambdamicrovm: work of unknown trust")
	}

	return nil
}

// Launch starts a browser golden's build, and refuses anything else: this provider runs no job,
// and its browser sessions are started by LaunchBrowser.
func (p *Provider) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	if spec.Workload == provider.WorkloadGoldenBuild {
		return p.launchBuild(ctx, spec)
	}

	return nil, fmt.Errorf("lambdamicrovm: %s asks to run a %s, and this backend runs browser sessions and "+
		"builds their goldens alone", spec.Name, spec.Workload)
}

// lock holds name against every other act of the provider's on it, and answers its release.
func (p *Provider) lock(name string) func() {
	p.mu.Lock()
	m, ok := p.launching[name]
	if !ok {
		m = &sync.Mutex{}
		p.launching[name] = m
	}
	p.mu.Unlock()

	m.Lock()

	return m.Unlock
}

// sayOnce says whether id's being unanswered for name is new.
func (p *Provider) sayOnce(name, id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.said[name] == id {
		return false
	}

	p.said[name] = id

	return true
}

// tryLock holds name as lock does, if it is free now: what may wait for the next pass (the
// keeper, an ended run's record) never waits behind a launch or a destroy.
func (p *Provider) tryLock(name string) (func(), bool) {
	p.mu.Lock()
	m, ok := p.launching[name]
	if !ok {
		m = &sync.Mutex{}
		p.launching[name] = m
	}
	p.mu.Unlock()

	if !m.TryLock() {
		return nil, false
	}

	return m.Unlock, true
}

// Find answers name's run: absent only when no record is there. A run whose MicroVM AWS said
// TERMINATED is there, ended and terminal, until a destroy settles it (its session forgotten at
// the gateway and its record removed), which the node's own destroy of an ended instance does; a
// record whose run has no MicroVM answered yet is there and not running, since its run may have
// been sent; any read AWS did not answer is an error.
func (p *Provider) Find(ctx context.Context, name string) (*provider.Instance, bool, error) {
	if b, found, err := p.bs.get(name); err != nil || found {
		if err != nil {
			return nil, false, err
		}

		inst, err := p.buildInstance(ctx, b)

		return inst, err == nil, err
	}

	r, found, err := p.rs.get(name)
	if err != nil || !found {
		return nil, false, err
	}

	ended := &provider.Instance{ID: name, Name: name, Terminal: true, Ended: true}

	switch {
	case r.ID == "":
		return &provider.Instance{ID: name, Name: name}, true, nil
	case r.Ended:
		return ended, true, nil
	}

	vm, err := p.cfg.Lambda.Get(ctx, r.ID)

	switch {
	case errors.Is(err, awsmicrovm.ErrNotFound):
		// COULD-NOT-TELL AS PRESENCE, never absence, and never an error that fails a listing: AWS
		// stops answering for an old MicroVM (its retention is not measured past two and a half
		// hours), and one session's must not hold a node's whole inventory. Said once a run.
		if p.sayOnce(name, r.ID) {
			p.cfg.Log.Warn("Lambda no longer answers for a run's MicroVM; it is held until it is settled",
				"instance", name, "microvm", r.ID)
		}

		return &provider.Instance{ID: name, Name: name}, true, nil
	case err != nil:
		return nil, false, fmt.Errorf("lambdamicrovm: read %s's MicroVM: %w", name, err)
	}

	switch vm.State {
	case awsmicrovm.StateTerminated:
		// KEPT ON THE RECORD, so a settle that waits past AWS's answering for it needs no read;
		// the answer is the record's as read again, which a new run may have replaced.
		if !p.markEnded(name, r.ID) {
			return &provider.Instance{ID: name, Name: name}, true, nil
		}

		return ended, true, nil
	case awsmicrovm.StateRunning:
		return &provider.Instance{ID: name, Name: name, Running: true, RunningObserved: true}, true, nil
	default:
		return &provider.Instance{ID: name, Name: name}, true, nil
	}
}

// markEnded records that name's run's MicroVM id was answered TERMINATED, under name's lock if it
// is free and only while the record still names it, and says whether the record is still that
// run's: a run another launch or a destroy holds is answered as it is, and recorded by a later read.
func (p *Provider) markEnded(name, id string) bool {
	unlock, ok := p.tryLock(name)
	if !ok {
		// A LAUNCH OR A DESTROY HOLDS IT: what it does with the record is not known yet, so the run
		// is answered there and not ended, and a later read records its end.
		return false
	}

	defer unlock()

	r, found, err := p.rs.get(name)
	if err != nil || !found || r.ID != id {
		return false
	}

	if r.Ended {
		return true
	}

	r.Ended = true
	if err := p.rs.put(r); err != nil {
		p.cfg.Log.Warn("a run's end could not be recorded", "instance", name, "error", err)
	}

	return true
}

// List is every run whose MicroVM is not proved TERMINATED; any read it could not make is an
// error, never a run left out.
func (p *Provider) List(ctx context.Context) ([]*provider.Instance, error) {
	names, err := p.rs.names()
	if err != nil {
		return nil, err
	}

	built, err := p.bs.names()
	if err != nil {
		return nil, err
	}

	names = append(names, built...)

	var out []*provider.Instance

	for _, name := range names {
		inst, found, err := p.Find(ctx, name)
		if err != nil {
			return nil, err
		}

		if found {
			out = append(out, inst)
		}
	}

	return out, nil
}

// Destroy ends name's run: its session forgotten at the gateway, its MicroVM terminated and
// proved TERMINATED, then its record removed. Stopped only on that proof; anything short of it
// is requested and an error, its record kept for the next ask.
func (p *Provider) Destroy(ctx context.Context, name string) (provider.Teardown, error) {
	unlock := p.lock(name)
	defer unlock()

	if b, found, err := p.bs.get(name); err != nil || found {
		if err != nil {
			return provider.TeardownRequested, err
		}

		return p.destroyBuild(ctx, b)
	}

	r, found, err := p.rs.get(name)
	if err != nil {
		return provider.TeardownRequested, err
	}

	// ABSENT IN A DIRECTORY THAT IS THERE (a gone one is get's error): billet removed it only once
	// its MicroVM was proved TERMINATED, and writes it before its run is sent, so none ran or the
	// one that did is proved ended (#2263).
	if !found {
		return provider.TeardownStopped, nil
	}

	if err := p.settle(ctx, r); err != nil {
		return provider.TeardownRequested, err
	}

	return provider.TeardownStopped, nil
}

// settle ends r's run, under its name's lock: its connections closed, its session forgotten at the
// gateway, its MicroVM proved TERMINATED, then its record removed. Anything short of that is an
// error, and the record is kept.
func (p *Provider) settle(ctx context.Context, r *record) error {
	p.dropConns(r.Name)

	// THE RELEASE IS ASKED, SO THE GATEWAY FORGETS FIRST, ending every tunnel its session holds;
	// one that could not be told keeps the record, and is asked again. Only a session never
	// granted has nothing there: a registration follows the grant's record, and a crash between
	// the two leaves the gateway holding what the record does not say.
	// RELEASING FROM HERE, AND RECORDED BEFORE THE GATEWAY IS TOLD: nothing registers the session
	// again once its release is asked, a forget or a terminate that fails leaving the record so.
	if !r.Releasing {
		r.Releasing = true

		if err := p.rs.put(r); err != nil {
			return err
		}
	}

	if r.Granted {
		// RELEASED BY THIS PROCESS before the gateway is told, so a registration landing after this
		// forget, while the destroy waits on its terminate or once its record is gone, is the
		// keeper's to forget.
		if d, err := digestOf(r); err == nil {
			p.mu.Lock()
			if p.released == nil {
				p.released = map[browsergateway.Digest]time.Time{}
			}

			p.released[d] = p.cfg.Now()
			p.mu.Unlock()
		}

		if err := p.forget(ctx, r); err != nil {
			return err
		}
	}

	// A RUN WITH NO MICROVM ANSWERED IS ASKED AGAIN WITH ITS TOKEN, which answers the MicroVM it
	// made, or makes the one it would have: either way the one to end.
	if r.ID == "" {
		if err := p.learnID(ctx, r); err != nil {
			return err
		}
	}

	if !r.Ended {
		if err := p.terminate(ctx, r.ID); err != nil {
			return fmt.Errorf("lambdamicrovm: end %s: %w", r.Name, err)
		}
	}

	if err := p.rs.remove(r.Name); err != nil {
		return err
	}

	p.mu.Lock()
	delete(p.said, r.Name)
	p.mu.Unlock()

	return nil
}

// terminate asks Lambda to end id and waits for its TERMINATED, the only proof it is gone.
func (p *Provider) terminate(ctx context.Context, id string) error {
	vm, err := p.cfg.Lambda.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("read its MicroVM: %w", err)
	}

	if vm.State == awsmicrovm.StateTerminated {
		return nil
	}

	if err := p.cfg.Lambda.Terminate(ctx, id); err != nil {
		return fmt.Errorf("terminate its MicroVM: %w", err)
	}

	_, err = p.await(ctx, id, terminateWait, func(s awsmicrovm.State) bool { return s == awsmicrovm.StateTerminated })

	return err
}

// await reads id's state until done says so, within wait; a read AWS did not answer ends it
// as an error.
func (p *Provider) await(ctx context.Context, id string, wait time.Duration,
	done func(awsmicrovm.State) bool,
) (awsmicrovm.MicroVM, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	for {
		vm, err := p.cfg.Lambda.Get(ctx, id)
		if err != nil {
			return vm, fmt.Errorf("read its MicroVM: %w", err)
		}

		if done(vm.State) {
			return vm, nil
		}

		if err := sleepCtx(ctx, pollEvery); err != nil {
			return vm, fmt.Errorf("its MicroVM is %s after %s: %w", vm.State, wait, err)
		}
	}
}

// forget asks the gateway to forget r's session, which is done when it does not hold it.
func (p *Provider) forget(ctx context.Context, r *record) error {
	d, err := digestOf(r)
	if err != nil {
		return err
	}

	if err := p.cfg.Gateway.Forget(ctx, d); err != nil {
		return fmt.Errorf("lambdamicrovm: the gateway could not be told to forget %s: %w", r.Name, err)
	}

	return nil
}

func digestOf(r *record) (browsergateway.Digest, error) {
	c, err := r.credential()
	if err != nil {
		return browsergateway.Digest{}, err
	}

	d, err := c.Digest()
	if err != nil {
		return browsergateway.Digest{}, fmt.Errorf("lambdamicrovm: %s's credential: %w", r.Name, err)
	}

	return browsergateway.Digest(d), nil
}

// learnID asks r's run again with its token, within replays, and records the MicroVM it
// answers. A token's answer names its MicroVM for good; a conflict is the first ask still in
// flight, asked again.
func (p *Provider) learnID(ctx context.Context, r *record) error {
	var last error

	for range replays {
		vm, err := p.cfg.Lambda.Run(ctx, runInput(r))
		if err == nil || (vm.ID != "" && !errors.Is(err, awsmicrovm.ErrNotThisRun)) {
			if vm.ID == "" {
				return errors.New("lambdamicrovm: Lambda answered a run with no MicroVM")
			}

			r.ID = vm.ID

			return p.rs.put(r)
		}

		last = err

		if errors.Is(err, awsmicrovm.ErrInvalidRun) || errors.Is(err, awsmicrovm.ErrNotThisRun) {
			break
		}

		if err := sleepCtx(ctx, time.Second); err != nil {
			return err
		}
	}

	return fmt.Errorf("lambdamicrovm: %s's run could not be told: %w", r.Name, last)
}

func runInput(r *record) awsmicrovm.RunInput {
	maxDuration := time.Duration(r.MaxSeconds) * time.Second

	return awsmicrovm.RunInput{
		Image: r.Image, ImageVersion: r.ImageVersion, Ingress: r.Ingress, Egress: r.Egress,
		Payload: awsmicrovm.NewHookPayload(r.Payload), MaximumDuration: maxDuration, ClientToken: r.Token,
		Idle: &awsmicrovm.IdlePolicy{MaxIdle: maxDuration, Suspended: maxDuration, AutoResume: false},
	}
}

// newRecord is a fresh run for spec of image at version, naming egress, the egress connector's
// version proved for it: its token, its secret, its credential, and the payload its guest proves
// its fork with.
func (p *Provider) newRecord(spec provider.Spec, image, version, egress string) (*record, error) {
	token, err := newToken()
	if err != nil {
		return nil, err
	}

	var secret [microvmbridge.SecretSize]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, fmt.Errorf("lambdamicrovm: a bridge secret: %w", err)
	}

	cred, err := microvmegress.NewCredential()
	if err != nil {
		return nil, fmt.Errorf("lambdamicrovm: a proxy credential: %w", err)
	}

	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, fmt.Errorf("lambdamicrovm: a nonce: %w", err)
	}

	// THE GUEST IS GIVEN THE SECRET'S SHA-256 ALONE, which it compares a bridge's hello with.
	digest := sha256.Sum256(secret[:])

	payload, err := json.Marshal(guestmicrovm.RunPayload{
		Digest: hex.EncodeToString(digest[:]), Nonce: hex.EncodeToString(nonce[:]),
		NodeTime: p.cfg.Now().UnixNano(),
	})
	if err != nil {
		return nil, fmt.Errorf("lambdamicrovm: a run's payload: %w", err)
	}

	var hosts []string
	if spec.Egress.IsHosts() {
		hosts = spec.Egress.Hosts()
	}

	return &record{
		Schema: recordSchema, Name: spec.Name, Session: spec.Browser.SessionID, Token: token,
		Image: image, ImageVersion: version, MaxSeconds: int64(p.cfg.MaxDuration / time.Second),
		Ingress: p.cfg.Ingress, Egress: []string{egress}, Payload: string(payload), Hosts: hosts,
		Secret: hex.EncodeToString(secret[:]), Credential: hex.EncodeToString(cred.Reveal()),
	}, nil
}

// snapshotOf reads a golden's snapshot as this backend names one: an image's ARN and its
// version, joined by an @, each held to what a run sends (awsmicrovm.ValidImage), so a run
// refused before it is sent is never recorded.
func snapshotOf(snapshot string) (string, string, error) {
	image, version, ok := strings.Cut(snapshot, "@")
	if !ok || !awsmicrovm.ValidImage(image, version) {
		return "", "", fmt.Errorf("lambdamicrovm: %q names no MicroVM image and version", snapshot)
	}

	return image, version, nil
}

// sleepCtx waits d, or less if ctx ends first, which it answers.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
