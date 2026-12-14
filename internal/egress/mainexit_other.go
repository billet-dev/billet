//go:build !linux

package egress

import "errors"

// ReadMainExit is could-not-tell off Linux, where no guest is routed by main.
func ReadMainExit() (MainExit, error) {
	return MainExit{}, errors.New("egress: this platform has no main table to read")
}
