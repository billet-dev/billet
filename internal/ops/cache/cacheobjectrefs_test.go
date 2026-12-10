package cache

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ebss3"
)

// objectRefsFake is an ebs-s3 store as the status reads it, answering only for the keys keep chose.
type objectRefsFake struct {
	keys    []ebss3.RefKeyBytes
	unnamed int
	quotas  map[string]int64
	err     error
}

func (f objectRefsFake) RefBytes(_ context.Context, keep func(string) bool) ([]ebss3.RefKeyBytes, int, error) {
	var out []ebss3.RefKeyBytes

	for _, k := range f.keys {
		if keep(k.Key) {
			out = append(out, k)
		}
	}

	return out, f.unnamed, f.err
}

func (f objectRefsFake) RefQuotas(context.Context) (map[string]int64, int, error) {
	return f.quotas, 0, nil
}

// AN EBS-S3 SITE'S STATUS NAMES EACH REPOSITORY'S PULL REQUESTS' GO CACHES EXACTLY AND ITS STICKY
// DISKS AT MOST (#1748), with the quota its Go caches are held to; at least where a key's name is
// not recorded; and an unread store is said, never a zero.
//
// Not parallel: it replaces the package's nodeCacheNamespace and openObjectRefs.
func TestAnEBSS3StatusCountsGoExactlyAndStickyDisksAtMost(t *testing.T) {
	savedNamespace, savedOpen, savedKeys := nodeCacheNamespace, openObjectRefs, openKeyGenerations
	t.Cleanup(func() { nodeCacheNamespace, openObjectRefs, openKeyGenerations = savedNamespace, savedOpen, savedKeys })

	// THE CEPH HALF ANSWERS NOTHING, never a cluster on the host the test runs on.
	openKeyGenerations = func(*config.CephConfig) (keyGenerationReader, error) { return keyReader{}, nil }

	const namespace = "dep/site"
	nodeCacheNamespace = func(*config.Config) (string, error) { return namespace, nil }

	scope := namespace + ".scoped/untrusted/acme/api/"
	fake := objectRefsFake{
		keys: []ebss3.RefKeyBytes{
			{Key: scope + "any/go-ref/" + strings.Repeat("a", 64), Bytes: 3 << 30},
			{Key: scope + "any/sticky-ref/" + strings.Repeat("b", 64) + "/npm", Bytes: 100 << 30, AtMost: true, Unsized: 1},
			{Key: namespace + ".scoped/untrusted/acme/api/any/go/x", Bytes: 500 << 30},
		},
		quotas: map[string]int64{scope: 50 << 30},
	}

	// A NODE ON AWS METAL CACHES IN EBS-S3 BESIDE ITS CEPH, and its status says so.
	cfg := &config.Config{Node: &config.NodeConfig{EBSS3: &config.EBSS3Config{Bucket: "b"},
		Ceph: &config.CephConfig{CachePool: "billet-cache"}}}

	for name, tc := range map[string]struct {
		unnamed int
		none    bool
		noQuota bool
		err     error
		want    []string
		never   []string
	}{
		"counted": {
			want:  []string{"\n  2     3.0 GiB  at most 100.0 GiB plus 1 snapshot(s) EC2 has not sized  50.0 GiB  acme/api\n"},
			never: []string{"at least", "500"},
		},
		"unnamed": {unnamed: 2, want: []string{"at least 3.0 GiB", "2 Go cache key(s) of any kind have no readable name"}},
		"only unnamed": {unnamed: 2, none: true, want: []string{"none named; 2 Go cache key(s) of any kind"},
			never: []string{"GiB"}},
		// A SITE WITH NO REPOSITORY'S QUOTA has no pull requests' caches to tell of.
		"only unnamed, no quota": {unnamed: 2, none: true, noQuota: true, never: []string{"none named"}},
		"unread": {err: errors.New("S3 refused the listing"), want: []string{"UNCHECKED: S3 refused the listing"},
			never: []string{"GiB"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := fake
			f.unnamed, f.err = tc.unnamed, tc.err
			if tc.none {
				f.keys = nil
			}
			if tc.noQuota {
				f.quotas = nil
			}
			openObjectRefs = func(_ *config.Config, owner string) (objectRefReader, error) {
				if owner != namespace {
					t.Errorf("the store was opened under %q; want the node's namespace %q", owner, namespace)
				}

				return f, nil
			}

			var out bytes.Buffer

			reportKeyGenerations(t.Context(), &out, cfg, time.Now(), "")

			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("the status said:\n%s\nwithout %q", out.String(), w)
				}
			}

			for _, n := range tc.never {
				if strings.Contains(out.String(), n) {
					t.Errorf("the status said:\n%s\nwith %q", out.String(), n)
				}
			}
		})
	}
}
