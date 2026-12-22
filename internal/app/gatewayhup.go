package app

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// GatewayHangups is each SIGHUP this process receives, until ctx ends or the stop it answers is called, as a gateway's
// reload (`systemctl reload billet-gateway`, #2200): caught from the call, before the gateway says it
// is ready, since a SIGHUP left to its default ends the process. Reloads asked faster than they are
// taken up are taken up once.
func GatewayHangups(ctx context.Context) (<-chan struct{}, func()) {
	hups := make(chan os.Signal, 1)
	signal.Notify(hups, syscall.SIGHUP)

	out := make(chan struct{}, 1)
	done := make(chan struct{})

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-hups:
				select {
				case out <- struct{}{}:
				default:
				}
			}
		}
	}()

	return out, func() {
		signal.Stop(hups)
		close(done)
	}
}
