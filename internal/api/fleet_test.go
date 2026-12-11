package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
)

const fleetPattern = "/api/v1/fleet"

// fakeFleet answers the fleet it holds, or its error, and counts its reads.
type fakeFleet struct {
	fleet api.Fleet
	err   error
	reads int
}

func (f *fakeFleet) Fleet(context.Context) (api.Fleet, error) {
	f.reads++

	return f.fleet, f.err
}

func fleetAPI(t *testing.T, f api.FleetReader, viewers ...int64) *api.API {
	t.Helper()

	viewer := func(id int64) bool {
		for _, v := range viewers {
			if v == id {
				return true
			}
		}

		return false
	}
	a, err := api.New(&fakeJobs{}, nil, nil, nil, func() time.Time { return now }, api.WithFleet(f, viewer))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	return a
}

// fleetPersonGrant is a GitHub person's session, by GitHub's id for them.
func fleetPersonGrant(t *testing.T, id string) *webauth.Grant {
	t.Helper()

	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SubjectID: id, SessionID: lease(998)}, webauth.NewScope(nil, nil), now.Add(time.Hour))
	t.Cleanup(g.End)

	return g
}

func sessionFleet(t *testing.T, a *api.API, g *webauth.Grant) bool {
	t.Helper()

	code, body := get(t, a, g, "/api/v1/session", "/api/v1/session")
	var s api.SessionResponse
	if err := json.Unmarshal(body, &s); err != nil || code != http.StatusOK {
		t.Fatalf("session: %d %v %s", code, err, body)
	}

	return s.Fleet
}

// THE FLEET IS ANSWERED TO A VIEWER THE DEPLOYMENT NAMES BY GITHUB'S ID (#519 phase 5), whole,
// and the session says so.
func TestTheFleetIsAnsweredToAViewer(t *testing.T) {
	t.Parallel()

	f := &fakeFleet{fleet: api.Fleet{MaxVCPU: 180, MaxMemoryBytes: 512 << 30, ReadAt: "2026-12-11T21:00:00Z",
		Hosts: []api.FleetHost{{Name: "host-01", Provider: "firecracker", State: api.HostDraining, VCPU: 120,
			MemoryBytes: 480 << 30, ChargedVCPU: 38, ChargedMemoryBytes: 148 << 30, JobLeases: 6, Computes: 2,
			CordonedAt: "2026-12-11T20:00:00Z"}},
		Tiers: []api.FleetTier{{Tier: "large", Waiting: 2, WaitingSince: "2026-12-11T20:57:00Z", HostShortage: true,
			ObservedAt: "2026-12-11T20:59:58Z"}}}}
	a := fleetAPI(t, f, 583231)
	viewer := fleetPersonGrant(t, "583231")

	code, body := get(t, a, viewer, fleetPattern, fleetPattern)
	if code != http.StatusOK {
		t.Fatalf("a viewer: %d %s", code, body)
	}
	var got api.Fleet
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Hosts) != 1 || got.Hosts[0] != f.fleet.Hosts[0] || len(got.Tiers) != 1 || got.Tiers[0] != f.fleet.Tiers[0] ||
		got.MaxVCPU != 180 || got.ReadAt != "2026-12-11T21:00:00Z" {
		t.Errorf("answered %+v, want %+v", got, f.fleet)
	}
	if !sessionFleet(t, a, viewer) {
		t.Error("a viewer's session does not say they see the fleet")
	}
}

// NOBODY ELSE SEES IT: a person the deployment does not name, one with no GitHub id, a token
// approved for workspaces and an application are each refused before the fleet is read.
func TestTheFleetIsRefusedToEveryoneElse(t *testing.T) {
	t.Parallel()

	f := &fakeFleet{}
	a := fleetAPI(t, f, 583231)

	token := webauth.NewTokenGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SubjectID: "583231", TokenID: "t"}, "https://billet.example.com/api/v1", nil,
		now.Add(time.Hour))
	t.Cleanup(token.End)

	for name, tc := range map[string]struct {
		g    *webauth.Grant
		code int
	}{
		"another person":    {fleetPersonGrant(t, "1001"), http.StatusForbidden},
		"no GitHub id":      {fleetPersonGrant(t, ""), http.StatusForbidden},
		"a workspace token": {token, http.StatusForbidden},
		"an application":    {keyGrant(t, "app-1", "key-1"), http.StatusForbidden},
	} {
		code, body := get(t, a, tc.g, fleetPattern, fleetPattern)
		if code != tc.code || codeOf(t, body) != api.CodeForbidden {
			t.Errorf("%s: %d %s, want %d forbidden", name, code, body, tc.code)
		}
	}
	if f.reads != 0 {
		t.Errorf("the fleet was read %d times for people who may not see it", f.reads)
	}
	if sessionFleet(t, a, fleetPersonGrant(t, "1001")) {
		t.Error("another person's session says they see the fleet")
	}
	// A VIEWER'S OWN WORKSPACE TOKEN LEARNS NOTHING OF IT: the route refuses the token, so its
	// session says no.
	if sessionFleet(t, a, token) {
		t.Error("a viewer's workspace token's session says it sees the fleet")
	}

	// A DEPLOYMENT THAT NAMES NOBODY SHOWS IT TO NOBODY.
	none, err := api.New(&fakeJobs{}, nil, nil, nil, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, none, fleetPersonGrant(t, "583231"), fleetPattern, fleetPattern); code != http.StatusForbidden {
		t.Errorf("a deployment with no fleet viewers answered %d, want 403", code)
	}
	if sessionFleet(t, none, fleetPersonGrant(t, "583231")) {
		t.Error("a deployment with no fleet viewers says someone sees it")
	}
}

// A FLEET THAT CANNOT BE READ IS COULD-NOT-TELL, never an empty fleet.
func TestAFleetThatCannotBeReadIsUnavailable(t *testing.T) {
	t.Parallel()

	a := fleetAPI(t, &fakeFleet{err: errors.New("database is locked")}, 583231)
	code, body := get(t, a, fleetPersonGrant(t, "583231"), fleetPattern, fleetPattern)
	if code != http.StatusServiceUnavailable || codeOf(t, body) != api.CodeUnavailable {
		t.Errorf("answered %d %s, want 503 unavailable", code, body)
	}
}
