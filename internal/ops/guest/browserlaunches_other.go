//go:build !linux

package guest

// serveLaunches adopts nothing off Linux, where the engine never serves.
func serveLaunches() (string, error) { return "", nil }
