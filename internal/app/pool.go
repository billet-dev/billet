package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsidentity"
	"github.com/billet-dev/billet/internal/awssts"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/hostsource"
	"github.com/billet-dev/billet/internal/hostsource/awsmetal"
	"github.com/billet-dev/billet/internal/hostsource/phoenixnap"
	"github.com/billet-dev/billet/internal/joinconsole"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/pool"
	"github.com/billet-dev/billet/internal/provider/ec2"
	"github.com/billet-dev/billet/internal/releasesource"
	"github.com/billet-dev/billet/internal/version"
	"github.com/billet-dev/billet/internal/wirecert"
)

// poolPolicies is each architecture's floor, maximum and choices, each choice carrying
// what a host of it offers, measured (config.HostType.Offers), so a surge is ordered at
// once (#1030); a size billet never measured stays zero, and grows the pool one at a time.
func poolPolicies(pc *config.PoolConfig) map[config.Arch]pool.Policy {
	archs := make(map[config.Arch]pool.Policy, len(pc.Architectures))
	for arch, pa := range pc.Architectures {
		choices := make([]pool.Choice, 0, len(pa.Order))
		for _, c := range pa.Order {
			choice := pool.Choice{Source: c.Source, Shape: c.Shape, Location: c.Location}
			if host, ok := pc.ChoiceHost(c); ok {
				choice.VCPU, choice.Memory = host.Offers()
			}
			if t, ok := pc.ChoiceType(c); ok {
				choice.WholeVCPU, choice.WholeMemory = t.VCPU, t.Memory
			}
			choices = append(choices, choice)
		}
		archs[arch] = pool.Policy{Floor: pa.Floor, Max: pa.Max, Choices: choices}
	}

	return archs
}

// maxBootPayload is EC2's user-data limit, which bounds every source's boot.
const maxBootPayload = 16384

// NewPool builds the pool server.pool configures, and the interval it steps at. The
// sources are built here, with the deployment's identity as the AWS owner, and the
// boot payload ends in the `billet join` this deployment's authority answers, each host
// held to this binary's own release (#1558).
func NewPool(cfg *config.Config, ledger *alloc.Allocator, deployment string, log *slog.Logger) (*pool.Pool, time.Duration, error) {
	return newPool(cfg, ledger, deployment, log, version.Build())
}

// newPool is NewPool for a plane that runs release.
func newPool(cfg *config.Config, ledger *alloc.Allocator, deployment string, log *slog.Logger, release string,
) (*pool.Pool, time.Duration, error) {
	pc := cfg.Server.Pool
	if pc == nil {
		return nil, 0, errors.New("app: server.pool is not configured")
	}
	if log == nil {
		log = slog.Default()
	}
	// A HOST IS HELD TO THE PLANE'S OWN BUILD, so a plane that cannot say which build it is
	// orders none.
	plane, err := newPlaneRelease(cfg, release, log)
	if err != nil {
		return nil, 0, err
	}
	sources, err := poolSources(pc, deployment)
	if err != nil {
		return nil, 0, err
	}
	prelude, err := os.ReadFile(pc.BootPrelude)
	if err != nil {
		return nil, 0, fmt.Errorf("app: read server.pool.boot_prelude: %w", err)
	}
	// A BOOT THAT CANNOT BE RENDERED IS REFUSED HERE, at the start, rather than once per
	// order after the order is committed: measured at its longest, with a release's
	// archive named as the release names its arm64 one.
	if _, err := PoolBoot(cfg, string(prelude), "SHA256:"+strings.Repeat("a", 64), "p000000000000", tokenStandIn,
		plane.standIn()); err != nil {
		return nil, 0, err
	}
	terms := poolTerms(cfg)
	terms.Sources, terms.Boot = sources, poolBootFor(cfg, string(prelude), plane)
	// ASKED BEFORE AN ORDER IS COMMITTED, so a release this plane cannot verify orders
	// nothing rather than recording a source's refusal.
	terms.Ready = poolReadyFor(plane)
	p, err := pool.New(ledger, terms, pool.WithLogger(log))
	if err != nil {
		return nil, 0, err
	}

	return p, pc.PoolInterval(), nil
}

// poolTerms is what the pool is told of the deployment, but for its sources and its
// boot: each architecture's choices with what their hosts offer, the tiers whose
// shortage is its demand, the site its hosts join at, and the ceiling no surge is sized
// past.
func poolTerms(cfg *config.Config) pool.Config {
	pc := cfg.Server.Pool
	site, _ := pc.SiteStore()

	return pool.Config{
		Archs:          poolPolicies(pc),
		RefusalBackoff: pc.PoolRefusalBackoff(),
		IdleAfter:      idleAfter(pc),
		Tiers:          cfg.Tiers,
		Site:           site,
		CeilingVCPU:    cfg.Server.MaxVCPU,
		CeilingMemory:  cfg.Server.MaxMemory,
	}
}

// idleAfter is how long a joined host holds nothing before the pool asks for its
// release, zero when the config does not have the pool shrink itself.
func idleAfter(pc *config.PoolConfig) time.Duration {
	d, ok := pc.PoolIdleAfter()
	if !ok {
		return 0
	}

	return d
}

// poolJoins is what the node wire asks of a pool host's enrollment: the ledger's half
// from the allocator and the source's word from the judge.
type poolJoins struct {
	*alloc.Allocator
	*pool.Joins
}

var _ nodeplane.PoolJoins = poolJoins{}

// NewPoolJoins builds what admits server.pool's hosts on their source's word (ADR-030),
// over sources of its own built as the pool's are.
func NewPoolJoins(cfg *config.Config, ledger *alloc.Allocator, deployment string) (nodeplane.PoolJoins, error) {
	pc := cfg.Server.Pool
	if pc == nil {
		return nil, errors.New("app: server.pool is not configured")
	}
	sources, err := poolSources(pc, deployment)
	if err != nil {
		return nil, err
	}

	return poolJoins{Allocator: ledger, Joins: pool.NewJoins(ledger, sources, nil)}, nil
}

// poolWireOptions is the wire's options with a pool's joins added when the config names
// a pool (ADR-030), so its hosts join on their source's word through the sources the
// pool orders from.
//
// AND WITHOUT ONE: orders a pool placed, and their tokens, outlive a config that names
// no pool any more, so their hosts are still answered by the ledger, and with no source
// to ask, each waits for a person.
func poolWireOptions(cfg *config.Config, ledger *alloc.Allocator, deployment string, opts ...wireOption) ([]wireOption, error) {
	if cfg.Server.Pool == nil {
		return append(opts, withPoolJoins(poolJoins{Allocator: ledger, Joins: pool.NewJoins(ledger, nil, nil)})), nil
	}
	joins, err := NewPoolJoins(cfg, ledger, deployment)
	if err != nil {
		return nil, err
	}

	return append(opts, withPoolJoins(joins)), nil
}

// seesHostAddress says whether an enrollment's peer is the host itself: a router in
// front of the listeners is every enrollment's peer.
func seesHostAddress(cfg *config.Config) bool { return cfg.Server.TLSRouter == nil }

// schedulePool is the controller's pool loop, its hosts held to release, the plane's
// own, and false when the config names no pool or the run is dry, which orders nothing
// as it accepts no job.
func schedulePool(cfg *config.Config, ledger *alloc.Allocator, deployment string, dryRun bool, release string,
) (func(context.Context), bool, error) {
	if cfg.Server.Pool == nil || dryRun {
		return nil, false, nil
	}
	hosts, interval, err := newPool(cfg, ledger, deployment, slog.Default(), release)
	if err != nil {
		return nil, false, err
	}

	return func(ctx context.Context) { hosts.Run(ctx, interval) }, true, nil
}

func poolSources(pc *config.PoolConfig, deployment string) (map[string]hostsource.Source, error) {
	out := map[string]hostsource.Source{}
	if m := pc.AWSMetal; m != nil {
		prov, err := ec2.New(deployment, config.EC2Config{
			Region: m.Region, SubnetID: m.SubnetID, SecurityGroupIDs: m.SecurityGroupIDs,
			InstanceProfile: m.InstanceProfile,
		})
		if err != nil {
			return nil, fmt.Errorf("app: server.pool.aws_metal: %w", err)
		}
		shapes := make([]awsmetal.Shape, 0, len(m.Shapes))
		for _, s := range m.Shapes {
			// A NESTED TYPE ASKS FOR NESTED VIRTUALISATION AT ITS LAUNCH, and only one the
			// config's validation accepted, on a dated probe, reaches here.
			_, nested := config.ProbedNestedType(s.Type)
			shapes = append(shapes, awsmetal.Shape{Type: s.Type, Arch: s.Arch, Image: m.Images[s.Arch], Nested: nested})
		}
		region := m.Region
		account := func(ctx context.Context) (string, error) {
			id, err := awssts.New(region, "", awscreds.Default(), nil).Whoami(ctx)

			return id.Account, err
		}
		identity, err := awsidentity.AWS()
		if err != nil {
			return nil, err
		}
		src, err := awsmetal.New(prov.Hosts(), awsmetal.Config{
			Region: m.Region, Location: m.AvailabilityZone, Shapes: shapes, Account: account, Identity: identity,
		})
		if err != nil {
			return nil, err
		}
		out[config.PoolSourceAWSMetal] = src
	}
	if n := pc.PhoenixNAP; n != nil {
		id, secret := os.Getenv(n.ClientIDEnv), os.Getenv(n.ClientSecretEnv)
		if id == "" || secret == "" {
			return nil, fmt.Errorf("app: server.pool.phoenixnap names %s and %s, and one of them is empty; export "+
				"both in the service's environment", n.ClientIDEnv, n.ClientSecretEnv)
		}
		shapes := make([]phoenixnap.Shape, 0, len(n.Shapes))
		for _, s := range n.Shapes {
			shapes = append(shapes, phoenixnap.Shape{Type: s.Type, Arch: s.Arch})
		}
		src, err := phoenixnap.New(phoenixnap.Credentials{ClientID: id, Secret: hostsource.NewSecret([]byte(secret))}, shapes)
		if err != nil {
			return nil, err
		}
		out[config.PoolSourcePhoenixNAP] = src
	}

	return out, nil
}

// poolBootFor renders each order's boot with the authority as it is when the order is
// sent, so a rotation between orders is followed, and with the plane's own release for
// the order's architecture, whose manifest's digest it logs with the prelude's, so what an
// order's host installed and ran can be traced.
func poolBootFor(cfg *config.Config, prelude string, plane *planeRelease,
) func(ctx context.Context, order string, arch config.Arch, token string) ([]byte, error) {
	digestOfPrelude := preludeSHA256(prelude)

	return func(ctx context.Context, order string, arch config.Arch, token string) ([]byte, error) {
		fingerprint, err := caFingerprint(cfg)
		if err != nil {
			return nil, err
		}
		host, digest, err := plane.forArch(ctx, arch)
		if err != nil {
			return nil, err
		}
		boot, err := PoolBoot(cfg, prelude, fingerprint, order, token, host)
		if err != nil {
			return nil, err
		}
		plane.log.Info("pool: an order's host is held to this control plane's release", "order", order,
			"arch", arch, "release", host.Version, "manifest_sha256", digest, "archive_sha256", host.SHA256,
			"prelude_sha256", digestOfPrelude)

		return boot, nil
	}
}

// poolReadyFor is the pool's Ready hook: whether this plane can say what an order's host
// of arch is held to now, which for a release is its manifest fetched and verified.
func poolReadyFor(plane *planeRelease) func(ctx context.Context, arch config.Arch) error {
	return func(ctx context.Context, arch config.Arch) error {
		_, _, err := plane.forArch(ctx, arch)

		return err
	}
}

// PoolHostRelease is the release an ordered host is held to: the plane's own version and,
// where the plane runs a release, the archive for the host's architecture that the
// release's verified manifest names, which the prelude installs in place of the
// operator's binary (#1558).
type PoolHostRelease struct {
	Version     string
	URL, SHA256 string
}

// manifestFetchTimeout bounds the fetch and verification of the plane's own manifest: two
// small documents, and the pool's step waits for them.
const manifestFetchTimeout = 30 * time.Second

// manifestRetryAfter is how long a failed fetch is answered from memory before the
// manifest is asked for again, so a source that stopped answering holds no step long.
const manifestRetryAfter = time.Minute

// planeRelease is the release this plane holds its pool hosts to and, for a release, its
// manifest, fetched and verified once and kept for the process.
type planeRelease struct {
	version string
	// release is a release tag, whose manifest names each host's archive; otherwise a
	// build of one commit, whose hosts run the operator's binary held to its version.
	release bool
	// cfg's release block names the signer the manifest is held to, as a rollout's is.
	cfg    *config.Config
	client *releasesource.Client
	log    *slog.Logger
	now    func() time.Time
	// fetched stands in for fetch in a test that is not about the signature; nil in a
	// deployment.
	fetched func(context.Context) (*releasesource.Manifest, string, error)

	mu       sync.Mutex
	manifest *releasesource.Manifest
	digest   string
	failed   error
	failedAt time.Time
}

// newPlaneRelease is what a plane at release holds its hosts to, refused when release
// names no one build ("(devel)", "(unknown)", a modified tree's), since two binaries
// reporting it may be any two builds.
func newPlaneRelease(cfg *config.Config, release string, log *slog.Logger) (*planeRelease, error) {
	if !version.Identifies(release) {
		return nil, fmt.Errorf("app: server.pool is configured, and this control plane's billet says it is %q, "+
			"so no pool host could be held to its build; run a billet release, or a build of one commit from a "+
			"clean checkout", release)
	}

	return &planeRelease{
		version: release, release: version.IsRelease(release), cfg: cfg, client: &releasesource.Client{},
		log: log, now: time.Now,
	}, nil
}

// fetch is the plane's own release's manifest, verified under the signer a rollout
// trusts, a deployment's own mirror's included.
func (r *planeRelease) fetch(ctx context.Context) (*releasesource.Manifest, string, error) {
	policy, err := ReleasePolicyFor(r.cfg, false)
	if err != nil {
		return nil, "", err
	}

	return r.client.Manifest(ctx, r.version, "", policy)
}

// resolve fetches and verifies the manifest, and keeps it only when it is this release's.
func (r *planeRelease) resolve(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, manifestFetchTimeout)
	defer cancel()

	fetch := r.fetch
	if r.fetched != nil {
		fetch = r.fetched
	}
	m, digest, err := fetch(ctx)
	if err != nil {
		return fmt.Errorf("app: verify this control plane's own release %s for a pool host: %w", r.version, err)
	}
	if m == nil || m.Version != r.version {
		got := "no release"
		if m != nil {
			got = m.Version
		}

		return fmt.Errorf("app: the manifest fetched for this control plane's release %s is %s's", r.version, got)
	}
	r.manifest, r.digest = m, digest

	return nil
}

// forArch is what a host of arch is held to, and the digest of the manifest that named
// its archive. A manifest that cannot be fetched or verified is an error, never the
// operator's binary in its place, answered from memory for manifestRetryAfter and then
// asked for again.
func (r *planeRelease) forArch(ctx context.Context, arch config.Arch) (PoolHostRelease, string, error) {
	if !r.release {
		return PoolHostRelease{Version: r.version}, "", nil
	}
	goarch, ok := goarchOf(arch)
	if !ok {
		return PoolHostRelease{}, "", fmt.Errorf("app: billet publishes no build for a pool host of architecture %q",
			arch)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.manifest == nil {
		if r.failed != nil && r.now().Sub(r.failedAt) < manifestRetryAfter {
			return PoolHostRelease{}, "", r.failed
		}
		if err := r.resolve(ctx); err != nil {
			// A STEP THAT WAS ITSELF CANCELLED SAYS NOTHING OF THE SOURCE, and is not
			// remembered as its failure.
			if ctx.Err() == nil {
				r.failed, r.failedAt = err, r.now()
			}

			return PoolHostRelease{}, "", err
		}
		r.failed = nil
	}

	a, err := r.manifest.Select("linux", goarch, releasesource.KindArchive)
	if err != nil {
		return PoolHostRelease{}, "", err
	}

	return PoolHostRelease{
		Version: r.version, URL: releasesource.ArtifactURL(releasesource.DefaultRepo, r.version, a.Name),
		SHA256: a.SHA256,
	}, r.digest, nil
}

// standIn is as long as any host's release this plane renders, for the boot's measure at
// the start: for a release, its arm64 archive, named as the release names it.
func (r *planeRelease) standIn() PoolHostRelease {
	if !r.release {
		return PoolHostRelease{Version: r.version}
	}
	name := "billet_" + strings.TrimPrefix(r.version, "v") + "_linux_arm64.tar.gz"

	return PoolHostRelease{
		Version: r.version, URL: releasesource.ArtifactURL(releasesource.DefaultRepo, r.version, name),
		SHA256: strings.Repeat("a", 64),
	}
}

// goarchOf is Go's name for a pool architecture.
func goarchOf(arch config.Arch) (string, bool) {
	switch arch {
	case config.ArchX64:
		return "amd64", true
	case config.ArchARM64:
		return "arm64", true
	default:
		return "", false
	}
}

// caFingerprint is the deployment authority's, read from the public certificate.
func caFingerprint(cfg *config.Config) (string, error) {
	raw, err := os.ReadFile(wirecert.CACertPath(cfg.Server.IdentityDir))
	if err != nil {
		return "", fmt.Errorf("app: read the deployment's authority for a pool host's join: %w", err)
	}

	return wirecert.FingerprintOfCAPEM(raw)
}

// PoolBoot is an ordered host's first boot: the operator's prelude, which installs
// billet and what a Firecracker node needs, then the `billet join` that enrolls it
// under its order's single-use token. The token is a credential, so the whole payload
// is one, and it fits EC2's user data.
//
// THE PRELUDE RUNS IN A SHELL OF ITS OWN, written to a file through a quoted heredoc,
// so a `set -x` it carries for its own debugging never traces the join, and tracing is
// switched off again before the token is ever in a command line.
//
// HELD TO THE PLANE'S RELEASE (#1558): the boot exports it as BILLET_POOL_RELEASE, with the
// archive a release's verified manifest names for the host, before the prelude runs, and
// the join, which runs in the same shell, refuses any billet but that release. In the
// environment and never a flag, so a billet from before #1558 that an operator's older
// prelude installs (necessarily older than this plane) joins as it did.
func PoolBoot(cfg *config.Config, prelude, fingerprint, order, token string, host PoolHostRelease) ([]byte, error) {
	boot, err := renderPoolBoot(cfg, prelude, fingerprint, order, token, host)
	if err != nil {
		return nil, err
	}
	// MEASURED AS SENT, the prelude packed.
	if len(boot) > maxBootPayload {
		return nil, fmt.Errorf("app: a pool host's boot is %d bytes, past the %d a source carries; shorten "+
			"server.pool.boot_prelude", len(boot), maxBootPayload)
	}

	return boot, nil
}

// renderPoolBoot is PoolBoot without its bound.
func renderPoolBoot(cfg *config.Config, prelude, fingerprint, order, token string, host PoolHostRelease,
) ([]byte, error) {
	if err := host.check(); err != nil {
		return nil, err
	}
	pc := cfg.Server.Pool
	join := []string{
		"billet", "join", "--server", pc.JoinServer, "--ca-fingerprint", fingerprint,
		"--token", token, "--node-name", alloc.PoolNodeName(order), "--pool-order", order,
		"--provider", string(config.ProviderFirecracker),
	}
	if addr := cfg.Server.PoolEnrollAddr(); addr != "" {
		join = append(join, "--bootstrap-addr", addr)
	}
	switch {
	case cfg.GitHub != nil && cfg.GitHub.Org != "":
		join = append(join, "--org", cfg.GitHub.Org)
	case cfg.GitHub != nil && cfg.GitHub.Repository != "":
		join = append(join, "--repository", cfg.GitHub.Repository)
	}
	// WHAT INIT NEEDS AND THE JOIN CANNOT KNOW: a Firecracker node's config names its
	// kernel image and Ceph identity, which the prelude prepared on the host.
	if len(pc.InitArgs) > 0 {
		join = append(append(join, "--"), pc.InitArgs...)
	}
	quoted := make([]string, len(join))
	for i, a := range join {
		// NO NUL IN A WORD OR THE PRELUDE: bash drops it, so what runs is not what was
		// configured.
		if strings.ContainsRune(a, 0) {
			return nil, fmt.Errorf("app: a pool host's join argument %d holds a NUL byte", i)
		}
		quoted[i] = singleQuoted(a)
	}
	if strings.ContainsRune(prelude, 0) {
		return nil, errors.New("app: server.pool.boot_prelude holds a NUL byte, which bash would drop")
	}
	packed, err := packPrelude(prelude)
	if err != nil {
		return nil, err
	}

	var b strings.Builder
	b.WriteString("#!/bin/bash\n# billet pool order " + order + "\nset -euo pipefail\n\n")
	b.WriteString("export " + joinconsole.ReleaseEnv + "=" + singleQuoted(host.Version) + "\n")
	if host.URL != "" {
		b.WriteString("export BILLET_POOL_URL=" + singleQuoted(host.URL) + " BILLET_POOL_SHA256=" + host.SHA256 + "\n")
	} else {
		// NO ARCHIVE BUT THE PLANE'S, whatever the boot's own environment held.
		b.WriteString("unset BILLET_POOL_URL BILLET_POOL_SHA256\n")
	}
	// THE PRELUDE RUNS IN A BASH OF ITS OWN, under the same errexit, nounset and
	// pipefail as the boot, so whatever it sets, traces or exits cannot reach the join,
	// and a failure in it stops the boot before the token is used. Its file is removed
	// however the boot ends.
	//
	// AND IS CARRIED COMPRESSED (#1558): gzip'd and in base64, whose alphabet has no line
	// that ends the heredoc, it takes half the room it would as text, and a pipeline that
	// fails to decode it stops the boot under pipefail.
	b.WriteString("umask 077\ntrap 'rm -f /run/billet-pool-prelude.sh' EXIT\n")
	b.WriteString("base64 -d <<'" + preludeEnd + "' | gunzip >/run/billet-pool-prelude.sh\n")
	b.WriteString(packed + preludeEnd + "\n")
	b.WriteString("bash -euo pipefail /run/billet-pool-prelude.sh\nrm -f /run/billet-pool-prelude.sh\n\n")
	b.WriteString("set +o xtrace +o verbose\n")
	b.WriteString(strings.Join(quoted, " ") + "\n")

	return []byte(b.String()), nil
}

// check refuses a release that holds a host to nothing: none named, one that names no
// one build, or an archive without its digest or a digest without its archive.
func (h PoolHostRelease) check() error {
	switch {
	case !version.Identifies(h.Version):
		return fmt.Errorf("app: a pool host's boot names release %q, which names no one build", h.Version)
	case (h.URL == "") != (h.SHA256 == ""):
		return errors.New("app: a pool host's boot names its release's archive without its sha256, or the sha256 " +
			"without the archive")
	case strings.ContainsFunc(h.URL, func(r rune) bool { return r < 0x21 || r == 0x7f || r == '\'' }):
		return fmt.Errorf("app: a pool host's release archive %q holds a space, a quote or a control character", h.URL)
	case h.URL != "" && !strings.HasPrefix(h.URL, "https://"):
		return fmt.Errorf("app: a pool host's release archive %q is not https", h.URL)
	case h.URL != "" && !sha256Hex.MatchString(h.SHA256):
		return fmt.Errorf("app: a pool host's release archive's sha256 %q is not 64 lowercase hex digits", h.SHA256)
	}

	return nil
}

// sha256Hex is a sha256 as a release manifest writes it.
var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// preludeEnd closes the heredoc the prelude is written through.
const preludeEnd = "BILLET_POOL_PRELUDE_END"

// packPrelude is the prelude exactly as configured, gzip'd and in base64, in lines of 76
// characters each ending in a newline, which `base64 -d | gunzip` gives back byte for
// byte. The gzip header names no file and no time, so one prelude always packs the same.
func packPrelude(prelude string) (string, error) {
	var z bytes.Buffer
	w, err := gzip.NewWriterLevel(&z, gzip.BestCompression)
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(w, prelude); err != nil {
		return "", fmt.Errorf("app: compress server.pool.boot_prelude: %w", err)
	}
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("app: compress server.pool.boot_prelude: %w", err)
	}

	encoded := base64.StdEncoding.EncodeToString(z.Bytes())
	var b strings.Builder
	for len(encoded) > 76 {
		b.WriteString(encoded[:76] + "\n")
		encoded = encoded[76:]
	}
	b.WriteString(encoded + "\n")

	return b.String(), nil
}

// preludeSHA256 is the configured prelude's digest, which the pool logs beside each order
// so an operator can tell which prelude a host ran.
func preludeSHA256(prelude string) string {
	sum := sha256.Sum256([]byte(prelude))

	return hex.EncodeToString(sum[:])
}

// tokenStandIn is as long as a join token (20 random bytes in base32), so a boot
// rendered with it at assembly is as long as every order's.
const tokenStandIn = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// singleQuoted is one shell word holding s exactly: inside single quotes the shell
// reads every byte literally, and an embedded quote closes, escapes and reopens.
func singleQuoted(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
