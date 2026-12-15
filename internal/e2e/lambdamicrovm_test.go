package e2e

import (
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awsmicrovm"
	sessions "github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/browserctl"
	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egressprobe"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/guestmicrovm"
	"github.com/billet-dev/billet/internal/microvmbridge"
	"github.com/billet-dev/billet/internal/microvmegress"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/ec2"
	"github.com/billet-dev/billet/internal/provider/lambdamicrovm"
	"github.com/billet-dev/billet/internal/relay/mux"
)

// e2eLambda is Lambda for a whole deployment: its images build, built, from the artifact put; its
// MicroVMs each serve a real bridge, whose egress stream is a fake agent taking the session's grant
// and whose control stream is a fake engine of the suite's own.
type e2eLambda struct {
	t       *testing.T
	engines *sessionEngines

	mu      sync.Mutex
	images  map[string]int
	imageOf map[string]string
	vms     map[string]*e2eVM
	byToken map[string]string
	runs    []awsmicrovm.RunInput
	granted int
	// created is every image made, tokens the token each was made under, and creates every create
	// asked; loseCreate loses the next create's answer after it made one.
	created    []string
	tokens     map[string]string
	tags       map[string]map[string]string
	artifacts  map[string]string
	creates    []string
	loseCreate bool
}

const e2eConnector = "arn:aws:lambda:us-west-2:111122223333:network-connector:nc-sessions"

// GetConnector answers the deployment's connector, active, in the e2e network's one subnet and group.
func (l *e2eLambda) GetConnector(_ context.Context, arn string) (awsmicrovm.Connector, error) {
	return awsmicrovm.Connector{ARN: e2eConnector, Version: 1, VersionARN: e2eConnector + ":1",
		State: awsmicrovm.ConnectorActive, Protocol: "IPv4", Subnets: []string{"subnet-a"},
		Groups: []string{"sg-a"}}, nil
}

// e2eNetwork is the connector's network as the proof admits it: a VPC with DNS off, its group
// letting out TCP to the gateway alone.
type e2eNetwork struct{}

func (e2eNetwork) SubnetVPCs(_ context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		out[id] = "vpc-a"
	}

	return out, nil
}

func (e2eNetwork) DNSSupport(context.Context, string) (bool, error) { return false, nil }

func (e2eNetwork) Egress(_ context.Context, groups []string) (map[string][]ec2.EgressRule, error) {
	out := map[string][]ec2.EgressRule{}
	for _, g := range groups {
		out[g] = []ec2.EgressRule{{Protocol: "tcp", FromPort: 3128, ToPort: 3128, HasPorts: true,
			CIDRs: []string{"203.0.113.10/32"}}}
	}

	return out, nil
}

type e2eVM struct {
	id    string
	state awsmicrovm.State
	srv   *httptest.Server
}

func (l *e2eLambda) CreateImage(_ context.Context, in awsmicrovm.ImageInput) (awsmicrovm.ImageVersion, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	arn := "arn:aws:lambda:us-west-2:111122223333:microvm-image:" + in.Name
	l.creates = append(l.creates, in.ClientToken)

	// A NAME HELD IS A CONFLICT, under its own token or another, in flight or built (measured
	// 2026-12-12): never the first answer again.
	if _, ok := l.images[arn]; ok {
		return awsmicrovm.ImageVersion{}, awsmicrovm.ErrConflict
	}

	l.images[arn] = 0
	l.tokens[arn] = in.ClientToken
	l.tags[arn] = in.Tags
	l.artifacts[arn] = in.Artifact
	l.created = append(l.created, arn)

	if l.loseCreate {
		l.loseCreate = false

		return awsmicrovm.ImageVersion{}, errors.New("an answer lost on the way back")
	}

	return awsmicrovm.ImageVersion{Image: arn, Version: "1.0", State: awsmicrovm.VersionPending}, nil
}

// GetImageVersion answers a version building for its first read, then built.
func (l *e2eLambda) GetImageVersion(_ context.Context, image, version string) (awsmicrovm.ImageVersion, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	reads, ok := l.images[image]
	if !ok || version != "1.0" {
		return awsmicrovm.ImageVersion{}, awsmicrovm.ErrNotFound
	}

	l.images[image] = reads + 1

	state := awsmicrovm.VersionInProgress
	if reads > 0 {
		state = awsmicrovm.VersionSuccessful
	}

	return awsmicrovm.ImageVersion{Image: image, Version: version, State: state, Artifact: l.artifacts[image]}, nil
}

func (l *e2eLambda) DeleteImage(context.Context, string) error { return nil }

// ListImages, GetImage and List are the reclaim's, which this deployment's one golden never asks.
func (l *e2eLambda) ListImages(context.Context, string) ([]awsmicrovm.Image, error) { return nil, nil }

// GetImage answers an image made, building until its version's second read, with its tags.
func (l *e2eLambda) GetImage(_ context.Context, arn string) (awsmicrovm.Image, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	reads, ok := l.images[arn]
	if !ok {
		return awsmicrovm.Image{}, awsmicrovm.ErrNotFound
	}

	img := awsmicrovm.Image{ARN: arn, Name: arn[strings.LastIndex(arn, ":")+1:], State: awsmicrovm.ImageCreating,
		Tags: l.tags[arn]}
	if reads > 1 {
		img.State, img.Active = awsmicrovm.ImageCreated, "1.0"
	}

	return img, nil
}

func (l *e2eLambda) List(context.Context, string, string) ([]awsmicrovm.MicroVM, error) {
	return nil, nil
}

func (l *e2eLambda) Run(_ context.Context, in awsmicrovm.RunInput) (awsmicrovm.MicroVM, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if id, ok := l.byToken[in.ClientToken]; ok {
		return awsmicrovm.MicroVM{ID: id, State: awsmicrovm.StatePending}, nil
	}

	var payload guestmicrovm.RunPayload
	if err := json.Unmarshal([]byte(in.Payload.Reveal()), &payload); err != nil {
		return awsmicrovm.MicroVM{}, fmt.Errorf("a run's payload is not the guest's: %w", err)
	}

	var digest [32]byte

	b, err := hex.DecodeString(payload.Digest)
	if err != nil || len(b) != 32 {
		return awsmicrovm.MicroVM{}, errors.New("a run's payload names no secret's digest")
	}

	copy(digest[:], b)

	id := fmt.Sprintf("microvm-%08x-0000-0000-0000-000000000000", len(l.vms)+1)
	vm := &e2eVM{id: id, state: awsmicrovm.StateRunning}
	bridge := microvmbridge.NewBridge(digest, func(_ context.Context, s microvmbridge.Stream) (io.ReadWriteCloser, error) {
		ours, theirs := net.Pipe()

		switch s {
		case microvmbridge.StreamEgress:
			go l.agent(ours)
		case microvmbridge.StreamControl:
			serve := l.engines.serve(id, guestbrowser.ControlPort)
			go serve(ours)
		default:
			_ = ours.Close()
		}

		return theirs, nil
	}, microvmbridge.Options{})
	vm.srv = httptest.NewTLSServer(bridge)
	l.t.Cleanup(vm.srv.Close)

	l.vms[id], l.byToken[in.ClientToken] = vm, id
	l.runs = append(l.runs, in)

	return awsmicrovm.MicroVM{ID: id, State: awsmicrovm.StatePending}, nil
}

// agent takes a session's grant, as the guest's agent does, and answers it.
func (l *e2eLambda) agent(c net.Conn) {
	defer c.Close()

	if _, err := microvmegress.ReadGrant(c); err != nil {
		_, _ = io.WriteString(c, "refused\n") //nolint:errcheck // the node reads the answer

		return
	}

	l.mu.Lock()
	l.granted++
	l.mu.Unlock()

	_, _ = io.WriteString(c, "ok\n") //nolint:errcheck // as above
}

func (l *e2eLambda) Get(_ context.Context, id string) (awsmicrovm.MicroVM, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	vm, ok := l.vms[id]
	if !ok {
		return awsmicrovm.MicroVM{}, awsmicrovm.ErrNotFound
	}

	if vm.state == awsmicrovm.StateTerminating {
		vm.state = awsmicrovm.StateTerminated
	}

	out := awsmicrovm.MicroVM{ID: id, State: vm.state}
	if vm.state == awsmicrovm.StateRunning {
		out.Endpoint = strings.TrimPrefix(vm.srv.URL, "https://")
	}

	return out, nil
}

func (l *e2eLambda) Terminate(_ context.Context, id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if vm, ok := l.vms[id]; ok && vm.state != awsmicrovm.StateTerminated {
		vm.state = awsmicrovm.StateTerminating
	}

	return nil
}

func (l *e2eLambda) AuthToken(context.Context, string, int, time.Duration) (awsmicrovm.Token, error) {
	return awsmicrovm.Token{}, nil
}

func (l *e2eLambda) clientFor(host string) *http.Client {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, vm := range l.vms {
		if strings.TrimPrefix(vm.srv.URL, "https://") == host {
			return vm.srv.Client()
		}
	}

	return nil
}

// e2eGateway is the deployment's gateway's registry, as its control channel answers.
type e2eGateway struct {
	mu   sync.Mutex
	held map[browsergateway.Digest][]string
}

func (g *e2eGateway) Register(_ context.Context, d browsergateway.Digest, hosts []string) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.held[d] = hosts

	return nil
}

func (g *e2eGateway) Forget(_ context.Context, d browsergateway.Digest) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	delete(g.held, d)

	return nil
}

func (g *e2eGateway) Probe(context.Context, string, *egressprobe.Secret) error { return nil }

func (g *e2eGateway) Registered(context.Context) ([]browsergateway.Digest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	var out []browsergateway.Digest
	for d := range g.held {
		out = append(out, d)
	}

	return out, nil
}

func (g *e2eGateway) Identity(context.Context) ([32]byte, error) {
	return sha256.Sum256([]byte("gateway")), nil
}

func (g *e2eGateway) holds() int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return len(g.held)
}

// e2eAmd64Billet is an x86-64 Linux executable's header alone, which an image's context takes.
func e2eAmd64Billet() []byte {
	h := make([]byte, 64)
	copy(h, elf.ELFMAG)
	h[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	h[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	h[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(h[16:], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(h[18:], uint16(elf.EM_X86_64))
	binary.LittleEndian.PutUint32(h[20:], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(h[52:], 64)
	binary.LittleEndian.PutUint16(h[58:], 64)

	return h
}

// A BROWSER GOLDEN IS BUILT AS A LAMBDA MICROVM IMAGE, AND A SESSION RUNS FROM IT IN A MICROVM, its
// egress registered at the gateway: the real plane, wire and node, the lambda-microvm backend over a
// fake Lambda and gateway, the session's engine reached through a real bridge (ADR-057).
func TestABrowserGoldenBuiltAsAnImageRunsASessionInAMicroVM(t *testing.T) {
	lambdaGoldenSession(t, false)
}

// A GOLDEN BUILD WHOSE IMAGE'S ANSWER WAS LOST IS ASKED AGAIN BY ITS HOLD, under its token, through the
// node: one image is made, and the golden it is runs the session.
func TestALambdaGoldenBuildWhoseAnswerWasLostIsResumed(t *testing.T) {
	lambdaGoldenSession(t, true)
}

func lambdaGoldenSession(t *testing.T, loseCreate bool) {
	t.Helper()

	engines := newSessionEngines(t)
	lambda := &e2eLambda{t: t, engines: engines, images: map[string]int{}, imageOf: map[string]string{},
		vms: map[string]*e2eVM{}, byToken: map[string]string{}, tokens: map[string]string{}, tags: map[string]map[string]string{}, artifacts: map[string]string{},
		loseCreate: loseCreate}
	gw := &e2eGateway{held: map[browsergateway.Digest][]string{}}

	var (
		putMu sync.Mutex
		puts  = map[string][]byte{}
	)

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		p, err := lambdamicrovm.New(lambdamicrovm.Config{
			StateDir: t.TempDir(), Region: "us-west-2", Ingress: []string{"ingress"}, Egress: []string{e2eConnector},
			Network:     e2eNetwork{},
			MaxDuration: config.LambdaMicroVMMaxLifetime, GatewayAddress: netip.MustParseAddrPort("203.0.113.10:3128"),
			Lambda: lambda, Gateway: gw, Log: testLogger(t),
			Account: func(context.Context) (string, error) { return "111122223333", nil },
			Dial: func(ctx context.Context, url string, _ awsmicrovm.Token, class microvmbridge.Class,
				secret [microvmbridge.SecretSize]byte,
			) (*mux.Session, error) {
				host := strings.TrimSuffix(strings.TrimPrefix(url, "wss://"), microvmbridge.Path)

				return microvmbridge.Dial(ctx, url, nil, lambda.clientFor(host), class, secret, microvmbridge.Options{})
			},
			Build: &lambdamicrovm.BuildConfig{
				Deployment: deployment, BaseImage: "arn:aws:lambda:us-west-2:aws:microvm-image:al2023-1",
				BuildRole: "arn:aws:iam::111122223333:role/billet-build", Bucket: "artifacts", Creator: lambda,
				Put: func(_ context.Context, key string, body []byte) error {
					putMu.Lock()
					defer putMu.Unlock()

					puts[key] = body

					return nil
				},
				Get: func(_ context.Context, key string) ([]byte, error) {
					putMu.Lock()
					defer putMu.Unlock()

					body, ok := puts[key]
					if !ok {
						return nil, errors.New("no such object")
					}

					return body, nil
				},
				Billet:         func() ([]byte, error) { return e2eAmd64Billet(), nil },
				ChromeAccepted: func() bool { return true },
			},
		})
		if err != nil {
			t.Fatalf("lambdamicrovm.New: %v", err)
		}

		return p
	}

	s := newStack(t, overTheWire, withBackend(config.ProviderLambdaMicroVM, build),
		// A TIER OF ANOTHER BACKEND, which no node serves: a lambda-microvm node runs no job, so no tier
		// may name it, and the control plane listens for at least one.
		withTiers([]config.Tier{{
			Label: testTier, Provider: config.ProviderDocker, VCPU: 2, Memory: 2 * config.GiB, Disk: 10 * config.GiB,
			Image: "nginx:alpine", RunnerGroup: testGroup, GuestOS: config.GuestLinux, Trust: config.WorkloadTrusted,
			Workflows: []string{"acme/test/.github/workflows/e2e.yml@refs/heads/main"},
		}}),
		withConfigure(func(c *config.Config) {
			c.Server.Browsers = &config.BrowsersConfig{
				GoldenImages: []string{workspaceImage}, MaxVCPU: workspaceVCPU, MaxMemory: workspaceMemory,
			}
		}))
	stop := s.run(t)
	defer stop()

	buildBrowserGolden(t, s)

	putMu.Lock()
	artifacts := len(puts)
	putMu.Unlock()

	if artifacts != 1 {
		t.Errorf("%d code artifacts were put, want the golden's one", artifacts)
	}

	// ITS BUILDER IS SETTLED BEFORE IT IS PUBLISHED, its image kept.
	if listed, err := s.provider.List(t.Context()); err != nil || len(listed) != 0 {
		t.Errorf("the node lists %v (%v) once its golden is published, want nothing", listed, err)
	}

	lambda.mu.Lock()
	created := lambda.created
	lambda.mu.Unlock()

	if len(created) != 1 {
		t.Fatalf("%d images were made, want the golden's one", len(created))
	}

	// A LOST ANSWER IS ASKED AGAIN UNDER ITS ONE TOKEN, by the node's capture.
	lambda.mu.Lock()
	creates := lambda.creates
	lambda.mu.Unlock()

	if want := map[bool]int{false: 1, true: 2}[loseCreate]; len(creates) != want || creates[len(creates)-1] != creates[0] {
		t.Errorf("the image was asked %d times under %v, want %d under one token", len(creates), creates, want)
	}

	app := anApplication(t, s)

	sess, err := s.scheduler.Browsers().Start(t.Context(), browserctl.StartRequest{ApplicationID: app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	sess = awaitSession(t, s, sess.ID, sessions.StateRunning)

	lambda.mu.Lock()
	runs, granted := lambda.runs, lambda.granted
	lambda.mu.Unlock()

	// ONE MICROVM, OF THE GOLDEN'S IMAGE, ITS SESSION GRANTED AND REGISTERED AT THE GATEWAY.
	if len(runs) != 1 || runs[0].Image != created[0] || runs[0].ImageVersion != "1.0" {
		t.Fatalf("the session ran %+v, want one MicroVM of the golden's image", runs)
	}

	if granted != 1 || gw.holds() != 1 {
		t.Errorf("the session was granted %d times and the gateway holds %d, want one each", granted, gw.holds())
	}

	engines.mu.Lock()
	reached := len(engines.engines)
	engines.mu.Unlock()

	if reached != 1 {
		t.Errorf("%d engines were reached, want the session's one", reached)
	}

	// ITS RELEASE IS SETTLED ONLY ON AWS'S TERMINATED, the gateway forgetting it first.
	if err := s.scheduler.Browsers().Release(t.Context(), sess.ID, sessions.ReleaseExplicit,
		"application "+app.ID); err != nil {
		t.Fatalf("Release: %v", err)
	}

	awaitSession(t, s, sess.ID, sessions.StateReleased)

	lambda.mu.Lock()

	var states []awsmicrovm.State
	for _, vm := range lambda.vms {
		states = append(states, vm.state)
	}

	lambda.mu.Unlock()

	if len(states) != 1 || states[0] != awsmicrovm.StateTerminated {
		t.Errorf("a released session's MicroVM is %v, want terminated", states)
	}

	if gw.holds() != 0 {
		t.Errorf("the gateway still holds %d sessions after the release", gw.holds())
	}
}
