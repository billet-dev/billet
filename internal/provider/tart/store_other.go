//go:build !darwin

package tart

import "errors"

// readStoreVolume refuses: a tart store is kept only on macOS, where its volume is proved.
func readStoreVolume(string) (storeVolume, error) {
	return storeVolume{}, errors.New("a tart store's volume is proved only on macOS")
}
