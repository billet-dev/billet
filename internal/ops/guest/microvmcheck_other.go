//go:build !linux

package guest

import (
	"fmt"
	"runtime"

	"github.com/billet-dev/billet/internal/cli"
)

func checkMicroVM(cli.Env) error {
	return fmt.Errorf("billet guest microvm check runs inside a Linux image, and this is %s", runtime.GOOS)
}
