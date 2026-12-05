package nodeclient_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/nodeplane"
)

// saidImages is what one registration said of its node's guest images.
type saidImages struct {
	images []string
	known  bool
}

// A FIRECRACKER NODE SAYS WHICH GUEST IMAGES IT CAN BOOT, and again once it holds one more
// (#1544): its first registration, which does not know its plane's wire, says nothing; the
// answer asks about the image its plane's tier names; the node says at once that it holds
// none, then, once its import ends, that it holds it; and asks its store no more after.
func TestAFirecrackerNodeSaysWhichGuestImagesItCanBoot(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		seen []saidImages
	)

	log := slog.New(slog.DiscardHandler)
	p := nodeplane.New(log, deployment, time.Minute,
		nodeplane.WithCommandTimeout(5*time.Second),
		nodeplane.WithTierCatalog([]config.Tier{{
			Label: "fc", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux, Arch: config.ArchX64,
			VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64@verified",
		}}))
	p.SetPollWindowForTest(60 * time.Millisecond)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/register" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read a registration: %v", err)
			}

			var req nodeapi.RegisterRequest
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("decode a registration: %v", err)
			}

			mu.Lock()
			seen = append(seen, saidImages{req.Images, req.ImagesKnown})
			mu.Unlock()

			r.Body = io.NopCloser(bytes.NewReader(body))
		}

		nodeplane.Handler(log, p, stubStore{}, stubJIT{}).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	c, err := nodeclient.New(nodeclient.Options{Base: srv.URL, Node: "n1"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	var (
		imported atomic.Bool
		reads    atomic.Int32
		askedMu  sync.Mutex
		asked    []string
	)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		done <- nodeclient.Run(ctx, c, &fakeCompute{}, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderFirecracker,
			Architectures: []config.Arch{config.ArchX64}, GuestOS: []config.GuestOS{config.GuestLinux},
			Deployment: deployment, Log: log, Backoff: 20 * time.Millisecond, ImagesEvery: 20 * time.Millisecond,
			ImagesNow: func(_ context.Context, names []string) ([]string, error) {
				reads.Add(1)
				askedMu.Lock()
				asked = slices.Clone(names)
				askedMu.Unlock()

				if !imported.Load() {
					return nil, nil
				}

				return []string{"ubuntu-2404-x64"}, nil
			},
		})
	}()

	t.Cleanup(func() {
		cancel()

		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
		}
	})

	registered := func() []saidImages {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(seen)
	}

	waitUntil(t, "a registration saying the node holds none", func() bool {
		regs := registered()

		return len(regs) >= 2 && regs[len(regs)-1].known
	})

	regs := registered()
	if first := regs[0]; first.known || first.images != nil {
		t.Fatalf("the first registration said %+v; a node that does not know its plane's wire says nothing", first)
	}
	if last := regs[len(regs)-1]; len(last.images) != 0 {
		t.Fatalf("a node holding none said %+v", last)
	}

	askedMu.Lock()
	gotAsked := slices.Clone(asked)
	askedMu.Unlock()

	if !slices.Equal(gotAsked, []string{"ubuntu-2404-x64"}) {
		t.Fatalf("the node was asked about %v, want the image its plane's tier names", gotAsked)
	}

	imported.Store(true)

	waitUntil(t, "a registration saying the node holds the image", func() bool {
		for _, r := range registered() {
			if r.known && slices.Equal(r.images, []string{"ubuntu-2404-x64"}) {
				return true
			}
		}

		return false
	})

	// ONCE IT HOLDS WHAT IT WAS ASKED, it reads its store and registers no more.
	after, readsAfter := len(registered()), reads.Load()

	time.Sleep(200 * time.Millisecond)

	if got := len(registered()); got != after {
		t.Fatalf("the node registered %d more times holding everything it was asked about", got-after)
	}
	if got := reads.Load(); got > readsAfter+1 {
		t.Fatalf("the node read its store %d more times holding everything it was asked about", got-readsAfter)
	}
}
