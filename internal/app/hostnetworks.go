package app

import (
	"context"

	"github.com/billet-dev/billet/internal/provider"
)

// runHostNetworkWatch runs p's watch of the host's networks (#1467) until its stop, which waits for
// it; a provider with none is nothing to run.
func runHostNetworkWatch(ctx context.Context, p provider.Provider) func() {
	w, ok := p.(provider.HostNetworkWatcher)
	if !ok {
		return func() {}
	}

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)
		w.WatchHostNetworks(ctx)
	}()

	return func() {
		cancel()
		<-done
	}
}
