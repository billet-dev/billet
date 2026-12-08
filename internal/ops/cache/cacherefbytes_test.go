package cache

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
)

// refStatusKeys are a namespace's keys: two pull requests' ref-scoped sticky disks of
// acme/api, one of acme/web, and a default branch's sticky disk of acme/api, which is none.
func refStatusKeys(namespace string) (ceph.GenerationReport, map[string]int64) {
	pr7 := namespace + ".scoped/untrusted/acme/api/amd64/sticky-ref/" + strings.Repeat("a", 64) + "/npm"
	pr8 := namespace + ".scoped/untrusted/acme/api/amd64/sticky-ref/" + strings.Repeat("b", 64) + "/npm"
	web := namespace + ".scoped/untrusted/acme/web/amd64/sticky-ref/" + strings.Repeat("c", 64) + "/deps"
	main := namespace + ".scoped/untrusted/acme/api/amd64/sticky/npm"

	return ceph.GenerationReport{Generations: 4, Keys: []ceph.KeyGenerations{
		{Key: pr7, Generations: 1}, {Key: pr8, Generations: 1}, {Key: web, Generations: 1},
		{Key: main, Generations: 1},
	}}, map[string]int64{pr7: 3 << 30, pr8: 1 << 30, web: 512 << 20, main: 9 << 30}
}

// THE POOL'S DOCUMENT SUMS EACH REPOSITORY'S REF-SCOPED STICKY DISKS (#1720), their count
// and the bytes the pool holds for them, so their growth is seen; a repository with none
// says none, and the default branch's keys are not counted among them.
//
// Not parallel: it replaces the package's openPoolStatus and nodeCacheNamespace.
func TestThePoolsDocumentSumsRefScopedStickyDisks(t *testing.T) {
	savedStatus, savedNamespace := openPoolStatus, nodeCacheNamespace
	t.Cleanup(func() { openPoolStatus, nodeCacheNamespace = savedStatus, savedNamespace })

	const namespace = "3f2a9c/home/rack-2"
	report, sizes := refStatusKeys(namespace)

	openPoolStatus = func(*config.Config) (poolStatusReader, error) {
		return statusFake{report: report, reading: ceph.PoolReading{Fill: 0.5}, bytes: sizes}, nil
	}
	nodeCacheNamespace = func(*config.Config) (string, error) { return namespace, nil }

	var out bytes.Buffer

	cfg := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{CachePool: "billet-cache"}}}
	if err := reportPoolJSON(t.Context(), &out, cfg); err != nil {
		t.Fatalf("reportPoolJSON: %v", err)
	}

	var doc poolStatus
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v\n%s", err, out.String())
	}

	if doc.RefBytesUnread != "" {
		t.Fatalf("ref bytes unread: %s", doc.RefBytesUnread)
	}

	got := map[string]repositoryStatus{}
	for _, r := range doc.Repositories {
		if r.Repository != nil {
			got[*r.Repository] = r
		}
	}

	if api := got["acme/api"]; api.RefKeys != 2 || api.RefBytes == nil || *api.RefBytes != 4<<30 {
		t.Errorf("acme/api = %+v; want 2 ref keys of 4 GiB, its default branch's not among them", api)
	}

	if web := got["acme/web"]; web.RefKeys != 1 || web.RefBytes == nil || *web.RefBytes != 512<<20 {
		t.Errorf("acme/web = %+v; want 1 ref key of 512 MiB", web)
	}
}

// THE TEXT STATUS NAMES THEM TOO, by repository, said bounded by age and the pool's fill
// until a quota is; and says nothing where there are none.
//
// Not parallel: it replaces the package's nodeCacheNamespace.
func TestTheStatusNamesRefScopedStickyDisksByRepository(t *testing.T) {
	saved := nodeCacheNamespace
	t.Cleanup(func() { nodeCacheNamespace = saved })

	const namespace = "3f2a9c/home/rack-2"
	nodeCacheNamespace = func(*config.Config) (string, error) { return namespace, nil }

	report, sizes := refStatusKeys(namespace)
	cfg := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{CachePool: "billet-cache"}}}

	var out bytes.Buffer
	printRefBytes(t.Context(), &out, cfg, keyReader{report: report, bytes: sizes}, report)

	for _, want := range []string{"bounded by age and the pool's fill until a quota is", "2     4.0 GiB  acme/api",
		"1     512.0 MiB  acme/web"} {
		if !strings.Contains(strings.Join(strings.Fields(out.String()), " "), strings.Join(strings.Fields(want), " ")) {
			t.Errorf("the status printed:\n%s\nwant it to say %q", out.String(), want)
		}
	}

	out.Reset()

	none := ceph.GenerationReport{Keys: []ceph.KeyGenerations{{Key: namespace + "/docker-images/amd64"}}}
	printRefBytes(t.Context(), &out, cfg, keyReader{report: none}, none)

	if out.Len() != 0 {
		t.Errorf("with no ref keys the status printed:\n%s", out.String())
	}
}
