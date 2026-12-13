//go:build linux

package e2e

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsmicrovm"
	sessions "github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/browserctl"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/lambdamicrovm"
	"github.com/billet-dev/billet/internal/workspace"
)

// realMicroVMEnv is the deployment a real lambda-microvm test runs against, each from the
// environment; the test skips unless every one is set.
type realMicroVMEnv struct {
	region, connector, gateway, socket, account, bucket, role, builder, base, billet string
}

func requireRealMicroVM(t *testing.T) realMicroVMEnv {
	t.Helper()

	e := realMicroVMEnv{
		region: os.Getenv("BILLET_TEST_MICROVM_REGION"), connector: os.Getenv("BILLET_TEST_MICROVM_CONNECTOR"),
		gateway: os.Getenv("BILLET_TEST_MICROVM_GATEWAY"), socket: os.Getenv("BILLET_TEST_MICROVM_GATEWAY_SOCKET"),
		account: os.Getenv("BILLET_TEST_MICROVM_GATEWAY_ACCOUNT"), bucket: os.Getenv("BILLET_TEST_MICROVM_BUCKET"),
		role: os.Getenv("BILLET_TEST_MICROVM_BUILD_ROLE"), builder: os.Getenv("BILLET_TEST_MICROVM_BUILDER_ROLE"),
		base:   os.Getenv("BILLET_TEST_MICROVM_BASE_IMAGE"),
		billet: os.Getenv("BILLET_TEST_MICROVM_BILLET"),
	}

	for _, v := range []string{e.region, e.connector, e.gateway, e.socket, e.account, e.bucket, e.role, e.builder,
		e.base, e.billet} {
		if v == "" {
			t.Skip("set BILLET_TEST_MICROVM_REGION, _CONNECTOR, _GATEWAY (the gateway's address and port), " +
				"_GATEWAY_SOCKET and _GATEWAY_ACCOUNT (a running `billet gateway serve`'s), _BUCKET, _BUILD_ROLE, " +
				"_BUILDER_ROLE (the role the node assumes to create an image), " +
				"_BASE_IMAGE and _BILLET (a linux/amd64 billet), with credentials that hold `billet init iam`'s grant; " +
				"it builds a Lambda MicroVM image and runs MicroVMs, which costs money")
		}
	}

	return e
}

// A BROWSER SESSION RUNS IN A REAL LAMBDA MICROVM, HELD TO ITS HOSTS BY THE DEPLOYMENT'S GATEWAY
// (ADR-057): the real plane, wire and node, the provider built as the CLI builds it against Lambda,
// EC2, S3 and a running gateway, a golden built as an image of this deployment's, a session of an
// application listed for example.com alone, its listed page loaded and an unlisted one refused
// through its own CDP, then released on AWS's TERMINATED; the test's cleanup deletes its images.
// It passed against AWS on 2026-12-13 (docs/reference/records/managed-browser-backends.md), in
// 227 s; on 2026-12-12 it failed, its golden's image unbuildable under the node's grant and its
// session's forwarder unreachable, both since fixed (#1984, #2035).
func TestRealLambdaMicroVMRunsASessionHeldToItsHosts(t *testing.T) {
	env := requireRealMicroVM(t)

	var deployment string

	build := func(t *testing.T, d string) provider.Provider {
		t.Helper()

		deployment = d

		cfg := &config.Config{
			Images: &config.ImagesConfig{Accept: []string{string(config.ComponentGoogleChrome)}},
			Node: &config.NodeConfig{
				Name: "real-mvm", Provider: config.ProviderLambdaMicroVM, StateDir: t.TempDir(),
				LambdaMicroVM: &config.LambdaMicroVMConfig{
					Region: env.region, EgressConnector: env.connector,
					Gateway: config.LambdaMicroVMGateway{Address: env.gateway, ControlSocket: env.socket,
						Account: env.account},
					Build: config.LambdaMicroVMBuild{BaseImage: env.base, Role: env.role, BuilderRole: env.builder,
						Bucket: env.bucket,
						Billet: env.billet},
				},
			},
		}

		p, err := app.NewProvider(cfg, d)
		if err != nil {
			t.Fatalf("app.NewProvider: %v", err)
		}

		return p
	}

	s := newStack(t, overTheWire, withBackend(config.ProviderLambdaMicroVM, build),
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

	t.Cleanup(func() { reclaimRealImages(t, env.region, deployment) })

	g, err := s.scheduler.Browsers().BuildGolden(t.Context(), workspaceImage, workspaceVCPU, workspaceMemory, "e2e")
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	waitUntilWithin(t, 20*time.Minute, "browser golden "+g.ID+" built as an image", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		if got.State == workspace.GoldenFailed {
			t.Fatalf("the golden's build failed: %+v", got)
		}

		return got.State == workspace.GoldenPublished
	})

	application := anApplication(t, s)

	if _, err := s.alloc.SetApplicationAllowedHosts(t.Context(), application.ID, []string{"example.com"}, "e2e"); err != nil {
		t.Fatalf("SetApplicationAllowedHosts: %v", err)
	}

	started, err := s.scheduler.Browsers().Start(t.Context(), browserctl.StartRequest{ApplicationID: application.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var sess sessions.Session

	waitUntilWithin(t, 5*time.Minute, "browser session "+started.ID+" running", func() bool {
		sess, err = s.alloc.BrowserSession(t.Context(), started.ID)
		if err != nil {
			t.Fatalf("read session: %v", err)
		}

		return sess.State == sessions.StateRunning
	})

	host, ok := s.provider.(provider.BrowserHost)
	if !ok {
		t.Fatal("the lambda-microvm provider hosts no browser")
	}

	// THE GUEST'S OWN ACCOUNT OF ITS SESSION, read while it still runs, whatever ends the test: a
	// MicroVM's run writes nothing else a node can read.
	dumped := false
	dump := func() {
		if dumped {
			return
		}

		dumped = true

		lp, ok := s.provider.(*lambdamicrovm.Provider)
		if !ok {
			t.Log("the provider is no lambda-microvm provider, so no guest log is read")

			return
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer cancel()

		got, err := lp.GuestLog(ctx, provider.InstanceName(sess.ComputeID), sess.ID)
		t.Logf("the session's guest log (%v):\n%s", err, got)
	}

	defer dump()

	stream, err := host.DialBrowser(t.Context(), provider.InstanceName(sess.ComputeID), sess.ID, guestbrowser.CDPPort)
	if err != nil {
		t.Fatalf("DialBrowser CDP: %v", err)
	}

	conn, ok := stream.(net.Conn)
	if !ok {
		t.Fatal("the session's CDP stream is no net.Conn")
	}

	if err := conn.SetDeadline(time.Now().Add(5 * time.Minute)); err != nil {
		t.Fatal(err)
	}

	cdp := realCDP(t, conn)

	var target struct {
		TargetID string `json:"targetId"`
	}

	cdp.call(t, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &target)

	var attached struct {
		SessionID string `json:"sessionId"`
	}

	cdp.call(t, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &attached)

	// THE LISTED HOST LOADS THROUGH THE GATEWAY, and an unlisted one is refused.
	// AN UNLISTED HOST'S REFUSAL MEANS SOMETHING ONLY ONCE THE LISTED ONE LOADED: a session that
	// reaches nothing is refused everything.
	if got := cdp.navigate(t, attached.SessionID, "https://example.com/"); !strings.HasPrefix(got, "https://example.com/") {
		t.Errorf("the session navigated to its listed host and came to %q", got)
	} else if got := cdp.navigate(t, attached.SessionID, "https://www.iana.org/"); strings.HasPrefix(got,
		"https://www.iana.org/") {
		t.Errorf("the session navigated to an unlisted host and came to %q", got)
	}

	dump()

	_ = conn.Close()

	if err := s.scheduler.Browsers().Release(t.Context(), sess.ID, sessions.ReleaseExplicit,
		"application "+application.ID); err != nil {
		t.Fatalf("Release: %v", err)
	}

	waitUntilWithin(t, 5*time.Minute, "browser session "+sess.ID+" released", func() bool {
		got, err := s.alloc.BrowserSession(t.Context(), sess.ID)
		if err != nil {
			t.Fatalf("read session: %v", err)
		}

		return got.State == sessions.StateReleased
	})
}

// reclaimRealImages ends every MicroVM of the deployment's golden images and deletes the images,
// whatever the test left: each image proved the deployment's by its own owner tag.
func reclaimRealImages(t *testing.T, region, deployment string) {
	t.Helper()

	if deployment == "" {
		return
	}

	// THE TEST'S CONTEXT IS ENDED BEFORE ITS CLEANUPS RUN, so this one keeps its values alone.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Minute)
	defer cancel()

	c := awsmicrovm.New(region, "", awscreds.Default(), nil)

	images, err := c.ListImages(ctx, provider.InstanceName(""))
	if err != nil {
		t.Errorf("list the test's images to reclaim them: %v", err)

		return
	}

	for i := range images {
		listed := &images[i]

		img, err := c.GetImage(ctx, listed.ARN)
		if err != nil {
			t.Errorf("read %s to reclaim it, which may be the test's: %v", listed.Name, err)

			continue
		}

		if img.Tags[lambdamicrovm.OwnerTagKey] != deployment {
			continue
		}

		for _, version := range []string{img.Active, img.Failed} {
			if version == "" {
				continue
			}

			vms, err := c.List(ctx, listed.ARN, version)
			if err != nil {
				t.Errorf("list %s's MicroVMs: %v", listed.Name, err)
			}

			for j := range vms {
				if err := c.Terminate(ctx, vms[j].ID); err != nil {
					t.Errorf("terminate %s: %v", vms[j].ID, err)
				}
			}
		}

		// A DELETE WHILE A MICROVM RUNS IS REFUSED (measured), so it is asked until it is taken.
		for deadline := time.Now().Add(5 * time.Minute); ; time.Sleep(15 * time.Second) {
			err := c.DeleteImage(ctx, listed.ARN)
			if err == nil {
				break
			}

			if time.Now().After(deadline) {
				t.Errorf("delete %s: %v", listed.Name, err)

				break
			}
		}
	}
}

// realCDPClient is the smallest CDP client over one WebSocket, as the Firecracker provider's real
// tests have it (internal/provider/firecracker/realbrowser_linux_test.go): text frames masked as a
// client's are, one call at a time, events skipped.
type realCDPClient struct {
	conn net.Conn
	r    *bufio.Reader
	next int
}

// realCDP upgrades conn to the engine's browser endpoint.
func realCDP(t *testing.T, conn net.Conn) *realCDPClient {
	t.Helper()

	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}

	request := "GET /devtools/browser HTTP/1.1\r\nHost: 127.0.0.1\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + base64.StdEncoding.EncodeToString(key) + "\r\nSec-WebSocket-Version: 13\r\n\r\n"

	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write the handshake: %v", err)
	}

	r := bufio.NewReader(conn)

	status, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 101") {
		t.Fatalf("the handshake answered %q, %v", status, err)
	}

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read the handshake's headers: %v", err)
		}

		if line == "\r\n" {
			break
		}
	}

	return &realCDPClient{conn: conn, r: r}
}

// navigate navigates the page session is attached to and says where it came to: Chrome's error
// for a navigation refused at once, or the page's location once it has loaded.
func (c *realCDPClient) navigate(t *testing.T, session, url string) string {
	t.Helper()

	var navigated struct {
		ErrorText string `json:"errorText"`
	}

	c.call(t, session, "Page.navigate", map[string]any{"url": url}, &navigated)

	if navigated.ErrorText != "" {
		return navigated.ErrorText
	}

	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		var evaluated struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}

		c.call(t, session, "Runtime.evaluate", map[string]any{
			"expression": "document.readyState === 'complete' ? location.href : ''", "returnByValue": true,
		}, &evaluated)

		if evaluated.Result.Value != "" {
			return evaluated.Result.Value
		}
	}

	return "no load within a minute"
}

// call sends one CDP method and decodes its result into out, skipping events.
func (c *realCDPClient) call(t *testing.T, session, method string, params, out any) {
	t.Helper()

	c.next++

	msg := map[string]any{"id": c.next, "method": method}
	if params != nil {
		msg["params"] = params
	}

	if session != "" {
		msg["sessionId"] = session
	}

	body, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.writeFrame(body); err != nil {
		t.Fatalf("send %s: %v", method, err)
	}

	for {
		frame, err := c.readFrame()
		if err != nil {
			t.Fatalf("read the answer to %s: %v", method, err)
		}

		var reply struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}

		if err := json.Unmarshal(frame, &reply); err != nil {
			t.Fatalf("an answer that is not JSON: %v", err)
		}

		if reply.ID != c.next {
			continue
		}

		if reply.Error != nil {
			t.Fatalf("%s answered an error: %s", method, reply.Error.Message)
		}

		if out != nil {
			if err := json.Unmarshal(reply.Result, out); err != nil {
				t.Fatalf("decode the answer to %s: %v", method, err)
			}
		}

		return
	}
}

// writeFrame writes one masked text frame.
func (c *realCDPClient) writeFrame(payload []byte) error {
	header := []byte{0x81}

	switch n := len(payload); {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n <= 0xffff:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		header = binary.BigEndian.AppendUint64(append(header, 0x80|127), uint64(n))
	}

	mask := make([]byte, 4)
	if _, err := rand.Read(mask); err != nil {
		return err
	}

	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}

	_, err := c.conn.Write(append(append(header, mask...), masked...))

	return err
}

// readFrame reads one whole message, joining its continuation frames.
func (c *realCDPClient) readFrame() ([]byte, error) {
	var message []byte

	for {
		head := make([]byte, 2)
		if _, err := io.ReadFull(c.r, head); err != nil {
			return nil, err
		}

		n := uint64(head[1] & 0x7f)

		switch n {
		case 126:
			ext := make([]byte, 2)
			if _, err := io.ReadFull(c.r, ext); err != nil {
				return nil, err
			}

			n = uint64(binary.BigEndian.Uint16(ext))
		case 127:
			ext := make([]byte, 8)
			if _, err := io.ReadFull(c.r, ext); err != nil {
				return nil, err
			}

			n = binary.BigEndian.Uint64(ext)
		}

		if n > 64<<20 {
			return nil, fmt.Errorf("a frame of %d bytes", n)
		}

		payload := make([]byte, n)
		if _, err := io.ReadFull(c.r, payload); err != nil {
			return nil, err
		}

		message = append(message, payload...)

		if head[0]&0x80 != 0 {
			return message, nil
		}
	}
}
