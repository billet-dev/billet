package ceph

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The discards of two deployments and of nobody, each a root disk in the trash under its id.
const (
	discardA    = "a0a0a0a0a0a0a0"
	discardB    = "b0b0b0b0b0b0b0"
	discardNone = "c0c0c0c0c0c0c0"
)

// discardClient is a client of deployment over f, or of none when deployment is empty.
func discardClient(t *testing.T, f *claimFake, deployment string, more ...Option) *Client {
	t.Helper()

	opts := append([]Option{WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run)}, more...)
	if deployment != "" {
		opts = append(opts, WithDeployment(deployment))
	}

	c, err := New(valid(), opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

// putDiscard records in f that deployment discarded the image id two hours ago, old enough to
// sweep.
func putDiscard(f *claimFake, deployment, id string) {
	putDiscardAt(f, deployment, id, time.Now().Add(-2*time.Hour))
}

// putDiscardAt records in f that deployment discarded the image id at.
func putDiscardAt(f *claimFake, deployment, id string, at time.Time) {
	if _, ok := f.pool[discardsImage]; !ok {
		f.pool[discardsImage] = "discards-0"
	}

	if f.meta["discards-0"] == nil {
		f.meta["discards-0"] = map[string]string{}
	}

	value, err := json.Marshal(map[string]any{"name": "billet-cache/discarded-" + id, "at": at.UTC()})
	if err != nil {
		panic(err)
	}

	f.meta["discards-0"][discardKey(deployment, id)] = string(value)
}

// threeDiscards is a fake whose trash holds a discard of dep-a, one of dep-b and one recorded by
// nobody, each a root disk carrying nothing.
func threeDiscards() *claimFake {
	f := newClaimFake()

	for id, name := range map[string]string{
		discardA: "billet-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", discardB: "billet-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		discardNone: "billet-cccccccccccccccccccccccccccccccc",
	} {
		f.trash[id] = name
	}

	putDiscard(f, "dep-a", discardA)
	putDiscard(f, "dep-b", discardB)

	return f
}

// A PURGE DELETES ITS OWN DEPLOYMENT'S DISCARDS AND THOSE NOBODY RECORDED, AND NEVER ANOTHER'S
// (#1518): two deployments on one pool each purge only their own, the other's said once; a client
// that knows no deployment deletes only what nobody recorded.
func TestAPurgeDeletesOnlyItsOwnDeploymentsDiscards(t *testing.T) {
	t.Parallel()

	f := threeDiscards()

	// ANOTHER DEPLOYMENT'S TRASHED CHECKOUT, MAPPED ON THIS HOST, which a purge lets go of before it
	// deletes one of its own: never asked about here.
	const checkout, checkoutName = "d1d1d1d1d1d1d1", "workspace-0123456789abcdef0123456789abcdef"
	f.trash[checkout] = checkoutName
	putDiscard(f, "dep-b", checkout)

	sysfs := t.TempDir()
	device := filepath.Join(sysfs, "bus", "rbd", "devices", "3")
	if err := os.MkdirAll(device, 0o755); err != nil {
		t.Fatal(err)
	}

	for attr, value := range map[string]string{
		"pool": "billet-cache", "pool_ns": "", "name": checkoutName, "current_snap": "-", "client_id": "client4242",
		"image_id": checkout, "cluster_fsid": fakeMonMapFSID,
	} {
		if err := os.WriteFile(filepath.Join(device, attr), []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// HOLDING THE WORKSPACES' LOCK, as a node's client does, so a release would be carried out.
	a := discardClient(t, f, "dep-a", withSysfs(sysfs), WithWorkspaceVolumeLock(func(context.Context, string) (func(), error) {
		return func() {}, nil
	}))

	_, err := a.PurgeTrash(t.Context())
	if _, ok := f.trash[discardB]; !ok || f.trash[checkout] == "" || len(f.trash) != 2 {
		t.Fatalf("dep-a's purge left the trash %v, want only dep-b's discards", f.trash)
	}

	if slices.ContainsFunc(f.calls, func(call []string) bool {
		return slices.Contains(call, "device") || slices.ContainsFunc(call, func(a string) bool {
			return strings.Contains(a, checkoutName)
		})
	}) {
		t.Fatalf("dep-a's purge asked about dep-b's checkout or its mapping: %v", f.calls)
	}

	if err == nil || !strings.Contains(err.Error(), `"dep-b"'s discard`) {
		t.Fatalf("dep-a's purge = %v, want dep-b's discard said", err)
	}

	if _, err := a.PurgeTrash(t.Context()); err != nil && strings.Contains(err.Error(), `"dep-b"'s discard`) {
		t.Fatalf("dep-a's next purge said dep-b's discard again: %v", err)
	}

	delete(f.trash, checkout)

	if _, err := discardClient(t, f, "dep-b").PurgeTrash(t.Context()); err != nil || len(f.trash) != 0 {
		t.Fatalf("dep-b's purge = %v, trash %v, want its own discard deleted", err, f.trash)
	}

	g := threeDiscards()

	if _, err := discardClient(t, g, "").PurgeTrash(t.Context()); err == nil || len(g.trash) != 2 ||
		g.trash[discardNone] != "" {
		t.Fatalf("a purge of no deployment = %v, trash %v, want only the discard nobody recorded deleted", err,
			g.trash)
	}
}

// A REGISTRY THAT CANNOT BE TOLD HOLDS THE PURGE (#1518): unreadable, or missing once this client has
// recorded a discard in it, nothing is deleted; missing with nothing recorded is nobody's records.
func TestAPurgeHoldsWhenTheDiscardRegistryCannotBeTold(t *testing.T) {
	t.Parallel()

	for name, stage := range map[string]func(f *claimFake, c *Client){
		"unreadable": func(f *claimFake, _ *Client) { f.discardsUnread = true },
		"missing after a record": func(f *claimFake, c *Client) {
			// A DISCARD OF ITS OWN RECORDED FIRST, then the registry gone.
			const disk = "billet-dddddddddddddddddddddddddddddddd"
			f.pool[disk] = "d0d0d0d0d0d0d0"

			if err := c.removeClone(t.Context(), disk); err != nil {
				t.Fatalf("removeClone = %v", err)
			}

			delete(f.pool, discardsImage)
		},
		"listed but not opened": func(f *claimFake, _ *Client) {
			// THE POOL LISTS IT, its metadata answering ENOENT: could-not-tell, never missing.
			f.discardsUnopened = true
		},
	} {
		f := threeDiscards()
		c := discardClient(t, f, "dep-a")
		stage(f, c)

		trashed := len(f.trash)

		if _, err := c.PurgeTrash(t.Context()); err == nil || len(f.trash) != trashed || f.ran("trash", "rm") {
			t.Errorf("%s: PurgeTrash = %v, trash %v; want nothing deleted and the hold said", name, err, f.trash)
		}
	}

	f := threeDiscards()
	delete(f.pool, discardsImage)

	if _, err := discardClient(t, f, "dep-a").PurgeTrash(t.Context()); err != nil || len(f.trash) != 0 {
		t.Errorf("missing with nothing recorded: PurgeTrash = %v, trash %v; want every entry nobody's", err, f.trash)
	}
}

// A DISCARD IS RECORDED BEFORE ITS MOVE, AND REFUSED WITHOUT ITS RECORD (#1518), by the image's id
// and the client's deployment.
func TestADiscardIsRecordedBeforeItsMove(t *testing.T) {
	t.Parallel()

	const disk, id = "billet-dddddddddddddddddddddddddddddddd", "d0d0d0d0d0d0d0"

	f := newClaimFake()
	f.pool[disk] = id
	c := discardClient(t, f, "dep-a")

	if err := c.removeClone(t.Context(), disk); err != nil {
		t.Fatalf("removeClone = %v", err)
	}

	if f.trash[id] != disk || f.meta[f.pool[discardsImage]][discardKey("dep-a", id)] == "" {
		t.Fatalf("trash %v, registry %v; want the disk trashed and its discard recorded for dep-a", f.trash,
			f.meta[f.pool[discardsImage]])
	}

	set := slices.IndexFunc(f.calls, func(call []string) bool {
		return slices.Contains(call, "set") && slices.Contains(call, "billet-cache/"+discardsImage)
	})
	moved := slices.IndexFunc(f.calls, func(call []string) bool { return slices.Contains(call, "mv") })

	if set < 0 || moved < 0 || set > moved {
		t.Fatalf("the record was written at call %d and the move made at %d; want the record first", set, moved)
	}

	g := newClaimFake()
	g.pool[disk] = id
	g.pool[discardsImage] = "discards-0"
	g.discardWriteFailures = 1

	if err := discardClient(t, g, "dep-a").removeClone(t.Context(), disk); err == nil || g.pool[disk] != id ||
		g.ran("trash", "mv") {
		t.Fatalf("removeClone with its record refused = %v, pool %v; want the disk left in the pool", err, g.pool)
	}
}

// A RECORD GOES ONCE ITS IMAGE IS PROVED GONE (#1518), whoever's it is; one whose image is still in the
// pool or the trash stays.
func TestADiscardRecordGoesOnceItsImageIsGone(t *testing.T) {
	t.Parallel()

	const inPool = "e0e0e0e0e0e0e0"

	f := newClaimFake()
	f.pool["billet-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"] = inPool
	f.trash[discardB] = "billet-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	putDiscard(f, "dep-a", discardA)
	putDiscard(f, "dep-b", "f0f0f0f0f0f0f0")
	putDiscard(f, "dep-a", inPool)
	putDiscard(f, "dep-b", discardB)

	// AN ID RBD COULD NOT ANSWER FOR is could-not-tell, never gone.
	const unread = "90909090909090"
	putDiscard(f, "dep-a", unread)
	f.idUnread = map[string]bool{unread: true}

	// RECORDED SINCE THE SWEEP'S AGE, its move perhaps on its way: never asked about.
	const fresh = "80808080808080"
	putDiscardAt(f, "dep-a", fresh, time.Now())

	_, err := discardClient(t, f, "dep-a").PurgeTrash(t.Context())
	if err != nil && !strings.Contains(err.Error(), `"dep-b"'s discard`) {
		t.Fatalf("PurgeTrash = %v", err)
	}

	left := f.meta[f.pool[discardsImage]]
	if _, ok := left[discardKey("dep-a", discardA)]; ok {
		t.Errorf("the record of a gone image stayed: %v", left)
	}

	if _, ok := left[discardKey("dep-b", "f0f0f0f0f0f0f0")]; ok {
		t.Errorf("another deployment's record of a gone image stayed: %v", left)
	}

	if _, ok := left[discardKey("dep-a", inPool)]; !ok {
		t.Errorf("the record of an image still in the pool went: %v", left)
	}

	if _, ok := left[discardKey("dep-b", discardB)]; !ok {
		t.Errorf("the record of an entry still in the trash went: %v", left)
	}

	if _, ok := left[discardKey("dep-a", unread)]; !ok {
		t.Errorf("the record of an image rbd could not answer for went: %v", left)
	}

	if _, ok := left[discardKey("dep-a", fresh)]; !ok {
		t.Errorf("a record younger than the sweep's age went: %v", left)
	}
}

// EVERY MOVE TO THE TRASH IS RECORDED FIRST (#1518): each function of the store that asks rbd for a
// `trash mv` calls recordDiscard before it, but for the two that move an id whose record its first
// move wrote (a claim's return, an interrupted move's finish), and a generation's, which any
// deployment's purge may finish: whoever judged it done deleted it there and then before #2583,
// and a record is two more commands under the lock every clone waits on.
func TestEveryMoveToTheTrashIsRecordedFirst(t *testing.T) {
	t.Parallel()

	keeps := map[string]bool{"moveClaimBack": true, "finishTrashMove": true, "removeCacheImage": true}

	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("list the store's source: %d files, %v", len(files), err)
	}

	moves := 0

	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}

			recorded, moved := token.NoPos, token.NoPos

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}

				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "recordDiscard" && recorded == token.NoPos {
					recorded = call.Pos()
				}

				if moved == token.NoPos && movesToTrash(call) {
					moved = call.Pos()
				}

				return true
			})

			if moved == token.NoPos {
				continue
			}

			moves++

			if keeps[fn.Name.Name] {
				continue
			}

			if recorded == token.NoPos || recorded > moved {
				t.Errorf("%s in %s moves an image to the trash without recording its discard first", fn.Name.Name, name)
			}
		}
	}

	if moves < 10 {
		t.Fatalf("found %d functions that move an image to the trash, want every one of the store's ten", moves)
	}
}

// movesToTrash says call's arguments include the words "trash" then "mv".
func movesToTrash(call *ast.CallExpr) bool {
	var words []string

	ast.Inspect(call, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if v, err := strconv.Unquote(lit.Value); err == nil {
				words = append(words, v)
			}
		}

		return true
	})

	i := slices.Index(words, "trash")

	return i >= 0 && i+1 < len(words) && words[i+1] == "mv"
}

// RECORDS THAT STAY NEVER TAKE EVERY PASS'S TURN (#1518): more than a pass asks about of records still
// in the trash, sorting first, do not keep a gone image's record from its sweep; and more than a pass
// asks about of records rbd cannot answer for are taken in turns, so the one after them is reached.
func TestRecordsThatStayNeverTakeEverySweepsTurn(t *testing.T) {
	t.Parallel()

	const gone = "ffffffffffffff"

	t.Run("still in the trash", func(t *testing.T) {
		t.Parallel()

		f := newClaimFake()
		for i := range discardSweepMax + 6 {
			id := fmt.Sprintf("%014x", i)
			f.trash[id] = "unsettleable-" + id
			putDiscard(f, "dep-b", id)
		}

		putDiscard(f, "dep-a", gone)

		if _, err := discardClient(t, f, "dep-a").PurgeTrash(t.Context()); err != nil &&
			!strings.Contains(err.Error(), `"dep-b"'s discard`) {
			t.Fatalf("PurgeTrash = %v", err)
		}

		if _, ok := f.meta[f.pool[discardsImage]][discardKey("dep-a", gone)]; ok {
			t.Fatal("a gone image's record stayed behind records still in the trash")
		}
	})

	t.Run("unanswered, in turns", func(t *testing.T) {
		t.Parallel()

		f := newClaimFake()
		f.idUnread = map[string]bool{}

		for i := range discardSweepMax + 6 {
			id := fmt.Sprintf("%014x", i)
			f.idUnread[id] = true
			putDiscard(f, "dep-a", id)
		}

		putDiscard(f, "dep-a", gone)

		c := discardClient(t, f, "dep-a")

		for range 2 {
			if _, err := c.PurgeTrash(t.Context()); err != nil {
				t.Fatalf("PurgeTrash = %v", err)
			}
		}

		if _, ok := f.meta[f.pool[discardsImage]][discardKey("dep-a", gone)]; ok {
			t.Fatal("a gone image's record was never reached behind records rbd could not answer for")
		}

		if left := len(f.meta[f.pool[discardsImage]]); left != discardSweepMax+6 {
			t.Fatalf("%d records left, want every unanswered one kept", left)
		}
	})
}

// A MOVE TO THE TRASH THAT ANSWERS ENOENT PROVES NOTHING BY ITSELF (#2251): rbd answers that for a pool
// that is not there as for an image that is not (Ceph 20.2.0, measured 2026-12-17), so a discard against
// a pool that is not there is not done, and a clone in the pool it was made in is never taken for gone;
// one whose image truly is not there is done once the pool, listed, does not name it; and one the pool
// still lists is not.
func TestADiscardThatAnswersENOENTIsDoneOnlyOnTheListing(t *testing.T) {
	t.Parallel()

	const disk, id = "billet-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "e0e0e0e0e0e0e0"

	t.Run("a pool that is not there", func(t *testing.T) {
		t.Parallel()

		f := newClaimFake()
		f.pool[disk] = id
		f.pool[discardsImage] = "discards-0"
		c := discardClient(t, f, "dep-a")
		f.poolMissing = true

		if err := c.removeClone(t.Context(), disk); err == nil || !strings.Contains(err.Error(), "could not be told") {
			t.Fatalf("removeClone against a pool that is not there = %v, want could-not-tell", err)
		}

		if f.pool[disk] != id || f.meta[f.pool[discardsImage]][discardKey("dep-a", id)] != "" {
			t.Fatalf("pool %v, registry %v; want the clone where it was and no discard recorded", f.pool,
				f.meta[f.pool[discardsImage]])
		}
	})

	t.Run("an image that is not there", func(t *testing.T) {
		t.Parallel()

		f := newClaimFake()
		c := discardClient(t, f, "dep-a")

		if err := c.removeClone(t.Context(), disk); err != nil {
			t.Fatalf("removeClone of an image the pool does not list = %v, want done", err)
		}
	})

	t.Run("an image the pool still lists", func(t *testing.T) {
		t.Parallel()

		f := newClaimFake()
		f.pool[disk] = id
		f.pool[discardsImage] = "discards-0"
		c := discardClient(t, f, "dep-a")
		f.moveSaysAbsent = true

		if err := c.removeClone(t.Context(), disk); err == nil || !strings.Contains(err.Error(), "still lists it") {
			t.Fatalf("removeClone of an image the pool lists = %v, want it refused as still listed", err)
		}
	})
}
