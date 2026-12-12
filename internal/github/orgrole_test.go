package github

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A PERSON'S ROLE IN AN ORGANISATION IS THREE ANSWERS, NEVER TWO (#519 phase 5d): an active owner,
// an active member, or not a member (not found, or pending); a refused token asks for a sign-in;
// anything else, the App lacking the permission included, is could-not-tell, never not an owner.
func TestAPersonsRoleInAnOrganisationIsThreeAnswers(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status  int
		body    string
		want    OrgRole
		unknown bool
		again   bool
	}{
		"an owner":           {200, `{"state":"active","role":"admin","organization":{"login":"Acme"}}`, OrgAdmin, false, false},
		"a member":           {200, `{"state":"active","role":"member","organization":{"login":"acme"}}`, OrgMember, false, false},
		"pending":            {200, `{"state":"pending","role":"admin","organization":{"login":"acme"}}`, OrgNotMember, false, false},
		"not found":          {404, `{"message":"Not Found"}`, OrgNotMember, false, false},
		"no permission":      {403, `{"message":"Resource not accessible by integration"}`, OrgRoleUnknown, true, false},
		"a refused token":    {401, `{"message":"Bad credentials"}`, OrgRoleUnknown, false, true},
		"another org":        {200, `{"state":"active","role":"admin","organization":{"login":"globex"}}`, OrgRoleUnknown, true, false},
		"no org":             {200, `{"state":"active","role":"admin"}`, OrgRoleUnknown, true, false},
		"an unknown role":    {200, `{"state":"active","role":"billing_manager","organization":{"login":"acme"}}`, OrgRoleUnknown, true, false},
		"an unknown state":   {200, `{"state":"invited","role":"admin","organization":{"login":"acme"}}`, OrgRoleUnknown, true, false},
		"a key named twice":  {200, `{"state":"active","role":"member","Role":"admin","organization":{"login":"acme"}}`, OrgRoleUnknown, true, false},
		"GitHub unavailable": {502, `bad gateway`, OrgRoleUnknown, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var path string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path = r.URL.Path
				w.WriteHeader(tc.status)
				answer(w, []byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			u := NewUserAuthAt(srv.URL, srv.URL, "Iv23li", ClientSecret("the-client-secret"))

			got, err := u.OrgRoleOf(t.Context(), UserToken{Access: "ghu_person"}, "acme")
			if path != "/user/memberships/orgs/acme" {
				t.Errorf("asked %q", path)
			}
			switch {
			case tc.again && !errors.Is(err, ErrSignInAgain):
				t.Errorf("err = %v, want ErrSignInAgain", err)
			case tc.unknown && (err == nil || errors.Is(err, ErrSignInAgain)):
				t.Errorf("err = %v, want could-not-tell", err)
			case !tc.unknown && !tc.again && err != nil:
				t.Errorf("err = %v, want an answer", err)
			}
			if got != tc.want {
				t.Errorf("role = %d, want %d", got, tc.want)
			}
		})
	}

	if _, err := (&UserAuth{}).OrgRoleOf(t.Context(), UserToken{Access: "ghu_person"}, "../x"); err == nil {
		t.Error("an organisation's name holding a path was asked for")
	}
}
