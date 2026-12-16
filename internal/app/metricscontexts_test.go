package app

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/metrics"
	"github.com/billet-dev/billet/internal/server"
)

// contextObjectsFake counts what a test sets, and says which store it was asked of.
type contextObjectsFake struct {
	n     int
	err   error
	asked []string
}

func (f *contextObjectsFake) ContextBlobsFailing(_ context.Context, store string) (int, error) {
	f.asked = append(f.asked, store)

	return f.n, f.err
}

// THE CONTROL PLANE'S LEDGER SOURCE SERVES THE GAUGE WHERE IT KEEPS CONTEXTS, and not
// otherwise: the family is in the source the role serves, not only in a helper.
func TestTheControlPlaneServesTheContextObjectsGauge(t *testing.T) {
	t.Parallel()

	a := newHomesAllocator(t)
	tier := metricsTestTier()

	declares := func(cfg *config.Config) bool {
		cfg.Tiers = []config.Tier{tier}
		cp := &ControlPlane{allocator: a, cfg: cfg, listenerTimings: &server.ListenerTimings{}}

		for _, f := range cp.LedgerMetrics().families {
			if f.Name == familyContextObjectsFailing {
				return true
			}
		}

		return false
	}

	kept := &config.Config{Server: &config.ServerConfig{Browsers: &config.BrowsersConfig{
		Contexts: &config.BrowserContextsConfig{Store: config.BrowserContextStore{Directory: "/srv/contexts"}}}}}

	if !declares(kept) {
		t.Error("the control plane's ledger metrics do not serve the contexts' objects gauge where it keeps contexts")
	}

	if declares(&config.Config{Server: &config.ServerConfig{Browsers: &config.BrowsersConfig{}}}) {
		t.Error("the control plane's ledger metrics serve the contexts' objects gauge where it keeps none")
	}
}

// THE GAUGE NAMES THE STORE AS THE STORE NAMES ITSELF: the identity it asks by, made without
// the store, is the one a store made from the same block records on its versions, which the
// sweep lists by.
func TestTheGaugesStoreIsTheStoresOwnIdentity(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "contexts")

	for name, block := range map[string]*config.BrowserContextsConfig{
		"a bucket": {Store: config.BrowserContextStore{S3: &config.ObjectStoreS3{Bucket: "billet-contexts",
			Region: "us-west-2"}}},
		"a bucket behind an endpoint, with a trailing slash": {Store: config.BrowserContextStore{
			S3: &config.ObjectStoreS3{Bucket: " billet-contexts ", Region: "us-west-2", Prefix: "pilot",
				Endpoint: "https://objects.example.internal/"}}},
		"a directory": {Store: config.BrowserContextStore{Directory: dir}},
	} {
		store, err := NewContextStore(block)
		if err != nil {
			t.Fatalf("%s: NewContextStore: %v", name, err)
		}

		if got, want := contextStoreIdentity(block), store.Identity(); got != want {
			t.Errorf("%s: the gauge asks by %q, the store records %q", name, got, want)
		}
	}
}

// THE CONTEXTS' OBJECTS A SWEEP CANNOT REMOVE ARE A GAUGE (#1186): served beside the ledger's
// families where a store is named, asked of that store by the identity its versions record,
// absent where none is, and a read that fails fails the source rather than say none fail.
func TestTheContextObjectsASweepCannotRemoveAreAGauge(t *testing.T) {
	t.Parallel()

	base := MetricsSource{name: "ledger", families: []metrics.Family{{Name: "billet_nodes"}},
		read: func(context.Context) (metrics.Snapshot, error) { return metrics.Snapshot{}, nil }}

	kept := &config.Config{Server: &config.ServerConfig{Browsers: &config.BrowsersConfig{
		Contexts: &config.BrowserContextsConfig{Store: config.BrowserContextStore{
			S3: &config.ObjectStoreS3{Bucket: "billet-contexts", Region: "us-west-2"}}}}}}

	// NONE KEPT, NONE SERVED.
	none := &contextObjectsFake{n: 3}

	plain := withContextObjects(base, none, &config.Config{Server: &config.ServerConfig{}})
	if len(plain.families) != 1 {
		t.Errorf("a deployment that keeps no contexts serves %v", plain.families)
	}

	if snap, err := plain.read(t.Context()); err != nil || len(snap) != 0 || len(none.asked) != 0 {
		t.Errorf("a deployment that keeps no contexts read %v, %v and asked %v", snap, err, none.asked)
	}

	f := &contextObjectsFake{n: 3}
	src := withContextObjects(base, f, kept)

	if !slices.ContainsFunc(src.families, func(fam metrics.Family) bool {
		return fam.Name == familyContextObjectsFailing && len(fam.Labels) == 0
	}) {
		t.Fatalf("the source serves %v, want the contexts' objects failing with no label", src.families)
	}

	snap, err := src.read(t.Context())
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if got := snap[familyContextObjectsFailing]; len(got) != 1 || got[0].Value != 3 || len(got[0].Labels) != 0 {
		t.Errorf("the gauge reads %v, want 3", got)
	}

	if want := []string{"s3:us-west-2/billet-contexts/billet-browser-contexts"}; !slices.Equal(f.asked, want) {
		t.Errorf("the ledger was asked of %v, want the configured store's identity %v", f.asked, want)
	}

	// COULD NOT TELL IS NOT ZERO.
	f.err = errors.New("the ledger could not be read")
	if snap, err := src.read(t.Context()); err == nil {
		t.Errorf("a failed read answered %v", snap)
	}
}
