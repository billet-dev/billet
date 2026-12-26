package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	storecontract "github.com/billet-dev/billet/internal/store"
)

// scopedNamespaceSuffix separates default-branch namespaces from every key a
// guest can name. A guest's key becomes `<namespace>/<key>`, always with a
// slash after the namespace, so no key any node build accepts can spell a
// key under `<namespace>.scoped/`, and a trusted session can never clone what
// an untrusted pool published there.
const scopedNamespaceSuffix = ".scoped"

// sessionPolicy is the publication policy a session was scoped with. A session
// with no cache configuration (an older control plane, or a record from before
// tiers[].cache) is trusted-only, which is the legacy behaviour.
func sessionPolicy(session *cacheSession) config.CachePublish {
	if session.cache == nil {
		return config.CachePublishTrustedOnly
	}

	return session.cache.Publish.Effective()
}

// sessionSetting is one cache's setting for a session, the legacy default when
// the session carries no configuration.
func sessionSetting(session *cacheSession, kind config.CacheKind) config.CacheSetting {
	if session.cache != nil {
		return session.cache.Setting(kind)
	}

	legacy := config.Tier{Intercept: session.intercept}.EffectiveCache()

	return legacy.Setting(kind)
}

// DockerStoreKey is the store key of a trusted-only or off tier's Docker image store
// for one guest architecture (the guest's name for it: amd64 or arm64), under a node's
// cache namespace. The acceptance matrix asks the store for it to know a cold run's
// image store has been published.
func DockerStoreKey(namespace, architecture string) string {
	return namespace + "/" + dockerStoreKey + architecture
}

// cacheKeyFor is the store key a session's cache of one kind uses. EVERY key a
// session's cache reads or writes is built here.
//
// A trusted-only or off session keeps exactly the keys it always had, so no
// published generation is orphaned by an upgrade: the Docker store at
// `<ns>/docker-images/<arch>`, a sticky disk at `<ns>/<key>`. A default-branch
// session's keys live under a namespace of their own, scoped by the pool's trust
// class, the repository and the architecture.
func (s *CacheService) cacheKeyFor(session *cacheSession, kind config.CacheKind, arch,
	rest string,
) string {
	legacyKind := kind == config.CacheDocker || kind == config.CacheSticky
	if legacyKind && !sessionPolicy(session).ByProof() {
		if kind == config.CacheDocker {
			return DockerStoreKey(s.namespace, arch)
		}

		return s.qualifiedKey(rest)
	}

	// THE CACHES THAT HAD NO KEYS BEFORE tiers[].cache ALWAYS LIVE UNDER THE
	// SCOPED ROOT, whatever the policy, so none of them can be named by a guest.
	// A trusted-only tier has no repository scope, and is keyed by its trust.
	if arch == "" {
		arch = "any"
	}
	owner, repository := "-", "-"
	if session.cache != nil && session.cache.Owner != "" {
		owner, repository = strings.ToLower(session.cache.Owner), strings.ToLower(session.cache.Repository)
	}
	key := s.namespace + scopedNamespaceSuffix + "/" + session.trust.String() + "/" +
		owner + "/" + repository + "/" + arch + "/" + string(kind)
	if rest != "" {
		key += "/" + rest
	}

	return key
}

// CacheKeyRepository is the repository a store key cacheKeyFor scoped under namespace
// names, as `owner/repository`, and false for any other key: one a tier scoped by its
// trust alone, and every key under the plain namespace, a trusted-only tier's sticky
// disk, Docker store and Actions cache entries among them (#1524). The namespace is the
// node's whole one (its deployment and site), since a site's name may hold a slash.
func CacheKeyRepository(namespace, key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, namespace+scopedNamespaceSuffix+"/")
	if !ok {
		return "", false
	}

	// TRUST, OWNER, REPOSITORY, ARCHITECTURE AND KIND, and what follows the kind.
	parts := strings.SplitN(rest, "/", 5)
	if len(parts) < 5 || parts[0] != provider.TrustTrusted.String() && parts[0] != provider.TrustUntrusted.String() {
		return "", false
	}

	owner, repository := parts[1], parts[2]
	if owner == "" || owner == "-" || repository == "" || repository == "-" {
		return "", false
	}

	return owner + "/" + repository, true
}

// CacheKeyIsRef says a store key cacheKeyFor scoped under namespace is a pull request's
// ref-scoped cache's (#1720): a sticky disk's or its Go build cache's.
func CacheKeyIsRef(namespace, key string) bool {
	if _, scoped := CacheKeyRepository(namespace, key); !scoped {
		return false
	}

	rest := strings.TrimPrefix(key, namespace+scopedNamespaceSuffix+"/")
	parts := strings.SplitN(rest, "/", 6)

	return len(parts) == 6 && (parts[4] == string(stickyRefKind) || parts[4] == string(goRefKind))
}

// CacheKeyRef is the scope a key under namespace that names the ref it was published under is
// in (the prefix RefQuotaScope makes) and that ref's digest (#1733): a ref-scoped sticky
// disk's or Go build cache's, or an Actions cache entry's of a tier that publishes by proof;
// false for any other key.
//
// AN ACTIONS CACHE ENTRY'S REF IS ANY REF, the default branch's among them, so the digest alone
// says nothing of a pull request: only its being PullRequestDigest of a number does.
func CacheKeyRef(namespace, key string) (string, string, bool) {
	if _, scoped := CacheKeyRepository(namespace, key); !scoped {
		return "", "", false
	}

	// TRUST, OWNER, REPOSITORY, ARCHITECTURE, KIND, AND THE DIGEST FIRST IN WHAT FOLLOWS.
	parts := strings.SplitN(strings.TrimPrefix(key, namespace+scopedNamespaceSuffix+"/"), "/", 6)
	if len(parts) != 6 {
		return "", "", false
	}

	digest, rest, _ := strings.Cut(parts[5], "/")

	switch parts[4] {
	case string(stickyRefKind), string(goRefKind):
	case string(config.CacheActions):
		// ITS VERSION'S DIGEST AND ITS OWN KEY FOLLOW, as actionsKeysForCall writes them.
		version, name, _ := strings.Cut(rest, "/")
		if !isKeyDigest(version) || name == "" {
			return "", "", false
		}
	default:
		return "", "", false
	}

	if !isKeyDigest(digest) {
		return "", "", false
	}

	return RefQuotaScope(namespace, parts[0], parts[1], parts[2]), digest, true
}

// isKeyDigest says s is a digest as a key spells one.
func isKeyDigest(s string) bool {
	return len(s) == sha256.Size*2 && strings.Trim(s, "0123456789abcdef") == ""
}

// PullRequestDigest is the digest a pull request's keys carry: its merge ref's, the one ref its
// jobs publish under (#1720).
func PullRequestDigest(number int64) string {
	digest := sha256.Sum256([]byte("refs/pull/" + strconv.FormatInt(number, 10) + "/merge"))

	return hex.EncodeToString(digest[:])
}

// defaultBranchScope reports whether a cache configuration scopes its caches by
// the job's proven ref rather than a static workflow.
func defaultBranchScope(spec *config.CacheSpec) bool {
	return spec != nil && spec.Publish.ByProof()
}

// stickyRefKind is the store kind a pull request's ref-scoped sticky disks are keyed
// under (#1720): never a guest's, since a guest's key always follows its kind.
const stickyRefKind config.CacheKind = "sticky-ref"

// goRefKind is the store kind a pull request's ref-scoped Go build cache is keyed under
// (#1720), its ref's digest after it.
const goRefKind config.CacheKind = "go-ref"

// pullMergeRef is a pull request's merge ref, the one ref a ref-scoped cache publishes
// under.
var pullMergeRef = regexp.MustCompile(`^refs/pull/[1-9]\d{0,9}/merge$`)

// stickyRefKey is a ref-scoped session's sticky disk key for ref: under the scoped root,
// its own kind, the ref's digest and the guest's key.
func (s *CacheService) stickyRefKey(session *cacheSession, arch, ref, key string) string {
	digest := sha256.Sum256([]byte(ref))

	return s.cacheKeyFor(session, stickyRefKind, arch, hex.EncodeToString(digest[:])+"/"+key)
}

// stickyRefReads is where a ref-scoped session's sticky disk key is read from, in order
// (#1720): its own pull request's ref, then the default branch's; and its own ref. Only a
// pull request's merge ref publishes a ref-scoped disk, so a base branch's ref has none to
// read, and a pull request into another branch reads the default branch's. proven is false, and nothing
// else is answered, unless the tier scopes sticky disks by ref and GitHub's record of
// the job's run, as the plane proved it, names a pull request's merge ref for this
// session's lease and repository, which sessionAuthorityFor answers only once proven: an
// unproven job reads the default branch's, as before. A provisional answer, given before
// the job was bound, is enough to read by.
//
// run is the run the job's sticky-disk action says it is in, the guest's word, which only
// says where the plane looks before the job is bound; the plane answers for it only once
// GitHub's record of that run names this lease's runner, so a run of another pull request
// reads nothing of its. A run the plane cannot prove the job from (a fork's pull request,
// a branch's push, a run that is not the job's) reads the default branch's at once rather
// than waiting for the binding; an attach that names no run, from an older action, waits.
func (s *CacheService) stickyRefReads(
	ctx context.Context, session *cacheSession, arch, key string, run int64,
) ([]string, string, bool) {
	ref, _ := s.provenPullRef(ctx, session, run)
	if ref == "" {
		return nil, "", false
	}

	return []string{s.stickyRefKey(session, arch, ref, key),
		s.cacheKeyFor(session, config.CacheSticky, arch, key)}, ref, true
}

// provenPullRef is the pull request's merge ref a ref-scoped session's job ran on, as the
// plane proved it from GitHub's record of the run (#1720), "" for any other job or any
// session whose tier does not scope by ref: the one rule a ref-scoped cache is read by, a
// sticky disk's or the Go build cache's. decided says the answer is definite: a ref
// proved, a job proved on another ref, a run the plane says is never a pull request's
// merge ref, or a bound job the plane could not prove; false is could-not-tell, which the
// Go volume, keyed once a session, asks again about, and a sticky attach, whose one wait
// for the binding is spent, reads as the default branch's for that attach alone. run is the run the guest says
// its job is in, which only says where the plane looks first (stickyRefReads).
func (s *CacheService) provenPullRef(ctx context.Context, session *cacheSession, run int64) (string, bool) {
	// NOTHING CAN BE PROVED where nothing is asked: a tier that does not scope by ref, a
	// service with no plane to ask, or a session with no lease.
	if sessionPolicy(session) != config.CachePublishRefScoped || s.authority == nil || session.leaseID == "" {
		return "", true
	}

	authority, ok := s.sessionAuthorityFor(ctx, session, authorityCall{runHint: run, unboundStands: true})

	// A PROVED OR BOUND JOB NAMES ITS JOB, which an answer that could not tell never does.
	switch {
	case ok && pullMergeRef.MatchString(authority.Ref):
		return authority.Ref, true
	case authority.LeaseID == session.leaseID && (authority.NoPullRequest || authority.JobID != ""):
		return "", true
	default:
		return "", false
	}
}

// RefQuotaScope is the prefix every key of a repository's scope begins with under
// namespace (#1720): what a ref quota is recorded for, and what the sweep that holds the
// repository's ref keys to it reads them by.
func RefQuotaScope(namespace, trust, owner, repository string) string {
	return namespace + scopedNamespaceSuffix + "/" + trust + "/" + strings.ToLower(owner) + "/" +
		strings.ToLower(repository) + "/"
}

// recordRefQuota records the session's repository's ref quota in the store, once one of
// its ref keys is published (#1720), so whichever node sweeps the store holds the
// repository's ref keys to it. A failure is said and costs nothing but the record, which
// the next publication writes.
func (s *CacheService) recordRefQuota(ctx context.Context, session *cacheSession) {
	recorder, ok := s.store.(storecontract.RefQuotaRecorder)
	if !ok || session.cache == nil || session.cache.RefQuota <= 0 || session.cache.Owner == "" {
		return
	}

	scope := RefQuotaScope(s.namespace, session.trust.String(), session.cache.Owner, session.cache.Repository)
	if err := recorder.RecordRefQuota(ctx, scope, int64(session.cache.RefQuota)); err != nil {
		s.log.Warn("could not record a repository's quota for its pull requests' caches; the next "+
			"publication records it", "instance", session.instance, "error", err)
	}
}

// goRefKey is a ref-scoped session's Go build cache key for ref: under the scoped root, its
// own kind and the ref's digest.
func (s *CacheService) goRefKey(session *cacheSession, ref string) string {
	digest := sha256.Sum256([]byte(ref))

	return s.cacheKeyFor(session, goRefKind, "", hex.EncodeToString(digest[:]))
}

// requestRunHint is the run a cache request says its job is in, by the header the
// sticky-disk action and the Go build cache's helper send (#1720): a positive decimal,
// or 0, which asks nothing of it.
func requestRunHint(r *http.Request) int64 {
	value := r.Header.Get("X-Billet-Run")
	if value == "" || len(value) > 16 || value[0] == '0' ||
		strings.TrimLeft(value, "0123456789") != "" {
		return 0
	}

	run, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0
	}

	return run
}

// hostPublishes says a succeeded job's content-addressed cache publishes: one keyed by a
// pull request's ref (#1720) only for a job proved to write that ref, any other only as the
// session's policy lets its default publish. A failed job's completion publishes nothing
// and never asks.
func hostPublishes(
	session *cacheSession, hv *hostVolume, defaultAllowed bool, authority dispatch.CacheAuthority,
) bool {
	if hv.Ref != "" {
		return authorisesRefPublication(session, authority, hv.Ref)
	}

	return defaultAllowed
}

// authorisesRefPublication says a completed job may publish a ref-scoped cache of ref, a
// sticky disk or a Go volume (#1720): the tier scopes them by ref, and GitHub's record of the job's run proves,
// for this session's lease and repository and not provisionally, that the job ran on that
// pull request's merge ref and may write it.
func authorisesRefPublication(session *cacheSession, authority dispatch.CacheAuthority, ref string) bool {
	return sessionPolicy(session) == config.CachePublishRefScoped &&
		session.leaseID != "" && authority.LeaseID == session.leaseID &&
		authority.Proven && !authority.Provisional && authority.WriteOwnRef &&
		pullMergeRef.MatchString(ref) && authority.Ref == ref &&
		strings.EqualFold(authority.Owner, session.cache.Owner) &&
		strings.EqualFold(authority.Repository, session.cache.Repository)
}

// cacheOwner and cacheRepository are the scope a session's kill switch is
// asked about: the tier's cache scope, or the static interception scope.
func (session *cacheSession) cacheOwner() string {
	if session.cache != nil && session.cache.Owner != "" {
		return session.cache.Owner
	}

	return session.owner
}

func (session *cacheSession) cacheRepository() string {
	if session.cache != nil && session.cache.Repository != "" {
		return session.cache.Repository
	}

	return session.repository
}

// publicationAllowed says whether a completed job's writes may be published
// under its session's policy: a trusted pool's successful job under
// trusted-only, a proven default-branch job under default-branch, never under
// off.
func publicationAllowed(session *cacheSession, succeeded bool, authority dispatch.CacheAuthority) bool {
	switch sessionPolicy(session) {
	case config.CachePublishTrustedOnly:
		return succeeded && session.trust == provider.TrustTrusted
	case config.CachePublishDefaultBranch, config.CachePublishRefScoped:
		return succeeded && authorisesPublication(session, authority)
	default:
		return false
	}
}

// attachmentPublishes says a succeeded job's sticky disk attachment publishes: one keyed by
// a ref (#1720) only for a job proved to write that ref, any other only as the session's
// policy lets its default publish. A failed job's completion publishes nothing and never
// asks.
func attachmentPublishes(session *cacheSession, attachment *cacheAttachment, authority dispatch.CacheAuthority) bool {
	if attachment.Ref != "" {
		return authorisesRefPublication(session, authority, attachment.Ref)
	}

	return publicationAllowed(session, true, authority)
}

// validateSessionCache refuses a cache configuration a session cannot be
// scoped by: a default-branch namespace needs the repository it belongs to.
func validateSessionCache(spec *config.CacheSpec) error {
	if spec == nil {
		return nil
	}
	if !spec.Publish.Valid() {
		return fmt.Errorf("node: unknown cache publication policy %q", spec.Publish)
	}
	if !spec.Publish.ByProof() {
		return nil
	}

	return errors.Join(config.CheckCacheScopeSegment(spec.Owner),
		config.CheckCacheScopeSegment(spec.Repository))
}

// authorisesPublication reports whether a completion's authority lets this
// session publish what the default branch reads.
//
// EVERYTHING IS CHECKED AGAIN HERE, on the node that holds the volumes: the
// authority names the exact lease the session belongs to and the repository
// its namespace is scoped by, and it must be proven. A grant for another lease
// on the same request, or for another repository in the same organization
// pool, publishes nothing.
func authorisesPublication(session *cacheSession, authority dispatch.CacheAuthority) bool {
	return sessionPolicy(session).ByProof() &&
		session.leaseID != "" && authority.LeaseID == session.leaseID &&
		authority.Proven && authority.PublishDefault &&
		strings.EqualFold(authority.Owner, session.cache.Owner) &&
		strings.EqualFold(authority.Repository, session.cache.Repository)
}
