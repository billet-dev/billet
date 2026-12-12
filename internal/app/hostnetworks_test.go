package app

import (
	"context"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
)

// watchingProvider is a provider that says when its watch of the host's networks runs and ends.
type watchingProvider struct {
	provider.Provider

	started, ended chan struct{}
}

func (w *watchingProvider) Kind() config.ProviderKind { return config.ProviderFirecracker }

func (w *watchingProvider) WatchHostNetworks(ctx context.Context) {
	close(w.started)
	<-ctx.Done()
	close(w.ended)
}

// THE NODE RUNS ITS PROVIDER'S WATCH OF THE HOST'S NETWORKS (#1467), and its stop ends it and waits
// for it; a provider with none is nothing to run.
func TestTheNodeRunsItsProvidersHostNetworkWatch(t *testing.T) {
	t.Parallel()

	w := &watchingProvider{started: make(chan struct{}), ended: make(chan struct{})}
	stop := runHostNetworkWatch(t.Context(), w)

	select {
	case <-w.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the node did not run its provider's watch")
	}

	stop()

	select {
	case <-w.ended:
	default:
		t.Fatal("the watch's stop returned before the watch ended")
	}

	runHostNetworkWatch(t.Context(), &fakeNoWatch{})()
}

// fakeNoWatch is a provider without a watch.
type fakeNoWatch struct{ provider.Provider }
