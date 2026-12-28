package app

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/billet-dev/billet/internal/fakeactions"
	billetgithub "github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/scaleset"
)

// BOTH ADAPTERS SAY WHICH RUNNER GITHUB DELETED, and zero for one it does not list: the id is what
// the listener and the node wire record as proof that a runner is over (#2665), and an adapter that
// dropped it would leave every such machine running.
func TestTheAssembledAdaptersSayWhichRunnerGitHubDeleted(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		listed string
		want   int64
	}{
		"listed":     {`{"count":1,"value":[{"id":79,"name":"billet-l1","runnerScaleSetId":9}]}`, 79},
		"not listed": {`{"count":0,"value":[]}`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := fakeactions.New(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, tc.listed)

					return
				}

				w.WriteHeader(http.StatusNoContent)
			})

			client, err := scaleset.New(scaleset.Config{
				Target: billetgithub.OrganizationTarget("acme"), GitHubURL: fake.URL, ClientID: "12345",
				InstallationID: 67890, PrivateKey: fake.PrivateKeyPEM(),
			}, nil)
			if err != nil {
				t.Fatalf("scaleset.New: %v", err)
			}

			if got, err := (Provisioner{Client: client}).RemoveRunner(t.Context(), 79, "billet-l1"); err != nil ||
				got != tc.want {
				t.Errorf("the listener's adapter = %d, %v; want %d", got, err, tc.want)
			}

			if got, err := (NodeJIT{Client: client}).RemoveRunner(t.Context(), 79, "billet-l1"); err != nil ||
				got != tc.want {
				t.Errorf("the node wire's adapter = %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}
