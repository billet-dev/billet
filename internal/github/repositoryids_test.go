package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// namesServer is a GitHub answering acme/api's repository and the acme account as each body says,
// and a redirect for acme/old, which GitHub answers a renamed repository's old name with.
func namesServer(t *testing.T, repository, account string) (*runnerGroupPolicyClient, *bool) {
	t.Helper()

	key, _ := testKeyPKCS1(t)
	followed := false
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/22/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	})
	mux.HandleFunc("GET /repos/acme/api", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, repository) })
	mux.HandleFunc("GET /users/acme", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, account) })
	mux.HandleFunc("GET /repos/acme/old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/repos/acme/api", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /repositories/7", func(w http.ResponseWriter, _ *http.Request) {
		followed = true
		fmt.Fprint(w, repository)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return newRunnerGroupPolicyClient(defaultPolicyBounds, srv.URL, OrganizationTarget("acme"), 11, 22, key), &followed
}

// A NAME'S IDS ARE THE ONES GITHUB GIVES THE REPOSITORY OR ACCOUNT IT NAMES NOW (#519): each read whole,
// an answer naming another or missing an id refused, and a renamed repository's redirect never followed.
func TestANamesIDsAreTheOnesItNamesNow(t *testing.T) {
	t.Parallel()

	const repo = `{"full_name":"Acme/API","id":1428,"owner":{"id":3456}}`
	c, _ := namesServer(t, repo, `{"login":"ACME","id":3456}`)
	got, err := c.RepositoryIdentity(t.Context(), "acme", "api")
	if err != nil || got != (VisibleRepository{FullName: "Acme/API", ID: 1428, OwnerID: 3456}) {
		t.Errorf("RepositoryIdentity = %+v, %v", got, err)
	}
	if id, err := c.OwnerIdentity(t.Context(), "acme"); err != nil || id != 3456 {
		t.Errorf("OwnerIdentity = %d, %v", id, err)
	}

	for name, body := range map[string]string{
		"another repository": `{"full_name":"acme/web","id":1428,"owner":{"id":3456}}`,
		"no id":              `{"full_name":"acme/api","owner":{"id":3456}}`,
		"a zero id":          `{"full_name":"acme/api","id":0,"owner":{"id":3456}}`,
		"no owner":           `{"full_name":"acme/api","id":1428}`,
		"no name":            `{"id":1428,"owner":{"id":3456}}`,
	} {
		c, _ := namesServer(t, body, `{}`)
		if got, err := c.RepositoryIdentity(t.Context(), "acme", "api"); err == nil {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}
	for name, body := range map[string]string{
		"another account": `{"login":"globex","id":3456}`,
		"no id":           `{"login":"acme"}`,
		"a negative id":   `{"login":"acme","id":-1}`,
	} {
		c, _ := namesServer(t, repo, body)
		if id, err := c.OwnerIdentity(t.Context(), "acme"); err == nil {
			t.Errorf("%s: accepted %d", name, id)
		}
	}

	c, followed := namesServer(t, repo, `{}`)
	_, err = c.RepositoryIdentity(t.Context(), "acme", "old")
	var answer *APIError
	if !errors.As(err, &answer) || answer.Status != http.StatusMovedPermanently || *followed {
		t.Errorf("a renamed repository's old name = %v, followed %v; want the redirect as the answer", err, *followed)
	}
	if _, err := c.OwnerIdentity(t.Context(), "acme/x"); err == nil {
		t.Error("a login with a slash was read")
	}
}

// A PERMISSION IS READ BY THE REPOSITORY'S ID AND HELD TO THE ACCOUNT'S (#519): measured on 2026-12-12
// through the test App's installation, GET /repositories/{id}/collaborators/{login}/permission answers
// the account's permission with its id; an answer about another account is could-not-tell, and a
// permission billet does not know is refused.
func TestAPermissionIsReadByTheRepositorysIDAndHeldToTheAccounts(t *testing.T) {
	t.Parallel()

	serve := func(body string) *runnerGroupPolicyClient {
		key, _ := testKeyPKCS1(t)
		mux := http.NewServeMux()
		mux.HandleFunc("POST /app/installations/22/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		})
		mux.HandleFunc("GET /repositories/501/collaborators/mona/permission", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, body)
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		return newRunnerGroupPolicyClient(defaultPolicyBounds, srv.URL, OrganizationTarget("acme"), 11, 22, key)
	}

	c := serve(`{"permission":"write","user":{"id":9}}`)
	if got, err := c.RepositoryPermissionByID(t.Context(), 501, "mona", 9); err != nil || got != PermissionWrite {
		t.Errorf("RepositoryPermissionByID = %q, %v; want write", got, err)
	}
	for name, body := range map[string]string{
		"another account":   `{"permission":"write","user":{"id":10}}`,
		"no account":        `{"permission":"write"}`,
		"an unknown answer": `{"permission":"maintain","user":{"id":9}}`,
	} {
		if got, err := serve(body).RepositoryPermissionByID(t.Context(), 501, "mona", 9); err == nil {
			t.Errorf("%s: accepted %q", name, got)
		}
	}
	if _, err := c.RepositoryPermissionByID(t.Context(), 0, "mona", 9); err == nil {
		t.Error("a repository id of zero was read")
	}
}
