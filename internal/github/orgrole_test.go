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
		"an owner":           {200, `{"state":"active","role":"admin","organization":{"login":"Kcme","id":42}}`, OrgAdmin, false, false},
		"a member":           {200, `{"state":"active","role":"member","organization":{"login":"kcme","id":42}}`, OrgMember, false, false},
		"pending":            {200, `{"state":"pending","role":"admin","organization":{"login":"kcme","id":42}}`, OrgNotMember, false, false},
		"not found":          {404, `{"message":"Not Found"}`, OrgNotMember, false, false},
		"no permission":      {403, `{"message":"Resource not accessible by integration"}`, OrgRoleUnknown, true, false},
		"a refused token":    {401, `{"message":"Bad credentials"}`, OrgRoleUnknown, false, true},
		"another org":        {200, `{"state":"active","role":"admin","organization":{"login":"globex","id":43}}`, OrgRoleUnknown, true, false},
		"no org":             {200, `{"state":"active","role":"admin"}`, OrgRoleUnknown, true, false},
		"an unknown role":    {200, `{"state":"active","role":"billing_manager","organization":{"login":"kcme","id":42}}`, OrgRoleUnknown, true, false},
		"an unknown state":   {200, `{"state":"invited","role":"admin","organization":{"login":"kcme","id":42}}`, OrgRoleUnknown, true, false},
		"a key named twice":  {200, `{"state":"active","role":"member","Role":"admin","organization":{"login":"kcme","id":42}}`, OrgRoleUnknown, true, false},
		"GitHub unavailable": {502, `bad gateway`, OrgRoleUnknown, true, false},
		"no org id":          {200, `{"state":"active","role":"admin","organization":{"login":"kcme"}}`, OrgRoleUnknown, true, false},
		// THE KELVIN SIGN, which strings.EqualFold folds to k.
		"a login out of ASCII": {200, `{"state":"active","role":"admin","organization":{"login":"\u212acme","id":42}}`, OrgRoleUnknown, true, false},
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

			m, err := u.OrgMembership(t.Context(), UserToken{Access: "ghu_person"}, "kcme")
			got := m.Role
			if path != "/user/memberships/orgs/kcme" {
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
			// THE ORGANISATION'S ID WITH AN ACTIVE ROLE, and none without one.
			if active := got == OrgAdmin || got == OrgMember; (active && m.OrgID != 42) || (!active && m.OrgID != 0) {
				t.Errorf("organisation id = %d with role %d", m.OrgID, got)
			}
		})
	}

	if _, err := (&UserAuth{}).OrgMembership(t.Context(), UserToken{Access: "ghu_person"}, "../x"); err == nil {
		t.Error("an organisation's name holding a path was asked for")
	}
}

// A 401 GITHUB SENT IS A REFUSAL OF THE TOKEN even when its body breaks off: never a read that
// failed, which would keep what was read before it.
func TestARefusedTokenWhoseBodyBreaksOffIsStillRefused(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusUnauthorized)
		answer(w, []byte(`{"mess`))
	}))
	t.Cleanup(srv.Close)
	u := NewUserAuthAt(srv.URL, srv.URL, "Iv23li", ClientSecret("the-client-secret"))

	if _, err := u.OrgMembership(t.Context(), UserToken{Access: "ghu_person"}, "kcme"); !errors.Is(err,
		ErrSignInAgain) {
		t.Errorf("a 401 whose body broke off: %v, want ErrSignInAgain", err)
	}
}
