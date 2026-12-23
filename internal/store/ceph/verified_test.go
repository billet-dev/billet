package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

	// NEVER ONE A PERSON TOOK BACK (#2497), unless it was verified since.
	f.meta = append(f.meta, WithdrawnKey+".g20260815033431  a")
	if got, found, err = verifiedClient(t, f).NewestForContract(t.Context(), "ubuntu-2404-x64", "7"); err != nil ||
		!found || got.Name != "g20260814072427" {
		t.Fatalf("beside one taken back = %q, found %v (%v), want the one before it", got.Name, found, err)
	}

	f.meta = append(f.meta, VerifiedKey+".g20260815033431  x")
	if got, found, err = verifiedClient(t, f).NewestForContract(t.Context(), "ubuntu-2404-x64", "7"); err != nil ||
		!found || got.Name != "g20260815033431" {
		t.Fatalf("once verified again = %q, found %v (%v), want it", got.Name, found, err)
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
		"taken back, not settled": {[]string{owes(late, "n1"), speaks(late, "7"), WithdrawnKey + "." + late + "  a"}, []string{late}, ""},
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

// owedFake is an importFake that answers what a generation is owed, "" for nothing.
type owedFake struct {
	*importFake
	owed string
	err  error
}

func (f *owedFake) run(ctx context.Context, bin string, args []string) ([]byte, error) {
	out, err := f.importFake.run(ctx, bin, args)

	if key := args[len(args)-1]; !slices.Contains(args, "get") || !strings.HasPrefix(key, OwedKey+".") {
		return out, err
	}

	switch {
	case f.err != nil:
		return nil, f.err
	case f.owed == "":
		return nil, errors.New("rbd: (2) No such file or directory")
	default:
		return []byte(f.owed + "\n"), nil
	}
}

// A VERIFICATION RUN BECAUSE IT WAS OWED IS RECORDED ONLY WHILE IT IS (#2416), read under the publish lock: one
// a person took back while its probe booted stays taken back. One a person asked for owes nobody.
func TestAVerificationIsRecordedOnlyWhileItIsOwed(t *testing.T) {
	const gen = "g20260815033431"

	for name, tc := range map[string]struct {
		asked, owed string
		err         error
		recorded    bool
	}{
		"still owed":           {asked: "n1", owed: "n1", recorded: true},
		"taken back":           {asked: "n1"},
		"another node's":       {asked: "n1", owed: "n2"},
		"could not be read":    {asked: "n1", owed: "n1", err: errors.New("rbd did not answer")},
		"asked for by someone": {recorded: true},
	} {
		f := &owedFake{importFake: &importFake{snapshots: []string{gen}}, owed: tc.owed, err: tc.err}

		c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run))
		if err != nil {
			t.Fatal(err)
		}

		err = c.RecordVerification(t.Context(), Probed{Image: "ubuntu-2404-x64", Generation: gen, Snapshot: 1}, "", "7", true, false,
			tc.asked, importAt)
		if (err == nil) != tc.recorded || f.appliedMetadata[VerifiedKey+"."+gen] != tc.recorded {
			t.Errorf("%s: answered %v and recorded %t, want recorded %t", name, err,
				f.appliedMetadata[VerifiedKey+"."+gen], tc.recorded)
		}

		locked, read := callOf(f.calls, "lock", "add"), callOf(f.calls, "get", OwedKey+"."+gen)
		if tc.asked != "" && (locked < 0 || read < locked) {
			t.Errorf("%s: what is owed was read at call %d and the lock taken at %d", name, read, locked)
		}

		// THE LOCK IS HELD UNTIL IT IS RECORDED, and a refusal records nothing at all.
		wrote, released := callOf(f.calls, "image-meta", "set", VerifiedKey+"."+gen), callOf(f.calls, "lock", "rm")
		if tc.recorded && (wrote < read || released < wrote) {
			t.Errorf("%s: read at call %d, recorded at %d and released at %d", name, read, wrote, released)
		}

		if !tc.recorded && callOf(f.calls, "image-meta", "set") >= 0 {
			t.Errorf("%s: something was recorded; billet ran %v", name, f.calls)
		}
	}
}

// AND IT IS FORGOTTEN UNDER THE SAME LOCK, so the two never cross.
func TestAVerificationIsForgottenUnderThePublishLock(t *testing.T) {
	const gen = "g20260815033431"

	f := &importFake{snapshots: []string{gen}}
	if err := importClient(t, f).ForgiveVerification(t.Context(),
		Probed{Image: "ubuntu-2404-x64", Generation: gen, Snapshot: 1}); err != nil {
		t.Fatal(err)
	}

	locked, forgot, released := callOf(f.calls, "lock", "add"), callOf(f.calls, "image-meta", "remove", OwedKey+"."+gen),
		callOf(f.calls, "lock", "rm")
	if locked < 0 || forgot < locked || released < forgot {
		t.Errorf("locked at call %d, forgot at %d and released at %d, want them in that order", locked, forgot, released)
	}
}

// A VERDICT IS OF THE GENERATION THAT WAS PROBED, AS IT WAS (#2497): one whose name another snapshot took since, or
// that a person took back while its probe ran, is not marked verified, and nothing of it is written. One verified by
// another meanwhile, or taken back before the probe began, is.
func TestAVerdictIsOfTheGenerationThatWasProbed(t *testing.T) {
	const image, gen = "ubuntu-2404-x64", "g20260815033431"

	mark := func(key, value string) string { return key + "." + gen + "  " + value + "\n" }

	for name, tc := range map[string]struct {
		before, after string
		id            int
		owedBy        string
		refused       string
	}{
		"nothing changed":                      {id: 7},
		"its name used again":                  {id: 8, refused: "another generation"},
		"taken back, never verified":           {id: 7, after: mark(WithdrawnKey, "a"), refused: "unpromoted while"},
		"taken back again":                     {id: 7, before: mark(WithdrawnKey, "a"), after: mark(WithdrawnKey, "b"), refused: "unpromoted while"},
		"taken back by an older billet":        {id: 7, before: mark(VerifiedKey, "x"), refused: "unpromoted while"},
		"taken back before it was probed":      {id: 7, before: mark(WithdrawnKey, "a"), after: mark(WithdrawnKey, "a")},
		"taken back before, and only owed":     {id: 7, owedBy: "n1", before: mark(WithdrawnKey, "a"), after: mark(WithdrawnKey, "a"), refused: "it was unpromoted;"},
		"verified by another since":            {id: 7, after: mark(VerifiedKey, "x")},
		"taken back, then verified by another": {id: 7, before: mark(WithdrawnKey, "a"), after: mark(VerifiedKey, "x")},
	} {
		f := &importFake{snapshots: []string{"g20260814033431", gen}, snapIDs: map[string]int{gen: 7}, metadata: tc.before}
		c := importClient(t, f)

		probed, err := c.Probing(t.Context(), image, gen)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		f.metadata, f.snapIDs[gen], f.calls = tc.after, tc.id, nil

		err = c.RecordVerification(t.Context(), probed, "", "7", true, false, tc.owedBy, importAt)
		if tc.refused == "" && (err != nil || !f.appliedMetadata[VerifiedKey+"."+gen]) {
			t.Errorf("%s: answered %v, want it recorded", name, err)
		}

		if tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused) || f.ranWith("image-meta", "set")) {
			t.Errorf("%s: answered %v, want %q and nothing written; billet ran %v", name, err, tc.refused, f.calls)
		}

		if locked, read := callOf(f.calls, "lock", "add"), callOf(f.calls, "snap", "ls"); locked < 0 || read < locked {
			t.Errorf("%s: read at call %d and locked at %d, want it read under the lock", name, read, locked)
		}
	}
}

// NOR DOES A FAILED VERDICT SETTLE WHAT ANOTHER SNAPSHOT OF THE NAME OWES (#2497), and one of a generation that is
// gone has nothing to settle.
func TestAFailedVerdictSettlesNothingOfAnotherSnapshot(t *testing.T) {
	const image, gen = "ubuntu-2404-x64", "g20260815033431"

	for name, tc := range map[string]struct {
		id     uint64
		gone   bool
		forgot bool
	}{"the one probed": {id: 1, forgot: true}, "its name used again": {id: 2}, "gone": {id: 1, gone: true}} {
		f := &importFake{snapshots: []string{gen}}
		if tc.gone {
			f.snapshots = nil
		}

		err := importClient(t, f).ForgiveVerification(t.Context(), Probed{Image: image, Generation: gen, Snapshot: tc.id})
		if err != nil || f.ranWith("image-meta", "remove", OwedKey+"."+gen) != tc.forgot {
			t.Errorf("%s: answered %v, billet ran %v; want forgotten %t", name, err, f.calls, tc.forgot)
		}
	}
}

// AN UNPROMOTE SAYS SO BEFORE IT TAKES ANYTHING BACK, differently each time, and changes nothing where it cannot
// (#2497). Of a generation that is gone there is nothing to say.
func TestAnUnpromoteIsRecordedBeforeAnythingIsTakenBack(t *testing.T) {
	const exact, gen = "ubuntu-2404-x64@g20260815033431", "g20260815033431"

	said := map[string]bool{}

	for range 2 {
		f := &importFake{snapshots: []string{gen}}
		if err := importClient(t, f).UnmarkVerified(t.Context(), exact); err != nil {
			t.Fatal(err)
		}

		wrote := callOf(f.calls, "image-meta", "set", WithdrawnKey+"."+gen)
		if took := callOf(f.calls, "image-meta", "remove"); wrote < 0 || took < wrote {
			t.Fatalf("said at call %d and took back at %d, want it said first", wrote, took)
		}

		said[f.calls[wrote][len(f.calls[wrote])-1]] = true
	}

	if len(said) != 2 {
		t.Errorf("two unpromotes said %v, want each its own", said)
	}

	unsaid := &importFake{snapshots: []string{gen}, failMetaSetKey: WithdrawnKey + "." + gen}
	if err := importClient(t, unsaid).UnmarkVerified(t.Context(), exact); err == nil ||
		unsaid.ranWith("image-meta", "remove", OwedKey+"."+gen) || unsaid.ranWith("image-meta", "remove", VerifiedKey+"."+gen) {
		t.Errorf("an unpromote that could not be said answered %v and ran %v", err, unsaid.calls)
	}

	gone := &importFake{}
	if err := importClient(t, gone).UnmarkVerified(t.Context(), exact); err != nil || gone.ranWith("image-meta", "set") {
		t.Errorf("an unpromote of what is gone answered %v and ran %v", err, gone.calls)
	}

	// A COMPLETION ROOT IS NO GENERATION, and nothing would ever remove what was said of one.
	root := &importFake{snapshots: []string{"c20260815033431"}}
	if err := importClient(t, root).UnmarkVerified(t.Context(), "ubuntu-2404-x64@c20260815033431"); err == nil ||
		root.ranWith("image-meta") {
		t.Errorf("an unpromote of a completion root answered %v and ran %v", err, root.calls)
	}
}

// WHAT RBD CANNOT SAY OF A GENERATION IS NEVER READ AS NOTHING SAID (#2497): a listing it answers ENOENT to, though the
// snapshot was just read, and a snapshot it gives no id.
func TestAVerdictIsNotRecordedOverWhatCannotBeRead(t *testing.T) {
	const image, gen = "ubuntu-2404-x64", "g20260815033431"

	f := &importFake{snapshots: []string{gen}, snapIDs: map[string]int{gen: 7}}
	c := importClient(t, f)

	probed, err := c.Probing(t.Context(), image, gen)
	if err != nil {
		t.Fatal(err)
	}

	f.metadataErr = errors.New("rbd: error opening image: (2) No such file or directory")
	if err := c.RecordVerification(t.Context(), probed, "", "7", true, false, "", importAt); err == nil ||
		f.ranWith("image-meta", "set") {
		t.Errorf("over an unreadable listing answered %v and ran %v, want nothing recorded", err, f.calls)
	}

	f.metadataErr, f.snapIDs[gen] = nil, 0
	if _, err := c.Probing(t.Context(), image, gen); err == nil || !strings.Contains(err.Error(), "no id") {
		t.Errorf("a snapshot without an id was read as one: %v", err)
	}
}

// callOf is the first of calls holding every one of want, -1 for none.
func callOf(calls [][]string, want ...string) int {
	return slices.IndexFunc(calls, func(call []string) bool { return matchesCall(call, want) })
}
