package github

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// THE COMMENTS SET IS EXACTLY WHAT A COMMENT NEEDS (#519): no contents, no actions, and its manifest private
// and inactive.
func TestTheCommentsSetIsExactlyWhatACommentNeeds(t *testing.T) {
	t.Parallel()

	want := map[string]string{"metadata": "read", "pull_requests": "write"}
	if got := CommentsPermissions(); !maps.Equal(got, want) {
		t.Errorf("the comments set is %v, want %v", got, want)
	}

	m := NewCommentsManifest("c", "http://127.0.0.1:1/callback", "http://127.0.0.1:1/installed")
	if !maps.Equal(m.Permissions, want) || m.Public || m.HookAttributes == nil || m.HookAttributes.Active {
		t.Errorf("the comments manifest is not private, inactive and exactly the set: %+v", m)
	}

	CommentsPermissions()["contents"] = "write"
	if _, leaked := CommentsPermissions()["contents"]; leaked {
		t.Error("CommentsPermissions handed out the package's own map")
	}
}

// A COMMENTS APP IS CREATED BY THE SAME FLOW, asking for the comments set alone (the browser's manifest
// check holds the exact set), and verified against it.
func TestACommentsAppIsOnboardedWithItsOwnPermissionSet(t *testing.T) {
	fake := newFakeGitHub(t)
	fake.role = RoleComments
	fake.permissions = CommentsPermissions()

	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	b := &browser{t: t, fake: fake, client: srv.Client()}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	result, err := Onboard(ctx, OnboardOptions{
		Role:         RoleComments,
		Target:       OrganizationTarget("acme"),
		Name:         "billet-comments",
		OpenBrowser:  b.open,
		Log:          func(string, ...any) {},
		Client:       srv.Client(),
		InstallPoll:  20 * time.Millisecond,
		apiBase:      srv.URL,
		OnAppCreated: func(*App) error { return nil },
	})
	b.pending.Wait()

	if err != nil {
		t.Fatalf("Onboard: %v", err)
	}
	if result.Installation.ID != fake.installationID {
		t.Errorf("installation id = %d, want %d", result.Installation.ID, fake.installationID)
	}
	if b.manifests.Load() == 0 {
		t.Fatal("no manifest reached the browser, so its permission set was never checked")
	}
}

// AN INSTALLATION HOLDING THE WORKSPACES SET IS NOT A COMMENTS APP, refused after its key is saved.
func TestACommentsOnboardingRefusesAnInstallationWithAnotherSet(t *testing.T) {
	fake := newFakeGitHub(t)
	fake.role = RoleComments
	fake.permissions = WorkspacesPermissions()

	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	b := &browser{t: t, fake: fake, client: srv.Client()}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	saved := false

	_, err := Onboard(ctx, OnboardOptions{
		Role:         RoleComments,
		Target:       OrganizationTarget("acme"),
		OpenBrowser:  b.open,
		Log:          func(string, ...any) {},
		Client:       srv.Client(),
		InstallPoll:  20 * time.Millisecond,
		apiBase:      srv.URL,
		OnAppCreated: func(*App) error { saved = true; return nil },
	})
	b.pending.Wait()

	if err == nil || !strings.Contains(err.Error(), "permission mismatch") {
		t.Fatalf("a comments App holding contents was accepted: %v", err)
	}
	if !saved {
		t.Error("the key was not saved before the refusal, so the App is orphaned")
	}
}

// A COMMENTS ONBOARDING ASKS FOR NO ACTIONS AND NO RUNNER APP'S PULL REQUEST READ, refused before anything
// is spent.
func TestACommentsOnboardingAsksForNothingButItsSet(t *testing.T) {
	t.Parallel()

	for name, opts := range map[string]OnboardOptions{
		"actions":                          {Role: RoleComments, Actions: ActionsRead},
		"pull requests":                    {Role: RoleComments, PullRequests: true},
		"a workspaces App's pull requests": {Role: RoleWorkspaces, PullRequests: true},
	} {
		opts.Target = OrganizationTarget("acme")
		opts.Log = func(string, ...any) {}
		opts.OnAppCreated = func(*App) error { return nil }

		if _, err := Onboard(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "asks for no actions permission") {
			t.Errorf("%s: an onboarding asking for it was not refused: %v", name, err)
		}
	}
}

const exactCommentsInstallation = `{"id": 42, "permissions": {"metadata": "read", "pull_requests": "write"},
	"account": {"login": "acme", "type": "Organization"}}`

// VERIFIED LIVE EXACTLY, in both directions, with the same classification as the other Apps: an App
// holding the workspaces set, or the runner set, is a verdict, and GitHub down could-not-tell.
func TestVerifyCommentsAppHoldsTheExactSet(t *testing.T) {
	t.Parallel()

	srv, _ := verifyFake(t, http.StatusOK, exactCommentsInstallation)
	if inst, err := VerifyCommentsAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(),
		OrganizationTarget("acme"), 42); err != nil || inst.ID != 42 {
		t.Fatalf("an exact comments installation: %v, %+v", err, inst)
	}

	for name, body := range map[string]string{
		"the workspaces set": `{"id": 42, "permissions": {"metadata": "read", "contents": "write", "pull_requests": "write"}}`,
		"read alone":         `{"id": 42, "permissions": {"metadata": "read", "pull_requests": "read"}}`,
		"the runner set":     `{"id": 42, "permissions": {"metadata": "read", "organization_self_hosted_runners": "write"}}`,
	} {
		srv, _ := verifyFake(t, http.StatusOK, body)

		_, err := VerifyCommentsAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(), OrganizationTarget("acme"), 42)
		if err == nil || errors.Is(err, ErrAppUnverifiable) ||
			!strings.Contains(err.Error(), "holds other permissions than a comment needs") {
			t.Errorf("%s: not refused as a verdict: %v", name, err)
		}
	}

	// AN ANSWER WITHOUT PERMISSIONS SAYS NOTHING OF THEM: could-not-tell, never a verdict, for both second
	// Apps; an empty set is a verdict.
	for _, body := range []string{`{"id": 42}`, `{"id": 42, "permissions": null}`} {
		srv, _ := verifyFake(t, http.StatusOK, body)
		if _, err := VerifyCommentsAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(),
			OrganizationTarget("acme"), 42); !errors.Is(err, ErrAppUnverifiable) {
			t.Errorf("comments, %s: %v, want could-not-tell", body, err)
		}
		if _, err := VerifyWorkspacesAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(),
			OrganizationTarget("acme"), 42); !errors.Is(err, ErrAppUnverifiable) {
			t.Errorf("workspaces, %s: %v, want could-not-tell", body, err)
		}
	}
	empty, _ := verifyFake(t, http.StatusOK, `{"id": 42, "permissions": {}}`)
	if _, err := VerifyCommentsAppAt(t.Context(), empty.Client(), empty.URL, 7, testAppKey(),
		OrganizationTarget("acme"), 42); err == nil || errors.Is(err, ErrAppUnverifiable) {
		t.Errorf("an empty set is not a verdict: %v", err)
	}

	down, _ := verifyFake(t, http.StatusBadGateway, `{"message": "upstream error"}`)
	if _, err := VerifyCommentsAppAt(t.Context(), down.Client(), down.URL, 7, testAppKey(),
		OrganizationTarget("acme"), 42); !errors.Is(err, ErrAppUnverifiable) {
		t.Errorf("GitHub down is not could-not-tell: %v", err)
	}
}

// A COMMENTS APP'S REFUSAL NAMES ITS OWN ROLE, never a workspaces App's.
func TestCommentsMismatchesNameTheCommentsApp(t *testing.T) {
	t.Parallel()

	inst := &Installation{Permissions: map[string]string{"metadata": "read", "pull_requests": "write", "contents": "read"}}
	got := strings.Join(inst.CommentsPermissionMismatches(), "\n")
	if !strings.Contains(got, "contents: granted read, but a comments App never needs it") {
		t.Errorf("the mismatch does not name the comments App: %q", got)
	}
	// MEMBERS READ IS A WORKSPACES APP'S TOLERANCE ALONE: a comments App never reads them.
	members := map[string]string{"metadata": "read", "pull_requests": "write", "members": "read"}
	if got := (&Installation{Permissions: members}).CommentsPermissionMismatches(); len(got) != 1 ||
		!strings.Contains(got[0], "members: granted read, but a comments App never needs it") {
		t.Errorf("members: read on a comments App: %v", got)
	}
	ws := map[string]string{"metadata": "read", "contents": "write", "pull_requests": "write", "members": "read"}
	if got := (&Installation{Permissions: ws}).WorkspacesPermissionMismatches(); len(got) != 0 {
		t.Errorf("members: read is refused of a workspaces App: %v", got)
	}
}

// ONBOARDING HOLDS THE INSTALLATION TO WHAT EVERY VERIFICATION DOES (#2015): a suspended one is refused, and one
// answered without its permissions is could-not-tell, never read as every grant missing; the key is saved either way.
func TestOnboardingRefusesAnInstallationNoVerificationWould(t *testing.T) {
	for name, tc := range map[string]struct {
		raw        string
		want       string
		unverified bool
	}{
		"suspended": {raw: `{"id":%d,"account":{"login":"acme","type":"Organization"},` +
			`"permissions":{"metadata":"read","pull_requests":"write"},"suspended_at":"2026-12-14T00:00:00Z"}`,
			want: "SUSPENDED"},
		"no permissions": {raw: `{"id":%d,"account":{"login":"acme","type":"Organization"}}`,
			want: "without its permissions", unverified: true},
		"null permissions": {raw: `{"id":%d,"account":{"login":"acme","type":"Organization"},"permissions":null}`,
			want: "without its permissions", unverified: true},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeGitHub(t)
			fake.role = RoleComments
			fake.permissions = CommentsPermissions()
			fake.installationRaw = tc.raw

			srv := httptest.NewServer(fake.handler())
			defer srv.Close()

			b := &browser{t: t, fake: fake, client: srv.Client()}

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			saved := false
			_, err := Onboard(ctx, OnboardOptions{
				Role: RoleComments, Target: OrganizationTarget("acme"), OpenBrowser: b.open,
				Log: func(string, ...any) {}, Client: srv.Client(), InstallPoll: 20 * time.Millisecond,
				apiBase: srv.URL, OnAppCreated: func(*App) error { saved = true; return nil },
			})
			b.pending.Wait()

			if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, ErrAppUnverifiable) != tc.unverified {
				t.Errorf("onboarding = %v; want %q, could-not-tell %v", err, tc.want, tc.unverified)
			}
			if !saved {
				t.Error("the key was not saved before the refusal")
			}
		})
	}
}

// THE RUNNER APP'S VERIFICATION READS AN ANSWER WITHOUT PERMISSIONS AS COULD-NOT-TELL TOO (#2015).
func TestVerifyAppReadsNoPermissionsAsCouldNotTell(t *testing.T) {
	t.Parallel()

	for _, body := range []string{`{"id": 42}`, `{"id": 42, "permissions": null}`} {
		srv, _ := verifyFake(t, http.StatusOK, body)
		if _, err := VerifyAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(), OrganizationTarget("acme"), 42,
			ActionsNone); !errors.Is(err, ErrAppUnverifiable) {
			t.Errorf("%s: %v, want could-not-tell", body, err)
		}
	}
}

// A PROVED INSTALLATION MISMATCH IS NEVER HIDDEN BY AN ANSWER WITHOUT PERMISSIONS (#2015): the id is compared
// first, so the check still fails on it.
func TestAnInstallationMismatchIsSaidWithoutPermissions(t *testing.T) {
	t.Parallel()

	srv, _ := verifyFake(t, http.StatusOK, `{"id": 43, "permissions": null}`)
	_, err := VerifyAppAt(t.Context(), srv.Client(), srv.URL, 7, testAppKey(), OrganizationTarget("acme"), 42,
		ActionsNone)
	if err == nil || errors.Is(err, ErrAppUnverifiable) || !strings.Contains(err.Error(), "installation_id 42") {
		t.Errorf("a mismatched installation without permissions: %v; want the mismatch, not could-not-tell", err)
	}
}
