package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alerts"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/sealing"
	"github.com/billet-dev/billet/internal/webpush"
	"github.com/billet-dev/billet/internal/workspace"
)

// WEB PUSH (#519): a person's devices told when their workspace's agent finishes or waits for them. The
// deployment's VAPID key and each subscription are sealed in the ledger in the push domain; the notifier,
// on the controller alone, reads each running workspace's agent through the page's own reader, records what
// it observed under the controller's fence, and only then sends. What it reads is the guest's word, which
// decides nothing but whether the guest's own owner hears about it.

const (
	// pushEvery is how often the notifier reads the agents of subscribed owners' running workspaces.
	pushEvery = 30 * time.Second
	// pushWorkspacesAPass bounds the workspaces one pass reads, and pushAtOnce how many it reads at once.
	pushWorkspacesAPass = 1000
	pushAtOnce          = 16
	// pushGap is the least time between two pushes about one workspace: one owed sooner waits, and the
	// latest state wins.
	pushGap = time.Minute
	// pushTTL is how long a push service holds a message for a device that is away.
	pushTTL = 12 * time.Hour
	// pushDeploymentOwner is the owner of the deployment's own data key in the push domain, the VAPID
	// key's: never a GitHub id, which is decimal.
	pushDeploymentOwner = "deployment"
)

// The events pushed, a closed set: the agent's hooks' own words.
const (
	PushFinished = "finished"
	PushWaiting  = "waiting"
)

// The words for a subscription's push service, a closed set read from its endpoint's host, never from
// anything the browser said of itself.
const (
	PushServiceGoogle    = "google"
	PushServiceMozilla   = "mozilla"
	PushServiceApple     = "apple"
	PushServiceMicrosoft = "microsoft"
	PushServiceOther     = "other"
)

// pushService is web push's keys, subscriptions and notifier.
type pushService struct {
	a        *alloc.Allocator
	ring     func(context.Context) (sealing.Ring, error)
	services webpush.Services
	subject  string
	now      func() time.Time
	log      *slog.Logger
	// send sends one request and answers the push service's status, or why it could not.
	send func(*http.Request) (int, error)

	mu  sync.Mutex
	key *webpush.Key
}

// newPushService is web push over the controller's ledger and sealing keys, nil where it is off. Its ring is
// read for each use, so a key an operator rotated since the edge started is the one used.
func newPushService(cfg *config.Config, a *alloc.Allocator) *pushService {
	e := cfg.Server.Edge
	if !e.PushOn() {
		return nil
	}

	client := alerts.NewClient()

	return &pushService{a: a, ring: func(ctx context.Context) (sealing.Ring, error) {
		deployment, err := SealingDeployment(cfg)
		if err != nil {
			return sealing.Ring{}, err
		}

		return SealingRing(ctx, cfg, deployment, a), nil
	}, services: e.PushServices(), subject: e.PushSubject(), now: a.Now, log: slog.Default(),
		send: func(req *http.Request) (int, error) {
			resp, err := client.Do(req)
			if err != nil {
				return 0, fmt.Errorf("app: the push service could not be reached: %s", alerts.FailureClass(err))
			}
			defer resp.Body.Close()
			//nolint:errcheck // what a push service says is not read; a failed drain says nothing of its status.
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

			return resp.StatusCode, nil
		}}
}

// vapidPlace is where the VAPID key's scalar is sealed: the deployment's data key, bound to the field.
func vapidPlace(dk alloc.DataKey) sealing.ValuePlace {
	return sealing.ValuePlace{Domain: sealing.DomainPush, Owner: pushDeploymentOwner, DataKeyID: dk.ID,
		Fields: []sealing.Field{{Name: "field", Value: "vapid"}}}
}

// subscriptionPlace is where a subscription is sealed: its owner's data key, bound to the owner and the row.
func subscriptionPlace(dk alloc.DataKey, ownerID int64, id string) sealing.ValuePlace {
	return sealing.ValuePlace{Domain: sealing.DomainPush, Owner: strconv.FormatInt(ownerID, 10), DataKeyID: dk.ID,
		Fields: []sealing.Field{{Name: "owner", Value: strconv.FormatInt(ownerID, 10)},
			{Name: "subscription", Value: id}}}
}

// vapid is the deployment's VAPID key, made once, by whichever controller first needs it, sealed under the
// deployment's data key: the first writer's key is everyone's.
func (p *pushService) vapid(ctx context.Context) (webpush.Key, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.key != nil {
		return *p.key, nil
	}

	ring, err := p.ring(ctx)
	if err != nil {
		return webpush.Key{}, err
	}
	kept, err := p.a.PushVAPIDKey(ctx)
	if errors.Is(err, alloc.ErrNoPushKey) {
		kept, err = p.makeVAPID(ctx, ring)
	}
	if err != nil {
		return webpush.Key{}, err
	}

	dk, err := p.a.ExistingDataKey(ctx, string(sealing.DomainPush), pushDeploymentOwner)
	if err != nil {
		return webpush.Key{}, fmt.Errorf("app: the VAPID key's data key: %w", err)
	}
	if dk.ID != kept.DataKeyID {
		return webpush.Key{}, errors.New("app: the VAPID key is sealed under a data key the ledger does not name")
	}
	v, err := ring.OpenValue(ctx, dataKeyPlace(dk), dk.Wrapped, vapidPlace(dk), kept.SealedPrivate)
	if err != nil {
		return webpush.Key{}, fmt.Errorf("app: open the VAPID key: %w", err)
	}
	key, err := webpush.ParseKey(v.Reveal())
	if err != nil {
		return webpush.Key{}, err
	}
	public, err := key.Public()
	if err != nil {
		return webpush.Key{}, err
	}
	// THE KEY OPENED IS THE ONE THE LEDGER NAMES, its public half equal to the row's.
	if base64.RawURLEncoding.EncodeToString(public) != kept.Public {
		return webpush.Key{}, errors.New("app: the VAPID key opened is not the one its row names")
	}

	p.key = &key

	return key, nil
}

// makeVAPID makes a VAPID key, seals it and keeps it unless another controller kept one first, and answers
// the one kept.
func (p *pushService) makeVAPID(ctx context.Context, ring sealing.Ring) (alloc.PushKey, error) {
	dk, err := DataKeyFor(ctx, p.a, ring, sealing.DomainPush, pushDeploymentOwner)
	if err != nil {
		return alloc.PushKey{}, fmt.Errorf("app: the push data key: %w", err)
	}
	key, err := webpush.NewKey()
	if err != nil {
		return alloc.PushKey{}, err
	}
	scalar, err := key.Bytes()
	if err != nil {
		return alloc.PushKey{}, err
	}
	sealed, err := ring.SealValue(ctx, dataKeyPlace(dk), dk.Wrapped, vapidPlace(dk), sealing.NewValue(scalar))
	if err != nil {
		return alloc.PushKey{}, fmt.Errorf("app: seal the VAPID key: %w", err)
	}
	public, err := key.Public()
	if err != nil {
		return alloc.PushKey{}, err
	}

	return p.a.RecordPushVAPIDKey(ctx, alloc.PushKey{DataKeyID: dk.ID, SealedPrivate: sealed,
		Public: base64.RawURLEncoding.EncodeToString(public)})
}

// PublicKey is the VAPID key's public half, base64url, which a page subscribes with.
func (p *pushService) PublicKey(ctx context.Context) (string, error) {
	if p == nil {
		return "", api.ErrPushOff
	}
	key, err := p.vapid(ctx)
	if err != nil {
		return "", err
	}
	public, err := key.Public()
	if err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(public), nil
}

// sealedSubscription is a subscription's endpoint and keys as they are sealed together.
type sealedSubscription struct {
	Endpoint string `json:"endpoint"`
	P256dh   string `json:"p256dh"`
	Auth     string `json:"auth"`
}

// serviceOf is the closed word for an endpoint's push service, read from its host.
func serviceOf(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return PushServiceOther
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "fcm.googleapis.com":
		return PushServiceGoogle
	case host == "updates.push.services.mozilla.com":
		return PushServiceMozilla
	case host == "web.push.apple.com":
		return PushServiceApple
	case strings.HasSuffix(host, ".notify.windows.com"):
		return PushServiceMicrosoft
	}

	return PushServiceOther
}

// Subscribe keeps a device's subscription for ownerID, made from sessionID, sealed under the owner's data
// key, and answers its id: one device subscribing again replaces its row.
func (p *pushService) Subscribe(ctx context.Context, ownerID int64, sessionID, endpoint string, p256dh,
	auth []byte,
) (string, error) {
	if p == nil {
		return "", api.ErrPushOff
	}
	sub := webpush.Subscription{Endpoint: endpoint, P256dh: p256dh, Auth: auth}
	if ownerID <= 0 || sessionID == "" {
		return "", errors.New("app: a subscription is a signed-in person's, by GitHub's id for them")
	}
	if err := p.services.Check(sub.Endpoint); err != nil {
		return "", fmt.Errorf("%w: %w", api.ErrPushSubscription, err)
	}
	if err := sub.Check(); err != nil {
		return "", fmt.Errorf("%w: %w", api.ErrPushSubscription, err)
	}

	ring, err := p.ring(ctx)
	if err != nil {
		return "", err
	}
	owner := strconv.FormatInt(ownerID, 10)
	dk, err := DataKeyFor(ctx, p.a, ring, sealing.DomainPush, owner)
	if err != nil {
		return "", fmt.Errorf("app: the person's push data key: %w", err)
	}

	hash := sha256.Sum256([]byte(sub.Endpoint))
	endpointHash := hex.EncodeToString(hash[:])

	// THE ROW'S ID IS WHAT ITS SEAL IS BOUND TO, so a device subscribing again is sealed for the id its row
	// keeps.
	id, err := sealing.NewID()
	if err != nil {
		return "", err
	}
	plain, err := json.Marshal(sealedSubscription{Endpoint: sub.Endpoint,
		P256dh: base64.RawURLEncoding.EncodeToString(sub.P256dh), Auth: base64.RawURLEncoding.EncodeToString(sub.Auth)})
	if err != nil {
		return "", err
	}

	for range 2 {
		sealed, err := ring.SealValue(ctx, dataKeyPlace(dk), dk.Wrapped, subscriptionPlace(dk, ownerID, id),
			sealing.NewValue(plain))
		if err != nil {
			return "", fmt.Errorf("app: seal the subscription: %w", err)
		}
		kept, err := p.a.RecordPushSubscription(ctx, alloc.PushSubscription{ID: id, OwnerID: ownerID,
			SessionID: sessionID, EndpointHash: endpointHash, Service: serviceOf(sub.Endpoint), DataKeyID: dk.ID,
			Sealed: sealed})
		if errors.Is(err, alloc.ErrTooManyPushSubscriptions) {
			return "", fmt.Errorf("%w: %w", api.ErrTooManyPushDevices, err)
		}
		if err != nil {
			return "", err
		}
		if kept == id {
			return id, nil
		}
		// THE DEVICE'S EARLIER ROW KEPT ITS ID: sealed again for that id, so it opens as its own.
		id = kept
	}

	return id, nil
}

// Devices are a person's subscribed devices.
func (p *pushService) Devices(ctx context.Context, ownerID int64) ([]api.PushDevice, error) {
	if p == nil {
		return nil, api.ErrPushOff
	}
	devices, err := p.a.PushDevices(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	out := make([]api.PushDevice, 0, len(devices))
	for _, d := range devices {
		out = append(out, api.PushDevice{ID: d.ID, Service: d.Service, CreatedAt: d.CreatedAt, SessionID: d.SessionID})
	}

	return out, nil
}

// Remove removes one of a person's devices, and says whether it was theirs.
func (p *pushService) Remove(ctx context.Context, ownerID int64, id string) (bool, error) {
	if p == nil {
		return false, api.ErrPushOff
	}

	return p.a.DeletePushSubscription(ctx, ownerID, id)
}

// pushable says an agent's state is one its owner is told of.
func pushable(state string) bool { return state == PushFinished || state == PushWaiting }

// decidePush is what the notifier keeps of a workspace's agent after reading st now, the event it pushes, if
// any, and whether anything changed to keep.
//
//   - A read the guest did not answer changes nothing: could-not-tell is never finished.
//   - The first read of a workspace on a compute is a baseline that pushes nothing, so an agent already
//     finished when push was turned on, the device subscribed or the controller started is not pushed.
//   - A change into finished or waiting is owed; any other change clears what was owed: the latest wins.
//   - What is owed is pushed once a minute has passed since the workspace's last push.
//
// The observed state is the agent's state and the time its hook recorded it, so waiting, then working, then
// waiting again is two waits, and so is a second wait recorded at another time.
func decidePush(prev alloc.PushObservation, have bool, ws alloc.PushWorkspace, st api.AgentState,
	now time.Time,
) (alloc.PushObservation, string, bool) {
	if st.Read != apiwire.AgentRead {
		return prev, "", false
	}

	marker := st.State + "@" + st.At
	if !have || prev.ComputeID != ws.CurrentCompute {
		return alloc.PushObservation{WorkspaceID: ws.ID, ComputeID: ws.CurrentCompute, Observed: marker}, "", true
	}

	next := prev
	if marker != prev.Observed {
		next.Observed, next.Pending = marker, ""
		if pushable(st.State) {
			next.Pending = st.State
		}
	}
	if next.Pending == "" || (!prev.PushedAt.IsZero() && now.Sub(prev.PushedAt) < pushGap) {
		return next, "", next != prev
	}

	event := next.Pending
	next.Pending, next.PushedAt = "", now

	return next, event, true
}

// Run reads the agents of subscribed owners' running workspaces every pushEvery until ctx ends, through
// read, the page's own reader.
func (p *pushService) Run(ctx context.Context, read func(context.Context, workspace.Workspace) api.AgentState) {
	if p == nil {
		return
	}

	ticker := time.NewTicker(pushEvery)
	defer ticker.Stop()

	for {
		p.pass(ctx, read)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// pass is one read of every subscribed owner's running workspaces.
func (p *pushService) pass(ctx context.Context, read func(context.Context, workspace.Workspace) api.AgentState) {
	now := p.now()
	if _, _, err := p.a.SweepPush(ctx, now); err != nil {
		p.log.Warn("web push: could not sweep ended sessions' subscriptions", "error", err)
	}

	workspaces, err := p.a.PushWorkspaces(ctx, now, pushWorkspacesAPass)
	if err != nil {
		p.log.Warn("web push: could not list the workspaces to read", "error", err)

		return
	}

	slots := make(chan struct{}, pushAtOnce)

	var wg sync.WaitGroup

	for _, ws := range workspaces {
		slots <- struct{}{}

		wg.Go(func() {
			defer func() { <-slots }()

			p.observe(ctx, ws, read)
		})
	}

	wg.Wait()
}

// observe reads one workspace's agent, keeps what it observed under the controller's fence and, only once
// that is kept, sends what it owes: a send whose answer is lost is never sent again.
func (p *pushService) observe(ctx context.Context, ws alloc.PushWorkspace,
	read func(context.Context, workspace.Workspace) api.AgentState,
) {
	prev, have, err := p.a.PushObserved(ctx, ws.ID)
	if err != nil {
		p.log.Warn("web push: could not read what was observed", "workspace", ws.ID, "error", err)

		return
	}

	st := read(ctx, workspace.Workspace{ID: ws.ID, State: workspace.StateRunning, CurrentCompute: ws.CurrentCompute})

	next, event, changed := decidePush(prev, have, ws, st, p.now())
	if !changed {
		return
	}
	if err := p.a.RecordPushObservation(ctx, next); err != nil {
		p.log.Warn("web push: could not keep what was observed; nothing is sent", "workspace", ws.ID, "error", err)

		return
	}
	if event != "" {
		p.notify(ctx, ws, event)
	}
}

// pushPayload is what a device is sent: the workspace and the event, never anything its guest wrote.
type pushPayload struct {
	Workspace string `json:"workspace"`
	Name      string `json:"name"`
	Event     string `json:"event"`
}

// notify sends event about ws to every live subscription of its owner.
func (p *pushService) notify(ctx context.Context, ws alloc.PushWorkspace, event string) {
	key, err := p.vapid(ctx)
	if err != nil {
		p.log.Warn("web push: no VAPID key to send with", "error", err)

		return
	}
	payload, err := json.Marshal(pushPayload{Workspace: ws.ID, Name: ws.Name, Event: event})
	if err != nil {
		return
	}

	subs, err := p.a.LivePushSubscriptions(ctx, ws.OwnerID, p.now())
	if err != nil {
		p.log.Warn("web push: could not read the owner's subscriptions", "workspace", ws.ID, "error", err)

		return
	}

	ring, err := p.ring(ctx)
	if err != nil {
		p.log.Warn("web push: no sealing keys to open subscriptions with", "error", err)

		return
	}
	owner := strconv.FormatInt(ws.OwnerID, 10)

	dk, err := p.a.ExistingDataKey(ctx, string(sealing.DomainPush), owner)
	if err != nil {
		p.log.Warn("web push: the owner's data key", "workspace", ws.ID, "error", err)

		return
	}

	for _, s := range subs {
		if s.DataKeyID != dk.ID {
			continue
		}
		v, err := ring.OpenValue(ctx, dataKeyPlace(dk), dk.Wrapped, subscriptionPlace(dk, ws.OwnerID, s.ID), s.Sealed)
		if err != nil {
			p.log.Warn("web push: a subscription did not open", "subscription", s.ID, "error", err)

			continue
		}

		var sealed sealedSubscription
		if err := json.Unmarshal(v.Reveal(), &sealed); err != nil {
			continue
		}
		pub, errP := base64.RawURLEncoding.DecodeString(sealed.P256dh)
		auth, errA := base64.RawURLEncoding.DecodeString(sealed.Auth)
		if errP != nil || errA != nil {
			continue
		}

		// A TOPIC REPLACES AN UNDELIVERED MESSAGE ABOUT THE SAME WORKSPACE on the push service, where the
		// workspace's id can be one.
		topic := ""
		if webpush.ValidTopic(ws.ID) {
			topic = ws.ID
		}
		req, err := webpush.Request(ctx, webpush.Message{
			Subscription: webpush.Subscription{Endpoint: sealed.Endpoint, P256dh: pub, Auth: auth},
			Payload:      payload, TTL: pushTTL, Urgency: webpush.UrgencyHigh, Topic: topic,
		}, key, p.subject, p.now(), p.services)
		if err != nil {
			p.log.Warn("web push: a message could not be built", "subscription", s.ID, "error", err)

			continue
		}

		status, err := p.send(req)
		if err != nil {
			p.log.Warn("web push: not sent", "subscription", s.ID, "error", err)

			continue
		}

		switch webpush.OutcomeOf(status) {
		case webpush.Delivered:
		case webpush.Gone:
			if err := p.a.ForgetPushSubscription(ctx, s.ID); err != nil {
				p.log.Warn("web push: could not forget a subscription its service says is gone",
					"subscription", s.ID, "error", err)
			}
		default:
			p.log.Warn("web push: the push service did not take a message", "subscription", s.ID, "status", status)
		}
	}
}
