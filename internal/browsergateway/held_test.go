package browsergateway

import (
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"testing"
)

// THE GATEWAY SAYS HOW MANY SESSIONS IT HOLDS, EVERY REGISTRANT'S, ON ITS OWN SOCKET (#2200): none at
// first, then each node's alike, a forgotten one gone, so its host's converge restarts it only while
// it holds none.
func TestTheGatewaySaysHowManySessionsItHoldsOnItsOwnSocket(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, ownAccount)
	ctx := t.Context()

	if n, err := r.client.Held(ctx); err != nil || n != 0 {
		t.Fatalf("an empty gateway holds %d, %v; want 0", n, err)
	}

	a, b := Digest(sha256.Sum256([]byte("a"))), Digest(sha256.Sum256([]byte("b")))

	if err := r.client.Register(ctx, a, []string{"example.com"}); err != nil {
		t.Fatal(err)
	}

	// ANOTHER REGISTRANT'S counts as the asker's does.
	if err := r.reg.Register("node:remote", b, Rule{}); err != nil {
		t.Fatal(err)
	}

	if n, err := r.client.Held(ctx); err != nil || n != 2 {
		t.Errorf("the gateway holds %d, %v; want 2, every registrant's", n, err)
	}

	if err := r.client.Forget(ctx, a); err != nil {
		t.Fatal(err)
	}

	if n, err := r.client.Held(ctx); err != nil || n != 1 {
		t.Errorf("after a forget the gateway holds %d, %v; want 1", n, err)
	}
}

// A REMOTE NODE IS NOT TOLD HOW MANY SESSIONS THE GATEWAY HOLDS (#2200): it learns nothing of
// another node's.
func TestARemoteNodeIsNotToldHowManySessionsTheGatewayHolds(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)

	ans, err := r.node(key).ask(t.Context(), controlRequest{Op: opHeld})
	if !errors.Is(err, ErrControl) || ans.Held != nil {
		t.Errorf("a remote held request answered %+v, %v; want it refused as a request", ans, err)
	}
}

// AN ANSWER THAT DOES NOT SAY HOW MANY IS NO ANSWER (#2200): a gateway too old to know the request
// refuses it, and one that answers without a count is an error, never none.
func TestAnAnswerWithoutACountIsNone(t *testing.T) {
	t.Parallel()

	if _, err := controlAnswerErr(controlAnswer{Error: controlRefusedRequest}); !errors.Is(err, ErrControl) {
		t.Errorf("an older gateway's refusal is %v, want ErrControl", err)
	}

	r := newControlRig(t, ownAccount)

	held := -1
	if ans := (&ControlServer{Registry: r.reg}).answer("uid:0", controlRequest{Op: opHeld}); ans.Held == nil {
		t.Fatal("a held request answered no count")
	} else {
		held = *ans.Held
	}

	if held != 0 {
		t.Errorf("an empty registry answered %d", held)
	}
}
