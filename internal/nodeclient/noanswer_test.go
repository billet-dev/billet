package nodeclient_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/billet-dev/billet/internal/nodeclient"
)

// noAnswerMarked is the node's view of nodeclient's mark on a silent ask.
type noAnswerMarked interface {
	error
	NoAnswer()
}

// A KILL-SWITCH ASK NO CONTROLLER ANSWERED SAYS SO TO A PACKAGE THAT CANNOT IMPORT THIS ONE
// (#1773): the node's one-shot cache decisions ask again only such an ask, so an error a
// controller answered with must never say it, and silence must.
func TestOnlyAnAskNoControllerAnsweredSaysNoAnswer(t *testing.T) {
	t.Parallel()

	answering := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	t.Cleanup(answering.Close)

	for name, tc := range map[string]struct {
		base string
		want bool
	}{
		"no controller": {"http://" + deadAddress(t), true},
		"an answer":     {answering.URL, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c, err := nodeclient.New(nodeclient.Options{Node: "n1", Targets: []nodeclient.Target{{Base: tc.base}}})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = c.ActionsCacheAllowed(t.Context(), "acme", "api")
			if err == nil {
				t.Fatal("the ask succeeded; each case here is a failure")
			}
			if marked, _ := errors.AsType[noAnswerMarked](err); (marked != nil) != tc.want {
				got := marked != nil
				t.Errorf("the ask's error %v says no answer = %v, want %v", err, got, tc.want)
			}
		})
	}
}
