package ceph

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

// registryCall answers, for a fake that models nothing of the discard registry (#1518), any call
// naming its image: a create, a write and a removal succeed, and a listing is empty. It says
// whether args named it.
func registryCall(args []string) ([]byte, bool) {
	if !slices.ContainsFunc(args, func(a string) bool {
		return strings.HasSuffix(a, "/"+discardsImage) || strings.HasSuffix(a, "/"+capturesImage)
	}) {
		return nil, false
	}

	if slices.Contains(args, "list") {
		return []byte("{}"), true
	}

	return nil, true
}

// fakeImageID is the id a fake answers for an image it was given none for: stable, and one
// checkTrashEntryID admits.
func fakeImageID(name string) string {
	sum := sha256.Sum256([]byte(name))

	return hex.EncodeToString(sum[:7])
}
