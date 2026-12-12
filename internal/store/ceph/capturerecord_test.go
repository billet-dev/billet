package ceph

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"
)

// putCapture records in f that the clone claimBuilder's capture of generation was of the image id,
// at at.
func putCapture(f *claimFake, generation, id string, at time.Time) {
	if _, ok := f.pool[capturesImage]; !ok {
		f.pool[capturesImage] = "captures-0"
	}

	if f.meta["captures-0"] == nil {
		f.meta["captures-0"] = map[string]string{}
	}

	value, err := json.Marshal(map[string]any{"id": id, "deployment": "dep-a", "at": at.UTC()})
	if err != nil {
		panic(err)
	}

	f.meta["captures-0"][captureKey(claimBuilder, generation)] = string(value)
}

// A CAPTURE IS RECORDED BY ITS CLONE'S IMAGE ID BEFORE ITS SNAPSHOT (#1914): PublishRoot asks for the
// record before it asks rbd to create the generation, and the record names the clone's id.
func TestACaptureIsRecordedBeforeItsSnapshot(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "golden.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}

	recorded, created := token.NoPos, token.NoPos

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "PublishRoot" {
			continue
		}

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "recordCapture" && recorded == token.NoPos {
				recorded = call.Pos()
			}

			if created == token.NoPos && createsSnapshot(call) {
				created = call.Pos()
			}

			return true
		})
	}

	if recorded == token.NoPos || created == token.NoPos || recorded > created {
		t.Fatalf("PublishRoot records its capture at %v and creates its snapshot at %v; want the record first",
			recorded, created)
	}

	f := newClaimFake()
	f.pool[claimBuilder] = claimID

	if err := claimClient(t, f, claimOwner).recordCapture(t.Context(), claimBuilder, claimGen, "dep-a"); err != nil {
		t.Fatalf("recordCapture = %v", err)
	}

	var value struct {
		ID         string `json:"id"`
		Deployment string `json:"deployment"`
	}
	if err := json.Unmarshal([]byte(f.meta[f.pool[capturesImage]][captureKey(claimBuilder, claimGen)]), &value); err != nil ||
		value.ID != claimID || value.Deployment != "dep-a" {
		t.Fatalf("the record is %+v (%v), want the clone's id and its deployment", value, err)
	}
}

// createsSnapshot says call's arguments include the words "snap" then "create".
func createsSnapshot(call *ast.CallExpr) bool {
	var words []string

	ast.Inspect(call, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			words = append(words, strings.Trim(lit.Value, `"`))
		}

		return true
	})

	for i := range len(words) - 1 {
		if words[i] == "snap" && words[i+1] == "create" {
			return true
		}
	}

	return false
}

// A RECORDED CAPTURE IS PROVED GONE BY ITS IMAGE'S ID, WHEREVER THE IMAGE IS AND WHATEVER IT IS CALLED
// (#1914): a clone renamed away still carrying the generation holds the teardown, though no name
// holds it; one a claim took and settled is proved; one deleted is proved; one nothing answers for
// holds; and another image under the clone's name is never touched.
func TestARecordedCaptureIsProvedGoneByItsImagesID(t *testing.T) {
	t.Parallel()

	const other = "0123456789abcd"

	for name, c := range map[string]struct {
		stage func(f *claimFake)
		gone  bool
	}{
		"renamed, still carrying it": {stage: func(f *claimFake) {
			f.pool["someone-elses-name"] = claimID
			f.snaps[claimID] = map[string]string{claimGen: "user"}
		}},
		"in the trash under a claim's name, settled": {gone: true, stage: func(f *claimFake) {
			f.trash[claimID] = "billet-trashclaim-0000000000000000-" + claimID + "." + claimBuilder
			f.snaps[claimID] = map[string]string{}
		}},
		"in the trash under a claim's name, still carrying it": {stage: func(f *claimFake) {
			f.trash[claimID] = "billet-trashclaim-0000000000000000-" + claimID + "." + claimBuilder
			f.snaps[claimID] = map[string]string{claimGen: "user"}
		}},
		"deleted": {gone: true, stage: func(*claimFake) {}},
		"nothing answers": {stage: func(f *claimFake) {
			f.pool["someone-elses-name"] = claimID
			f.snapsUnread = claimID
			f.idUnread = map[string]bool{claimID: true}
		}},
		"published under its golden's name": {gone: true, stage: func(f *claimFake) {
			golden := GoldenPrefix + strings.TrimPrefix(claimBuilder, "billet-")
			f.pool[golden] = claimID
			f.snaps[claimID] = map[string]string{claimGen: "user"}
			f.meta[claimID] = map[string]string{goldenMetaPrefix + "builder": strings.TrimPrefix(claimBuilder, "billet-")}
		}},
		"its golden's name holding another image": {stage: func(f *claimFake) {
			golden := GoldenPrefix + strings.TrimPrefix(claimBuilder, "billet-")
			f.pool[golden] = "0123456789abcd"
			f.meta["0123456789abcd"] = map[string]string{goldenMetaPrefix + "builder": strings.TrimPrefix(claimBuilder, "billet-")}
			f.pool["someone-elses-name"] = claimID
			f.snaps[claimID] = map[string]string{claimGen: "user"}
		}},
		"under its golden's name, another builder's": {stage: func(f *claimFake) {
			golden := GoldenPrefix + strings.TrimPrefix(claimBuilder, "billet-")
			f.pool[golden] = claimID
			f.snaps[claimID] = map[string]string{claimGen: "user"}
			f.meta[claimID] = map[string]string{goldenMetaPrefix + "builder": "ffffffffffffffffffffffffffffffff"}
		}},
		"removed by its name, a child's moving it to the trash namespace": {stage: func(f *claimFake) {
			f.pool[claimBuilder] = claimID
			f.snaps[claimID] = map[string]string{claimGen: "user"}
			f.children[claimID+"@"+claimGen] = 1
		}},
		"another image under its name": {gone: true, stage: func(f *claimFake) {
			f.pool[claimBuilder] = other
			f.snaps[other] = map[string]string{claimGen: "user"}
		}},
	} {
		f := newClaimFake()
		putCapture(f, claimGen, claimID, time.Now())
		c.stage(f)

		err := claimClient(t, f, claimOwner).RemoveRootGeneration(t.Context(), claimBuilder, claimGen)

		if c.gone != (err == nil) {
			t.Errorf("%s: RemoveRootGeneration = %v, want proved gone %t", name, err, c.gone)
		}

		// ANOTHER IMAGE UNDER THE CLONE'S NAME KEEPS ITS SNAPSHOT: removed by the name, it would lose it.
		if name == "another image under its name" && f.snaps[other][claimGen] != "user" {
			t.Errorf("%s: another image's snapshot was removed: %v", name, f.snaps[other])
		}
	}
}

// A REGISTRY THAT CANNOT BE TOLD HOLDS A TEARDOWN AND A CLAIM (#1914).
func TestACaptureRegistryThatCannotBeToldHolds(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.pool[capturesImage] = "captures-0"
	f.meta["captures-0"] = map[string]string{captureKey(claimBuilder, claimGen): "{not json"}

	if err := claimClient(t, f, claimOwner).RemoveRootGeneration(t.Context(), claimBuilder, claimGen); err == nil {
		t.Fatal("a teardown whose capture registry holds what is not a record proved its generation gone")
	}

	g := newClaimFake()
	g.trash[claimID] = claimBuilder
	g.snaps[claimID] = map[string]string{claimGen: "user"}
	g.pool[capturesImage] = "captures-0"
	g.discardsUnopened = false
	g.meta["captures-0"] = map[string]string{captureKey(claimBuilder, claimGen): "{not json"}

	if _, err := claimClient(t, g, claimOwner).PurgeTrash(t.Context()); err == nil || g.ran("snap", "rm") {
		t.Fatalf("a purge whose capture registry cannot be told = %v, calls %v; want its claim held", err, g.calls)
	}
}

// A CLAIM REMOVES ONLY WHAT ITS IMAGE'S CAPTURES RECORDED (#1914): a snapshot in the capture grammar no
// capture of the image recorded is a person's, and the claim goes back untouched; what the records
// name is settled; and an image no capture recorded is judged by the grammar, as before the record.
func TestAClaimRemovesOnlyWhatItsImagesCapturesRecorded(t *testing.T) {
	t.Parallel()

	const another = "g20261203180000"

	for name, c := range map[string]struct {
		records []string
		settles bool
	}{
		"a snapshot no capture recorded": {records: []string{claimGen}},
		"every snapshot recorded":        {records: []string{claimGen, another}, settles: true},
		"no record at all":               {settles: true},
	} {
		f := newClaimFake()
		f.trash[claimID] = claimBuilder
		f.snaps[claimID] = map[string]string{claimGen: "user", another: "user"}

		for _, g := range c.records {
			putCapture(f, g, claimID, time.Now())
		}

		_, err := claimClient(t, f, claimOwner).PurgeTrash(t.Context())

		if c.settles {
			if err != nil || len(f.trash) != 0 {
				t.Errorf("%s: PurgeTrash = %v, trash %v; want it settled and purged", name, err, f.trash)
			}

			continue
		}

		if !errors.Is(err, errNotACapture) || len(f.snaps[claimID]) != 2 {
			t.Errorf("%s: PurgeTrash = %v, snapshots %v; want it left for a person, untouched", name, err,
				f.snaps[claimID])
		}
	}
}

// A CAPTURE'S RECORD GOES ONCE ITS IMAGE IS PROVED GONE (#1914), and stays while the trash holds it or
// while it is younger than the sweep's age.
func TestACaptureRecordGoesOnceItsImageIsGone(t *testing.T) {
	t.Parallel()

	const trashed, fresh, live = "aaaaaaaaaaaaaa", "bbbbbbbbbbbbbb", "cccccccccccccc"

	f := newClaimFake()
	f.trash[trashed] = "unsettleable-" + trashed
	f.pool["someone-elses-name"] = live
	putCapture(f, "g20261203200000", live, time.Now().Add(-2*time.Hour))
	putCapture(f, claimGen, claimID, time.Now().Add(-2*time.Hour))
	putCapture(f, "g20261203180000", trashed, time.Now().Add(-2*time.Hour))
	putCapture(f, "g20261203190000", fresh, time.Now())

	if _, err := claimClient(t, f, claimOwner).PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash = %v", err)
	}

	left := f.meta[f.pool[capturesImage]]
	if _, ok := left[captureKey(claimBuilder, claimGen)]; ok {
		t.Errorf("the record of a deleted image stayed: %v", left)
	}

	if _, ok := left[captureKey(claimBuilder, "g20261203180000")]; !ok {
		t.Errorf("the record of an image in the trash went: %v", left)
	}

	if _, ok := left[captureKey(claimBuilder, "g20261203190000")]; !ok {
		t.Errorf("a record younger than the sweep's age went: %v", left)
	}

	if _, ok := left[captureKey(claimBuilder, "g20261203200000")]; !ok {
		t.Errorf("the record of an image alive in the pool under another name went: %v", left)
	}
}

// ONE KEY, ONE IMAGE (#1914): a capture whose clone's name and generation the registry records for
// another image is refused, and the other image's record is kept.
func TestACaptureRecordedForAnotherImageIsRefused(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.pool[claimBuilder] = claimID
	putCapture(f, claimGen, "0123456789abcd", time.Now())
	before := f.meta[f.pool[capturesImage]][captureKey(claimBuilder, claimGen)]

	if err := claimClient(t, f, claimOwner).recordCapture(t.Context(), claimBuilder, claimGen, "dep-a"); err == nil {
		t.Fatal("a capture recorded for another image was recorded again")
	}

	if f.meta[f.pool[capturesImage]][captureKey(claimBuilder, claimGen)] != before {
		t.Fatal("another image's capture record was written over")
	}
}

// A RETRY OF ONE CAPTURE RECORDS AGAIN, AND A KEY THAT IS NOT A RECORD REFUSES (#1914): the same clone,
// generation and image is written again; a key the registry holds as what is not a record is not.
func TestACapturesRetryRecordsAgainAndAnUnreadKeyRefuses(t *testing.T) {
	t.Parallel()

	f := newClaimFake()
	f.pool[claimBuilder] = claimID
	putCapture(f, claimGen, claimID, time.Now())

	if err := claimClient(t, f, claimOwner).recordCapture(t.Context(), claimBuilder, claimGen, "dep-a"); err != nil {
		t.Fatalf("a retry of the same capture = %v, want it recorded again", err)
	}

	g := newClaimFake()
	g.pool[claimBuilder] = claimID
	g.pool[capturesImage] = "captures-0"
	g.meta["captures-0"] = map[string]string{captureKey(claimBuilder, claimGen): "{not json"}

	if err := claimClient(t, g, claimOwner).recordCapture(t.Context(), claimBuilder, claimGen, "dep-a"); err == nil {
		t.Fatal("a capture whose key the registry holds as what is not a record was recorded")
	}

	if g.meta["captures-0"][captureKey(claimBuilder, claimGen)] != "{not json" {
		t.Fatal("a key that is not a record was written over")
	}
}
