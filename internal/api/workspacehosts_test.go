package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/webauth"
)

// hostingWorkspaces is the workspace backend with host choices: what it answers, and what it was
// asked.
type hostingWorkspaces struct {
	*fakeWorkspaces

	off     bool
	choices []alloc.HostChoice
	sizes   goldenspec.Sizes
	err     error
	asked   []string
	// during runs as the choices are read.
	during func()
}

func (h *hostingWorkspaces) HostChoicesOffered() bool { return !h.off }

func (h *hostingWorkspaces) HostChoices(_ context.Context, o api.WorkspaceOwner, repository, golden, size string,
	task bool,
) (alloc.HostChoiceSet, error) {
	h.mu.Lock()
	asked := o.Login + " " + repository + " " + golden + " " + map[bool]string{true: "task", false: "plain"}[task]
	if size != "" {
		asked += " size=" + size
	}
	h.asked = append(h.asked, asked)
	during, err, choices, sizes := h.during, h.err, h.choices, h.sizes
	h.mu.Unlock()

	if during != nil {
		during()
	}

	set := alloc.HostChoiceSet{Hosts: choices, Sizes: sizes, Size: size}
	if size == "" && len(sizes) > 0 {
		set.Size = sizes[0].Name
	}

	return set, err
}

func (h *hostingWorkspaces) calls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]string(nil), h.asked...)
}

const hostsPath = "/api/v1/workspace-hosts"

// THE HOST CHOICES ARE A HOST'S NAME AND STATE FOR EVERYONE, AND ITS FREE FIGURES ONLY FOR THE PEOPLE
// WHO SEE THE FLEET (#519): the backend is asked for the repository, the golden and whether there is
// a task, and names no golden back; a repository the caller does not see is answered as one with no
// golden, in the same words, and asks the backend nothing.
func TestTheHostChoicesShowFiguresOnlyToTheFleet(t *testing.T) {
	t.Parallel()

	h := &hostingWorkspaces{fakeWorkspaces: backend(), choices: []alloc.HostChoice{
		{Name: "ubuntu-01", FreeVCPU: 12, FreeMemory: 24 * config.GiB},
		{Name: "ubuntu-02", Refusal: alloc.HostFull},
		{Name: "macos-01", Refusal: alloc.HostNoGolden},
	}}
	plain := workspacesAPI(t, h)
	viewing, err := api.New(&fakeJobs{}, h, nil, nil, func() time.Time { return now },
		api.WithFleet(&fakeFleet{}, func(id int64) bool { return id == 1001 }, false))
	if err != nil {
		t.Fatal(err)
	}
	me := person(t, "")

	read := func(a *api.API, path string) (int, api.HostChoicesResponse, []byte) {
		t.Helper()

		code, body := send(t, a, me, http.MethodGet, hostsPath, path, "")
		var out api.HostChoicesResponse
		if code == http.StatusOK {
			if err := json.Unmarshal(body, &out); err != nil {
				t.Fatalf("decode %s: %v", body, err)
			}
		}

		return code, out, body
	}

	code, out, body := read(plain, hostsPath+"?repository=acme/api")
	if code != http.StatusOK || len(out.Hosts) != 3 || out.Hosts[0].Name != "ubuntu-01" ||
		out.Hosts[0].State != apiwire.HostRoom || out.Hosts[1].State != apiwire.HostFull ||
		out.Hosts[2].State != apiwire.HostNoGolden ||
		strings.Contains(string(body), "free_") || strings.Contains(string(body), "golden\":") {
		t.Errorf("a person's choices: %d %s", code, body)
	}

	code, out, body = read(viewing, hostsPath+"?repository=acme/api&golden="+strings.Repeat("cd", 16)+"&task=true")
	if code != http.StatusOK || out.Hosts[0].FreeVCPU == nil || *out.Hosts[0].FreeVCPU != 12 ||
		out.Hosts[0].FreeMemoryBytes == nil || *out.Hosts[0].FreeMemoryBytes != int64(24*config.GiB) {
		t.Errorf("a fleet viewer's choices: %d %s", code, body)
	}
	want := []string{"octocat acme/api  plain", "octocat acme/api " + strings.Repeat("cd", 16) + " task"}
	if got := h.calls(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("the backend was asked %q; want %q", got, want)
	}

	// ANOTHER'S REPOSITORY AND ONE WITH NO GOLDEN ARE ONE ANSWER, and the first asks nothing.
	code, unseen := send(t, plain, me, http.MethodGet, hostsPath, hostsPath+"?repository=globex/x", "")
	if got := h.calls(); len(got) != 2 {
		t.Errorf("another's repository asked the backend: %q", got)
	}
	h.mu.Lock()
	h.err = api.ErrNoGoldenToChoose
	h.mu.Unlock()
	code2, none := send(t, plain, me, http.MethodGet, hostsPath, hostsPath+"?repository=acme/api", "")
	if code != http.StatusConflict || code2 != code || !bytes.Equal(unseen, none) {
		t.Errorf("another's repository: %d %s; one with no golden: %d %s", code, unseen, code2, none)
	}

	for _, bad := range []string{"?repository=api", "?repository=acme/api&golden=nope", "?repository=acme/api&task=yes",
		"?repository=acme/api&extra=1", "?repository=acme/api&size=" + strings.Repeat("s", 33),
		"?repository=acme/api&size=a%20b", "?repository=acme/api&size=large&golden=" + strings.Repeat("cd", 16)} {
		if code, _ := send(t, plain, me, http.MethodGet, hostsPath, hostsPath+bad, ""); code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, code)
		}
	}

	// A BACKEND WITHOUT CHOICES, or a deployment running no workspaces, offers none, whichever
	// repository is asked.
	if code, _ := send(t, workspacesAPI(t, backend()), me, http.MethodGet, hostsPath,
		hostsPath+"?repository=acme/api", ""); code != http.StatusNotImplemented {
		t.Errorf("a backend without host choices: %d", code)
	}
	off := workspacesAPI(t, &hostingWorkspaces{fakeWorkspaces: backend(), off: true})
	_, seen := send(t, off, me, http.MethodGet, hostsPath, hostsPath+"?repository=acme/api", "")
	_, other := send(t, off, me, http.MethodGet, hostsPath, hostsPath+"?repository=globex/x", "")
	if !bytes.Equal(seen, other) || !strings.Contains(string(seen), "not_offered") {
		t.Errorf("no workspaces: %s for a repository seen, %s for another's; want one not_offered", seen, other)
	}
}

// THE HOST CHOICES ARE JUDGED FOR THE SIZE ASKED FOR, AND SAY THE SIZES A CREATE MAY ASK FOR (#519):
// the backend is asked the size, and its sizes are answered by name and shape, in its order.
func TestTheHostChoicesSayTheSizes(t *testing.T) {
	t.Parallel()

	h := &hostingWorkspaces{fakeWorkspaces: backend(), choices: []alloc.HostChoice{{Name: "ubuntu-01"}},
		sizes: goldenspec.Sizes{{Name: "small", VCPU: 2, Memory: 4 * config.GiB},
			{Name: "large", VCPU: 8, Memory: 16 * config.GiB}}}
	a := workspacesAPI(t, h)

	code, body := send(t, a, person(t, ""), http.MethodGet, hostsPath, hostsPath+"?repository=acme/api&size=large", "")
	var out api.HostChoicesResponse
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.Size != "large" || len(out.Sizes) != 2 || out.Sizes[1].Name != "large" || out.Sizes[1].VCPU != 8 ||
		out.Sizes[1].MemoryBytes != int64(16*config.GiB) {
		t.Errorf("the sizes answered: %s", body)
	}
	if got := h.calls(); len(got) != 1 || got[0] != "octocat acme/api  plain size=large" {
		t.Errorf("the backend was asked %q", got)
	}
}

// A TOKEN IS NOT SHOWN THE CHOICES, which no repository it sees bounds; A GRANT ENDED WHILE THEY
// WERE READ IS TOLD SO, whatever the read found.
func TestTheHostChoicesAreASessionsAndSettledAgainstItsGrant(t *testing.T) {
	t.Parallel()

	h := &hostingWorkspaces{fakeWorkspaces: backend(), choices: []alloc.HostChoice{{Name: "ubuntu-01"}}}
	a := workspacesAPI(t, h)

	token := person(t, "tok-1", webauth.ScopeWorkspaces)
	if code, body := send(t, a, token, http.MethodGet, hostsPath, hostsPath+"?repository=acme/api", ""); code !=
		http.StatusForbidden || !strings.Contains(string(body), "signed-in session") || len(h.calls()) != 0 {
		t.Errorf("a token: %d %s, asked %q", code, body, h.calls())
	}

	// AN ISSUER'S BEARER, which carries neither a session nor billet's own token, is refused alike.
	bearer := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SubjectID: "1001"}, testScope(nil, []string{"acme/api"}), now.Add(time.Hour))
	t.Cleanup(bearer.End)
	if code, body := send(t, a, bearer, http.MethodGet, hostsPath, hostsPath+"?repository=acme/api", ""); code !=
		http.StatusForbidden || !strings.Contains(string(body), "signed-in session") || len(h.calls()) != 0 {
		t.Errorf("a bearer that is no session: %d %s, asked %q", code, body, h.calls())
	}

	// A TOKEN IS REFUSED THE SAME WHERE THE DEPLOYMENT OFFERS NO CHOICES.
	off := workspacesAPI(t, &hostingWorkspaces{fakeWorkspaces: backend(), off: true})
	if code, _ := send(t, off, token, http.MethodGet, hostsPath, hostsPath+"?repository=acme/api", ""); code !=
		http.StatusForbidden {
		t.Errorf("a token where no choices are offered: %d; want 403", code)
	}

	// A GRANT ENDED AS THE ANSWER IS MADE (while the fleet's figures are decided) hears it ended,
	// never the hosts.
	ending := person(t, "")
	viewing, err := api.New(&fakeJobs{}, h, nil, nil, func() time.Time { return now },
		api.WithFleet(&fakeFleet{}, func(int64) bool { ending.End(); return true }, false))
	if err != nil {
		t.Fatal(err)
	}
	if code, body := send(t, viewing, ending, http.MethodGet, hostsPath, hostsPath+"?repository=acme/api", ""); code !=
		http.StatusUnauthorized || strings.Contains(string(body), "ubuntu-01") {
		t.Errorf("a grant ended as the answer was made: %d %s; want 401 and no host", code, body)
	}

	for name, err := range map[string]error{"found": nil, "no golden": api.ErrNoGoldenToChoose} {
		g := person(t, "")
		h.mu.Lock()
		h.err, h.during = err, g.End
		h.mu.Unlock()
		if code, body := send(t, a, g, http.MethodGet, hostsPath, hostsPath+"?repository=acme/api", ""); code !=
			http.StatusUnauthorized {
			t.Errorf("%s with the grant ended meanwhile: %d %s; want 401", name, code, body)
		}
	}
}

// THE DOCUMENT OFFERS THE HOST CHOICES THE SESSION SCHEME ALONE, as the route answers a session alone.
func TestTheHostChoicesAreDocumentedAsASessions(t *testing.T) {
	t.Parallel()

	var doc struct {
		Paths map[string]map[string]struct {
			Security []map[string][]string `json:"security"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(api.Schema, &doc); err != nil {
		t.Fatal(err)
	}
	got := doc.Paths[hostsPath]["get"].Security
	if len(got) != 1 || len(got[0]) != 1 || got[0]["session"] == nil {
		t.Errorf("GET %s offers %v; want the session scheme alone", hostsPath, got)
	}
}

// THE DOCUMENT NAMES A HOST'S STATE AS EXACTLY THE THREE THE ROUTE ANSWERS (#1328): room, full and no_golden, the
// judgement of each host a create naming it would make, and no fourth no host is ever answered in.
func TestTheDocumentNamesTheHostStatesTheRouteAnswers(t *testing.T) {
	t.Parallel()

	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Enum []string `json:"enum"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(api.Schema, &doc); err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(slices.Values(doc.Components.Schemas["apiwire.HostChoice"].Properties["state"].Enum))
	want := []string{string(apiwire.HostFull), string(apiwire.HostNoGolden), string(apiwire.HostRoom)}
	if !slices.Equal(got, want) {
		t.Errorf("the document names a host's state as %v, want %v", got, want)
	}
}
