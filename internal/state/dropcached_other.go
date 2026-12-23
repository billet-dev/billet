//go:build !linux

package state

// dropCached does nothing: no other host says what memory it has, so none reads a
// ledger ahead and none has this to undo.
func dropCached(string) error {
	return nil
}
