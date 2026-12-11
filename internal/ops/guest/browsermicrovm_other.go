//go:build !linux

package guest

import (
	"context"
	"fmt"
	"runtime"

	"github.com/junioryono/billet/internal/cli"
)

// microvmServe is a MicroVM's engine's start; it runs only in a Linux guest.
type microvmServe struct {
	chrome, xvfb, state, browserDir, launches, egressSocket string
	devtoolsPort, egressPort                                int
	browserUser                                             string
	narrowed                                                bool
	args                                                    []string
}

func serveMicroVM(context.Context, cli.Env, microvmServe) error {
	return fmt.Errorf("billet guest browser serve --microvm runs inside a Linux guest, and this is %s", runtime.GOOS)
}
