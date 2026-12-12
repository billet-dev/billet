//go:build !linux

package guest

import (
	"context"
	"fmt"
	"runtime"

	"github.com/billet-dev/billet/internal/cli"
)

func forwardMicroVM(context.Context, cli.Env, bool) error {
	return fmt.Errorf("billet guest microvm forward runs inside a Linux guest, and this is %s", runtime.GOOS)
}
