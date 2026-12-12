//go:build !linux

package guest

import (
	"context"
	"fmt"
	"runtime"

	"github.com/billet-dev/billet/internal/cli"
)

func agentMicroVM(context.Context, cli.Env, string, string, string) error {
	return fmt.Errorf("billet guest microvm agent runs inside a Linux guest, and this is %s", runtime.GOOS)
}
