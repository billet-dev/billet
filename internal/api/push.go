package api

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"

	"github.com/billet-dev/billet/internal/webauth"
)

// WEB PUSH (#519): a person's devices subscribed to hear when their workspace's agent finishes or waits for
// them. Every route is a signed-in person's session alone, by GitHub's id for them: a token or an
// application's key is refused, since a subscription is a device the person holds in their hand.

// Push is web push's keys and subscriptions, which the control plane gives the API where push is on.
type Push interface {
	// PublicKey is the deployment's VAPID public key, base64url, which a page subscribes with.
	PublicKey(ctx context.Context) (string, error)
	// Subscribe keeps a device's subscription for ownerID, made from sessionID, and answers its id.
	Subscribe(ctx context.Context, ownerID int64, sessionID, endpoint string, p256dh, auth []byte) (string, error)
	// Devices are ownerID's subscribed devices, newest first.
	Devices(ctx context.Context, ownerID int64) ([]PushDevice, error)
	// Remove removes one of ownerID's devices, and says whether it was theirs.
	Remove(ctx context.Context, ownerID int64, sessionID, id string) (bool, error)
}

// PushDevice is one of a person's subscribed devices as the API says it.
type PushDevice struct {
	ID        string
	Service   string
	CreatedAt string
	SessionID string
}

// The refusals web push's backend answers with, which the API words.
var (
	// ErrPushOff is web push not turned on.
	ErrPushOff = errors.New("web push is not turned on")
	// ErrPushSubscription is a subscription billet does not send to.
	ErrPushSubscription = errors.New("not a subscription billet sends to")
	// ErrTooManyPushDevices is a person at the bound of their devices.
	ErrTooManyPushDevices = errors.New("too many devices subscribed")
	// ErrPushNoSealingKey is a deployment that holds no sealing key yet, which an operator makes.
	ErrPushNoSealingKey = errors.New("this deployment holds no sealing key yet")
	// ErrPushSessionEnded is a subscription made from a session that ended while it was being kept.
	ErrPushSessionEnded = errors.New("the session ended while the device was being subscribed")
)

// WithPush serves web push's routes from p.
func WithPush(p Push) Option {
	return func(a *API) { a.push = p }
}

// PushKeyResponse is the deployment's VAPID public key: an uncompressed P-256 point, base64url, which a
// page passes to the Push API as its applicationServerKey.
type PushKeyResponse struct {
	Key string `json:"key"`
}

// PushSubscribeRequest is a device's subscription, as the Push API's PushSubscription says it: its endpoint
// and its keys, each base64url.
type PushSubscribeRequest struct {
	Endpoint string            `json:"endpoint"`
	Keys     PushSubscribeKeys `json:"keys"`
	// ExpirationTime is what a browser's subscription says of its own end, taken so its serialised
	// subscription is posted as it is, and not read: a push service's 404 or 410 says when it ended.
	ExpirationTime *int64 `json:"expirationTime,omitempty"`
}

// PushSubscribeKeys are a subscription's keys: the device's P-256 public key and its 16-byte
// authentication secret.
type PushSubscribeKeys struct {
	P256dh string `json:"p256dh"`
	Auth   string `json:"auth"`
}

// PushDeviceResponse is one of a person's subscribed devices: its id, its push service (google, mozilla,
// apple, microsoft or other, read from its endpoint), when it was subscribed, and whether the session
// asking made it.
type PushDeviceResponse struct {
	ID          string `json:"id"`
	Service     string `json:"service"`
	CreatedAt   string `json:"created_at"`
	ThisSession bool   `json:"this_session"`
}

// PushDeviceList is a person's subscribed devices, newest first, and GitHub's id for the person whose they are,
// which a page holds to its own session's before it shows them: two reads of one browser can be two people's.
type PushDeviceList struct {
	GitHubID int64                `json:"github_id"`
	Devices  []PushDeviceResponse `json:"devices"`
}

var (
	refusePushOff = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this deployment does not send web push"}
	refusePushToToken = &Refusal{http.StatusForbidden, CodeForbidden,
		"web push is a signed-in session's: a token or a key holds no device"}
	refusePushSubscription = &Refusal{http.StatusBadRequest, CodeBadRequest,
		"the subscription is not one billet sends to: an https endpoint on an allowed push service, a P-256 " +
			"key and a 16-byte secret"}
	refusePushTooMany = &Refusal{http.StatusConflict, CodeConflict,
		"this person has as many devices subscribed as one may; remove one first"}
	refuseNoPushDevice     = &Refusal{http.StatusNotFound, CodeNotFound, "no such device"}
	refusePushNoSealingKey = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"this deployment holds no sealing key yet; an operator makes one with `billet sealing key init`"}
	refusePushSessionEnded = &Refusal{http.StatusUnauthorized, CodeSignInAgain,
		"the session ended while the device was being subscribed; sign in again"}
)

// pushRoutes are web push's routes.
func pushRoutes() []Route {
	refusals := []int{http.StatusForbidden, http.StatusNotImplemented}

	return []Route{
		{Method: http.MethodGet, Pattern: "/api/v1/push/key", OperationID: "getPushKey",
			Summary: "The deployment's VAPID public key, which a page subscribes a device with", Response: PushKeyResponse{},
			Refusals: refusals, SessionOnly: true},
		{Method: http.MethodGet, Pattern: "/api/v1/push/subscriptions", OperationID: "listPushDevices",
			Summary:  "The caller's devices subscribed to hear when their workspaces' agents finish or wait",
			Response: PushDeviceList{}, Refusals: refusals, SessionOnly: true},
		{Method: http.MethodPost, Pattern: "/api/v1/push/subscriptions", OperationID: "subscribePushDevice",
			Summary:  "Subscribe this device; the same device subscribing again replaces its subscription",
			Response: PushDeviceResponse{}, Status: http.StatusCreated, Request: PushSubscribeRequest{},
			Refusals: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusConflict,
				http.StatusNotImplemented}, SessionOnly: true},
		{Method: http.MethodDelete, Pattern: "/api/v1/push/subscriptions/{id}", OperationID: "removePushDevice",
			Summary: "Remove one of the caller's devices; the caller's devices left", Response: PushDeviceList{},
			PathParameter: "id", Refusals: []int{http.StatusForbidden, http.StatusNotFound, http.StatusNotImplemented},
			SessionOnly: true},
	}
}

// pushOwner is the person a push request is for, by GitHub's id, or why it is refused: push off first,
// then anything that is not a signed-in GitHub person's session.
func (a *API) pushOwner(g *webauth.Grant) (int64, *Refusal) {
	if a.push == nil {
		return 0, refusePushOff
	}
	// A TOKEN OR A KEY CARRIES NO SESSION, so the session alone is the test, as the host choices' is.
	if g.IsApplication() || g.Principal.SessionID == "" {
		return 0, refusePushToToken
	}
	id, ok := g.Principal.GitHubID()
	if !ok {
		return 0, refuseNotGitHub
	}

	return id, nil
}

// pushRefusal words what the backend refused.
func (a *API) pushRefusal(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrPushOff):
		a.writeRefusal(w, refusePushOff)
	case errors.Is(err, ErrPushSubscription):
		a.writeRefusal(w, refusePushSubscription)
	case errors.Is(err, ErrTooManyPushDevices):
		a.writeRefusal(w, refusePushTooMany)
	case errors.Is(err, ErrPushSessionEnded):
		a.writeRefusal(w, refusePushSessionEnded)
	case errors.Is(err, ErrPushNoSealingKey):
		a.writeRefusal(w, refusePushNoSealingKey)
	default:
		WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "web push could not be read just now")
	}
}

func (a *API) pushKey(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	if _, refused := a.pushOwner(g); refused != nil {
		a.writeRefusal(w, refused)

		return
	}
	key, err := a.push.PublicKey(r.Context())
	if err != nil {
		a.pushRefusal(w, err)

		return
	}
	WriteJSON(w, http.StatusOK, PushKeyResponse{Key: key})
}

// pushDevices answers ownerID's devices, the caller's session's marked.
func (a *API) pushDevices(w http.ResponseWriter, r *http.Request, g *webauth.Grant, ownerID int64) {
	devices, err := a.push.Devices(r.Context(), ownerID)
	if err != nil {
		a.pushRefusal(w, err)

		return
	}
	out := PushDeviceList{GitHubID: ownerID, Devices: make([]PushDeviceResponse, 0, len(devices))}
	for _, d := range devices {
		out.Devices = append(out.Devices, PushDeviceResponse{ID: d.ID, Service: d.Service, CreatedAt: d.CreatedAt,
			ThisSession: d.SessionID == g.Principal.SessionID})
	}
	WriteJSON(w, http.StatusOK, out)
}

func (a *API) listPushDevices(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	owner, refused := a.pushOwner(g)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}
	a.pushDevices(w, r, g, owner)
}

func (a *API) subscribePush(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	owner, refused := a.pushOwner(g)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	var req PushSubscribeRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}
	p256dh, errP := base64.RawURLEncoding.DecodeString(req.Keys.P256dh)
	auth, errA := base64.RawURLEncoding.DecodeString(req.Keys.Auth)
	if errP != nil || errA != nil || req.Endpoint == "" {
		a.writeRefusal(w, refusePushSubscription)

		return
	}

	id, err := a.push.Subscribe(r.Context(), owner, g.Principal.SessionID, req.Endpoint, p256dh, auth)
	if err != nil {
		a.pushRefusal(w, err)

		return
	}

	devices, err := a.push.Devices(r.Context(), owner)
	if err != nil {
		a.pushRefusal(w, err)

		return
	}
	for _, d := range devices {
		if d.ID == id {
			WriteJSON(w, http.StatusCreated, PushDeviceResponse{ID: d.ID, Service: d.Service, CreatedAt: d.CreatedAt,
				ThisSession: d.SessionID == g.Principal.SessionID})

			return
		}
	}
	WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the subscription was kept and could not be read back")
}

func (a *API) removePush(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	owner, refused := a.pushOwner(g)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}
	removed, err := a.push.Remove(r.Context(), owner, g.Principal.SessionID, r.PathValue("id"))
	if err != nil {
		a.pushRefusal(w, err)

		return
	}
	if !removed {
		a.writeRefusal(w, refuseNoPushDevice)

		return
	}
	a.pushDevices(w, r, g, owner)
}
