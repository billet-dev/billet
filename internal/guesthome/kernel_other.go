//go:build !linux

package guesthome

import (
	"errors"
	"time"

	"github.com/billet-dev/billet/internal/kmsg"
)

func readKernel() (kmsg.Log, time.Duration, error) {
	return kmsg.Log{}, 0, errors.New("guesthome: a guest's kernel log is read on Linux alone")
}
