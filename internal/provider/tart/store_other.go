//go:build linux

package tart

// readStoreVolume reads a store's identity alone: a tart store is kept only on macOS, so no volume elsewhere has a
// mount billet judges, and a configured store is refused by the judge for want of one.
func readStoreVolume(dir string) (storeVolume, error) {
	return readStoreIdentity(dir)
}
