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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/nodeplane"
)

// saidImages is what one registration said of its node's guest images, and its body.
type saidImages struct {
	images []string
	known  bool
	raw    string
}

// imagesRig is a real plane whose one tier names a Firecracker image by `@verified`, served
// through a handler that records every registration and counts every poll; older answers
// every registration as a plane one below the wire would, which asks nothing of images, and strict,
// while set, refuses a registration carrying them as an older plane's decoder does.
type imagesRig struct {
	plane *nodeplane.Plane
	c     *nodeclient.Client
	srv   *httptest.Server
	older bool

	strict  atomic.Bool
	refused atomic.Int32
	// strictContract, while set, refuses a registration carrying a guest contract as an
	// older plane's decoder does (#1555), counted in refused.
	strictContract atomic.Bool
	// strictDisks, while set, refuses a registration carrying guest disks as an older plane's
	// decoder does (#1761), counted in refused; disksOlder, while set, answers as a plane one
	// below nodeapi.VersionGuestDisks would.
	strictDisks atomic.Bool
	disksOlder  atomic.Bool

	mu    sync.Mutex
	seen  []saidImages
	polls atomic.Int32
}

func newImagesRig(t *testing.T, older bool) *imagesRig {
	t.Helper()

	return newImagesRigOf(t, older, "ubuntu-2404-x64@verified")
}

// newImagesRigOf is newImagesRig whose one tier names image.
func newImagesRigOf(t *testing.T, older bool, image string) *imagesRig {
	t.Helper()

	log := slog.New(slog.DiscardHandler)
	r := &imagesRig{older: older}
	r.plane = nodeplane.New(log, deployment, time.Minute,
		nodeplane.WithCommandTimeout(5*time.Second),
		nodeplane.WithTierCatalog([]config.Tier{{
			Label: "fc", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux, Arch: config.ArchX64,
			VCPU: 2, Memory: 8 * config.GiB, Image: image,
		}}))
	r.plane.SetPollWindowForTest(60 * time.Millisecond)
	handler := nodeplane.Handler(log, r.plane, stubStore{}, stubJIT{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/poll") {
			r.polls.Add(1)
		}
		if req.URL.Path != "/v1/register" {
			handler.ServeHTTP(w, req)

			return
		}

		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Errorf("read a registration: %v", err)
		}
		var said nodeapi.RegisterRequest
		if err := json.Unmarshal(body, &said); err != nil {
			t.Errorf("decode a registration: %v", err)
		}
		r.mu.Lock()
		r.seen = append(r.seen, saidImages{said.Images, said.ImagesKnown, string(body)})
		r.mu.Unlock()
		req.Body = io.NopCloser(bytes.NewReader(body))

		if r.strict.Load() && (bytes.Contains(body, []byte(`"images_known"`)) || bytes.Contains(body, []byte(`"images"`))) ||
			r.strictContract.Load() && bytes.Contains(body, []byte(`"guest_contract"`)) ||
			r.strictDisks.Load() && bytes.Contains(body, []byte(`"guest_disks"`)) {
			r.refused.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			if err := json.NewEncoder(w).Encode(nodeapi.ErrorResponse{Code: nodeapi.CodeRefused,
				Message: `json: unknown field "images"`}); err != nil {
				t.Errorf("refuse as an older plane: %v", err)
			}

			return
		}

		if !r.older && !r.disksOlder.Load() {
			handler.ServeHTTP(w, req)

			return
		}
		// AN OLDER PLANE'S ANSWER: settled one below the wire, whatever else it carries, so
		// only the node's own reading of the version keeps it from asking its store.
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var answer map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || rec.Code != http.StatusOK {
			w.WriteHeader(rec.Code)
			if _, err := w.Write(rec.Body.Bytes()); err != nil {
				t.Errorf("relay the plane's refusal: %v", err)
			}

			return
		}
		settled := nodeapi.VersionGuestImages - 1
		if !r.older {
			settled = nodeapi.VersionGuestDisks - 1
		}
		answer["version"], answer["max_version"] = settled, settled
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(answer); err != nil {
			t.Errorf("answer as an older plane: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	r.srv = srv

	c, err := nodeclient.New(nodeclient.Options{Base: srv.URL, Node: "n1"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	r.c = c

	return r
}

func (r *imagesRig) registered() []saidImages {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.seen)
}

// run runs the node's loop with imagesNow until the test ends, or until the stop it returns
// is called, which waits for the loop to return.
func (r *imagesRig) run(t *testing.T, imagesNow func(context.Context, []string) ([]string, error)) func() {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	var once sync.Once

	go func() {
		done <- nodeclient.Run(ctx, r.c, &fakeCompute{}, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderFirecracker,
			Architectures: []config.Arch{config.ArchX64}, GuestOS: []config.GuestOS{config.GuestLinux},
			Deployment: deployment, Log: slog.New(slog.DiscardHandler), Backoff: 20 * time.Millisecond,
			ImagesEvery: 20 * time.Millisecond, ImagesNow: imagesNow,
		})
	}()

	stop := func() {
		once.Do(func() {
			cancel()

			select {
			case err := <-done:
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("the loop did not stop within 10s of its cancellation")
			}
		})
	}
	t.Cleanup(stop)

	return stop
}

// afterPolls waits until the node has polled n more times than when it was called: each
// poll is a turn of the loop that reads the node's store when it is due.
func (r *imagesRig) afterPolls(t *testing.T, n int32) {
	t.Helper()

	base := r.polls.Load()
	waitUntil(t, "more polls", func() bool { return r.polls.Load() >= base+n })
}

// A FIRECRACKER NODE SAYS WHICH GUEST IMAGES IT CAN BOOT, and again once it holds one more
// (#1544): its first registration, which does not know its plane's wire, says nothing; the
// answer asks about the image its plane's tier names; the node says at once that it holds
// none, then, once its import ends, that it holds it; asks its store no more after; and,
// forgotten by its plane, registers silently and then says it again though it gained nothing.
func TestAFirecrackerNodeSaysWhichGuestImagesItCanBoot(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)

	var (
		imported atomic.Bool
		reads    atomic.Int32
		askedMu  sync.Mutex
		asked    []string
	)

	r.run(t, func(_ context.Context, names []string) ([]string, error) {
		reads.Add(1)
		askedMu.Lock()
		asked = slices.Clone(names)
		askedMu.Unlock()

		if !imported.Load() {
			return nil, nil
		}

		return []string{"ubuntu-2404-x64"}, nil
	})

	waitUntil(t, "a registration saying the node holds none", func() bool {
		regs := r.registered()

		return len(regs) >= 2 && regs[len(regs)-1].known
	})

	// NOTHING READ YET, so nothing said: TestAFirstRegistrationNeverCarriesItsImages is what
	// holds a first registration silent whatever the node holds.
	regs := r.registered()
	if first := regs[0]; first.known || first.images != nil {
		t.Fatalf("the first registration said %+v; a node that has read nothing says nothing", first)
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
		for _, s := range r.registered() {
			if s.known && slices.Equal(s.images, []string{"ubuntu-2404-x64"}) {
				return true
			}
		}

		return false
	})

	// ONCE IT HOLDS WHAT IT WAS ASKED, it reads its store and registers no more.
	after, readsAfter := len(r.registered()), reads.Load()

	r.afterPolls(t, 3)

	if got := len(r.registered()); got != after {
		t.Fatalf("the node registered %d more times holding everything it was asked about", got-after)
	}
	if got := reads.Load(); got > readsAfter+1 {
		t.Fatalf("the node read its store %d more times holding everything it was asked about", got-readsAfter)
	}

	// FORGOTTEN, IT REGISTERS AGAIN BEFORE IT KNOWS ITS PLANE'S WIRE, saying nothing, and then
	// says what it holds once more, though it gained nothing: the ledger it lands in may hold
	// less than it said (a restored ledger, a promoted standby), and keeps the same process's
	// record meanwhile (alloc.keepsGuestImages).
	r.plane.ForgetForTest("n1")

	waitUntil(t, "a registration after the plane forgot the node saying it holds the image", func() bool {
		regs := r.registered()
		if len(regs) <= after || regs[after].known {
			return false
		}
		for _, s := range regs[after+1:] {
			if s.known && slices.Equal(s.images, []string{"ubuntu-2404-x64"}) {
				return true
			}
		}

		return false
	})

	// AND THAT ONE IS THE LAST: having said it, it registers no more.
	resaid := len(r.registered())

	r.afterPolls(t, 3)

	if got := len(r.registered()); got != resaid {
		t.Fatalf("a node that said its images again registered %d more times holding nothing more", got-resaid)
	}
}

// A NODE'S FIRST REGISTRATION NEVER CARRIES ITS IMAGES, WHATEVER IT HOLDS (#1544): an older
// plane decodes strictly and would refuse the node; only a registration after one that
// settled at the wire that carries them says them.
func TestAFirstRegistrationNeverCarriesItsImages(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)
	reg := nodeclient.Registration{
		Provider: config.ProviderFirecracker, GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
		VCPU: testNodeVCPU, Memory: testNodeMemory, Architectures: []config.Arch{config.ArchX64},
		Images: []string{"ubuntu-2404-x64"}, ImagesKnown: true,
	}

	for range 2 {
		if err := r.c.Register(t.Context(), reg); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	regs := r.registered()
	if len(regs) != 2 {
		t.Fatalf("%d registrations reached the plane, want 2", len(regs))
	}
	if first := regs[0].raw; strings.Contains(first, `"images"`) || strings.Contains(first, `"images_known"`) {
		t.Fatalf("the first registration carried the images: %s", first)
	}
	if second := regs[1].raw; !strings.Contains(second, `"images":["ubuntu-2404-x64"]`) ||
		!strings.Contains(second, `"images_known":true`) {
		t.Fatalf("a registration after one settled at the wire did not carry them: %s", second)
	}
}

// A NODE WHOSE STORE COULD NOT BE READ SAYS NOTHING (#1544): could-not-tell is not holds none,
// so it registers no more, and stays held from the work, however often it tries.
func TestANodeWhoseStoreCannotBeReadSaysNothing(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)

	var reads atomic.Int32

	r.run(t, func(context.Context, []string) ([]string, error) {
		reads.Add(1)

		return nil, errors.New("rbd: timed out")
	})

	waitUntil(t, "two reads of the store", func() bool { return reads.Load() >= 2 })
	r.afterPolls(t, 3)

	if regs := r.registered(); len(regs) != 1 || regs[0].known {
		t.Fatalf("a node that could not read its store registered %+v, want its first registration alone", regs)
	}
}

// A NODE OF AN OLDER PLANE IS ASKED NOTHING, AND READS NOTHING (#1544): an answer below the
// wire carries no question, so the node never reads its store or registers again for it.
func TestANodeOfAnOlderPlaneReadsNoImages(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, true)

	var reads atomic.Int32

	r.run(t, func(context.Context, []string) ([]string, error) {
		reads.Add(1)

		return []string{"ubuntu-2404-x64"}, nil
	})

	waitUntil(t, "the first registration", func() bool { return len(r.registered()) > 0 })
	r.afterPolls(t, 5)

	if got := reads.Load(); got != 0 {
		t.Fatalf("a node of an older plane read its store %d times", got)
	}
	if regs := r.registered(); len(regs) != 1 {
		t.Fatalf("a node of an older plane registered %d times, want once", len(regs))
	}
}

// imagesRegistration is a Firecracker node's registration saying it holds the image.
func imagesRegistration() nodeclient.Registration {
	return nodeclient.Registration{
		Provider: config.ProviderFirecracker, GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
		VCPU: testNodeVCPU, Memory: testNodeMemory, Architectures: []config.Arch{config.ArchX64},
		Images: []string{"ubuntu-2404-x64"}, ImagesKnown: true,
	}
}

// A PLANE THAT REFUSES THE IMAGES IS ASKED AGAIN WITHOUT THEM (#1544): one rolled back under
// a node that has not heard decodes strictly, and its refusal would stop the node undrained;
// asked again without them, it accepts the node, which says them at its next registration
// with a plane that speaks them.
func TestARegistrationRefusedForItsImagesIsSentAgainWithoutThem(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)
	reg := imagesRegistration()

	for range 2 {
		if err := r.c.Register(t.Context(), reg); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	r.strict.Store(true)

	if err := r.c.Register(t.Context(), reg); err != nil {
		t.Fatalf("a registration refused for its images was not accepted without them: %v", err)
	}

	regs := r.registered()
	if r.refused.Load() != 1 || len(regs) != 4 {
		t.Fatalf("%d refusals and %d registrations, want one refusal and the registration again", r.refused.Load(),
			len(regs))
	}
	if last := regs[3]; last.known || strings.Contains(last.raw, `"images"`) {
		t.Fatalf("the registration sent again still carried the images: %s", last.raw)
	}
}

// A CONTROLLER FAILED OVER TO IS NOT SENT THE IMAGES (#1544): the wire the node knows is the
// other controller's, and this one may be older, its strict decoder refusing the node.
func TestAControllerFailedOverToIsNotSentTheImages(t *testing.T) {
	t.Parallel()

	first, second := newImagesRig(t, false), newImagesRig(t, false)
	second.strict.Store(true)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Targets: []nodeclient.Target{
		{Base: first.srv.URL}, {Base: second.srv.URL},
	}})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	reg := imagesRegistration()
	for range 2 {
		if err := c.Register(t.Context(), reg); err != nil {
			t.Fatalf("Register with the first controller: %v", err)
		}
	}
	if regs := first.registered(); len(regs) != 2 || !regs[1].known {
		t.Fatalf("the first controller saw %+v, want the images said at the second registration", regs)
	}

	first.srv.Close()

	if err := c.Register(t.Context(), reg); err != nil {
		t.Fatalf("Register with the controller failed over to: %v", err)
	}
	if got := second.refused.Load(); got != 0 {
		t.Fatalf("the controller failed over to was sent the images and refused them %d times", got)
	}
	if regs := second.registered(); len(regs) != 1 || regs[0].known {
		t.Fatalf("the controller failed over to saw %+v, want one registration saying nothing", regs)
	}
}

// A NODE OF AN OLDER PLANE NEVER SENDS THE IMAGES, however often it registers (#1544): the
// wire it settled on is below theirs, so a strict decoder never sees them.
func TestANodeOfAnOlderPlaneNeverSendsItsImages(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, true)
	r.strict.Store(true)

	for range 2 {
		if err := r.c.Register(t.Context(), imagesRegistration()); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	if got := r.refused.Load(); got != 0 {
		t.Fatalf("an older plane was sent the images and refused them %d times", got)
	}
	for _, s := range r.registered() {
		if strings.Contains(s.raw, `"images_known"`) || strings.Contains(s.raw, `"images"`) {
			t.Fatalf("a registration with an older plane carried the images: %s", s.raw)
		}
	}
}

// A REFUSAL OF A REGISTRATION THAT CARRIED NO IMAGES IS NOT ASKED AGAIN (#1544): it is the
// plane's answer about this node, and stops it as before.
func TestARefusalOfARegistrationWithoutImagesIsNotAskedAgain(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)
	reg := imagesRegistration()
	reg.Deployment = "another-deployment"

	if err := r.c.Register(t.Context(), reg); !errors.Is(err, nodeclient.ErrRefused) {
		t.Fatalf("a registration for another deployment answered %v, want ErrRefused", err)
	}
	if got := len(r.registered()); got != 1 {
		t.Fatalf("%d registrations reached the plane, want the one refused", got)
	}
}

// A PLANE THAT ASKS ABOUT NO IMAGE IS NOT ANSWERED (#1544): a node whose plane's tiers name
// none by `@verified` reads nothing and registers once.
func TestANodeAskedAboutNoImageReadsNothing(t *testing.T) {
	t.Parallel()

	r := newImagesRigOf(t, false, "ubuntu-2404-x64@20261106")

	var reads atomic.Int32

	r.run(t, func(context.Context, []string) ([]string, error) {
		reads.Add(1)

		return nil, nil
	})

	waitUntil(t, "the first registration", func() bool { return len(r.registered()) > 0 })
	r.afterPolls(t, 5)

	if got := reads.Load(); got != 0 {
		t.Fatalf("a node asked about no image read its store %d times", got)
	}
	if regs := r.registered(); len(regs) != 1 {
		t.Fatalf("a node asked about no image registered %d times, want once", len(regs))
	}
}

// A STORE SLOW TO ANSWER HOLDS UP NO POLL (#1544): its read runs beside the loop, one at a
// time, and is cancelled and joined before the loop returns.
func TestASlowStoreReadHoldsUpNoPoll(t *testing.T) {
	t.Parallel()

	r := newImagesRig(t, false)

	var (
		running, most, reads atomic.Int32
		cancelled            atomic.Bool
	)

	stop := r.run(t, func(ctx context.Context, _ []string) ([]string, error) {
		reads.Add(1)
		now := running.Add(1)
		for {
			old := most.Load()
			if now <= old || most.CompareAndSwap(old, now) {
				break
			}
		}
		defer running.Add(-1)

		<-ctx.Done()
		cancelled.Store(true)

		return nil, ctx.Err()
	})

	waitUntil(t, "a read of the store", func() bool { return reads.Load() == 1 })
	r.afterPolls(t, 5)

	if got := most.Load(); got != 1 {
		t.Fatalf("%d reads of the store ran at once, want one", got)
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("the store was read %d times while one read had not ended, want once", got)
	}

	stop()

	if !cancelled.Load() {
		t.Fatal("the loop returned before the read of the store it began was cancelled and ended")
	}
}
