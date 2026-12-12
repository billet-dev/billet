package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
)

// hostingWorkspaces is the workspace backend with host choices: what it answers, and what it was
// asked.
type hostingWorkspaces struct {
	*fakeWorkspaces

	choices []alloc.HostChoice
	err     error
	asked   []string
}

func (h *hostingWorkspaces) HostChoices(_ context.Context, o api.WorkspaceOwner, repository, golden string,
	task bool,
) (string, []alloc.HostChoice, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.asked = append(h.asked, o.Login+" "+repository+" "+golden+" "+map[bool]string{true: "task", false: "plain"}[task])
	if h.err != nil {
		return "", nil, h.err
	}

	return strings.Repeat("ab", 16), h.choices, nil
}

const hostsPath = "/api/v1/workspace-hosts"

// THE HOST CHOICES ARE A HOST'S NAME AND STATE FOR EVERYONE, AND ITS FREE FIGURES ONLY FOR THE PEOPLE
// WHO SEE THE FLEET (#519): the backend is asked for the repository, the golden and whether there is
// a task; a repository the caller does not see is answered as one with no golden, in the same words,
// and asks the backend nothing.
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
	if code != http.StatusOK || out.Golden != strings.Repeat("ab", 16) || len(out.Hosts) != 3 ||
		out.Hosts[0].Name != "ubuntu-01" || out.Hosts[0].State != "room" || out.Hosts[1].State != "full" ||
		out.Hosts[2].State != "no_golden" || strings.Contains(string(body), "free_") {
		t.Errorf("a person's choices: %d %s", code, body)
	}

	code, out, body = read(viewing, hostsPath+"?repository=acme/api&golden="+strings.Repeat("cd", 16)+"&task=true")
	if code != http.StatusOK || out.Hosts[0].FreeVCPU == nil || *out.Hosts[0].FreeVCPU != 12 ||
		out.Hosts[0].FreeMemoryBytes == nil || *out.Hosts[0].FreeMemoryBytes != int64(24*config.GiB) {
		t.Errorf("a fleet viewer's choices: %d %s", code, body)
	}
	if want := []string{"octocat acme/api  plain", "octocat acme/api " + strings.Repeat("cd", 16) + " task"}; len(h.asked) != 2 ||
		h.asked[0] != want[0] || h.asked[1] != want[1] {
		t.Errorf("the backend was asked %q; want %q", h.asked, want)
	}

	// ANOTHER'S REPOSITORY AND ONE WITH NO GOLDEN ARE ONE ANSWER, and the first asks nothing.
	code, unseen := send(t, plain, me, http.MethodGet, hostsPath, hostsPath+"?repository=globex/x", "")
	h.err = api.ErrNoGoldenToChoose
	code2, none := send(t, plain, me, http.MethodGet, hostsPath, hostsPath+"?repository=acme/api", "")
	if code != http.StatusConflict || code2 != code || !bytes.Equal(unseen, none) || len(h.asked) != 3 {
		t.Errorf("another's repository: %d %s; one with no golden: %d %s; asked %d", code, unseen, code2, none,
			len(h.asked))
	}

	for _, bad := range []string{"?repository=api", "?repository=acme/api&golden=nope", "?repository=acme/api&task=yes",
		"?repository=acme/api&extra=1", ""} {
		if code, _ := send(t, plain, me, http.MethodGet, hostsPath, hostsPath+bad, ""); code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, code)
		}
	}

	// A BACKEND WITHOUT CHOICES offers none.
	if code, _ := send(t, workspacesAPI(t, backend()), me, http.MethodGet, hostsPath,
		hostsPath+"?repository=acme/api", ""); code != http.StatusNotImplemented {
		t.Errorf("a backend without host choices: %d", code)
	}
}
