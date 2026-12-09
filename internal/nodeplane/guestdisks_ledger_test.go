package nodeplane_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
)

// GUEST DISKS FROM AN OLDER PAIRING NEVER REACH THE LEDGER (#1761), driven through registration so a
// plane that recorded the field unchanged would fail. The body is hand-built, since no billet
// client sends the field below its version.
func TestGuestDisksFromAnOlderPairingNeverReachTheLedger(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		version int
		said    config.GuestDisks
		want    config.GuestDisks
	}{
		{"a pairing older than the field", nodeapi.VersionGuestDisks - 1, config.GuestDisksHolds, ""},
		{"the pairing that introduced it", nodeapi.VersionGuestDisks, config.GuestDisksDiffers,
			config.GuestDisksDiffers},
		{"a word that is not a state", nodeapi.VersionGuestDisks, "fine", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reg := &fakeRegistrar{}
			_, base := serve(t, &fakeStore{}, nodeplane.WithRegistrar(reg))

			body, err := json.Marshal(nodeapi.RegisterRequest{
				Version: tc.version, MinVersion: nodeapi.MinVersion, Release: "v0.4.0", GuestDisks: tc.said,
				Node: "n1", Provider: config.ProviderDocker, Deployment: deployment, VCPU: 8,
				Memory: 32 * config.GiB,
			})
			if err != nil {
				t.Fatalf("render the registration: %v", err)
			}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/v1/register",
				bytes.NewReader(body))
			if err != nil {
				t.Fatalf("build the request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")

			res, err := wireClient.Do(req)
			if err != nil {
				t.Fatalf("register: %v", err)
			}
			defer func() { _ = res.Body.Close() }()

			if res.StatusCode != http.StatusOK {
				t.Fatalf("the registration was refused with %d", res.StatusCode)
			}
			if got := reg.lastRegistration().GuestDisks; got != tc.want {
				t.Errorf("a registration declaring wire %d and guest disks %q put %q in the ledger, want %q",
					tc.version, tc.said, got, tc.want)
			}
		})
	}
}
