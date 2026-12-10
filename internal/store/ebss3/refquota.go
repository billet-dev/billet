package ebss3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/awss3"
	storecontract "github.com/junioryono/billet/internal/store"
)

// A REPOSITORY'S PULL REQUESTS' GO CACHES HELD TO ITS QUOTA ON EBS-S3 (#1748). On Ceph every ref
// key's bytes are counted (#1720); here a Go cache is objects whose listing gives their sizes
// exactly, and a sticky disk is EBS snapshots whose bytes AWS does not report without listing their
// blocks, so only the Go objects are counted and held to the quota, and a sticky disk goes by age as
// before, until what a ref's snapshots hold is measured.
//
// A KEY'S NAME IS RECORDED BESIDE ITS OBJECTS (blobNameObject), since they are kept under its
// digest: a listing cannot otherwise tell whose a key is. Within the blobs subtree, so a dropped
// key's name goes with it under the deletes a node may already make, and age takes it with its key.
const (
	refQuotaDir  = "refquota/"
	blobNameFile = "name"
	// maxRefQuotaRecord bounds reading a quota's record; maxBlobName a key's name.
	maxRefQuotaRecord = 4 << 10
	maxBlobName       = 4 << 10
)

var _ storecontract.RefQuotaRecorder = Store{}

// errTooLarge is readSmall's refusal of an object past its bound: read whole, it is not what it
// should be, which is an answer, never a failure to read.
var errTooLarge = errors.New("larger than its bound")

// refQuotaRecord is a scope's quota as the store records it.
type refQuotaRecord struct {
	Scope string `json:"scope"`
	Bytes int64  `json:"bytes"`
}

func (s Store) refQuotaObject(scope string) string {
	return s.ownerPrefix() + refQuotaDir + keyDigest(scope)
}

func (s Store) blobNameObject(key string) string { return s.blobPrefix(key) + blobNameFile }

// RecordRefQuota records that scope's ref keys are held to quota bytes, where whichever node sweeps the
// store finds it; an unchanged record is not written again.
func (s Store) RecordRefQuota(ctx context.Context, scope string, quota int64) error {
	if s.bulk == nil {
		return errNoBulk
	}

	if scope == "" || quota <= 0 {
		return fmt.Errorf("ebs-s3: a quota of %d bytes for scope %q is no quota", quota, scope)
	}

	want := refQuotaRecord{Scope: scope, Bytes: quota}

	if got, err := s.readRefQuota(ctx, s.refQuotaObject(scope)); err == nil && got == want {
		return nil
	}

	body, err := json.Marshal(want)
	if err != nil {
		return err
	}

	return s.bulk.PutStream(ctx, s.refQuotaObject(scope), bytesReader(body), int64(len(body)), false)
}

// RefQuotas is every scope's recorded quota, and how many records could not be read, which hold
// their scopes to none this pass.
func (s Store) RefQuotas(ctx context.Context) (map[string]int64, int, error) {
	if s.bulk == nil {
		return nil, 0, errNoBulk
	}

	objects, err := s.bulk.ListObjects(ctx, s.ownerPrefix()+refQuotaDir)
	if err != nil {
		return nil, 0, err
	}

	quotas := map[string]int64{}
	unreadable := 0

	for _, o := range objects {
		q, err := s.readRefQuota(ctx, o.Key)

		// ITS OWN NAME, OR NOT A QUOTA: a record whose scope another name holds is no record of it.
		if err != nil || q.Scope == "" || q.Bytes <= 0 || o.Key != s.refQuotaObject(q.Scope) {
			unreadable++

			continue
		}

		quotas[q.Scope] = q.Bytes
	}

	return quotas, unreadable, nil
}

func (s Store) readRefQuota(ctx context.Context, object string) (refQuotaRecord, error) {
	body, err := s.readSmall(ctx, object, maxRefQuotaRecord)
	if err != nil {
		return refQuotaRecord{}, err
	}

	var q refQuotaRecord
	if err := json.Unmarshal(body, &q); err != nil {
		return refQuotaRecord{}, fmt.Errorf("ebs-s3: %s is not a quota's record", object)
	}

	return q, nil
}

// recordBlobName records key's name beside its objects.
func (s Store) recordBlobName(ctx context.Context, key string) error {
	return s.bulk.PutStream(ctx, s.blobNameObject(key), strings.NewReader(key), int64(len(key)), false)
}

// BlobKeyUse is one named key's objects: their bytes, counted exactly from the listing, and when a
// job last used it, by its use records' and its objects' times.
type BlobKeyUse struct {
	Key      string
	Bytes    int64
	LastUsed time.Time
}

// BlobKeys is every key of the object half whose name is recorded, with what it holds and when it
// was last used, and how many keys hold objects with no name recorded: kept before names were, or
// whose name could not be read, counted by none and taken by age alone.
func (s Store) BlobKeys(ctx context.Context) ([]BlobKeyUse, int, error) {
	if s.bulk == nil {
		return nil, 0, errNoBulk
	}

	prefix := s.ownerPrefix() + "blobs/"

	objects, err := s.bulk.ListObjects(ctx, prefix)
	if err != nil {
		return nil, 0, err
	}

	type held struct {
		bytes    int64
		modified time.Time
		named    bool
	}

	byDigest := map[string]*held{}

	for _, o := range objects {
		digest, rest, ok := strings.Cut(strings.TrimPrefix(o.Key, prefix), "/")
		if !ok {
			continue
		}

		h := byDigest[digest]
		if h == nil {
			h = &held{}
			byDigest[digest] = h
		}

		if rest == blobNameFile {
			h.named = true

			continue
		}

		if _, ok := parseBlobRef(rest); ok {
			h.bytes += o.Size
			if o.Modified.After(h.modified) {
				h.modified = o.Modified
			}
		}
	}

	uses, err := s.bulk.ListObjects(ctx, s.ownerPrefix()+"blob-uses/")
	if err != nil {
		return nil, 0, err
	}

	lastUse := map[string]time.Time{}

	for _, u := range uses {
		digest, _, ok := strings.Cut(strings.TrimPrefix(u.Key, s.ownerPrefix()+"blob-uses/"), "/")
		if ok && u.Modified.After(lastUse[digest]) {
			lastUse[digest] = u.Modified
		}
	}

	var out []BlobKeyUse

	unnamed := 0

	for digest, h := range byDigest {
		if !h.named {
			unnamed++

			continue
		}

		body, err := s.readSmall(ctx, prefix+digest+"/"+blobNameFile, maxBlobName)

		// GONE SINCE THE LISTING, OR NOT ITS OWN: a name past its bound, or whose digest is not its
		// directory's, names nothing of it; one S3 refuses for good (a denial, an archived object)
		// is counted as one with no name rather than stopping every pass. ANY OTHER FAILURE COULD NOT TELL, and the pass that asked is retried rather
		// than told the key has no name, which would take another key in its place.
		if errors.Is(err, errObjectAbsent) || errors.Is(err, errTooLarge) || refusedForGood(err) ||
			err == nil && keyDigest(string(body)) != digest {
			unnamed++

			continue
		}

		if err != nil {
			return nil, 0, fmt.Errorf("ebs-s3: read a cache key's name: %w", err)
		}

		used := h.modified
		if lastUse[digest].After(used) {
			used = lastUse[digest]
		}

		out = append(out, BlobKeyUse{Key: string(body), Bytes: h.bytes, LastUsed: used})
	}

	return out, unnamed, nil
}

// ErrBlobKeyInUse is DropBlobKey's refusal of a key something wrote or recorded a use of since
// the cut-off it was given: the pass that chose it read an older listing.
var ErrBlobKeyInUse = errors.New("ebs-s3: the key was used since it was chosen")

// ErrBlobKeyUsedDuringDrop is DropBlobKey's answer for a key a job used while its deletes ran:
// what it listed is gone, and the key keeps its name and what the job wrote.
var ErrBlobKeyUsedDuringDrop = errors.New("ebs-s3: the key was used while it was dropped")

// DropBlobKey removes every object key holds, its use records, and last its name, so one that
// stops partway is named, counted and dropped again by the next pass. It lists them again first and
// refuses with ErrBlobKeyInUse, removing nothing, if any was written after idleSince; and lists them
// once more before the name goes, answering ErrBlobKeyUsedDuringDrop, the name kept, if a job used
// the key meanwhile. A job that ends between that listing and the name's delete loses only the name,
// which its key's next use writes again.
func (s Store) DropBlobKey(ctx context.Context, key string, idleSince time.Time) error {
	if s.bulk == nil {
		return errNoBulk
	}

	if err := checkKey(key); err != nil {
		return err
	}

	var drop []string

	for _, prefix := range []string{s.blobPrefix(key), s.ownerPrefix() + "blob-uses/" + keyDigest(key) + "/"} {
		objects, err := s.bulk.ListObjects(ctx, prefix)
		if err != nil {
			return err
		}

		for _, o := range objects {
			if o.Key == s.blobNameObject(key) {
				continue
			}

			if o.Modified.After(idleSince) {
				return ErrBlobKeyInUse
			}

			drop = append(drop, o.Key)
		}
	}

	var failures []error
	for _, object := range drop {
		failures = append(failures, s.objects.Delete(ctx, object))
	}

	if err := errors.Join(failures...); err != nil {
		return err
	}

	// LISTED AGAIN BEFORE THE NAME GOES: a job that ended while the deletes ran wrote its objects
	// and its use record after them, and its key stays named and counted.
	for _, prefix := range []string{s.blobPrefix(key), s.ownerPrefix() + "blob-uses/" + keyDigest(key) + "/"} {
		objects, err := s.bulk.ListObjects(ctx, prefix)
		if err != nil {
			return err
		}

		for _, o := range objects {
			if o.Key != s.blobNameObject(key) && o.Modified.After(idleSince) {
				return ErrBlobKeyUsedDuringDrop
			}
		}
	}

	return s.objects.Delete(ctx, s.blobNameObject(key))
}

// refusedForGood is a refusal S3 will repeat: a 4xx other than throttling.
func refusedForGood(err error) bool {
	status := awss3.StatusOf(err)

	return status >= http.StatusBadRequest && status < http.StatusInternalServerError &&
		status != http.StatusTooManyRequests
}

// readSmall reads object whole, refusing one past limit.
func (s Store) readSmall(ctx context.Context, object string, limit int64) ([]byte, error) {
	body, err := s.bulk.GetAll(ctx, object)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()

	read, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}

	if int64(len(read)) > limit {
		return nil, fmt.Errorf("ebs-s3: %s is larger than %d bytes: %w", object, limit, errTooLarge)
	}

	return read, nil
}

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

// RefKeyBytes is what one key holds, as this store can count it: a Go cache's objects exactly, or
// a sticky disk's snapshots at most, by the sizes of the volumes they were taken of, since EC2 does
// not say what an incremental snapshot holds of its own.
type RefKeyBytes struct {
	Key   string
	Bytes int64
	// AtMost says Bytes is the snapshots' provisioned sizes, an upper bound.
	AtMost bool
	// Unsized is how many of its snapshots EC2 did not list complete, counted by none.
	Unsized int
}

// RefBytes is what the keys keep chooses hold (#1748), and how many keys of the object half have
// no name recorded, which are counted by none and make every Go sum "at least".
func (s Store) RefBytes(ctx context.Context, keep func(key string) bool) ([]RefKeyBytes, int, error) {
	var out []RefKeyBytes

	unnamed := 0

	if s.bulk != nil {
		keys, n, err := s.BlobKeys(ctx)
		if err != nil {
			return nil, 0, err
		}

		unnamed = n

		for _, k := range keys {
			if keep(k.Key) {
				out = append(out, RefKeyBytes{Key: k.Key, Bytes: k.Bytes})
			}
		}
	}

	objects, err := s.objects.List(ctx, s.statePrefix())
	if err != nil {
		return nil, 0, err
	}

	handles := map[string][]string{}

	for _, objectKey := range objects {
		body, _, found, err := s.objects.Get(ctx, objectKey)
		if err != nil {
			return nil, 0, err
		}

		if !found {
			continue
		}

		var state keyState
		if err := json.Unmarshal(body, &state); err != nil || state.Key == "" || objectKey != s.stateKey(state.Key) {
			return nil, 0, fmt.Errorf("ebs-s3: state object %s is not a valid cache state", objectKey)
		}

		if !keep(state.Key) {
			continue
		}

		seen := map[string]bool{}

		for name := range state.Generations {
			if h := state.Generations[name].Handle; h != "" && !seen[h] {
				seen[h] = true
				handles[state.Key] = append(handles[state.Key], h)
			}
		}

		for _, c := range state.Candidates {
			if c.Handle != "" && !seen[c.Handle] {
				seen[c.Handle] = true
				handles[state.Key] = append(handles[state.Key], c.Handle)
			}
		}

		if len(handles[state.Key]) == 0 {
			out = append(out, RefKeyBytes{Key: state.Key, AtMost: true})
		}
	}

	if len(handles) == 0 {
		return out, unnamed, nil
	}

	snapshots, err := s.blocks.ListSnapshots(ctx)
	if err != nil {
		return nil, 0, err
	}

	size := make(map[string]int64, len(snapshots))
	for _, snapshot := range snapshots {
		size[snapshot.ID] = snapshot.SizeGiB << 30
	}

	for key, hs := range handles {
		k := RefKeyBytes{Key: key, AtMost: true}

		for _, h := range hs {
			b, ok := size[h]
			if !ok || b <= 0 {
				k.Unsized++

				continue
			}

			k.Bytes += b
		}

		out = append(out, k)
	}

	return out, unnamed, nil
}
