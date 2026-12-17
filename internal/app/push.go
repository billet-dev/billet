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
	"github.com/billet-dev/billet/internal/webauth"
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
	// pushSendBudget is the longest one send may take, which a message's TTL leaves out of its session's time.
	pushSendBudget = 10 * time.Second
	// pushTTL is the longest a push service holds a message for a device that is away, and a message is
	// never held past its session's expiry: a device signed out hears at most what was sent before, for
	// this long.
	pushTTL = 10 * time.Minute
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
	// run is this process's run of the notifier: what it observed before its start is a baseline to it.
	run string
	// linking is the issuers whose people's links to a GitHub account count, by the identifier a session row
	// records, as the edge reads them: a link an operator turned off, or of an issuer removed, sends nothing.
	linking map[string]bool

	mu  sync.Mutex
	key *webpush.Key
	// after is where the next pass's read of the workspaces starts, and limit how many one pass reads
	// (pushWorkspacesAPass where zero).
	after string
	limit int
}

// newPushService is web push over the controller's ledger and sealing keys, nil where it is off. Its ring is
// read for each use, so a key an operator rotated since the edge started is the one used.
func newPushService(cfg *config.Config, a *alloc.Allocator) *pushService {
	e := cfg.Server.Edge
	if !e.PushOn() {
		return nil
	}

	client := alerts.NewClient()

	linking := map[string]bool{}
	for i := range e.OIDC {
		if e.OIDC[i].LinkGitHub {
			linking[e.OIDC[i].Issuer] = true
		}
	}

	run, err := sealing.NewID()
	if err != nil {
		run = time.Now().UTC().Format(time.RFC3339Nano)
	}

	return &pushService{a: a, run: run, linking: linking, ring: func(ctx context.Context) (sealing.Ring, error) {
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
		return "", noSealingKey(err)
	}
	public, err := key.Public()
	if err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(public), nil
}

// noSealingKey is err said as the API's refusal where it is a deployment with no sealing key yet.
func noSealingKey(err error) error {
	if errors.Is(err, alloc.ErrNoSealingKey) {
		return fmt.Errorf("%w: %w", api.ErrPushNoSealingKey, err)
	}

	return err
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
	case host == "fcm.googleapis.com", host == "jmt17.google.com":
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
// key for the row it is kept in, and answers its id: one device subscribing again replaces its row.
func (p *pushService) Subscribe(ctx context.Context, ownerID int64, sessionID, endpoint string, p256dh,
	auth []byte,
) (string, error) {
	if p == nil {
		return "", api.ErrPushOff
	}
	if ownerID <= 0 || sessionID == "" {
		return "", errors.New("app: a subscription is a signed-in person's, by GitHub's id for them")
	}
	// THE ENDPOINT KEPT IS THE ONE SENT TO, spelled once, so one device is one row however it spelled it.
	normal, err := p.services.Endpoint(endpoint)
	if err != nil {
		return "", fmt.Errorf("%w: %w", api.ErrPushSubscription, err)
	}
	sub := webpush.Subscription{Endpoint: normal, P256dh: p256dh, Auth: auth}
	if err := sub.Check(); err != nil {
		return "", fmt.Errorf("%w: %w", api.ErrPushSubscription, err)
	}

	ring, err := p.ring(ctx)
	if err != nil {
		return "", err
	}
	dk, err := DataKeyFor(ctx, p.a, ring, sealing.DomainPush, strconv.FormatInt(ownerID, 10))
	if err != nil {
		return "", noSealingKey(fmt.Errorf("app: the person's push data key: %w", err))
	}

	hash := sha256.Sum256([]byte(normal))
	endpointHash := hex.EncodeToString(hash[:])

	plain, err := json.Marshal(sealedSubscription{Endpoint: normal,
		P256dh: base64.RawURLEncoding.EncodeToString(sub.P256dh), Auth: base64.RawURLEncoding.EncodeToString(sub.Auth)})
	if err != nil {
		return "", err
	}

	// SEALED FOR THE ROW IT IS KEPT IN: the device's own row where it subscribed before, else a new one; a
	// row that turns out to be another's is sealed for again, and nothing sealed for another id is written.
	id, found, err := p.a.PushSubscriptionByEndpoint(ctx, ownerID, endpointHash)
	if err != nil {
		return "", err
	}
	if !found {
		if id, err = sealing.NewID(); err != nil {
			return "", err
		}
	}

	for range 3 {
		sealed, err := ring.SealValue(ctx, dataKeyPlace(dk), dk.Wrapped, subscriptionPlace(dk, ownerID, id),
			sealing.NewValue(plain))
		if err != nil {
			return "", fmt.Errorf("app: seal the subscription: %w", err)
		}
		kept, written, err := p.a.RecordPushSubscription(ctx, alloc.PushSubscription{ID: id, OwnerID: ownerID,
			SessionID: sessionID, EndpointHash: endpointHash, Service: serviceOf(normal), DataKeyID: dk.ID,
			Sealed: sealed}, p.counts)
		if errors.Is(err, alloc.ErrTooManyPushSubscriptions) {
			return "", fmt.Errorf("%w: %w", api.ErrTooManyPushDevices, err)
		}
		if errors.Is(err, alloc.ErrPushSessionEnded) {
			return "", fmt.Errorf("%w: %w", api.ErrPushSessionEnded, err)
		}
		if err != nil {
			return "", err
		}
		if written {
			return kept, nil
		}
		id = kept
	}

	return "", errors.New("app: the device's subscription moved under three attempts to keep it")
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

// Remove removes one of a person's devices, asked from sessionID, and says whether it was theirs.
func (p *pushService) Remove(ctx context.Context, ownerID int64, sessionID, id string) (bool, error) {
	if p == nil {
		return false, api.ErrPushOff
	}

	removed, err := p.a.DeletePushSubscription(ctx, ownerID, sessionID, id)
	if errors.Is(err, alloc.ErrPushSessionEnded) {
		return false, fmt.Errorf("%w: %w", api.ErrPushSessionEnded, err)
	}

	return removed, err
}

// pushable says an agent's state is one its owner is told of.
func pushable(state string) bool { return state == PushFinished || state == PushWaiting }

// decidePush is what the notifier keeps of a workspace's agent after reading st now, the event it owes a push
// of now, if any, and whether anything changed to keep.
//
//   - A read the guest did not answer, or one it answered that it could not read its own record (unknown),
//     changes nothing: could-not-tell is never finished.
//   - The first read of a workspace on a compute, or by a run of the notifier, is a baseline that pushes
//     nothing, so an agent already finished when push was turned on, the device subscribed, the controller
//     started or the workspace resumed is not pushed; the last push's time is kept across it.
//   - A change into finished or waiting is owed; any other change clears what was owed: the latest wins.
//   - What is owed is pushed once a minute has passed since the workspace's last push.
//
// The observed state is the agent's state and the time its hook recorded it, so waiting, then working, then
// waiting again is two waits, and so is a second wait recorded at another time.
func decidePush(prev alloc.PushObservation, have bool, ws alloc.PushWorkspace, run string, st api.AgentState,
	now time.Time,
) (alloc.PushObservation, string, bool) {
	if st.Read != apiwire.AgentRead || st.State == apiwire.AgentActivityUnknown {
		return prev, "", false
	}

	marker := string(st.State) + "@" + st.At
	if !have || prev.ComputeID != ws.CurrentCompute || prev.Run != run {
		return alloc.PushObservation{WorkspaceID: ws.ID, ComputeID: ws.CurrentCompute, Run: run, Observed: marker,
			PushedAt: prev.PushedAt}, "", true
	}

	next := prev
	if marker != prev.Observed {
		next.Observed, next.Pending = marker, ""
		if pushable(string(st.State)) {
			next.Pending = string(st.State)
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

// pass is one read of subscribed owners' running workspaces, at most pushWorkspacesAPass of them, resuming
// where the last pass stopped and starting again from the first once it reaches the last.
func (p *pushService) pass(ctx context.Context, read func(context.Context, workspace.Workspace) api.AgentState) {
	now := p.now()
	if _, _, err := p.a.SweepPush(ctx, now); err != nil {
		p.log.Warn("web push: could not sweep ended sessions' subscriptions", "error", err)
	}

	p.mu.Lock()
	after := p.after
	p.mu.Unlock()

	limit := p.limit
	if limit <= 0 {
		limit = pushWorkspacesAPass
	}
	workspaces, err := p.a.PushWorkspaces(ctx, now, after, limit)
	// PAST THE LAST, FROM THE FIRST, in the same pass: no pass reads nothing while there is something to read.
	if err == nil && len(workspaces) == 0 && after != "" {
		workspaces, err = p.a.PushWorkspaces(ctx, now, "", limit)
	}
	if err != nil {
		p.log.Warn("web push: could not list the workspaces to read", "error", err)

		return
	}

	next := ""
	if len(workspaces) == limit {
		next = workspaces[len(workspaces)-1].ID
	}
	p.mu.Lock()
	p.after = next
	p.mu.Unlock()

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

// pushRecipient is one subscription a push is sent to: where, its keys, its seal as read (which it must
// still be when it is sent), and when its session expires, past which no push service may hold a message
// for it.
type pushRecipient struct {
	id      string
	sealed  string
	sub     webpush.Subscription
	expires time.Time
}

// observe reads one workspace's agent and decides. What it owes is prepared first (the key, and every
// subscription opened), so nothing local can lose it after it is kept; then what it observed is kept under
// the controller's fence, only while the workspace still runs on the compute it was read on; and only then
// is anything sent, so a send whose answer is lost is never sent again.
func (p *pushService) observe(ctx context.Context, ws alloc.PushWorkspace,
	read func(context.Context, workspace.Workspace) api.AgentState,
) {
	prev, have, err := p.a.PushObserved(ctx, ws.ID)
	if err != nil {
		p.log.Warn("web push: could not read what was observed", "workspace", ws.ID, "error", err)

		return
	}

	st := read(ctx, workspace.Workspace{ID: ws.ID, State: workspace.StateRunning, CurrentCompute: ws.CurrentCompute})

	next, event, changed := decidePush(prev, have, ws, p.run, st, p.now())
	if !changed {
		return
	}

	var (
		key        webpush.Key
		recipients []pushRecipient
	)
	if event != "" {
		if key, recipients, err = p.prepare(ctx, ws); err != nil {
			// NOTHING IS KEPT, so what is owed stays owed for the next pass.
			p.log.Warn("web push: could not prepare a push; it stays owed", "workspace", ws.ID, "error", err)

			return
		}
		// A PUSH NOBODY WOULD HEAR IS NOT SENT, and spends no minute: what was owed is dropped, as the
		// latest state's, and the last push's time stays.
		if len(recipients) == 0 {
			next.PushedAt, event = prev.PushedAt, ""
		} else {
			// THE MINUTE COUNTS FROM THE WRITE THAT KEEPS THE PUSH, the writer's time.
			next.Pushing = true
		}
	}

	kept, err := p.a.RecordPushObservation(ctx, next)
	if err != nil {
		p.log.Warn("web push: could not keep what was observed; nothing is sent", "workspace", ws.ID, "error", err)

		return
	}
	if !kept || event == "" {
		return
	}

	payload, err := json.Marshal(pushPayload{Workspace: ws.ID, Event: event, Owner: ws.OwnerID})
	if err != nil {
		return
	}
	for _, r := range recipients {
		p.sendOne(ctx, key, r, payload)
	}
}

// pushPayload is what a device is sent, only what its worker uses: the workspace's id, the event and the owner,
// never the workspace's name nor anything its guest wrote. A name would be a change of its own design, since a
// notification left on a shared browser must tell the next person nothing (ADR-063).
type pushPayload struct {
	Workspace string `json:"workspace"`
	Event     string `json:"event"`
	// Owner is GitHub's id for the person it is for: the app's service worker shows it only while the
	// browser's own session is that person's, so a browser that switched accounts shows nobody else's.
	Owner int64 `json:"owner"`
}

// prepare is the VAPID key and every live subscription of ws's owner, opened, each with the time a push
// service may hold a message for it.
func (p *pushService) prepare(ctx context.Context, ws alloc.PushWorkspace) (webpush.Key, []pushRecipient, error) {
	key, err := p.vapid(ctx)
	if err != nil {
		return webpush.Key{}, nil, err
	}

	now := p.now()
	subs, err := p.a.LivePushSubscriptions(ctx, ws.OwnerID, now)
	if err != nil {
		return webpush.Key{}, nil, err
	}
	if len(subs) == 0 {
		return key, nil, nil
	}

	ring, err := p.ring(ctx)
	if err != nil {
		return webpush.Key{}, nil, err
	}
	dk, err := p.a.ExistingDataKey(ctx, string(sealing.DomainPush), strconv.FormatInt(ws.OwnerID, 10))
	if err != nil {
		return webpush.Key{}, nil, err
	}

	var (
		kept   []alloc.SealedPushSubscription
		places []sealing.ValuePlace
		sealed []string
	)
	for _, s := range subs {
		if s.DataKeyID != dk.ID || !p.counts(s.Session) {
			continue
		}
		kept = append(kept, s)
		places = append(places, subscriptionPlace(dk, ws.OwnerID, s.ID))
		sealed = append(sealed, s.Sealed)
	}
	if len(kept) == 0 {
		return key, nil, nil
	}

	// THE KEY UNWRAPPED ONCE: a key service that could not answer fails the whole preparation, so what is
	// owed stays owed; a value that does not open under a key that did is damaged, and is passed over.
	values, errs, err := ring.OpenValues(ctx, dataKeyPlace(dk), dk.Wrapped, places, sealed)
	if err != nil {
		return webpush.Key{}, nil, fmt.Errorf("app: the person's push data key: %w", err)
	}

	out := make([]pushRecipient, 0, len(kept))
	for i, s := range kept {
		if errs[i] != nil {
			p.log.Warn("web push: a subscription did not open", "subscription", s.ID, "error", errs[i])

			continue
		}

		var opened sealedSubscription
		if err := json.Unmarshal(values[i].Reveal(), &opened); err != nil {
			continue
		}
		pub, errP := base64.RawURLEncoding.DecodeString(opened.P256dh)
		auth, errA := base64.RawURLEncoding.DecodeString(opened.Auth)
		if errP != nil || errA != nil {
			continue
		}
		// ONLY A DEVICE A SEND COULD REACH IS A RECIPIENT, so a push none could reach spends no minute: one
		// whose service the operator no longer allows, or whose session has too little time left to send in.
		if _, err := p.services.Endpoint(opened.Endpoint); err != nil || s.Expires.Sub(now)-pushSendBudget < time.Second {
			continue
		}
		out = append(out, pushRecipient{id: s.ID, sealed: s.Sealed, expires: s.Expires,
			sub: webpush.Subscription{Endpoint: opened.Endpoint, P256dh: pub, Auth: auth}})
	}

	return key, out, nil
}

// counts says a standing subscription's session counts as its owner's GitHub person to the edge now: a
// GitHub sign-in's, or an issuer's whose links the edge reads.
func (p *pushService) counts(s alloc.PushSession) bool {
	switch s.Kind {
	case string(webauth.KindGitHub):
		return true
	case string(webauth.KindOIDC):
		return p.linking[s.Issuer]
	}

	return false
}

// sendOne sends payload to one recipient, asking first whether its subscription still stands as it was read:
// a device signed out, removed or replaced since the pass read it is not sent to.
func (p *pushService) sendOne(ctx context.Context, key webpush.Key, r pushRecipient, payload []byte) {
	session, stands, err := p.a.PushSubscriptionStands(ctx, r.id, r.sealed, p.now())
	if err != nil || !stands || !p.counts(session) {
		return
	}

	// NEVER HELD PAST ITS SESSION'S EXPIRY, and never long: counted once the ledger answered, less the time
	// the send itself may take, which its own deadline bounds.
	now := p.now()
	ttl := min(pushTTL, r.expires.Sub(now)-pushSendBudget)
	if ttl < time.Second {
		return
	}
	// THE SEND'S DEADLINE IS ITS REQUEST'S ALONE: forgetting a device its service says is gone is a write of
	// its own, never cut short by a service that answered slowly.
	sending, cancel := context.WithTimeout(ctx, pushSendBudget)
	defer cancel()

	req, err := webpush.Request(sending, webpush.Message{Subscription: r.sub, Payload: payload, TTL: ttl,
		Urgency: webpush.UrgencyHigh}, key, p.subject, now, p.services)
	if err != nil {
		p.log.Warn("web push: a message could not be built", "subscription", r.id, "error", err)

		return
	}

	status, err := p.send(req)
	if err != nil {
		p.log.Warn("web push: not sent", "subscription", r.id, "error", err)

		return
	}

	switch webpush.OutcomeOf(status) {
	case webpush.Delivered:
	case webpush.Gone:
		if err := p.a.ForgetPushSubscription(ctx, r.id, r.sealed); err != nil {
			p.log.Warn("web push: could not forget a subscription its service says is gone",
				"subscription", r.id, "error", err)
		}
	default:
		p.log.Warn("web push: the push service did not take a message", "subscription", r.id, "status", status)
	}
}
