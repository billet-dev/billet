package ceph

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// A VERIFICATION KEY IS NOT PROOF THE GENERATION IS STILL THERE.
//
// `@verified` resolved from metadata alone, so a key that outlived its snapshot --
// a reap that removed the snapshot and failed to remove the key, or a verify that
// raced one -- made every launch resolve to a generation that does not exist. The
// clone then fails, and the message is about a missing snapshot rather than about
// the alias that chose it.
func TestNewestVerifiedIgnoresGenerationsThatNoLongerExist(t *testing.T) {
	f := &verifiedFake{
		meta: []string{
			VerifiedKey + ".g20260814072427  2026-08-14T07:24:27Z",
			VerifiedKey + ".g20260815033431  2026-08-15T03:34:31Z",
		},
		// Only the older one still has a snapshot; the newer key is stale.
		snapshots: []string{"g20260814072427"},
	}

	got, found, err := verifiedClient(t, f).NewestVerified(t.Context(), "ubuntu-2404-x64")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	if !found {
		t.Fatal("nothing resolved, though one verified generation still exists")
	}

	if got.Name != "g20260814072427" {
		t.Fatalf("@verified resolved to %q, which has no snapshot; every launch would fail "+
			"on a missing generation rather than on the alias that chose it", got.Name)
	}
}

// AND WITH EVERY VERIFIED GENERATION GONE, the alias resolves to nothing rather
// than to the newest corpse.
func TestNewestVerifiedFindsNothingWhenEveryVerifiedGenerationIsGone(t *testing.T) {
	f := &verifiedFake{
		meta:      []string{VerifiedKey + ".g20260814072427  2026-08-14T07:24:27Z"},
		snapshots: []string{},
	}

	_, found, err := verifiedClient(t, f).NewestVerified(t.Context(), "ubuntu-2404-x64")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	if found {
		t.Fatal("@verified resolved to a generation whose snapshot is gone")
	}
}

// @VERIFIED IS RELATIVE TO THE HOST/GUEST CONTRACT DURING A ROLLING UPGRADE.
// Publishing the new guest must not make nodes on the prior binary select it;
// both generations remain verified, and each binary resolves its own newest one.
func TestNewestVerifiedForContractKeepsOldNodesOnTheirCompatibleGeneration(t *testing.T) {
	f := &verifiedFake{
		meta: []string{
			VerifiedKey + ".g20260814072427  2026-08-14T07:24:27Z",
			GuestContractKey + ".g20260814072427  6",
			VerifiedKey + ".g20260815033431  2026-08-15T03:34:31Z",
			GuestContractKey + ".g20260815033431  7",
		},
		snapshots: []string{"g20260814072427", "g20260815033431"},
	}

	client := verifiedClient(t, f)
	old, found, err := client.NewestVerifiedForContract(t.Context(), "ubuntu-2404-x64", "6")
	if err != nil {
		t.Fatalf("resolve old contract: %v", err)
	}
	if !found || old.Name != "g20260814072427" {
		t.Fatalf("old contract resolved to %q, found %v", old.Name, found)
	}

	current, found, err := client.NewestVerifiedForContract(t.Context(), "ubuntu-2404-x64", "7")
	if err != nil {
		t.Fatalf("resolve current contract: %v", err)
	}
	if !found || current.Name != "g20260815033431" {
		t.Fatalf("current contract resolved to %q, found %v", current.Name, found)
	}
}

func TestNewestVerifiedForContractDoesNotTrustMissingContractMetadata(t *testing.T) {
	f := &verifiedFake{
		meta:      []string{VerifiedKey + ".g20260815033431  2026-08-15T03:34:31Z"},
		snapshots: []string{"g20260815033431"},
	}

	_, found, err := verifiedClient(t, f).NewestVerifiedForContract(
		t.Context(), "ubuntu-2404-x64", "7")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if found {
		t.Fatal("a legacy verification with no contract metadata was treated as compatible")
	}
}

func TestNewestForContractFindsAnUnverifiedImportedGeneration(t *testing.T) {
	f := &verifiedFake{
		meta: []string{
			GuestContractKey + ".g20260814072427  7",
			GuestContractKey + ".g20260815033431  7",
		},
		snapshots: []string{"g20260814072427", "g20260815033431"},
	}

	got, found, err := verifiedClient(t, f).NewestForContract(
		t.Context(), "ubuntu-2404-x64", "7")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !found || got.Name != "g20260815033431" {
		t.Fatalf("matching imported generation = %q, found %v", got.Name, found)
	}
}

// verifiedFake answers the two questions NewestVerified asks: which keys the image
// carries, and which snapshots actually exist.
type verifiedFake struct {
	meta      []string
	snapshots []string
}

func (f *verifiedFake) run(_ context.Context, _ string, args []string) ([]byte, error) {
	switch subcommandOf(args) {
	case "image-meta":
		return []byte("There are " + strconv.Itoa(len(f.meta)) + " metadata on this image.\n" +
			strings.Join(f.meta, "\n") + "\n"), nil
	case "snap":
		entries := make([]string, 0, len(f.snapshots))
		for i, name := range f.snapshots {
			entries = append(entries, fmt.Sprintf(`{"id":%d,"name":%q}`, i+1, name))
		}

		return []byte("[" + strings.Join(entries, ",") + "]"), nil
	default:
		return []byte(""), nil
	}
}

func verifiedClient(t *testing.T, f *verifiedFake) *Client {
	t.Helper()

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"),
		withRunner(f.run))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

// WHAT A NODE OWES A VERIFICATION is its own newest import nobody verified, of this contract, still
// there, and newer than what is verified (#2416).
func TestWhatANodeOwesAVerification(t *testing.T) {
	const early, late = "g20260814072427", "g20260815033431"

	owes := func(gen, node string) string { return OwedKey + "." + gen + "  " + node }
	speaks := func(gen, contract string) string { return GuestContractKey + "." + gen + "  " + contract }
	passed := func(gen string) string { return VerifiedKey + "." + gen + "  2026-08-15T03:34:31Z" }

	for name, tc := range map[string]struct {
		meta  []string
		snaps []string
		want  string
	}{
		"its newest":              {[]string{owes(early, "n1"), owes(late, "n1"), speaks(early, "7"), speaks(late, "7")}, []string{early, late}, late},
		"over an older verified":  {[]string{owes(late, "n1"), speaks(late, "7"), passed(early), speaks(early, "7")}, []string{early, late}, late},
		"under a newer verified":  {[]string{owes(early, "n1"), speaks(early, "7"), passed(late), speaks(late, "7")}, []string{early, late}, ""},
		"verified though owed":    {[]string{owes(late, "n1"), speaks(late, "7"), passed(late)}, []string{late}, ""},
		"another node's":          {[]string{owes(late, "n2"), speaks(late, "7")}, []string{late}, ""},
		"another contract's":      {[]string{owes(late, "n1"), speaks(late, "6")}, []string{late}, ""},
		"one that is gone":        {[]string{owes(late, "n1"), speaks(late, "7")}, []string{early}, ""},
		"unverified and not owed": {[]string{speaks(late, "7")}, []string{late}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := &verifiedFake{meta: tc.meta, snapshots: tc.snaps}

			got, found, err := verifiedClient(t, f).OwedVerification(t.Context(), "ubuntu-2404-x64", "7", "n1")
			if err != nil || found != (tc.want != "") || got.Name != tc.want {
				t.Errorf("owed %q (found %v, %v), want %q", got.Name, found, err, tc.want)
			}
		})
	}
}

// AN IMPORT THAT IS TO BE VERIFIED SAYS SO BEFORE ITS SNAPSHOT EXISTS, or an interruption between the
// two would leave a generation nothing verifies; one that cannot say so makes none.
func TestAnImportRecordsTheVerificationItIsOwedFirst(t *testing.T) {
	raw, device := stageRaw(t, "content")
	f := &importFake{device: device}

	gen, err := importClient(t, f).ImportCompletedGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64",
		"2.336.0", "", "7", nil, "n1", importAt)
	if err != nil {
		t.Fatal(err)
	}

	owed, made := -1, -1
	for i, call := range f.calls {
		if matchesCall(call, []string{"image-meta", "set", OwedKey + "." + gen, "n1"}) {
			owed = i
		}
		if matchesCall(call, []string{"snap", "create", "ubuntu-2404-x64@" + gen}) {
			made = i
		}
	}

	if owed < 0 || made < owed {
		t.Errorf("owed recorded at call %d and the snapshot made at %d, want it recorded first", owed, made)
	}

	refused := &importFake{device: device, failMetaSetKey: OwedKey + "." + gen}
	if _, err := importClient(t, refused).ImportCompletedGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64",
		"2.336.0", "", "7", nil, "n1", importAt); err == nil || refused.ranWith("snap", "create") {
		t.Errorf("an import that could not say what it is owed answered %v, want nothing made", err)
	}
}

// A GENERATION TAKEN BACK IS OWED NOTHING, forgotten before its verification is withdrawn: an
// interruption between the two leaves it verified, never one a refresh verifies again. A
// verification that passes forgets it too.
func TestAGenerationTakenBackOrVerifiedIsOwedNothing(t *testing.T) {
	const exact, gen = "ubuntu-2404-x64@g20260815041709", "g20260815041709"

	f := &importFake{}
	client := importClient(t, f)

	if err := client.UnmarkVerified(t.Context(), exact); err != nil {
		t.Fatal(err)
	}

	forgot, withdrew := -1, -1
	for i, call := range f.calls {
		if matchesCall(call, []string{"image-meta", "remove", OwedKey + "." + gen}) {
			forgot = i
		}
		if matchesCall(call, []string{"image-meta", "remove", VerifiedKey + "." + gen}) {
			withdrew = i
		}
	}

	if forgot < 0 || withdrew < forgot {
		t.Errorf("forgot at call %d and withdrew at %d, want what it is owed forgotten first", forgot, withdrew)
	}

	verified := &importFake{}
	if err := importClient(t, verified).markVerified(t.Context(), "ubuntu-2404-x64", gen, importAt); err != nil {
		t.Fatal(err)
	}

	if !verified.ranWith("image-meta", "remove", OwedKey+"."+gen) {
		t.Error("a generation that passed is still owed a verification")
	}
}
