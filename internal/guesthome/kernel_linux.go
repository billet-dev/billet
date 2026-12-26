package guesthome

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/kmsg"
)

// readKernel is the kernel's log as it holds it, and how long the guest has been up. A read that
// failed answers what it held, which says whether records were lost before it did.
func readKernel() (kmsg.Log, time.Duration, error) {
	log, err := kmsg.Read(time.Second)
	if err != nil {
		return log, 0, fmt.Errorf("guesthome: read the kernel's log: %w", err)
	}

	var up unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &up); err != nil {
		return kmsg.Log{}, 0, fmt.Errorf("guesthome: read the kernel's clock: %w", err)
	}

	return log, time.Duration(up.Nano()), nil
}
