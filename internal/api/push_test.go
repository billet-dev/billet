package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
)

// fakePush is web push's backend in memory: what it was asked, and devices by owner.
type fakePush struct {
	mu        sync.Mutex
	devices   map[int64][]api.PushDevice
	refuse    error
	subscribe []string
	// removedFrom is the session each removal was asked from.
	removedFrom []string
}

func (f *fakePush) PublicKey(context.Context) (string, error) { return "BPublicKey", nil }

func (f *fakePush) Subscribe(_ context.Context, ownerID int64, sessionID, endpoint string, p256dh, auth []byte,
) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.refuse != nil {
		return "", f.refuse
	}
	f.subscribe = append(f.subscribe, endpoint+" "+string(p256dh)+" "+string(auth))
	id := "d" + string(rune('0'+len(f.devices[ownerID])))
	f.devices[ownerID] = append([]api.PushDevice{{ID: id, Service: "google", CreatedAt: "2026-12-14T12:00:00Z",
		SessionID: sessionID}}, f.devices[ownerID]...)

	return id, nil
}

func (f *fakePush) Devices(_ context.Context, ownerID int64) ([]api.PushDevice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]api.PushDevice(nil), f.devices[ownerID]...), nil
}

func (f *fakePush) Remove(_ context.Context, ownerID int64, sessionID, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.removedFrom = append(f.removedFrom, sessionID)

	for i, d := range f.devices[ownerID] {
		if d.ID == id {
			f.devices[ownerID] = append(f.devices[ownerID][:i], f.devices[ownerID][i+1:]...)

			return true, nil
		}
	}

	return false, nil
}

func pushAPI(t *testing.T, p api.Push) *api.API {
	t.Helper()

	opts := []api.Option{}
	if p != nil {
		opts = append(opts, api.WithPush(p))
	}
	a, err := api.New(&fakeJobs{}, nil, nil, nil, func() time.Time { return now }, opts...)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	return a
}

const subscribeBody = `{"endpoint":"https://fcm.googleapis.com/fcm/send/x","keys":{"p256dh":"cG9pbnQ","auth":"c2VjcmV0"}}`

// A SIGNED-IN PERSON SUBSCRIBES THIS DEVICE, LISTS THEIR DEVICES AND REMOVES ONE (#519): by GitHub's id for
// them, from their session, the device's keys decoded from base64url and the device they asked from marked.
func TestAPersonSubscribesListsAndRemovesTheirDevices(t *testing.T) {
	t.Parallel()

	f := &fakePush{devices: map[int64][]api.PushDevice{1001: {{ID: "old", Service: "apple",
		CreatedAt: "2026-12-01T00:00:00Z", SessionID: "another session"}}}}
	a := pushAPI(t, f)
	g := person(t, "")

	code, body := get(t, a, g, "/api/v1/push/key", "/api/v1/push/key")
	var key api.PushKeyResponse
	if err := json.Unmarshal(body, &key); err != nil || code != http.StatusOK || key.Key != "BPublicKey" {
		t.Fatalf("the key answered %d %s", code, body)
	}

	code, body = send(t, a, g, http.MethodPost, "/api/v1/push/subscriptions", "/api/v1/push/subscriptions",
		subscribeBody)
	var made api.PushDeviceResponse
	if err := json.Unmarshal(body, &made); err != nil || code != http.StatusCreated || !made.ThisSession ||
		made.Service != "google" {
		t.Fatalf("subscribing answered %d %s", code, body)
	}
	if len(f.subscribe) != 1 || f.subscribe[0] != "https://fcm.googleapis.com/fcm/send/x point secret" {
		t.Errorf("the backend was asked %q", f.subscribe)
	}

	code, body = get(t, a, g, "/api/v1/push/subscriptions", "/api/v1/push/subscriptions")
	var list api.PushDeviceList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Devices) != 2 ||
		list.GitHubID != 1001 ||
		!list.Devices[0].ThisSession || list.Devices[1].ThisSession || list.Devices[1].ID != "old" {
		t.Errorf("the list answered %d %s", code, body)
	}

	code, body = send(t, a, g, http.MethodDelete, "/api/v1/push/subscriptions/{id}", "/api/v1/push/subscriptions/old", "")
	var left api.PushDeviceList
	if err := json.Unmarshal(body, &left); err != nil || code != http.StatusOK || len(left.Devices) != 1 ||
		left.GitHubID != 1001 || left.Devices[0].ID == "old" {
		t.Errorf("removing answered %d %s", code, body)
	}
	// ASKED AS THE CALLER'S OWN SESSION, which the ledger holds to standing, though another session made the
	// device.
	if len(f.removedFrom) != 1 || f.removedFrom[0] == "" || f.removedFrom[0] != g.Principal.SessionID {
		t.Errorf("the removal was asked from %q, want the caller's session %q", f.removedFrom, g.Principal.SessionID)
	}
	if code, body := send(t, a, g, http.MethodDelete, "/api/v1/push/subscriptions/{id}",
		"/api/v1/push/subscriptions/old", ""); code != http.StatusNotFound {
		t.Errorf("removing a device that is not theirs answered %d %s", code, body)
	}
}

// WEB PUSH IS A SIGNED-IN PERSON'S SESSION ALONE, AND OFF UNLESS ON: a token, an application's key, an
// issuer's subject with no GitHub account and a deployment without push are each refused, asking the backend
// nothing.
func TestWebPushIsASessionsAloneAndOffUnlessOn(t *testing.T) {
	t.Parallel()

	f := &fakePush{devices: map[int64][]api.PushDevice{}}
	a := pushAPI(t, f)

	unlinked := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindOIDC, Issuer: "corp",
		Subject: "someone", SessionID: "s"}, testScope(nil, []string{"acme/api"}), now.Add(time.Hour))
	t.Cleanup(unlinked.End)

	for name, c := range map[string]struct {
		g    *webauth.Grant
		want int
	}{
		"a token":                   {person(t, lease(5), webauth.ScopeWorkspaces), http.StatusForbidden},
		"an application's key":      {keyGrant(t, wsID(7), wsID(8)), http.StatusForbidden},
		"an issuer's subject alone": {unlinked, http.StatusForbidden},
	} {
		for _, route := range []struct{ method, pattern, target, body string }{
			{http.MethodGet, "/api/v1/push/key", "/api/v1/push/key", ""},
			{http.MethodGet, "/api/v1/push/subscriptions", "/api/v1/push/subscriptions", ""},
			{http.MethodPost, "/api/v1/push/subscriptions", "/api/v1/push/subscriptions", subscribeBody},
			{http.MethodDelete, "/api/v1/push/subscriptions/{id}", "/api/v1/push/subscriptions/x", ""},
		} {
			if code, body := send(t, a, c.g, route.method, route.pattern, route.target, route.body); code != c.want {
				t.Errorf("%s: %s %s answered %d %s, want %d", name, route.method, route.target, code, body, c.want)
			}
		}
	}
	if len(f.subscribe) != 0 {
		t.Errorf("a refused request reached the backend: %q", f.subscribe)
	}

	off := pushAPI(t, nil)
	if code, body := get(t, off, person(t, ""), "/api/v1/push/key", "/api/v1/push/key"); code != http.StatusNotImplemented {
		t.Errorf("push off answered %d %s, want 501", code, body)
	}
}

// A SUBSCRIPTION THE BACKEND WILL NOT KEEP IS SAID AS WHAT IT IS: not one billet sends to (400), one device
// too many (409), and keys that are not base64url refused before the backend is asked.
func TestARefusedSubscriptionIsSaidAsWhatItIs(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		refuse error
		body   string
		want   int
	}{
		"not one billet sends to": {errors.Join(api.ErrPushSubscription, errors.New("x")), subscribeBody,
			http.StatusBadRequest},
		"too many devices": {errors.Join(api.ErrTooManyPushDevices, errors.New("x")), subscribeBody,
			http.StatusConflict},
		"no sealing key": {errors.Join(api.ErrPushNoSealingKey, errors.New("x")), subscribeBody,
			http.StatusServiceUnavailable},
		"keys that are not base64url": {nil, `{"endpoint":"https://x","keys":{"p256dh":"*","auth":"c2VjcmV0"}}`,
			http.StatusBadRequest},
		"no endpoint": {nil, `{"endpoint":"","keys":{"p256dh":"cG9pbnQ","auth":"c2VjcmV0"}}`, http.StatusBadRequest},
		"a member it does not know": {nil, `{"endpoint":"https://x","extra":null,"keys":{"p256dh":"cG9pbnQ","auth":"c2VjcmV0"}}`,
			http.StatusBadRequest},
	} {
		f := &fakePush{devices: map[int64][]api.PushDevice{}, refuse: c.refuse}
		a := pushAPI(t, f)
		if code, body := send(t, a, person(t, ""), http.MethodPost, "/api/v1/push/subscriptions",
			"/api/v1/push/subscriptions", c.body); code != c.want {
			t.Errorf("%s: answered %d %s, want %d", name, code, body, c.want)
		} else if errors.Is(c.refuse, api.ErrPushNoSealingKey) && !strings.Contains(string(body), "billet sealing key init") {
			// SAID AS WHAT AN OPERATOR DOES, never as a read to try again.
			t.Errorf("%s: answered %s, which names no command", name, body)
		}
		if c.refuse == nil && len(f.subscribe) != 0 {
			t.Errorf("%s: the backend was asked", name)
		}
	}
}

// A BROWSER'S SUBSCRIPTION IS TAKEN AS IT SERIALISES ITSELF: its expirationTime, null or a time, is taken and
// not read, and the endpoint and keys are what the backend is asked with.
func TestABrowsersSerialisedSubscriptionIsTaken(t *testing.T) {
	t.Parallel()

	for _, expiry := range []string{"null", "1765000000000"} {
		f := &fakePush{devices: map[int64][]api.PushDevice{}}
		a := pushAPI(t, f)
		body := `{"endpoint":"https://x","expirationTime":` + expiry + `,"keys":{"p256dh":"cG9pbnQ","auth":"c2VjcmV0"}}`
		if code, answer := send(t, a, person(t, ""), http.MethodPost, "/api/v1/push/subscriptions",
			"/api/v1/push/subscriptions", body); code != http.StatusCreated {
			t.Errorf("expirationTime %s: answered %d %s", expiry, code, answer)
		}
		if len(f.subscribe) != 1 || f.subscribe[0] != "https://x point secret" {
			t.Errorf("expirationTime %s: the backend was asked %+v", expiry, f.subscribe)
		}
	}
}
