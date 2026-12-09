package cache

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
)

// refStatusNamespace is the namespace refStatusKeys are under.
const refStatusNamespace = "3f2a9c/home/rack-2"

// refStatusKeys are refStatusNamespace's keys: two pull requests' ref-scoped sticky disks of
// acme/api, one of acme/web, a default branch's sticky disk of acme/api, which is none, and
// acme/cli's, which has none at all.
func refStatusKeys() (ceph.GenerationReport, map[string]int64) {
	const namespace = refStatusNamespace

	pr7 := namespace + ".scoped/untrusted/acme/api/amd64/sticky-ref/" + strings.Repeat("a", 64) + "/npm"
	pr8 := namespace + ".scoped/untrusted/acme/api/amd64/sticky-ref/" + strings.Repeat("b", 64) + "/npm"
	web := namespace + ".scoped/untrusted/acme/web/amd64/sticky-ref/" + strings.Repeat("c", 64) + "/deps"
	main := namespace + ".scoped/untrusted/acme/api/amd64/sticky/npm"
	cli := namespace + ".scoped/untrusted/acme/cli/amd64/sticky/npm"

	return ceph.GenerationReport{Generations: 5, Keys: []ceph.KeyGenerations{
		{Key: pr7, Generations: 1}, {Key: pr8, Generations: 1}, {Key: web, Generations: 1},
		{Key: main, Generations: 1}, {Key: cli, Generations: 1},
	}}, map[string]int64{pr7: 3 << 30, pr8: 1 << 30, web: 512 << 20, main: 9 << 30, cli: 2 << 30}
}

// THE POOL'S DOCUMENT SUMS EACH REPOSITORY'S REF-SCOPED STICKY DISKS (#1720), their count
// and the bytes the pool holds for them, so their growth is seen; a repository with none
// says none, and the default branch's keys are not counted among them. A key whose count
// fell short makes its repository's sum at least, and no other's.
//
// Not parallel: it replaces the package's openPoolStatus and nodeCacheNamespace.
func TestThePoolsDocumentSumsRefScopedStickyDisks(t *testing.T) {
	savedStatus, savedNamespace := openPoolStatus, nodeCacheNamespace
	t.Cleanup(func() { openPoolStatus, nodeCacheNamespace = savedStatus, savedNamespace })

	const namespace = refStatusNamespace
	report, sizes := refStatusKeys()

	openPoolStatus = func(*config.Config) (poolStatusReader, error) {
		return statusFake{report: report, reading: ceph.PoolReading{Fill: 0.5}, bytes: sizes,
			short:  map[string]bool{report.Keys[1].Key: true},
			quotas: map[string]int64{namespace + ".scoped/untrusted/acme/api/": 50 << 30}}, nil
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

	if api := got["acme/api"]; api.RefKeys != 2 || api.RefBytes == nil || *api.RefBytes != 4<<30 ||
		!api.RefBytesAtLeast || api.RefQuota == nil || *api.RefQuota != 50<<30 {
		t.Errorf("acme/api = %+v; want 2 ref keys of at least 4 GiB, its default branch's not among them", api)
	}

	if web := got["acme/web"]; web.RefKeys != 1 || web.RefBytes == nil || *web.RefBytes != 512<<20 ||
		web.RefBytesAtLeast || web.RefQuota != nil {
		t.Errorf("acme/web = %+v; want 1 ref key of 512 MiB, whole", web)
	}

	if cli := got["acme/cli"]; cli.Keys != 1 || cli.RefKeys != 0 || cli.RefBytes != nil {
		t.Errorf("acme/cli = %+v; want its key and no ref keys or bytes", cli)
	}

	// A RECORD THAT COULD NOT BE READ makes every sum at least, and is counted.
	openPoolStatus = func(*config.Config) (poolStatusReader, error) {
		return statusFake{report: report, reading: ceph.PoolReading{Fill: 0.5}, bytes: sizes, unreadable: 2}, nil
	}

	out.Reset()

	if err := reportPoolJSON(t.Context(), &out, cfg); err != nil {
		t.Fatalf("reportPoolJSON: %v", err)
	}

	doc = poolStatus{}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v\n%s", err, out.String())
	}

	if doc.RefRecordsUnread != 2 {
		t.Errorf("ref_records_unread = %d; want 2", doc.RefRecordsUnread)
	}

	for _, r := range doc.Repositories {
		if r.RefKeys > 0 && (r.RefBytes == nil || !r.RefBytesAtLeast) {
			t.Errorf("with records unread, %+v was given a whole sum", r)
		}
	}
}

// A REF-SCOPED BYTE COUNT THAT CANNOT BE READ IS SAID, AND NO REPOSITORY IS GIVEN A NUMBER:
// could-not-tell is never a zero.
//
// Not parallel: it replaces the package's openPoolStatus and nodeCacheNamespace.
func TestAnUnreadRefByteCountIsSaid(t *testing.T) {
	savedStatus, savedNamespace := openPoolStatus, nodeCacheNamespace
	t.Cleanup(func() { openPoolStatus, nodeCacheNamespace = savedStatus, savedNamespace })

	const namespace = refStatusNamespace
	report, _ := refStatusKeys()

	openPoolStatus = func(*config.Config) (poolStatusReader, error) {
		return statusFake{report: report, reading: ceph.PoolReading{Fill: 0.5},
			bytesErr: errors.New("rbd du timed out")}, nil
	}
	nodeCacheNamespace = func(*config.Config) (string, error) { return namespace, nil }

	var out bytes.Buffer

	cfg := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{CachePool: "billet-cache"}}}
	if err := reportPoolJSON(t.Context(), &out, cfg); err != nil {
		t.Fatalf("reportPoolJSON: %v", err)
	}

	var doc poolStatus
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if !strings.Contains(doc.RefBytesUnread, "rbd du timed out") {
		t.Fatalf("ref_bytes_unread = %q; want the failure said", doc.RefBytesUnread)
	}

	for _, r := range doc.Repositories {
		if r.RefBytes != nil {
			t.Errorf("repository %v was given %d ref bytes from a count that could not be read", r.Repository,
				*r.RefBytes)
		}
	}
}

// THE TEXT STATUS NAMES THEM TOO, through the status's own report, by repository, said
// bounded by age, the pool's fill and the repository's quota; and says nothing where there
// are none.
//
// Not parallel: it replaces the package's nodeCacheNamespace and openKeyGenerations.
func TestTheStatusNamesRefScopedStickyDisksByRepository(t *testing.T) {
	savedNamespace, savedKeys := nodeCacheNamespace, openKeyGenerations
	t.Cleanup(func() { nodeCacheNamespace, openKeyGenerations = savedNamespace, savedKeys })

	const namespace = refStatusNamespace
	nodeCacheNamespace = func(*config.Config) (string, error) { return namespace, nil }

	report, sizes := refStatusKeys()
	cfg := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{CachePool: "billet-cache"}}}

	openKeyGenerations = func(*config.CephConfig) (keyGenerationReader, error) {
		return keyReader{report: report, bytes: sizes, short: map[string]bool{report.Keys[1].Key: true},
			quotas: map[string]int64{namespace + ".scoped/untrusted/acme/api/": 50 << 30}}, nil
	}

	var out bytes.Buffer
	reportKeyGenerations(t.Context(), &out, cfg, time.Now(), "")

	printed := func() map[string]bool {
		lines := map[string]bool{}
		for line := range strings.Lines(out.String()) {
			lines[strings.Join(strings.Fields(line), " ")] = true
		}

		return lines
	}

	lines := printed()
	for _, want := range []string{"KEYS BYTES QUOTA REPOSITORY", "2 at least 4.0 GiB 50.0 GiB acme/api", "1 512.0 MiB - acme/web"} {
		if !lines[want] {
			t.Errorf("the status printed:\n%s\nwant the line %q", out.String(), want)
		}
	}

	// A RECORD THAT COULD NOT BE READ makes every sum at least.
	out.Reset()

	openKeyGenerations = func(*config.CephConfig) (keyGenerationReader, error) {
		return keyReader{report: report, bytes: sizes, unreadable: 1}, nil
	}

	reportKeyGenerations(t.Context(), &out, cfg, time.Now(), "")

	lines = printed()
	for _, want := range []string{"2 at least 4.0 GiB - acme/api", "1 at least 512.0 MiB - acme/web",
		"1 generation record(s) could not be read, so every sum is at least"} {
		if !lines[want] {
			t.Errorf("with a record unread the status printed:\n%s\nwant the line %q", out.String(), want)
		}
	}

	if !strings.Contains(out.String(), "bounded by age, the pool's fill and the repository's QUOTA") {
		t.Errorf("the status printed:\n%s\nwithout saying what bounds them", out.String())
	}

	_, section, _ := strings.Cut(out.String(), "ref-scoped caches")
	if section == "" || strings.Contains(section, "acme/cli") {
		t.Errorf("the ref-scoped section named acme/cli, which has no ref keys, or is missing:\n%s", out.String())
	}

	out.Reset()

	none := ceph.GenerationReport{Keys: []ceph.KeyGenerations{{Key: namespace + "/docker-images/amd64"}}}
	openKeyGenerations = func(*config.CephConfig) (keyGenerationReader, error) {
		return keyReader{report: none}, nil
	}

	reportKeyGenerations(t.Context(), &out, cfg, time.Now(), "")

	if strings.Contains(out.String(), "ref-scoped") {
		t.Errorf("with no ref keys the status printed:\n%s", out.String())
	}

	// A COUNT THAT CANNOT BE READ IS SAID.
	out.Reset()

	openKeyGenerations = func(*config.CephConfig) (keyGenerationReader, error) {
		return keyReader{report: report, bytesErr: errors.New("rbd du timed out")}, nil
	}

	reportKeyGenerations(t.Context(), &out, cfg, time.Now(), "")

	if !strings.Contains(out.String(), "ref-scoped caches: UNCHECKED: rbd du timed out") {
		t.Errorf("an unread count printed:\n%s", out.String())
	}
}

// A POOL HOLDING A GO CACHE'S REF KEY SAYS IT COULD NOT READ ITS REF SUMS (#1720) when the
// node's namespace cannot be read, as one holding a sticky disk's does.
//
// Not parallel: it replaces the package's nodeCacheNamespace and openKeyGenerations.
func TestAnUnreadNamespaceIsSaidForAGoRefKey(t *testing.T) {
	savedNamespace, savedKeys := nodeCacheNamespace, openKeyGenerations
	t.Cleanup(func() { nodeCacheNamespace, openKeyGenerations = savedNamespace, savedKeys })

	nodeCacheNamespace = func(*config.Config) (string, error) {
		return "", errors.New("this node has no deployment identity yet")
	}

	report := ceph.GenerationReport{Keys: []ceph.KeyGenerations{
		{Key: "3f2a9c/home/rack-2.scoped/untrusted/acme/api/any/go-ref/" + strings.Repeat("d", 64), Generations: 1},
	}}
	openKeyGenerations = func(*config.CephConfig) (keyGenerationReader, error) {
		return keyReader{report: report}, nil
	}

	var out bytes.Buffer

	cfg := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{CachePool: "billet-cache"}}}
	reportKeyGenerations(t.Context(), &out, cfg, time.Now(), "")

	if !strings.Contains(out.String(), "ref-scoped caches: UNCHECKED: this node's cache namespace") {
		t.Fatalf("the status printed:\n%s\nwithout saying its ref sums could not be read", out.String())
	}
}

// A QUOTA THAT COULD NOT BE READ IS SAID, AND NO REPOSITORY IS GIVEN ONE (#1720): a record
// that did not read, or a read that failed, leaves every quota untold, in the text as in the
// JSON.
//
// Not parallel: it replaces the package's nodeCacheNamespace, openKeyGenerations and
// openPoolStatus.
func TestAnUnreadQuotaIsSaid(t *testing.T) {
	savedNamespace, savedKeys, savedStatus := nodeCacheNamespace, openKeyGenerations, openPoolStatus
	t.Cleanup(func() {
		nodeCacheNamespace, openKeyGenerations, openPoolStatus = savedNamespace, savedKeys, savedStatus
	})

	const namespace = refStatusNamespace
	nodeCacheNamespace = func(*config.Config) (string, error) { return namespace, nil }

	report, sizes := refStatusKeys()
	cfg := &config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{CachePool: "billet-cache"}}}
	quotas := map[string]int64{namespace + ".scoped/untrusted/acme/api/": 50 << 30}

	for name, failed := range map[string]struct {
		unread int
		err    error
	}{"a record unread": {unread: 1}, "the read failed": {err: errors.New("rbd timed out")}} {
		openKeyGenerations = func(*config.CephConfig) (keyGenerationReader, error) {
			return keyReader{report: report, bytes: sizes, quotas: quotas, quotasUnread: failed.unread,
				quotasErr: failed.err}, nil
		}

		var out bytes.Buffer
		reportKeyGenerations(t.Context(), &out, cfg, time.Now(), "")

		lines := map[string]bool{}
		for line := range strings.Lines(out.String()) {
			lines[strings.Join(strings.Fields(line), " ")] = true
		}

		if !strings.Contains(out.String(), "QUOTA UNCHECKED:") || !lines["2 4.0 GiB - acme/api"] {
			t.Errorf("with %s the status printed:\n%s\nwant the quota unchecked and none shown", name, out.String())
		}

		openPoolStatus = func(*config.Config) (poolStatusReader, error) {
			return statusFake{report: report, reading: ceph.PoolReading{Fill: 0.5}, bytes: sizes, quotas: quotas,
				quotasUnread: failed.unread, quotasErr: failed.err}, nil
		}

		out.Reset()
		if err := reportPoolJSON(t.Context(), &out, cfg); err != nil {
			t.Fatalf("reportPoolJSON: %v", err)
		}

		var doc poolStatus
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("decode: %v", err)
		}

		if doc.RefQuotasUnread == "" {
			t.Errorf("with %s the JSON said no quota was unread", name)
		}

		for _, r := range doc.Repositories {
			if r.RefQuota != nil {
				t.Errorf("with %s, %v was given a quota", name, r.Repository)
			}
		}
	}
}
