package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const theNewHead = "2222222222222222222222222222222222222222"

// changesRepo is GitHub as a rebuild's poll reads it: a default branch's head, tagged with its
// sha, and a comparison of any commit with it.
type changesRepo struct {
	f *workspacesFake

	mu sync.Mutex
	// head is the default branch's commit; headStatus, when set, is answered instead.
	head       string
	headStatus int
	// compareStatus, compareBody and files answer a comparison: a set status with its body, or
	// the status written with each file as {filename, previous_filename}.
	status        string
	compareStatus int
	compareBody   string
	files         [][2]string
	// padding is bytes of patch added to each file, to grow the answer.
	padding int
	// routes is every read in order, with the conditional tag and the comparison's base and
	// head it named.
	routes []string
}

func newChangesRepo(t *testing.T) (*changesRepo, WorkspaceTokens) {
	t.Helper()

	f := newWorkspacesFake(t)
	f.minted = func(repoID int64) map[string]any {
		return map[string]any{
			"token": mintedTok + "_build", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions":          map[string]any{"contents": "read", "metadata": "read"},
			"repository_selection": "selected",
			"repositories":         []any{map[string]any{"id": repoID, "full_name": "acme/widgets"}},
		}
	}

	c := &changesRepo{f: f, head: theNewHead, status: "ahead"}

	mux := http.NewServeMux()
	mux.Handle("/", f.handler())

	honoured := func(w http.ResponseWriter, r *http.Request) bool {
		if r.PathValue("id") != fmt.Sprint(fakeRepoID) {
			t.Errorf("a read named repository %s, not the token's %d", r.PathValue("id"), fakeRepoID)
		}

		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

		f.mu.Lock()
		revoked := slices.Contains(f.revokedBearers, bearer)
		f.mu.Unlock()

		if bearer != mintedTok+"_build" || revoked {
			w.WriteHeader(http.StatusUnauthorized)

			return false
		}

		return true
	}

	mux.HandleFunc("GET /repositories/{id}/commits/HEAD", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/vnd.github.sha" {
			t.Errorf("the head was read asking for %q, want the sha media type", r.Header.Get("Accept"))
		}

		c.mu.Lock()
		c.routes = append(c.routes, "head:"+r.Header.Get("If-None-Match"))
		head, status := c.head, c.headStatus
		c.mu.Unlock()

		if !honoured(w, r) {
			return
		}

		tag := `"` + head + `"`

		switch {
		case status != 0:
			w.WriteHeader(status)
		case r.Header.Get("If-None-Match") == tag:
			w.WriteHeader(http.StatusNotModified)
		default:
			w.Header().Set("ETag", tag)
			if _, err := w.Write([]byte(head)); err != nil {
				t.Errorf("write the head: %v", err)
			}
		}
	})

	mux.HandleFunc("GET /repositories/{id}/compare/{basehead}", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("per_page") != "1" {
			t.Errorf("a comparison was asked at %q commits a page, want 1", r.URL.Query().Get("per_page"))
		}

		c.mu.Lock()
		c.routes = append(c.routes, "compare:"+r.PathValue("basehead"))
		status, body, files, padding, word := c.compareStatus, c.compareBody, c.files, c.padding, c.status
		c.mu.Unlock()

		if !honoured(w, r) {
			return
		}

		if status != 0 {
			w.WriteHeader(status)

			if _, err := w.Write([]byte(body)); err != nil && !pastTheBound(body) {
				t.Errorf("write the comparison: %v", err)
			}

			return
		}

		list := make([]map[string]any, 0, len(files))
		for _, f := range files {
			entry := map[string]any{"filename": f[0], "status": "modified", "patch": strings.Repeat("x", padding)}
			if f[1] != "" {
				entry["previous_filename"], entry["status"] = f[1], "renamed"
			}

			list = append(list, entry)
		}

		out, err := json.Marshal(map[string]any{"status": word, "ahead_by": 1, "behind_by": 0, "total_commits": 1,
			"commits": []any{map[string]any{"sha": theNewHead}}, "files": list})
		if err != nil {
			t.Error(err)
		}

		if _, err := w.Write(out); err != nil && !pastTheBound(string(out)) {
			t.Errorf("write the comparison: %v", err)
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return c, NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey())
}

// pastTheBound says a comparison's answer is longer than billet reads of one. The client stops at
// its bound and closes the connection, which is what such a case tests, so the server's write of
// the rest may meet a reset (#1987: 3 of 20 runs, `connection reset by peer`); a write of an
// answer that fits must still succeed.
func pastTheBound(body string) bool { return len(body) > maxCompareResponse }

func (c *changesRepo) asked() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.routes)
}

// everyBuildTokenRevoked fails t unless a read minted exactly one token and revoked it.
func everyBuildTokenRevoked(t *testing.T, c *changesRepo) {
	t.Helper()

	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	if !slices.Equal(c.f.revokedBearers, []string{mintedTok + "_build"}) {
		t.Fatalf("revoked %v, want the read's one token", c.f.revokedBearers)
	}
}

// A HEAD THAT MOVED IS COMPARED WITH THE GOLDEN'S COMMIT (#1588): the files that changed, a
// renamed one by both its names, read by the repository's id, its tag kept for the next read,
// and the read's token revoked.
func TestAMovedHeadIsComparedWithTheGoldensCommit(t *testing.T) {
	t.Parallel()

	c, w := newChangesRepo(t)
	c.files = [][2]string{{"package-lock.json", ""}, {"docker/app.Dockerfile", "Dockerfile"}}

	got, err := w.ChangesSince(t.Context(), "acme/widgets", fakeRepoID, theCommit, "")
	if err != nil {
		t.Fatalf("ChangesSince: %v", err)
	}

	if got.NotModified || got.Head != theNewHead || got.ETag != `"`+theNewHead+`"` || !got.Compared ||
		got.Truncated || got.RepositoryID != fakeRepoID {
		t.Fatalf("changes = %+v", got)
	}

	if want := []string{"package-lock.json", "docker/app.Dockerfile", "Dockerfile"}; !slices.Equal(got.Files, want) {
		t.Fatalf("files = %v, want %v", got.Files, want)
	}

	if want := []string{"head:", "compare:" + theCommit + "..." + theNewHead}; !slices.Equal(c.asked(), want) {
		t.Fatalf("asked %v, want %v", c.asked(), want)
	}

	everyBuildTokenRevoked(t, c)
}

// A HEAD GITHUB SAYS IS UNCHANGED IS NotModified, asked on the tag the last read kept, and
// nothing else is read.
func TestAnUnchangedHeadIsNotCompared(t *testing.T) {
	t.Parallel()

	c, w := newChangesRepo(t)

	got, err := w.ChangesSince(t.Context(), "acme/widgets", fakeRepoID, theCommit, `"`+theNewHead+`"`)
	if err != nil {
		t.Fatalf("ChangesSince: %v", err)
	}

	if !got.NotModified || got.Compared || got.Head != "" || len(got.Files) != 0 {
		t.Fatalf("changes = %+v, want NotModified alone", got)
	}

	if want := []string{`head:"` + theNewHead + `"`}; !slices.Equal(c.asked(), want) {
		t.Fatalf("asked %v, want %v", c.asked(), want)
	}

	everyBuildTokenRevoked(t, c)
}

// A HEAD THAT IS THE GOLDEN'S COMMIT, or a read with no commit to compare, compares nothing.
func TestAHeadAtTheGoldensCommitComparesNothing(t *testing.T) {
	t.Parallel()

	for name, base := range map[string]string{"the same commit": theNewHead, "no commit": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c, w := newChangesRepo(t)

			got, err := w.ChangesSince(t.Context(), "acme/widgets", fakeRepoID, base, "")
			if err != nil {
				t.Fatalf("ChangesSince: %v", err)
			}

			if got.Compared || got.NotModified || got.Head != theNewHead {
				t.Fatalf("changes = %+v", got)
			}

			if !slices.Equal(c.asked(), []string{"head:"}) {
				t.Fatalf("asked %v", c.asked())
			}
		})
	}
}

// A COMPARISON THAT CANNOT LIST EVERY FILE IS TRUNCATED, saying why: GitHub's cap reached, an
// answer past billet's bound, or a head not ahead of the golden's commit.
func TestAComparisonThatCannotListEveryFileIsTruncated(t *testing.T) {
	t.Parallel()

	many := make([][2]string, maxCompareFiles)
	for i := range many {
		many[i][0] = fmt.Sprintf("f%d", i)
	}

	for name, tc := range map[string]struct {
		files   [][2]string
		status  string
		padding int
		why     string
		listed  int
	}{
		"at GitHub's cap":        {files: many, status: "ahead", why: "lists at most 300", listed: maxCompareFiles},
		"past billet's bound":    {files: many[:20], status: "ahead", padding: maxCompareResponse / 16, why: "past the"},
		"behind the golden":      {files: many[:1], status: "behind", why: "is not ahead"},
		"diverged from it":       {files: many[:1], status: "diverged", why: "is not ahead"},
		"one short of the cap":   {files: many[:maxCompareFiles-1], status: "ahead", listed: maxCompareFiles - 1},
		"identical in its files": {files: nil, status: "identical"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c, w := newChangesRepo(t)
			c.files, c.status, c.padding = tc.files, tc.status, tc.padding

			got, err := w.ChangesSince(t.Context(), "acme/widgets", fakeRepoID, theCommit, "")
			if err != nil {
				t.Fatalf("ChangesSince: %v", err)
			}

			if got.Truncated != (tc.why != "") || !strings.Contains(got.TruncatedWhy, tc.why) {
				t.Fatalf("truncated %v (%q), want %v saying %q", got.Truncated, got.TruncatedWhy, tc.why != "",
					tc.why)
			}

			if len(got.Files) != tc.listed {
				t.Fatalf("%d files read, want %d", len(got.Files), tc.listed)
			}

			everyBuildTokenRevoked(t, c)
		})
	}
}

// ANYTHING ELSE IS COULD-NOT-TELL, never a repository with nothing changed: a status GitHub
// did not answer whole, a comparison it refused, or one that is not a comparison; each with
// the read's token revoked.
func TestAChangesReadThatCannotTellSaysSo(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(c *changesRepo){
		"a head not found":              func(c *changesRepo) { c.headStatus = http.StatusNotFound },
		"a head GitHub could not serve": func(c *changesRepo) { c.headStatus = http.StatusBadGateway },
		"a head that is no commit":      func(c *changesRepo) { c.head = "main" },
		"a 304 asked on no tag":         func(c *changesRepo) { c.headStatus = http.StatusNotModified },
		"a comparison not found": func(c *changesRepo) {
			c.compareStatus, c.compareBody = http.StatusNotFound, `{"message":"Not Found"}`
		},
		"a comparison that timed out": func(c *changesRepo) {
			c.compareStatus, c.compareBody = http.StatusInternalServerError, `{"message":"timeout"}`
		},
		"a status billet does not know": func(c *changesRepo) { c.status = "sideways" },
		// AN ERROR PAGE PAST THE BOUND IS NO COMPARISON, never a truncated one.
		"an error page past the bound": func(c *changesRepo) {
			c.compareStatus, c.compareBody = http.StatusBadGateway, strings.Repeat("x", maxCompareResponse+1)
		},
		"a document with no files": func(c *changesRepo) {
			c.compareStatus, c.compareBody = http.StatusOK, `{"status":"ahead"}`
		},
		"a file with no name": func(c *changesRepo) {
			c.compareStatus, c.compareBody = http.StatusOK, `{"status":"ahead","files":[{"filename":""}]}`
		},
		"a field named twice": func(c *changesRepo) {
			c.compareStatus, c.compareBody = http.StatusOK, `{"status":"ahead","status":"ahead","files":[]}`
		},
		"an answer carrying the token": func(c *changesRepo) {
			c.files = [][2]string{{mintedTok + "_build", ""}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c, w := newChangesRepo(t)
			set(c)

			got, err := w.ChangesSince(t.Context(), "acme/widgets", fakeRepoID, theCommit, "")
			if !Undecided(err) {
				t.Fatalf("ChangesSince = %+v, %v; want could-not-tell", got, err)
			}

			if strings.Contains(err.Error(), mintedTok) {
				t.Fatalf("the error quotes the token: %v", err)
			}

			everyBuildTokenRevoked(t, c)
		})
	}
}

// A NAME THAT NOW NAMES ANOTHER REPOSITORY IS SAID SO, its head never read.
func TestARepositoryWhoseNameMovedIsNotRead(t *testing.T) {
	t.Parallel()

	c, w := newChangesRepo(t)

	_, err := w.ChangesSince(t.Context(), "acme/widgets", fakeRepoID+1, theCommit, "")
	if !errors.Is(err, ErrRepositoryMoved) {
		t.Fatalf("ChangesSince = %v, want ErrRepositoryMoved", err)
	}

	if len(c.asked()) != 0 {
		t.Fatalf("asked %v of a repository that is not the golden's", c.asked())
	}

	everyBuildTokenRevoked(t, c)
}

// A GOLDEN'S COMMIT THAT IS NOT ONE, or a repository outside the App's target, mints nothing.
func TestAChangesReadRefusesWhatItCannotAsk(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ repository, base string }{
		"a short commit":       {"acme/widgets", "0123456"},
		"a branch":             {"acme/widgets", "main"},
		"another owner's repo": {"other/widgets", theCommit},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c, w := newChangesRepo(t)

			if _, err := w.ChangesSince(t.Context(), tc.repository, fakeRepoID, tc.base, ""); err == nil {
				t.Fatal("ChangesSince read what it cannot ask")
			}

			c.f.mu.Lock()
			minted := len(c.f.mintJWTs)
			c.f.mu.Unlock()

			if minted != 0 || len(c.asked()) != 0 {
				t.Fatalf("minted %d tokens and asked %v", minted, c.asked())
			}
		})
	}
}
