package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/server"
)

// AN ASSEMBLED TARGET READS A RUN'S REPOSITORY IDS (#519): the sweep asserts the reader on each tier's
// target as BuildTargets makes it, so a target that does not forward the read proves no job's repository
// in any deployment, and the sweep's own tests, which hand it a reader, would never see it.
func TestAnAssembledTargetReadsARunsRepositoryIDs(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/22/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`,
			time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	})
	mux.HandleFunc("GET /repos/acme/api/actions/runs/31", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"id":31,"repository":{"full_name":"acme/api","id":1428,"owner":{"id":3456}}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	servers, _, err := BuildTargets([]Target{{Config: config.GitHubTarget{Name: "first", Org: "acme",
		InstallationID: 22}, Client: restClient(t, 22, srv.URL)}})
	if err != nil {
		t.Fatalf("BuildTargets: %v", err)
	}
	reader, ok := servers[0].Provisioner.(server.RunIdentities)
	if !ok {
		t.Fatal("an assembled target reads no run's repository ids")
	}
	got, err := reader.RunIdentity(t.Context(), "acme", "api", 31)
	if err != nil || got.RepositoryID != 1428 || got.OwnerID != 3456 || got.Repository != "acme/api" {
		t.Errorf("RunIdentity through the target = %+v, %v; want GitHub's ids", got, err)
	}
}
