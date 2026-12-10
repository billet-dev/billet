package ebss3

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/awss3"
	"github.com/junioryono/billet/internal/config"
	storecontract "github.com/junioryono/billet/internal/store"
)

func TestARefQuotaIsRecordedOnceAndReadBackByItsOwnName(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, bulk := archiveStore(&now)

	if err := store.RecordRefQuota(t.Context(), "ns/scoped/trusted/o/r/", 50<<30); err != nil {
		t.Fatal(err)
	}

	written := bulk.objects[store.refQuotaObject("ns/scoped/trusted/o/r/")].modified

	now = now.Add(time.Hour)
	if err := store.RecordRefQuota(t.Context(), "ns/scoped/trusted/o/r/", 50<<30); err != nil {
		t.Fatal(err)
	}

	if got := bulk.objects[store.refQuotaObject("ns/scoped/trusted/o/r/")].modified; !got.Equal(written) {
		t.Fatalf("an unchanged quota was written again, at %s", got)
	}

	// A LOWERED QUOTA IS WRITTEN, binding from its next pass.
	if err := store.RecordRefQuota(t.Context(), "ns/scoped/trusted/o/r/", 20<<30); err != nil {
		t.Fatal(err)
	}

	// ANOTHER SCOPE'S RECORD UNDER THIS ONE'S NAME is no record of either, nor is one of no bytes.
	body := `{"scope":"ns/scoped/trusted/o/other/","bytes":1}`
	if err := bulk.PutStream(t.Context(), store.refQuotaObject("ns/scoped/trusted/o/moved/"),
		strings.NewReader(body), int64(len(body)), false); err != nil {
		t.Fatal(err)
	}

	zero := `{"scope":"ns/scoped/trusted/o/zero/","bytes":0}`
	if err := bulk.PutStream(t.Context(), store.refQuotaObject("ns/scoped/trusted/o/zero/"),
		strings.NewReader(zero), int64(len(zero)), false); err != nil {
		t.Fatal(err)
	}

	quotas, unreadable, err := store.RefQuotas(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if unreadable != 2 || len(quotas) != 1 || quotas["ns/scoped/trusted/o/r/"] != 20<<30 {
		t.Fatalf("RefQuotas = %v, %d unreadable", quotas, unreadable)
	}
}

func TestAKeysGoObjectsAreCountedExactlyOnceItsNameIsRecorded(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, bulk := archiveStore(&now)

	first, second := blobRef(storecontract.BlobTableCAS, 'a'), blobRef(storecontract.BlobTableAC, 'b')
	if err := store.PutBlob(t.Context(), "named", first, strings.NewReader("12345"), 5); err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Hour)
	if err := store.PutBlob(t.Context(), "named", second, strings.NewReader("123"), 3); err != nil {
		t.Fatal(err)
	}

	if err := store.PutBlob(t.Context(), "unnamed", first, strings.NewReader("1"), 1); err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Hour)
	if err := store.RecordBlobUse(t.Context(), "named", "job", []storecontract.BlobRef{first}); err != nil {
		t.Fatal(err)
	}

	// A JOB'S WRITE LANDS BEFORE ITS USE RECORD, at its release: the newer of the two is its use.
	now = now.Add(time.Hour)
	if err := store.PutBlob(t.Context(), "named", blobRef(storecontract.BlobTableCAS, 'c'),
		strings.NewReader("12"), 2); err != nil {
		t.Fatal(err)
	}

	used := now

	// A NAME WHOSE DIGEST IS NOT ITS DIRECTORY'S names nothing of what is in it.
	if err := store.PutBlob(t.Context(), "forged", first, strings.NewReader("1"), 1); err != nil {
		t.Fatal(err)
	}

	if err := bulk.PutStream(t.Context(), store.blobNameObject("forged"), strings.NewReader("named"), 5,
		false); err != nil {
		t.Fatal(err)
	}

	keys, unnamed, err := store.BlobKeys(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if unnamed != 2 || len(keys) != 1 {
		t.Fatalf("BlobKeys = %+v, %d unnamed; want the one named key, and two unnamed", keys, unnamed)
	}

	if k := keys[0]; k.Key != "named" || k.Bytes != 10 || !k.LastUsed.Equal(used) {
		t.Fatalf("the named key = %+v, want 10 bytes last used at %s, its newest write's time", k, used)
	}
}

func TestADroppedKeyLosesEverythingAndItsNameLast(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, bulk := archiveStore(&now)

	ref := blobRef(storecontract.BlobTableCAS, 'a')
	for _, key := range []string{"drop", "keep"} {
		if err := store.PutBlob(t.Context(), key, ref, strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}

		if err := store.RecordBlobUse(t.Context(), key, "job", []storecontract.BlobRef{ref}); err != nil {
			t.Fatal(err)
		}
	}

	chosen := now
	now = now.Add(2 * time.Hour)

	if err := store.DropBlobKey(t.Context(), "drop", chosen); err != nil {
		t.Fatal(err)
	}

	if left := listed(t, bulk, store.blobPrefix("drop")); len(left) != 0 {
		t.Fatalf("the dropped key keeps %v", left)
	}

	if left := listed(t, bulk, store.ownerPrefix()+"blob-uses/"+keyDigest("drop")+"/"); len(left) != 0 {
		t.Fatalf("the dropped key keeps its use records %v", left)
	}

	if refs, err := store.ListBlobs(t.Context(), "keep"); err != nil || len(refs) != 1 {
		t.Fatalf("the other key holds %v, %v", refs, err)
	}

	keys, _, err := store.BlobKeys(t.Context())
	if err != nil || len(keys) != 1 || keys[0].Key != "keep" {
		t.Fatalf("BlobKeys after the drop = %+v, %v", keys, err)
	}
}

func TestADropRefusesAKeyAJobUsedSinceItWasChosen(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, bulk := archiveStore(&now)

	ref := blobRef(storecontract.BlobTableCAS, 'a')
	if err := store.PutBlob(t.Context(), "key", ref, strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}

	chosen := now
	now = now.Add(time.Minute)

	if err := store.RecordBlobUse(t.Context(), "key", "job", []storecontract.BlobRef{ref}); err != nil {
		t.Fatal(err)
	}

	if err := store.DropBlobKey(t.Context(), "key", chosen); !errors.Is(err, ErrBlobKeyInUse) {
		t.Fatalf("DropBlobKey = %v, want ErrBlobKeyInUse", err)
	}

	if left := listed(t, bulk, store.blobPrefix("key")); len(left) != 2 {
		t.Fatalf("a refused drop left %d objects of the key, want its entry and its name", len(left))
	}
}

// A JOB'S WRITE ALONE REFUSES THE DROP, since it lands before its use record.
func TestADropRefusesAKeyAJobWroteToSinceItWasChosen(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, bulk := archiveStore(&now)

	ref := blobRef(storecontract.BlobTableCAS, 'a')
	if err := store.PutBlob(t.Context(), "key", ref, strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}

	if err := store.RecordBlobUse(t.Context(), "key", "job", []storecontract.BlobRef{ref}); err != nil {
		t.Fatal(err)
	}

	chosen := now
	now = now.Add(time.Minute)

	if err := store.PutBlob(t.Context(), "key", blobRef(storecontract.BlobTableCAS, 'b'), strings.NewReader("y"),
		1); err != nil {
		t.Fatal(err)
	}

	if err := store.DropBlobKey(t.Context(), "key", chosen); !errors.Is(err, ErrBlobKeyInUse) {
		t.Fatalf("DropBlobKey = %v, want ErrBlobKeyInUse", err)
	}

	if left := len(listed(t, bulk, store.blobPrefix("key"))); left != 3 {
		t.Fatalf("a refused drop left %d objects of the key, want its two entries and its name", left)
	}
}

// A DROP THAT STOPS PARTWAY KEEPS THE KEY'S NAME, so the next pass counts and drops it again.
func TestADropStoppedPartwayKeepsItsName(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, bulk := archiveStore(&now)

	first, second := blobRef(storecontract.BlobTableCAS, 'a'), blobRef(storecontract.BlobTableCAS, 'b')
	for _, ref := range []storecontract.BlobRef{first, second} {
		if err := store.PutBlob(t.Context(), "key", ref, strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}
	}

	if err := store.RecordBlobUse(t.Context(), "key", "job", []storecontract.BlobRef{first}); err != nil {
		t.Fatal(err)
	}

	chosen := now
	now = now.Add(2 * time.Hour)

	refused := errors.New("S3 refused the delete")
	bulk.failDelete = map[string]error{store.blobObject("key", second): refused}

	if err := store.DropBlobKey(t.Context(), "key", chosen); !errors.Is(err, refused) {
		t.Fatalf("DropBlobKey = %v, want the refused delete", err)
	}

	keys, _, err := store.BlobKeys(t.Context())
	if err != nil || len(keys) != 1 || keys[0].Key != "key" || keys[0].Bytes != 1 {
		t.Fatalf("BlobKeys after a drop stopped partway = %+v, %v; want the key named with what is left", keys, err)
	}
}

// A JOB THAT ENDED WHILE THE DELETES RAN KEEPS ITS KEY NAMED, so it is counted and its next drop
// proves it idle again.
func TestADropKeepsTheNameOfAKeyAJobUsedWhileItRan(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, bulk := archiveStore(&now)

	ref := blobRef(storecontract.BlobTableCAS, 'a')
	if err := store.PutBlob(t.Context(), "key", ref, strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}

	if err := store.RecordBlobUse(t.Context(), "key", "job", []storecontract.BlobRef{ref}); err != nil {
		t.Fatal(err)
	}

	chosen := now
	now = now.Add(2 * time.Hour)

	fresh := blobRef(storecontract.BlobTableCAS, 'b')
	ended := false
	bulk.onDelete = func(string) {
		if ended {
			return
		}

		ended = true
		if err := store.PutBlob(t.Context(), "key", fresh, strings.NewReader("y"), 1); err != nil {
			t.Error(err)
		}

		if err := store.RecordBlobUse(t.Context(), "key", "job-2", []storecontract.BlobRef{fresh}); err != nil {
			t.Error(err)
		}
	}

	if err := store.DropBlobKey(t.Context(), "key", chosen); !errors.Is(err, ErrBlobKeyUsedDuringDrop) {
		t.Fatalf("DropBlobKey = %v, want ErrBlobKeyUsedDuringDrop once a job used the key meanwhile", err)
	}

	keys, unnamed, err := store.BlobKeys(t.Context())
	if err != nil || unnamed != 0 || len(keys) != 1 || keys[0].Key != "key" || !keys[0].LastUsed.Equal(now) {
		t.Fatalf("BlobKeys = %+v, %d unnamed, %v; want the key named, used now", keys, unnamed, err)
	}
}

// A NAME THAT COULD NOT BE READ COULD NOT TELL: the listing fails rather than counting the key as
// unnamed, which would take another in its place.
func TestANameThatCouldNotBeReadFailsTheListing(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, bulk := archiveStore(&now)

	ref := blobRef(storecontract.BlobTableCAS, 'a')
	if err := store.PutBlob(t.Context(), "key", ref, strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}

	if err := store.RecordBlobUse(t.Context(), "key", "job", []storecontract.BlobRef{ref}); err != nil {
		t.Fatal(err)
	}

	bulk.truncateGets = true

	if keys, unnamed, err := store.BlobKeys(t.Context()); err == nil {
		t.Fatalf("BlobKeys over an unreadable name = %+v, %d unnamed; want an error", keys, unnamed)
	}
}

// A NAME PAST ITS BOUND IS NO NAME, and stops no pass: it names nothing of its directory.
func TestANamePastItsBoundIsNoName(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, bulk := archiveStore(&now)

	ref := blobRef(storecontract.BlobTableCAS, 'a')
	for _, key := range []string{"named", "huge"} {
		if err := store.PutBlob(t.Context(), key, ref, strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}

		if err := store.RecordBlobUse(t.Context(), key, "job", []storecontract.BlobRef{ref}); err != nil {
			t.Fatal(err)
		}
	}

	huge := strings.Repeat("x", maxBlobName+1)
	if err := bulk.PutStream(t.Context(), store.blobNameObject("huge"), strings.NewReader(huge), int64(len(huge)),
		false); err != nil {
		t.Fatal(err)
	}

	keys, unnamed, err := store.BlobKeys(t.Context())
	if err != nil || unnamed != 1 || len(keys) != 1 || keys[0].Key != "named" {
		t.Fatalf("BlobKeys = %+v, %d unnamed, %v; want the named key and one unnamed", keys, unnamed, err)
	}
}

// A NAME S3 REFUSES FOR GOOD IS NO NAME, and stops no pass; a failure a second attempt could change
// fails the listing, retried by the next.
func TestANameS3RefusesForGoodIsNoName(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		fails  bool
	}{
		"denied":    {status: http.StatusForbidden},
		"archived":  {status: http.StatusConflict},
		"throttled": {status: http.StatusTooManyRequests, fails: true},
		"unwell":    {status: http.StatusServiceUnavailable, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
			store, bulk := archiveStore(&now)

			ref := blobRef(storecontract.BlobTableCAS, 'a')
			for _, key := range []string{"named", "refused"} {
				if err := store.PutBlob(t.Context(), key, ref, strings.NewReader("x"), 1); err != nil {
					t.Fatal(err)
				}

				if err := store.RecordBlobUse(t.Context(), key, "job", []storecontract.BlobRef{ref}); err != nil {
					t.Fatal(err)
				}
			}

			bulk.failGet = map[string]error{store.blobNameObject("refused"): &awss3.Refusal{Status: tc.status}}

			keys, unnamed, err := store.BlobKeys(t.Context())
			if tc.fails {
				if err == nil {
					t.Fatalf("BlobKeys = %+v, %d unnamed; want a failure a later pass retries", keys, unnamed)
				}

				return
			}

			if err != nil || unnamed != 1 || len(keys) != 1 || keys[0].Key != "named" {
				t.Fatalf("BlobKeys = %+v, %d unnamed, %v; want the named key and one unnamed", keys, unnamed, err)
			}
		})
	}
}

// NO QUOTA IS RECORDED THAT NO READER WOULD ACCEPT.
func TestANoQuotaIsRefused(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, bulk := archiveStore(&now)

	for _, tc := range []struct {
		scope string
		bytes int64
	}{{"ns/scoped/trusted/o/r/", 0}, {"ns/scoped/trusted/o/r/", -1}, {"", 1 << 30}} {
		if err := store.RecordRefQuota(t.Context(), tc.scope, tc.bytes); err == nil {
			t.Fatalf("RecordRefQuota(%q, %d) = nil; want a refusal", tc.scope, tc.bytes)
		}
	}

	if written := listed(t, bulk, store.ownerPrefix()+refQuotaDir); len(written) != 0 {
		t.Fatalf("refused quotas wrote %v", written)
	}
}

// THE NAME LIVES IN THE BLOBS SUBTREE, so age takes a dead key's with it and a live key's stays.
func TestEvictionKeepsALiveKeysNameAndTakesADeadOnes(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, bulk := archiveStore(&now)

	ref := blobRef(storecontract.BlobTableCAS, 'a')
	for _, key := range []string{"live", "dead"} {
		if err := store.PutBlob(t.Context(), key, ref, strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}

		if err := store.RecordBlobUse(t.Context(), key, "job", []storecontract.BlobRef{ref}); err != nil {
			t.Fatal(err)
		}
	}

	now = now.Add(6 * 24 * time.Hour)
	if err := store.RecordBlobUse(t.Context(), "live", "job-2", []storecontract.BlobRef{ref}); err != nil {
		t.Fatal(err)
	}

	now = now.Add(2 * 24 * time.Hour)
	if err := store.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}

	if _, ok := bulk.objects[store.blobNameObject("dead")]; ok {
		t.Fatal("a key past its retention kept its name")
	}

	keys, unnamed, err := store.BlobKeys(t.Context())
	if err != nil || unnamed != 0 || len(keys) != 1 || keys[0].Key != "live" {
		t.Fatalf("BlobKeys after eviction = %+v, %d unnamed, %v", keys, unnamed, err)
	}
}

func TestAStickyDiskIsCountedAtMostItsSnapshotsVolumes(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	store, _ := archiveStore(&now)
	blocks, ok := store.blocks.(*fakeBlocks)
	if !ok {
		t.Fatal("not the fake blocks")
	}

	state := keyState{Key: "ref-sticky", Generations: map[string]generationState{
		"g1": {Handle: "snap-1"}, "g2": {Handle: "snap-2"}, "g3": {Handle: "snap-gone"},
	}, Candidates: map[string]candidateState{"c1": {Handle: "snap-1"}}}
	other := keyState{Key: "not-a-ref", Generations: map[string]generationState{"g": {Handle: "snap-3"}}}

	for _, s := range []keyState{state, other} {
		if _, err := store.objects.Put(t.Context(), store.stateKey(s.Key), mustJSON(t, s), ""); err != nil {
			t.Fatal(err)
		}
	}

	blocks.snapshots["snap-1"] = snapshotInfo{ID: "snap-1", SizeGiB: 100}
	blocks.snapshots["snap-2"] = snapshotInfo{ID: "snap-2", SizeGiB: 20}
	blocks.snapshots["snap-3"] = snapshotInfo{ID: "snap-3", SizeGiB: 7}

	ref := blobRef(storecontract.BlobTableCAS, 'a')
	if err := store.PutBlob(t.Context(), "ref-go", ref, strings.NewReader("12345"), 5); err != nil {
		t.Fatal(err)
	}

	if err := store.RecordBlobUse(t.Context(), "ref-go", "job", []storecontract.BlobRef{ref}); err != nil {
		t.Fatal(err)
	}

	if err := store.PutBlob(t.Context(), "not-a-ref-go", ref, strings.NewReader("1"), 1); err != nil {
		t.Fatal(err)
	}

	if err := store.RecordBlobUse(t.Context(), "not-a-ref-go", "job", []storecontract.BlobRef{ref}); err != nil {
		t.Fatal(err)
	}

	keys, unnamed, err := store.RefBytes(t.Context(), func(key string) bool { return strings.HasPrefix(key, "ref-") })
	if err != nil || unnamed != 0 || len(keys) != 2 {
		t.Fatalf("RefBytes = %+v, %d unnamed, %v", keys, unnamed, err)
	}

	for _, k := range keys {
		switch k.Key {
		case "ref-go":
			if k.Bytes != 5 || k.AtMost || k.Unsized != 0 {
				t.Fatalf("the Go key = %+v, want its 5 bytes exactly", k)
			}
		case "ref-sticky":
			// EACH SNAPSHOT ONCE, though a candidate names one a generation does too.
			if k.Bytes != 120<<30 || !k.AtMost || k.Unsized != 1 {
				t.Fatalf("the sticky key = %+v, want at most 120 GiB with one snapshot unsized", k)
			}
		default:
			t.Fatalf("RefBytes counted %q, which keep refused", k.Key)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()

	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return body
}

func TestASnapshotsListingCarriesItsVolumesSize(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "text/xml")
		writeAWSResponse(t, w, `<DescribeSnapshotsResponse><snapshotSet><item><snapshotId>snap-1</snapshotId>`+
			`<status>completed</status><startTime>2026-12-10T00:00:00.000Z</startTime><volumeSize>64</volumeSize>`+
			`</item></snapshotSet></DescribeSnapshotsResponse>`)
	}))
	defer server.Close()

	api := newEBSAPI(config.EBSS3Config{Region: "us-west-2", AvailabilityZone: "us-west-2a"}, "deployment/site",
		staticCredentials{}, server.Client(), server.URL, time.Now,
		func(context.Context, time.Duration) error { return nil })

	snapshots, err := api.ListSnapshots(t.Context())
	if err != nil || len(snapshots) != 1 || snapshots[0].SizeGiB != 64 {
		t.Fatalf("ListSnapshots = %+v, %v; want snap-1 of 64 GiB", snapshots, err)
	}
}
