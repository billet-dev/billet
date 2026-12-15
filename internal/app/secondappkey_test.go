package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awsssm"
	"github.com/billet-dev/billet/internal/config"
)

// fakeParameters is an identity store holding values by name, saying what it was asked.
type fakeParameters struct {
	mu     sync.Mutex
	values map[string]string
	err    error
	asked  []string
}

func (f *fakeParameters) Get(_ context.Context, name string) (awsssm.Parameter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, name)

	if f.err != nil {
		return awsssm.Parameter{}, f.err
	}

	v, ok := f.values[name]
	if !ok {
		return awsssm.Parameter{}, awsssm.ErrNotFound
	}

	return awsssm.Parameter{Name: name, Value: v}, nil
}

func (f *fakeParameters) askedOf() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.asked...)
}

// storedWorkspacesConfig is workspacesConfig under the aws-ssm identity backend, its
// workspaces App's key the store's (no path).
func storedWorkspacesConfig() *config.Config {
	cfg := workspacesConfig("/unused")
	cfg.GitHub.PrivateKeyPath = ""
	cfg.GitHub.WorkspacesApp.PrivateKeyPath = ""
	cfg.Server.Identity = &config.IdentityConfig{Backend: config.IdentitySSM,
		AWSSSM: &config.IdentitySSMConfig{Region: "us-west-2", Prefix: "/billet/prod"}}

	return cfg
}

// testKeyPEM is a key the validating reader accepts, as bytes.
func testKeyPEM(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile(writeTestKey(t))
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

// A SECOND APP'S KEY HAS A LEAF OF ITS OWN (#991): by the target's own name, and never
// any target's runner key's, whatever the targets are called.
func TestASecondAppsKeyHasALeafOfItsOwn(t *testing.T) {
	t.Parallel()

	ssm := &config.IdentitySSMConfig{Region: "us-west-2", Prefix: "/billet/prod"}

	for target, want := range map[string]string{
		config.DefaultTargetName: "/billet/prod/github-workspaces-app-key",
		"gadgets":                "/billet/prod/github-workspaces-app-key-gadgets",
	} {
		if got := WorkspacesKeyPath(ssm, target); got != want {
			t.Errorf("WorkspacesKeyPath(%q) = %s, want %s", target, got, want)
		}
	}

	if got := CommentsKeyPath(ssm, "gadgets"); got != "/billet/prod/github-comments-app-key-gadgets" {
		t.Errorf("CommentsKeyPath(gadgets) = %s", got)
	}

	// NO TARGET NAME MAKES ONE APP'S LEAF ANOTHER'S.
	names := []string{config.DefaultTargetName, "workspaces", "comments", "app-key", "workspaces-app-key",
		"github-workspaces-app-key", "gadgets"}
	seen := map[string]string{}

	for _, n := range names {
		runner := KeyPath(ssm, config.GitHubTarget{Name: n})
		for kind, path := range map[string]string{
			"runner": runner, "workspaces": WorkspacesKeyPath(ssm, n), "comments": CommentsKeyPath(ssm, n),
		} {
			if other, dup := seen[path]; dup {
				t.Errorf("%s is %s and %s %s's", path, other, kind, n)
			}

			seen[path] = kind + " " + n
		}
	}
}

// UNDER aws-ssm THE KEY IS THE STORE'S PARAMETER (#991): read by its name, an absent one
// fs.ErrNotExist as a missing file is, any other failure could-not-tell, a value that
// is no key refused, and a broker refused by name (#2149).
func TestASecondAppsKeyIsReadFromTheStore(t *testing.T) {
	t.Parallel()

	cfg := storedWorkspacesConfig()
	name := WorkspacesKeyPath(cfg.Server.IdentitySSM(), config.DefaultTargetName)
	store := &fakeParameters{values: map[string]string{name: testKeyPEM(t)}}
	params := func(*config.IdentitySSMConfig) keyParameters { return store }

	key, err := resolveSecondKey(t.Context(), cfg, params, workspacesSecond, config.DefaultTargetName, "")
	if err != nil || len(key) == 0 {
		t.Fatalf("a key the store holds: %v", err)
	}

	if got := store.askedOf(); len(got) != 1 || got[0] != name {
		t.Errorf("the store was asked %v, want %s", got, name)
	}

	absent := &fakeParameters{values: map[string]string{}}
	_, err = resolveSecondKey(t.Context(), cfg, func(*config.IdentitySSMConfig) keyParameters { return absent },
		workspacesSecond, config.DefaultTargetName, "")
	if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "store-key --workspaces") {
		t.Errorf("an absent parameter answered %v, want fs.ErrNotExist naming store-key --workspaces", err)
	}

	down := &fakeParameters{err: errors.New("connection reset")}
	_, err = resolveSecondKey(t.Context(), cfg, func(*config.IdentitySSMConfig) keyParameters { return down },
		workspacesSecond, config.DefaultTargetName, "")
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a store that could not answer answered %v, want could-not-tell, never an absent key", err)
	}

	junk := &fakeParameters{values: map[string]string{name: "not a key"}}
	_, err = resolveSecondKey(t.Context(), cfg, func(*config.IdentitySSMConfig) keyParameters { return junk },
		workspacesSecond, config.DefaultTargetName, "")
	if err == nil || !strings.Contains(err.Error(), "not a usable GitHub App private key") {
		t.Errorf("a value that is no key answered %v", err)
	}

	brokered := storedWorkspacesConfig()
	brokered.Server.Identity = nil
	brokered.Server.TokenBroker = &config.TokenBrokerConfig{URL: "https://broker.internal:8443"}

	_, err = resolveSecondKey(t.Context(), brokered, params, commentsSecond, config.DefaultTargetName, "")
	if err == nil || !strings.Contains(err.Error(), config.BrokerSecondAppsFollowUp) {
		t.Errorf("a brokered deployment answered %v, want a refusal citing %s", err, config.BrokerSecondAppsFollowUp)
	}

	// AND THE FILE BACKEND READS THE FILE, never the store.
	file := workspacesConfig(writeTestKey(t))
	untouched := &fakeParameters{}

	if _, err := resolveSecondKey(t.Context(), file, func(*config.IdentitySSMConfig) keyParameters { return untouched },
		workspacesSecond, config.DefaultTargetName, file.GitHub.WorkspacesApp.PrivateKeyPath); err != nil ||
		len(untouched.askedOf()) != 0 {
		t.Errorf("the file backend: %v, the store asked %v", err, untouched.askedOf())
	}
}

// A KEY READ FROM THE STORE IS KEPT FOR storedKeyFor AND NO LONGER: within it the store is
// not asked again, past it it is, and a failed read is never kept.
func TestAStoredKeyIsKeptForItsBoundAndNoLonger(t *testing.T) {
	t.Parallel()

	cfg := storedWorkspacesConfig()
	name := WorkspacesKeyPath(cfg.Server.IdentitySSM(), config.DefaultTargetName)
	store := &fakeParameters{values: map[string]string{}}

	now := time.Unix(1_800_000_000, 0)
	keys := &storedKeys{params: func(*config.IdentitySSMConfig) keyParameters { return store },
		now: func() time.Time { return now }, kept: map[string]storedKey{}}

	resolve := func() error {
		_, err := keys.resolve(t.Context(), cfg, workspacesSecond, config.DefaultTargetName, "")

		return err
	}

	// ABSENT FIRST, AND NOT KEPT: the next ask asks again.
	if err := resolve(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an absent key answered %v", err)
	}

	store.mu.Lock()
	store.values[name] = testKeyPEM(t)
	store.mu.Unlock()

	if err := resolve(); err != nil {
		t.Fatalf("the key once published: %v", err)
	}

	asked := len(store.askedOf())

	now = now.Add(storedKeyFor - time.Second)
	if err := resolve(); err != nil || len(store.askedOf()) != asked {
		t.Errorf("within its bound: %v, the store asked %d times, want %d", err, len(store.askedOf()), asked)
	}

	// REMOVED FROM THE STORE, IT REFUSES ONCE ITS BOUND HAS PASSED.
	store.mu.Lock()
	delete(store.values, name)
	store.mu.Unlock()

	now = now.Add(time.Second)
	if err := resolve(); !errors.Is(err, fs.ErrNotExist) || len(store.askedOf()) != asked+1 {
		t.Errorf("past its bound, the key removed: %v, the store asked %d times, want %d", err,
			len(store.askedOf()), asked+1)
	}
}

// THE CONTROL PLANE MINTS THROUGH THE STORE (#991): a WorkspaceAccess under aws-ssm builds its
// App from the store's parameter, never a file, and asks the store once within the bound.
func TestWorkspaceAccessReadsItsKeyFromTheStore(t *testing.T) {
	t.Parallel()

	cfg := storedWorkspacesConfig()
	name := WorkspacesKeyPath(cfg.Server.IdentitySSM(), config.DefaultTargetName)
	store := &fakeParameters{values: map[string]string{name: testKeyPEM(t)}}

	access := NewWorkspaceAccess(cfg)
	access.keys.params = func(*config.IdentitySSMConfig) keyParameters { return store }

	for range 3 {
		if _, err := access.tokensFor(t.Context(), "acme/web"); err != nil {
			t.Fatalf("tokensFor under the store: %v", err)
		}
	}

	if got := store.askedOf(); len(got) != 1 || got[0] != name {
		t.Errorf("the store was asked %v, want %s once", got, name)
	}

	if _, ok := access.apps[config.DefaultTargetName]; !ok {
		t.Error("no App was built from the store's key")
	}
}
