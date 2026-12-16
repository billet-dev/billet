package app

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/metrics"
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

// THE CONTROL PLANE SERVES THE GAUGE: its ledger source is wrapped with it, over its own
// allocator and configuration.
func TestTheControlPlaneServesTheContextObjectsGauge(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("metricsledger.go")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(src), "return withContextObjects(withEFSTunnels(") ||
		!strings.Contains(string(src), "cp.allocator, cp.cfg, time.Now), cp.allocator, cp.cfg)") {
		t.Error("LedgerMetrics does not serve the contexts' objects a sweep cannot remove")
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
