package state

import "testing"

// SeedLedgerForTests puts a ledger migrated once per test binary at a directory's billet.db:
// ledgertest's template, which this package's own tests cannot import (ledgertest imports
// state), handed in by seedhook_test.go, an external test file in the same binary.
var SeedLedgerForTests func(testing.TB, string)

// SeedLedgerOneBehindForTests is SeedLedgerForTests with every migration but the newest applied.
var SeedLedgerOneBehindForTests func(testing.TB, string)

// seededDir is a fresh directory holding a migrated ledger, for a test that is not about
// migrating one: under -race on a hosted runner a migration from empty took up to 17 s, and
// the package's tests opened some two hundred, which ran it past its job's 35-minute bound
// (run 48370445377, 2026-12-09).
func seededDir(t *testing.T) string {
	t.Helper()

	if SeedLedgerForTests == nil {
		t.Fatal("seedhook_test.go did not hand this package ledgertest's seed")
	}

	dir := t.TempDir()
	SeedLedgerForTests(t, dir)

	return dir
}

// seededDirOneBehind is seededDir with the newest migration still to apply, for a test of what the next open does
// about it.
func seededDirOneBehind(t *testing.T) string {
	t.Helper()

	if SeedLedgerOneBehindForTests == nil {
		t.Fatal("seedhook_test.go did not hand this package ledgertest's seed one behind")
	}

	dir := t.TempDir()
	SeedLedgerOneBehindForTests(t, dir)

	return dir
}
