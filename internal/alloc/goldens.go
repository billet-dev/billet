package alloc

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

// A golden's ledger record is its manifest (#508, decided 2026-10-22): the
// evidence its builder's node reported over its authenticated connection, accepted
// only from the node and the process holding the golden-build compute the control
// plane admitted, and carried back by every restore for the node to compare. The
// authority is the plane's admission of the build, the proof billet trusts for
// everything else; no signature stands in for it.

// GoldenBuildRequest asks for a golden of one repository, or a browser golden, booted
// from an image.
type GoldenBuildRequest struct {
	// Kind is what the golden is restored as: a repository's workspaces (the zero
	// value) or an application's browser sessions (#1022).
	Kind workspace.GoldenKind
	// Scope is the repository a repository's golden is admitted for, owner/name. A
	// browser golden names none: its scope is workspace.BrowserScope of its image.
	Scope string
	// RepositoryID is GitHub's id for Scope, read through the target's workspaces
	// App before the build is asked for (#512); required of a repository's golden, and
	// refused of a browser golden.
	RepositoryID int64
	Image        string
	VCPU         int
	// Memory is the guest's memory; a restore runs at exactly this shape.
	Memory config.ByteSize
	// Disk is a runner golden's root size (#1895): its builder is launched at it, so every fork
	// runs on its tier's disk. Zero is the image's own size; only a runner golden names one.
	Disk        config.ByteSize
	RequestedBy string
	// Network is the default network of every workspace created from a repository's
	// golden without naming its own (#1013): recorded with the golden and never changed,
	// so a create reads it outside its own transaction. The caller held it to the
	// configured one; nil declares none. A browser golden names none: its sessions take
	// no workspace's network.
	Network *workspace.Network
	// Application is the canonical encoding of the repository's .billet/golden.yaml the
	// golden is built from (#518, goldenspec), read at ApplicationCommit, a whole commit,
	// whose file's digest as read is ApplicationDigest; empty builds a golden of the
	// image alone. A browser golden names none.
	Application       string
	ApplicationCommit string
	ApplicationDigest string
	// Rebuild is the rebuild the application's declaration opted in to (#1588),
	// goldenspec.Rebuild's canonical encoding; only with an application, and empty for none.
	Rebuild string
	// Sizes is the sizes the application's declaration declares (#519), goldenspec.Sizes's
	// canonical encoding; only with an application, the build's own shape one of them, and empty
	// for none.
	Sizes string
	// Tier is the label of the tier a runner golden is its runners' (#939): required of a runner
	// golden, judged by the tier as this allocator's own configuration holds it, whose image and shape
	// the golden must have and whose builder is placed only where the tier could run; refused of every
	// other kind.
	Tier string
}

// checkRunnerGolden answers the tier a runner golden is its runners' (#939), as this allocator's own
// configuration holds it, never the caller's copy: one that starts from a snapshot it could take,
// whose image on Firecracker and shape the golden has, with no repository, application or network.
func (a *Allocator) checkRunnerGolden(req GoldenBuildRequest) (config.Tier, error) {
	t, ok := a.tiers[req.Tier]

	switch {
	case req.Tier == "" || !ok:
		return config.Tier{}, fmt.Errorf("%w: a runner golden names a configured tier, and %q is none",
			ErrWorkspaceRefused, req.Tier)
	case !t.Forks():
		return config.Tier{}, fmt.Errorf("%w: tier %s starts its runners cold, so no golden is built for it",
			ErrWorkspaceRefused, t.Label)
	case len(t.StartErrors("")) > 0:
		return config.Tier{}, fmt.Errorf("%w: tier %s could never fork: %w", ErrWorkspaceRefused, t.Label,
			errors.Join(t.StartErrors("tier "+t.Label)...))
	case req.Scope != "" || req.RepositoryID != 0:
		return config.Tier{}, fmt.Errorf("%w: a runner golden names no repository", ErrWorkspaceRefused)
	case req.Application != "" || req.ApplicationCommit != "" || req.ApplicationDigest != "" || req.Rebuild != "":
		return config.Tier{}, fmt.Errorf("%w: a runner golden is built from no repository's declaration",
			ErrWorkspaceRefused)
	case req.Network != nil:
		return config.Tier{}, fmt.Errorf("%w: a runner golden declares no workspace's network", ErrWorkspaceRefused)
	case req.Image != t.ImageFor(config.ProviderFirecracker):
		return config.Tier{}, fmt.Errorf("%w: a runner golden of tier %s boots its image %q, not %q",
			ErrWorkspaceRefused, t.Label, t.ImageFor(config.ProviderFirecracker), req.Image)
	case req.VCPU != t.VCPU || req.Memory != t.Memory:
		return config.Tier{}, fmt.Errorf("%w: a runner golden of tier %s has its shape, %d vCPU and %s",
			ErrWorkspaceRefused, t.Label, t.VCPU, t.Memory)
	case req.Disk != t.Disk:
		// ITS ROOT IS ITS TIER'S DISK (#1895), which every fork runs on: a restore cannot resize it.
		return config.Tier{}, fmt.Errorf("%w: a runner golden of tier %s is built at its disk, %s, not %s",
			ErrWorkspaceRefused, t.Label, t.Disk, req.Disk)
	}

	return t, nil
}

// RequestGoldenBuild places and charges a golden-build compute and records the
// golden building, in one transaction. The build is the one compute allowed to
// publish this golden.
func (a *Allocator) RequestGoldenBuild(ctx context.Context, req GoldenBuildRequest) (workspace.Golden, workspace.Compute, error) {
	return a.requestGoldenBuild(ctx, req, nil)
}

// requestGoldenBuild is RequestGoldenBuild with within run in its transaction once the golden
// and its builder are written, whose error takes both back.
func (a *Allocator) requestGoldenBuild(ctx context.Context, req GoldenBuildRequest,
	within func(tx *sql.Tx, golden workspace.Golden) error,
) (workspace.Golden, workspace.Compute, error) {
	var all func(tx *sql.Tx, goldens []workspace.Golden) error
	if within != nil {
		all = func(tx *sql.Tx, goldens []workspace.Golden) error { return within(tx, goldens[0]) }
	}

	goldens, computes, err := a.requestGoldenBuilds(ctx, []GoldenBuildRequest{req}, all)
	if err != nil {
		return workspace.Golden{}, workspace.Compute{}, err
	}

	return goldens[0], computes[0], nil
}

// RequestGoldenBuilds is RequestGoldenBuild of each of reqs, ALL IN ONE TRANSACTION (#519): a
// repository's sizes are recorded together or not at all, so one refused for room leaves nothing to
// lose and nothing half done, and the whole is asked again.
func (a *Allocator) RequestGoldenBuilds(ctx context.Context, reqs []GoldenBuildRequest) ([]workspace.Golden, error) {
	goldens, _, err := a.requestGoldenBuilds(ctx, reqs, nil)

	return goldens, err
}

// requestGoldenBuilds places and records a build of each of reqs in one transaction, each placed
// with the ones before it charged, then runs within, whose error takes them all back.
func (a *Allocator) requestGoldenBuilds(ctx context.Context, reqs []GoldenBuildRequest,
	within func(tx *sql.Tx, goldens []workspace.Golden) error,
) ([]workspace.Golden, []workspace.Compute, error) {
	if len(reqs) == 0 {
		return nil, nil, fmt.Errorf("%w: no golden build was asked for", ErrWorkspaceRefused)
	}

	prepared := make([]preparedBuild, len(reqs))

	for i := range reqs {
		p, err := a.prepareGoldenBuild(reqs[i])
		if err != nil {
			return nil, nil, err
		}

		prepared[i] = p
	}

	var (
		goldens  []workspace.Golden
		computes []workspace.Compute
	)

	// THE LARGEST PLACED FIRST (#519), so a smaller size never takes the one host a larger one fits
	// on while another would hold it; AND THE ORDER ASKED where that finds no room, since shapes of two
	// dimensions may fit only so. Either is one transaction, answered in the order asked.
	place := func(order []int) error {
		return a.db.Tx(ctx, func(tx *sql.Tx) error {
			if err := refuseIfSealed(ctx, tx); err != nil {
				return err
			}

			// A TRANSACTION RUN AGAIN starts its lists again.
			goldens, computes = make([]workspace.Golden, len(prepared)), make([]workspace.Compute, len(prepared))

			for _, i := range order {
				g, c, err := a.placeGoldenBuildTx(ctx, tx, &prepared[i])
				if err != nil {
					return err
				}

				goldens[i], computes[i] = g, c
			}

			if within == nil {
				return nil
			}

			return within(tx, goldens)
		})
	}

	largest := largestFirst(prepared)

	err := place(largest)
	if asked := askedOrder(len(prepared)); errors.Is(err, ErrNoCapacity) && !slices.Equal(largest, asked) {
		err = place(asked)
	}

	if err != nil {
		return nil, nil, err
	}

	return goldens, computes, nil
}

// largestFirst is the indices of prepared, the most vCPU first, then the most memory, two the same
// in the order asked.
func largestFirst(prepared []preparedBuild) []int {
	order := make([]int, len(prepared))
	for i := range order {
		order[i] = i
	}

	slices.SortStableFunc(order, func(x, y int) int {
		px, py := &prepared[x].req, &prepared[y].req
		if c := cmp.Compare(py.VCPU, px.VCPU); c != 0 {
			return c
		}

		return cmp.Compare(py.Memory, px.Memory)
	})

	return order
}

// askedOrder is the indices 0 to n-1.
func askedOrder(n int) []int {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}

	return order
}

// preparedBuild is a golden build held to every rule a transaction need not read: its request, with
// the scope its kind gives it, a runner golden's tier, the oldest wire its builder is placed at, and
// its network's encoding.
type preparedBuild struct {
	req        GoldenBuildRequest
	runnerTier config.Tier
	minWire    int64
	network    string
}

// prepareGoldenBuild holds req to every rule a golden build is held to before anything is read.
func (a *Allocator) prepareGoldenBuild(req GoldenBuildRequest) (preparedBuild, error) {
	if strings.TrimSpace(req.Image) == "" || strings.TrimSpace(req.Image) != req.Image {
		return preparedBuild{}, fmt.Errorf("%w: a golden names the image it boots, "+
			"unpadded", ErrWorkspaceRefused)
	}

	// runnerTier is a runner golden's tier, as this allocator's configuration holds it.
	var runnerTier config.Tier

	switch req.Kind {
	case workspace.GoldenRepository:
		if err := config.CheckRepository(req.Scope); err != nil {
			return preparedBuild{}, fmt.Errorf("%w: the golden's scope: %w",
				ErrWorkspaceRefused, err)
		}

		// THE REPOSITORY BY ITS ID, which every workspace restored from the golden is
		// compared with: a name can be renamed and given to another repository.
		if req.RepositoryID <= 0 {
			return preparedBuild{}, fmt.Errorf("%w: a golden's repository is named by "+
				"GitHub's id, read through the target's workspaces App", ErrWorkspaceRefused)
		}
	case workspace.GoldenBrowser:
		// A BROWSER GOLDEN IS NO REPOSITORY'S: its scope is its image's, which its capture
		// records and no repository's scope can equal.
		if req.Scope != "" || req.RepositoryID != 0 {
			return preparedBuild{}, fmt.Errorf("%w: a browser golden names no repository",
				ErrWorkspaceRefused)
		}

		// A SCOPE A NODE CAN RECORD, or the build's capture is refused for ever while its
		// builder stays charged.
		if !config.BrowserImageScoped(req.Image) {
			return preparedBuild{}, fmt.Errorf("%w: a browser golden's image is at most %d "+
				"bytes of printable ASCII", ErrWorkspaceRefused, config.MaxBrowserImage)
		}

		req.Scope = workspace.BrowserScope(req.Image)

		if req.Network != nil {
			return preparedBuild{}, fmt.Errorf("%w: a browser golden declares no "+
				"workspace's network", ErrWorkspaceRefused)
		}

		if req.Application != "" || req.ApplicationCommit != "" || req.ApplicationDigest != "" {
			return preparedBuild{}, fmt.Errorf("%w: a browser golden is built from no "+
				"application", ErrWorkspaceRefused)
		}
	case workspace.GoldenRunner:
		t, err := a.checkRunnerGolden(req)
		if err != nil {
			return preparedBuild{}, err
		}

		runnerTier = t
		req.Scope = workspace.RunnerScope(t.Label)
	case workspace.GoldenBase:
		// A BASE GOLDEN IS NO REPOSITORY'S (#1588): its image alone, the toolchain and the
		// coding agents, its scope its image's, which no repository's and no browser
		// golden's can equal; and it is built from no application, since what a repository
		// declares runs in each workspace's own guest.
		if req.Scope != "" || req.RepositoryID != 0 {
			return preparedBuild{}, fmt.Errorf("%w: a base golden names no repository",
				ErrWorkspaceRefused)
		}

		if req.Application != "" || req.ApplicationCommit != "" || req.ApplicationDigest != "" {
			return preparedBuild{}, fmt.Errorf("%w: a base golden is built from no "+
				"repository's declaration", ErrWorkspaceRefused)
		}

		// A SCOPE A NODE CAN RECORD, by a browser golden's bound, whose longer prefix leaves
		// room for this one's.
		if !config.BrowserImageScoped(req.Image) {
			return preparedBuild{}, fmt.Errorf("%w: a base golden's image is at most %d "+
				"bytes of printable ASCII", ErrWorkspaceRefused, config.MaxBrowserImage)
		}

		req.Scope = workspace.BaseScope(req.Image)
	default:
		return preparedBuild{}, fmt.Errorf("%w: a golden of kind %q, which billet does "+
			"not build", ErrWorkspaceRefused, req.Kind)
	}

	if strings.TrimSpace(req.RequestedBy) == "" {
		return preparedBuild{}, fmt.Errorf("%w: a golden build names who asked for it",
			ErrWorkspaceRefused)
	}

	if req.Tier != "" && req.Kind != workspace.GoldenRunner {
		return preparedBuild{}, fmt.Errorf("%w: only a runner golden is its tier's",
			ErrWorkspaceRefused)
	}

	application, err := checkApplication(req)
	if err != nil {
		return preparedBuild{}, err
	}

	// THE OLDEST WIRE ITS BUILD IS PLACED AT: an application's on a host that refuses it what a
	// workspace is (#1454), which also reads its registries (#1513) and starts its stack (#518).
	var minWire int64

	if application != nil {
		minWire = max(RefusedGoldenWireVersion, RegistriesGoldenWireVersion, ApplicationGoldenWireVersion)
	}

	// AND ONE NAMING ITS BUILD'S OWN LEVEL OR PACKAGE MANAGERS' HOSTS ON A HOST THAT READS THEM (#1454).
	if application != nil && application.Build.NamesLevel() {
		minWire = max(minWire, LevelGoldenWireVersion)
	}

	// UNDER A STORAGE LIMIT, A GOLDEN A WORKSPACE IS CREATED FROM ON A HOST WHOSE CAPTURE SAYS ITS DISK (#516).
	if a.storage.ReadsGoldenDisk(req.Kind) {
		minWire = max(minWire, RootBytesGoldenWireVersion)
	}

	// A RUNNER GOLDEN ONLY ON A HOST THAT RESTORES ONE (#2397).
	if req.Kind == workspace.GoldenRunner {
		minWire = max(minWire, RunnerGoldenWireVersion)
	}

	// A RUNNER GOLDEN'S ROOT SIZE, ON A HOST THAT BUILDS AT IT (#1895), and no other kind's.
	switch {
	case req.Disk < 0:
		return preparedBuild{}, fmt.Errorf("%w: a golden's root size cannot be %s",
			ErrWorkspaceRefused, req.Disk)
	case req.Disk > 0 && req.Kind != workspace.GoldenRunner:
		return preparedBuild{}, fmt.Errorf("%w: only a runner golden is built at a root "+
			"size of its own", ErrWorkspaceRefused)
	case req.Disk > 0:
		minWire = max(minWire, DiskGoldenWireVersion)
	}

	var network string

	if req.Network != nil {
		if err := req.Network.Check(); err != nil {
			return preparedBuild{}, fmt.Errorf("%w: the golden's network: %w",
				ErrWorkspaceRefused, err)
		}

		var err error
		if network, err = req.Network.Encode(); err != nil {
			return preparedBuild{}, err
		}
	}

	return preparedBuild{req: req, runnerTier: runnerTier, minWire: minWire, network: network}, nil
}

// placeGoldenBuildTx places p's builder, charged, and records its golden building, in tx.
func (a *Allocator) placeGoldenBuildTx(ctx context.Context, tx *sql.Tx, p *preparedBuild,
) (workspace.Golden, workspace.Compute, error) {
	q := state.WriteQueries(tx)

	var golden workspace.Golden

	var compute workspace.Compute

	var chosen workspaceCaps

	var provider config.ProviderKind

	// A RUNNER GOLDEN'S BUILDER ONLY WHERE ITS TIER COULD RUN (#939), by the rule a lease of it is
	// placed by: a golden built where the tier never runs is a copy every fork fetches first.
	var serves map[string]bool

	if p.req.Kind == workspace.GoldenRunner {
		eligible, err := a.eligibleNodes(ctx, tx, p.runnerTier)
		if err != nil {
			return workspace.Golden{}, workspace.Compute{}, err
		}

		serves = make(map[string]bool, len(eligible))
		for _, n := range eligible {
			serves[n.name] = true
		}
	}

	node, site, cost, ok, err := a.placeWorkspaceCompute(ctx, tx, p.req.VCPU, p.req.Memory,
		func(n nodeRow, c workspaceCaps) bool {
			// AND ONLY WHERE ITS TIER'S RUNNERS ARE RESTORED (#2498).
			if serves != nil && (!serves[n.name] || c.coldRunners) {
				return false
			}

			// AN APPLICATION ONLY WHERE ONE IS BUILT (#518): a host below the wire would
			// build the image alone. A BROWSER GOLDEN ONLY AT A SITE ITS SESSIONS RUN AT
			// (server.browsers.sites): one built elsewhere is kept in a store no session there
			// restores from. ONLY ON A HOST THAT REFUSES ITS OWN ADDRESS where that is required
			// (#1511), as everything a person or a repository drives there is.
			// ONLY A BROWSER GOLDEN WHERE THE GUESTS RUN ELSEWHERE (lambda-microvm,
			// ADR-057): its node runs sessions and no workspace.
			return c.builds && c.store != "" && c.wire >= p.minWire && a.ownAddressAdmits(c) &&
				(p.req.Kind != workspace.GoldenBrowser || a.browserSiteOffered(n.site)) &&
				(n.provider.RunsOnHost() || p.req.Kind == workspace.GoldenBrowser)
		})
	if err != nil {
		return workspace.Golden{}, workspace.Compute{}, err
	}

	if !ok {
		at := ""
		if p.minWire > 0 {
			at = fmt.Sprintf(" at wire %d or newer", p.minWire)
		}

		if p.req.Kind == workspace.GoldenBrowser {
			at += a.browserSiteWords()
		}

		if p.req.Kind == workspace.GoldenRunner {
			at += fmt.Sprintf(" that tier %s could run on and that starts runners from a snapshot (a Firecracker "+
				"node needs node.firecracker.workspace_network)", p.req.Tier)
		}

		at += a.ownAddressWords()

		return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("%w for a golden build: no host that builds goldens%s has %d vCPU and %s free",
			ErrNoCapacity, at, p.req.VCPU, p.req.Memory)
	}

	caps, err := readWorkspaceCaps(ctx, tx)
	if err != nil {
		return workspace.Golden{}, workspace.Compute{}, err
	}

	chosen = caps[node]

	// UNDER THE DEPLOYMENT'S LIMIT, A COUNTED BUILD ON A NODE THAT HOLDS ITS ROOT TO WHAT IT RESERVES IS ADMITTED
	// BEFORE ANYTHING OF IT IS WRITTEN (#516 stage 4c); one on an older node is charged from its capture, as
	// before.
	reserved, held, err := a.admitGoldenBuildTx(ctx, tx, &p.req, chosen)
	if err != nil {
		return workspace.Golden{}, workspace.Compute{}, err
	}

	registered, err := q.ReadNodeProvider(ctx, node)
	if err != nil {
		return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("alloc: read node %s's provider: %w", node, err)
	}

	provider = config.ProviderKind(registered)

	goldenID, err := newLeaseID()
	if err != nil {
		return workspace.Golden{}, workspace.Compute{}, err
	}

	computeID, err := newLeaseID()
	if err != nil {
		return workspace.Golden{}, workspace.Compute{}, err
	}

	now := ts(a.now())

	golden = workspace.Golden{
		ID: goldenID, Kind: p.req.Kind, Scope: p.req.Scope, RepositoryID: p.req.RepositoryID, Image: p.req.Image,
		VCPU:     p.req.VCPU,
		Memory:   p.req.Memory,
		Provider: provider, BuilderCompute: computeID, Node: node, StoreID: chosen.store,
		Snapshot: goldenID, State: workspace.GoldenBuilding, RequestedBy: p.req.RequestedBy, CreatedAt: now,
		Network: p.network, Application: p.req.Application, ApplicationCommit: p.req.ApplicationCommit,
		ApplicationDigest: p.req.ApplicationDigest, Rebuild: p.req.Rebuild, Sizes: p.req.Sizes, RootDisk: p.req.Disk,
		ReservedBytes: reserved, RootHeld: held,
	}

	if err := q.InsertGolden(ctx, ledgerdb.InsertGoldenParams{
		ID: golden.ID, Scope: golden.Scope, Image: golden.Image, Vcpu: int64(golden.VCPU),
		Memory: int64(golden.Memory), Provider: string(golden.Provider), BuilderCompute: computeID,
		Node: node, StoreID: golden.StoreID, Snapshot: golden.Snapshot, RequestedBy: golden.RequestedBy,
		CreatedAt: now, RepositoryID: golden.RepositoryID, Kind: string(golden.Kind), Network: golden.Network,
		Application: golden.Application, ApplicationCommit: golden.ApplicationCommit,
		ApplicationDigest: golden.ApplicationDigest, Rebuild: golden.Rebuild, RootBytes: int64(golden.RootDisk),
		Sizes: golden.Sizes, ReservedBytes: reserved, RootHeld: boolInt(held),
	}); err != nil {
		return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("alloc: record golden of %s: %w", p.req.Scope, err)
	}

	compute = workspace.Compute{
		ID: computeID, Kind: workspace.KindGoldenBuild, GoldenID: goldenID, Node: node, Site: site,
		Provider: provider, StoreID: chosen.store, VCPU: cost.vcpu, Memory: cost.memory,
		Phase: workspace.PhasePlaced, CreatedAt: now,
	}

	if err := insertComputeTx(ctx, q, compute); err != nil {
		return workspace.Golden{}, workspace.Compute{}, err
	}

	return golden, compute, nil
}

// commitRule is a whole commit, as GitHub names one.
var commitRule = regexp.MustCompile(`^[0-9a-f]{40}$`)

// digestRule is a file's digest as goldenspec.FileDigest writes it.
var digestRule = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// checkApplication is the application a golden is built from, refused when a golden could
// not be built from it: one the rules refuse, or one without the whole commit and the file's
// digest it was read with; nil, none at all, is a golden of its image alone.
func checkApplication(req GoldenBuildRequest) (*goldenspec.Spec, error) {
	if req.Application == "" && req.ApplicationCommit == "" && req.ApplicationDigest == "" {
		if req.Sizes != "" {
			return nil, fmt.Errorf("%w: a golden's sizes are its declaration's, and it names none",
				ErrWorkspaceRefused)
		}

		if req.Rebuild != "" {
			return nil, fmt.Errorf("%w: a golden's rebuild is its declaration's, and it names none",
				ErrWorkspaceRefused)
		}

		return nil, nil //nolint:nilnil // no application is a state, not an error
	}

	// A REBUILD RECORDED IS ONE THAT READS BACK, so the controller that reads it decides from
	// what the declaration said and from nothing else.
	if req.Rebuild != "" {
		if _, err := goldenspec.DecodeRebuild([]byte(req.Rebuild)); err != nil {
			return nil, fmt.Errorf("%w: the golden's rebuild: %w", ErrWorkspaceRefused, err)
		}
	}

	// SIZES RECORDED READ BACK, AND THE BUILD IS ONE OF THEM (#519): a golden's size is the declared
	// one of its shape, so a shape no size declares would be a golden of no size.
	if req.Sizes != "" {
		sizes, err := goldenspec.DecodeSizes([]byte(req.Sizes))
		if err != nil {
			return nil, fmt.Errorf("%w: the golden's sizes: %w", ErrWorkspaceRefused, err)
		}

		if _, ok := sizes.Shaped(req.VCPU, req.Memory); !ok {
			return nil, fmt.Errorf("%w: a golden of %d vCPU and %s is none of the sizes its declaration declares",
				ErrWorkspaceRefused, req.VCPU, req.Memory)
		}
	}

	spec, err := goldenspec.Decode([]byte(req.Application))
	if err != nil {
		return nil, fmt.Errorf("%w: the golden's application: %w", ErrWorkspaceRefused, err)
	}

	if !commitRule.MatchString(req.ApplicationCommit) {
		return nil, fmt.Errorf("%w: a golden's application is read at a whole commit, 40 lower-case hexadecimal "+
			"digits", ErrWorkspaceRefused)
	}

	if !digestRule.MatchString(req.ApplicationDigest) {
		return nil, fmt.Errorf("%w: a golden's application names its file's digest, sha256:<64 hexadecimal digits>",
			ErrWorkspaceRefused)
	}

	return &spec, nil
}

// RecordGoldenEvidence records what a golden build's capture published, from the
// node process that holds the build's compute, and from nothing else.
//
// THE PERMISSION IS THE ADMISSION: the compute must be this golden's builder, still
// running, under the epoch the caller read and taken by the incarnation that reports
// (holder), and the evidence must name that builder, this deployment and the
// golden's scope. Anything else is refused before a byte is written, so a node that
// merely holds a certificate cannot publish a golden every other node trusts.
func (a *Allocator) RecordGoldenEvidence(
	ctx context.Context, computeID string, epoch int64, holder, deployment string, ev workspace.GoldenEvidence,
) error {
	return a.RecordGoldenEvidenceWith(ctx, computeID, epoch, holder, deployment, ev, nil)
}

// RecordGoldenEvidenceWith is RecordGoldenEvidence with the image components the capture's
// node read for the golden's generation (#1230), written in the same update and never
// after: nil records none (a node that could not tell, or one before the wire carried
// them), and an unknown name refuses the record. A repeat with the same evidence changes
// nothing, components included.
func (a *Allocator) RecordGoldenEvidenceWith(
	ctx context.Context, computeID string, epoch int64, holder, deployment string, ev workspace.GoldenEvidence,
	components *[]config.ImageComponent,
) error {
	encoded, err := encodeComponents(components)
	if err != nil {
		return err
	}

	if missing := ev.Complete(); missing != "" {
		return fmt.Errorf("%w: the golden's evidence has no %s", ErrEvidenceRefused, missing)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, computeID)
		if err != nil {
			return err
		}

		switch {
		case c.Kind != workspace.KindGoldenBuild:
			return fmt.Errorf("%w: compute %s is a %s, not a golden build", ErrEvidenceRefused, c.ID, c.Kind)
		case c.Epoch != epoch:
			return fmt.Errorf("%w: compute %s is at epoch %d, not %d", ErrFenced, c.ID, c.Epoch, epoch)
		case c.Phase != workspace.PhaseRunning:
			return fmt.Errorf("%w: golden build %s is %s, and only a running build captures", ErrEvidenceRefused,
				c.ID, c.Phase)
		case holder == "" || c.HolderIncarnation != holder:
			return fmt.Errorf("%w: golden build %s is held by another node process", ErrEvidenceRefused, c.ID)
		}

		golden, err := readGoldenTx(ctx, q, c.GoldenID)
		if err != nil {
			return err
		}

		switch {
		case golden.BuilderCompute != c.ID:
			return fmt.Errorf("%w: golden %s was admitted for builder %s, not %s", ErrEvidenceRefused,
				golden.ID, golden.BuilderCompute, c.ID)
		case ev.Builder != c.ID:
			return fmt.Errorf("%w: the evidence names builder %s, and the build is %s", ErrEvidenceRefused,
				ev.Builder, c.ID)
		case deployment == "" || ev.Deployment != deployment:
			return fmt.Errorf("%w: the evidence names deployment %s, not this one", ErrEvidenceRefused, ev.Deployment)
		case ev.Scope != golden.Scope:
			return fmt.Errorf("%w: the evidence names scope %s, and golden %s was admitted for %s",
				ErrEvidenceRefused, ev.Scope, golden.ID, golden.Scope)
		}

		if golden.State == workspace.GoldenPublishing && golden.Evidence == ev {
			return nil
		}

		rows, err := q.RecordGoldenEvidence(ctx, ledgerdb.RecordGoldenEvidenceParams{
			ID: golden.ID, Deployment: ev.Deployment, Disk: ev.Disk, Fingerprint: ev.Fingerprint,
			RecordDigest: ev.Record, StateDigest: ev.State, MemoryDigest: ev.Memory, Components: encoded,
		})
		if err != nil {
			return fmt.Errorf("alloc: record golden %s's evidence: %w", golden.ID, err)
		}

		if rows == 0 {
			return fmt.Errorf("%w: golden %s is %s, and evidence is recorded once, while it builds",
				ErrEvidenceRefused, golden.ID, golden.State)
		}

		return nil
	})
}

// PublishGolden makes a golden restorable once its builder is proved gone: the VMM
// that produced a golden is terminated and never resumed (ADR-017). The builder's
// node holds the first published copy.
func (a *Allocator) PublishGolden(ctx context.Context, id string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		golden, err := readGoldenTx(ctx, q, id)
		if err != nil {
			return err
		}

		if golden.State == workspace.GoldenPublished {
			return nil
		}

		builder, err := readComputeTx(ctx, q, golden.BuilderCompute)
		if err != nil {
			return err
		}

		if builder.Phase != workspace.PhaseGone {
			return fmt.Errorf("%w: golden %s's builder is %s, and a golden is published only once its "+
				"builder is proved gone", ErrWorkspaceRefused, golden.ID, builder.Phase)
		}

		now := ts(a.now())

		// UNDER A STORAGE LIMIT, A GOLDEN A WORKSPACE IS CREATED FROM IS NEVER PUBLISHED WITH ITS DISK UNREAD
		// (#516): every create from it would be refused, and once published it would be its repository's
		// newest, chosen over a read one and displacing it in every path that replaces a golden. Its builder,
		// gone, can no longer be read, so it is retired, its copy recorded so its removal finds it, and
		// whatever it would have replaced stays.
		if a.storage.ReadsGoldenDisk(golden.Kind) && golden.DiskBytes <= 0 {
			if err := q.UpsertGoldenCopy(ctx, ledgerdb.UpsertGoldenCopyParams{
				GoldenID: golden.ID, Node: golden.Node, State: string(workspace.CopyPresent), UpdatedAt: now,
			}); err != nil {
				return err
			}

			return setGoldenTx(ctx, q, a, golden.ID, workspace.GoldenPublishing, workspace.GoldenRetired,
				"its disk was not read, and under a storage limit no create could start from it, so it was "+
					"never published; build it again on a node whose capture reads it")
		}

		rows, err := q.SetGoldenState(ctx, ledgerdb.SetGoldenStateParams{
			ID: golden.ID, FromState: string(workspace.GoldenPublishing), ToState: string(workspace.GoldenPublished),
			PublishedAt: now,
		})
		if err != nil {
			return fmt.Errorf("alloc: publish golden %s: %w", golden.ID, err)
		}

		if rows == 0 {
			return fmt.Errorf("%w: golden %s is %s, not publishing", ErrWorkspaceRefused, golden.ID, golden.State)
		}

		return q.UpsertGoldenCopy(ctx, ledgerdb.UpsertGoldenCopyParams{
			GoldenID: golden.ID, Node: golden.Node, State: string(workspace.CopyPresent), UpdatedAt: now,
		})
	})
}

// MarkGoldenShared records a golden made fetchable through its store.
func (a *Allocator) MarkGoldenShared(ctx context.Context, id string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).MarkGoldenShared(ctx, id)
	})
}

// FailGolden records a build that will not publish: one whose capture failed, or
// whose evidence was refused. Its builder is stopped and released on its own proof.
func (a *Allocator) FailGolden(ctx context.Context, id string, from workspace.GoldenState, detail string) error {
	return a.setGolden(ctx, id, from, workspace.GoldenFailed, boundDetail(detail))
}

// maxGoldenBuildOutput bounds what a golden keeps of what its unfit build said, as the ledger's
// check holds it (migration 140).
const maxGoldenBuildOutput = 8 << 10

// FailGoldenWithOutput is FailGolden for a build unfit at its hold that said what it said,
// keeping output beside the failure in the same transaction: the first kept, never replaced. It is
// the build's guest's word, already made text and scrubbed by its caller, kept to its last
// maxGoldenBuildOutput bytes, and nothing reads it but whoever is shown the golden's failure.
func (a *Allocator) FailGoldenWithOutput(ctx context.Context, id string, from workspace.GoldenState, detail,
	output string,
) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if err := setGoldenTx(ctx, q, a, id, from, workspace.GoldenFailed, boundDetail(detail)); err != nil {
			return err
		}

		if output == "" {
			return nil
		}

		for len(output) > maxGoldenBuildOutput {
			_, size := utf8.DecodeRuneInString(output)
			output = output[size:]
		}

		if err := q.InsertGoldenBuildOutput(ctx, ledgerdb.InsertGoldenBuildOutputParams{
			GoldenID: id, Output: output, RecordedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: keep what golden %s's build said: %w", id, err)
		}

		return nil
	})
}

// GoldenBuildOutput is what a golden's unfit build said and when it was kept, nothing for a
// golden that kept none.
func (a *Allocator) GoldenBuildOutput(ctx context.Context, id string) (string, string, error) {
	var output, recordedAt string

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).GetGoldenBuildOutput(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: read what golden %s's build said: %w", id, err)
		}

		if len(rows) > 0 {
			output, recordedAt = rows[0].Output, rows[0].RecordedAt
		}

		return nil
	})

	return output, recordedAt, err
}

// RetireGolden stops new workspaces from starting from a golden. It removes nothing:
// removal waits until nothing restored from it is still charged.
func (a *Allocator) RetireGolden(ctx context.Context, id string) error {
	return a.setGolden(ctx, id, workspace.GoldenPublished, workspace.GoldenRetired, "")
}

// BeginGoldenRemoval moves a retired golden to removing, only when nothing still
// needs it: no charged compute restored from it and no workspace that names it and
// has not started. Decided in the transaction that writes it.
func (a *Allocator) BeginGoldenRemoval(ctx context.Context, id string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		holders, err := q.CountGoldenHolders(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: count what holds golden %s: %w", id, err)
		}

		if holders.Computes > 0 || holders.Creating > 0 || holders.Generations > 0 {
			return fmt.Errorf("%w: golden %s is still held by %d running restores, %d workspaces starting from "+
				"it and %d suspensions of its workspaces", ErrWorkspaceRefused, id, holders.Computes,
				holders.Creating, holders.Generations)
		}

		return setGoldenTx(ctx, q, a, id, workspace.GoldenRetired, workspace.GoldenRemoving, "")
	})
}

// MarkGoldenCopy records where a golden is published, or that a node's copy went.
func (a *Allocator) MarkGoldenCopy(ctx context.Context, id, node string, st workspace.CopyState) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).UpsertGoldenCopy(ctx, ledgerdb.UpsertGoldenCopyParams{
			GoldenID: id, Node: node, State: string(st), UpdatedAt: ts(a.now()),
		})
	})
}

// goldenHostMovedTx says which provider node is registered on now, and whether that is another than the one
// golden id was built on.
func goldenHostMovedTx(ctx context.Context, q state.ReadOps, id, node string) (string, bool, error) {
	golden, err := q.ReadGolden(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, fmt.Errorf("%w: %s", ErrGoldenNotFound, id)
	} else if err != nil {
		return "", false, fmt.Errorf("alloc: read golden %s: %w", id, err)
	}

	now, err := q.ReadNodeProvider(ctx, node)
	if err != nil {
		return "", false, fmt.Errorf("alloc: read which provider node %s is on: %w", node, err)
	}

	return now, now != golden.Provider, nil
}

// GoldenHostMoved says which provider node is registered on now, and whether that is another than the one golden
// id was built on, whose node can remove no copy of it (#2498).
func (a *Allocator) GoldenHostMoved(ctx context.Context, id, node string) (string, bool, error) {
	var (
		now   string
		moved bool
	)

	err := a.db.View(ctx, func(tx querier) error {
		var err error
		now, moved, err = goldenHostMovedTx(ctx, state.ReadQueries(tx), id, node)

		return err
	})

	return now, moved, err
}

// ForgetGoldenCopy records an operator's word that golden id's copy on node is gone (#2498), taken only for a
// golden being removed, so nothing runs from the copy, and a host registered on another provider than the
// golden's: any other host's node removes its own copy and proves it.
func (a *Allocator) ForgetGoldenCopy(ctx context.Context, id, node, by, reason string) error {
	node, by, reason = strings.TrimSpace(node), strings.TrimSpace(by), strings.TrimSpace(reason)
	if node == "" || by == "" || reason == "" {
		return fmt.Errorf("%w: a word that a golden's copy is gone names the host, who and why", ErrWorkspaceRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		golden, err := readGoldenTx(ctx, q, id)
		if err != nil {
			return err
		}

		if golden.State != workspace.GoldenRemoving {
			return fmt.Errorf("%w: golden %s is %s, not removing: a copy is forgotten only once its golden was "+
				"retired and nothing restored from it is still charged", ErrWorkspaceRefused, id, golden.State)
		}

		copies, err := q.ListGoldenCopies(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: list golden %s's copies: %w", id, err)
		}

		if !slices.ContainsFunc(copies, func(c ledgerdb.GoldenCopy) bool {
			return c.Node == node && workspace.CopyState(c.State) != workspace.CopyRemoved
		}) {
			return fmt.Errorf("%w: golden %s has no copy on %s left to forget", ErrWorkspaceRefused, id, node)
		}

		now, moved, err := goldenHostMovedTx(ctx, q, id, node)
		if err != nil {
			return err
		}

		if !moved {
			return fmt.Errorf("%w: %s is still on %s, the provider golden %s was built on, so its node removes the "+
				"copy itself; for a host gone for good, decommission it", ErrWorkspaceRefused, node, now, id)
		}

		if _, err := q.ForgetGoldenCopy(ctx, ledgerdb.ForgetGoldenCopyParams{
			GoldenID: id, Node: node, UpdatedAt: ts(a.now()), ForgottenBy: by, ForgottenReason: reason,
		}); err != nil {
			return fmt.Errorf("alloc: record golden %s's copy on %s gone: %w", id, node, err)
		}

		return nil
	})
}

// FinishGoldenRemoval records a golden removed, once every node's copy is proved
// removed and its store's family reclaimed (the caller's proof, reclaimed).
func (a *Allocator) FinishGoldenRemoval(ctx context.Context, id string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		copies, err := q.ListGoldenCopies(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: list golden %s's copies: %w", id, err)
		}

		for _, c := range copies {
			if workspace.CopyState(c.State) != workspace.CopyRemoved {
				return fmt.Errorf("%w: golden %s's copy on %s is %s", ErrWorkspaceRefused, id, c.Node, c.State)
			}
		}

		golden, err := readGoldenTx(ctx, q, id)
		if err != nil {
			return err
		}

		// A GOLDEN OF AN UNPINNED IMAGE TAKES ITS HOSTS' FINGERPRINTS WITH IT (#1781): they are
		// keyed by it alone. A pinned image's are every golden of that image's, and stay.
		if golden.State == workspace.GoldenRemoving && !golden.PinnedImage() {
			if err := q.DeleteNodeFingerprintsFor(ctx, golden.FingerprintKey()); err != nil {
				return fmt.Errorf("alloc: remove golden %s's hosts' fingerprints: %w", id, err)
			}
		}

		return setGoldenTx(ctx, q, a, id, workspace.GoldenRemoving, workspace.GoldenRemoved, "")
	})
}

func (a *Allocator) setGolden(ctx context.Context, id string, from, to workspace.GoldenState, detail string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return setGoldenTx(ctx, state.WriteQueries(tx), a, id, from, to, detail)
	})
}

func setGoldenTx(ctx context.Context, q state.WriteOps, a *Allocator, id string, from, to workspace.GoldenState,
	detail string,
) error {
	golden, err := readGoldenTx(ctx, q, id)
	if err != nil {
		return err
	}

	if golden.State == to {
		return nil
	}

	p := ledgerdb.SetGoldenStateParams{
		ID: id, FromState: string(from), ToState: string(to), PublishedAt: golden.PublishedAt,
		RetiredAt: golden.RetiredAt, RemovedAt: golden.RemovedAt, Detail: detail,
	}

	switch to {
	case workspace.GoldenRetired:
		p.RetiredAt = ts(a.now())
	case workspace.GoldenRemoved:
		p.RemovedAt = ts(a.now())
	}

	if p.Detail == "" {
		p.Detail = golden.Detail
	}

	rows, err := q.SetGoldenState(ctx, p)
	if err != nil {
		return fmt.Errorf("alloc: move golden %s to %s: %w", id, to, err)
	}

	if rows == 0 {
		return fmt.Errorf("%w: golden %s is %s, not %s", ErrWorkspaceRefused, id, golden.State, from)
	}

	return nil
}

// Golden reads one golden.
func (a *Allocator) Golden(ctx context.Context, id string) (workspace.Golden, error) {
	var g workspace.Golden

	err := a.db.View(ctx, func(tx querier) error {
		var err error
		g, err = readGoldenTx(ctx, state.ReadQueries(tx), id)

		return err
	})

	return g, err
}

// Goldens lists goldens, newest first, at most limit.
func (a *Allocator) Goldens(ctx context.Context, includeRemoved bool, limit int) ([]workspace.Golden, error) {
	var out []workspace.Golden

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListGoldens(ctx, ledgerdb.ListGoldensParams{
			IncludeRemoved: boolInt(includeRemoved), MaxRows: int64(max(limit, 1)),
		})
		if err != nil {
			return fmt.Errorf("alloc: list goldens: %w", err)
		}

		for idx := range rows {
			out = append(out, goldenFrom(rows[idx]))
		}

		return nil
	})

	return out, err
}

// PublishedGoldens is every published golden, unbounded.
func (a *Allocator) PublishedGoldens(ctx context.Context) ([]workspace.Golden, error) {
	var out []workspace.Golden

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListPublishedGoldens(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list published goldens: %w", err)
		}

		for i := range rows {
			out = append(out, goldenFrom(rows[i]))
		}

		return nil
	})

	return out, err
}

// GoldenUnplaceable is a published golden no host's fingerprint, asked under its current
// registration, matches (#1781), so no workspace of it can be placed: Other is how many hosts
// said another, a golden built under a host build none of them has now; none at all is one no
// host has said a fingerprint for yet, which the controller's next pass asks, unless no host can.
// Rebuild is the newest rebuild the control plane asked of it for that (#1928), whatever became of
// it; nil, none was asked.
type GoldenUnplaceable struct {
	Golden  workspace.Golden
	Other   int
	Rebuild *workspace.Golden
}

// MaxRebuildsRead bounds the goldens read for the rebuilds asked of the unrestorable ones, newest
// first: a rebuild is always newer than the golden it replaces, and one older than these is long
// past its bound.
const MaxRebuildsRead = 1000

// GoldenUnrestorable says whether no host can restore golden any more (#1928), as when every host of
// its store booted another kernel since its capture. Judged on every host not decommissioned that runs
// workspaces on its provider and its store and holds it (it is shared through its store, or a copy of
// it is present there), whether in contact, draining or cordoned, and only on proof: each of them has a
// fingerprint for it recorded under its current registration, each another than its own, and there is
// at least one. A host not asked yet keeps it, as does one of its own fingerprint that takes no work now,
// a golden that records no fingerprint, and a store no such host serves: could-not-tell is never
// unrestorable. An unshared golden is judged on the hosts its copy is present on alone, since none other
// restores it now, one still copying it among them.
func (a *Allocator) GoldenUnrestorable(ctx context.Context, golden workspace.Golden) (bool, error) {
	if golden.Evidence.Fingerprint == "" {
		return false, nil
	}

	var out bool

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		_, other, err := goldenFingerprintHosts(ctx, q, golden)
		if err != nil {
			return err
		}

		copies, err := q.ListGoldenCopies(ctx, golden.ID)
		if err != nil {
			return fmt.Errorf("alloc: list golden %s's copies: %w", golden.ID, err)
		}

		present := map[string]bool{}
		for _, cp := range copies {
			present[cp.Node] = workspace.CopyState(cp.State) == workspace.CopyPresent
		}

		hosts, err := q.ListGoldenHolderHosts(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the hosts that run workspaces: %w", err)
		}

		var holders int

		for i := range hosts {
			h := &hosts[i]
			if config.ProviderKind(h.Provider) != golden.Provider || h.GoldenStore != golden.StoreID ||
				(!golden.Shared && !present[h.Name]) {
				continue
			}

			holders++

			// ONE NOT ASKED, OR ONE OF ITS OWN FINGERPRINT, is none that said another, and keeps it.
			if !other[h.Name] {
				return nil
			}
		}

		out = holders > 0

		return nil
	})

	return out, err
}

// UnplaceableGoldens is every published golden no host's fingerprint matches: what `billet status`
// names, so a golden whose fingerprint no host can say is never hidden (#1781).
func (a *Allocator) UnplaceableGoldens(ctx context.Context) ([]GoldenUnplaceable, error) {
	goldens, err := a.PublishedGoldens(ctx)
	if err != nil {
		return nil, err
	}

	var out []GoldenUnplaceable

	err = a.db.View(ctx, func(tx querier) error {
		for i := range goldens {
			matching, other, err := goldenFingerprintHosts(ctx, state.ReadQueries(tx), goldens[i])
			if err != nil {
				return err
			}

			if len(matching) == 0 {
				out = append(out, GoldenUnplaceable{Golden: goldens[i], Other: len(other)})
			}
		}

		return nil
	})
	if err != nil || len(out) == 0 {
		return out, err
	}

	// THE REBUILD ASKED OF EACH, newest first, so what is said is what became of the latest: a failed
	// one among them, which is what is most worth saying.
	all, err := a.Goldens(ctx, true, MaxRebuildsRead)
	if err != nil {
		return nil, err
	}

	for i := range out {
		for j := range all {
			if of, ok := workspace.UnrestorableRebuildOf(all[j].RequestedBy); ok && of == out[i].Golden.ID {
				rebuild := all[j]
				out[i].Rebuild = &rebuild

				break
			}
		}
	}

	return out, nil
}

// UnsettledGoldens is every golden the reconciler still has something to do for.
func (a *Allocator) UnsettledGoldens(ctx context.Context) ([]workspace.Golden, error) {
	var out []workspace.Golden

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListUnsettledGoldens(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list unsettled goldens: %w", err)
		}

		for idx := range rows {
			out = append(out, goldenFrom(rows[idx]))
		}

		return nil
	})

	return out, err
}

// GoldenCopies is where one golden is published.
func (a *Allocator) GoldenCopies(ctx context.Context, id string) (map[string]workspace.CopyState, error) {
	out := map[string]workspace.CopyState{}

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListGoldenCopies(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: list golden %s's copies: %w", id, err)
		}

		for _, r := range rows {
			out[r.Node] = workspace.CopyState(r.State)
		}

		return nil
	})

	return out, err
}

// GoldenBuilders is every golden builder this deployment's ledger still names: the
// reclaim sweep's permission is that a family's builder is not among them.
func (a *Allocator) GoldenBuilders(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListGoldenBuilders(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the golden builders the ledger names: %w", err)
		}

		for _, b := range rows {
			out[b] = true
		}

		return nil
	})

	return out, err
}

// RecordNodeFingerprint records a host's fingerprint for an image, as of the
// registration it was asked under.
func (a *Allocator) RecordNodeFingerprint(ctx context.Context, node string, nodeEpoch int64, image, fingerprint string) error {
	if fingerprint == "" {
		return fmt.Errorf("%w: an empty fingerprint is no fingerprint", ErrEvidenceRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).UpsertNodeFingerprint(ctx, ledgerdb.UpsertNodeFingerprintParams{
			Node: node, Image: image, Fingerprint: fingerprint, NodeEpoch: nodeEpoch, ObservedAt: ts(a.now()),
		})
	})
}

// NodeFingerprints is each host's fingerprint for an image, asked under its current
// registration.
func (a *Allocator) NodeFingerprints(ctx context.Context, image string) (map[string]string, error) {
	out := map[string]string{}

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListNodeFingerprintsFor(ctx, image)
		if err != nil {
			return fmt.Errorf("alloc: read fingerprints for %s: %w", image, err)
		}

		for _, r := range rows {
			out[r.Node] = r.Fingerprint
		}

		return nil
	})

	return out, err
}

// GoldenHost is a host a tier could be placed on now, and what it is to one golden under its current registration.
type GoldenHost struct {
	Name string
	// Store is the store its registration names, "" for none, and Wire what its process speaks.
	Store  string
	Wire   int
	Builds bool
	// Fits is whether it is large enough for one of the tier's runners: no lease is placed on one that is not.
	Fits bool
	// Cold is whether it said it can start no runner from a snapshot (#2498): it restores no golden of the tier's.
	Cold bool
	// Copy is its copy of the golden, "" where it was never given one.
	Copy workspace.CopyState
	// Fingerprint is its fingerprint for the golden, "" where none is recorded under this registration.
	Fingerprint string
}

// GoldenHoldersOff is what the ledger proves of the hosts holding a present copy of a golden that its tier cannot be
// placed on now (#2426).
type GoldenHoldersOff struct {
	// Away is whether one may be placed again as the tier is configured: one restarting, offline, draining, or not
	// yet saying it holds the tier's image.
	Away bool
	// Gone is whether one never will be: decommissioned, of a name, site or provider the tier no longer takes, or
	// saying it starts every runner cold (#2498).
	Gone bool
}

// GoldenHosts is golden id as it is now, and every host eligible for tier t, by the rule its leases are placed by, as
// each is to it: one snapshot of the ledger, so that no host's wire or store is one registration's and its fingerprint
// another's (#2397). With it, what became of the golden's holders that are not eligible (#2426).
func (a *Allocator) GoldenHosts(ctx context.Context, t config.Tier, id string) (workspace.Golden, []GoldenHost,
	GoldenHoldersOff, error,
) {
	var (
		g   workspace.Golden
		out []GoldenHost
		off GoldenHoldersOff
	)

	err := a.db.ViewSnapshot(ctx, func(tx querier) error {
		var err error

		if g, err = readGoldenTx(ctx, state.ReadQueries(tx), id); err != nil {
			return err
		}

		eligible, err := a.eligibleNodes(ctx, tx, t)
		if err != nil {
			return err
		}

		q := state.ReadQueries(tx)

		nodes, err := q.ListWorkspaceNodes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the hosts that run workspaces: %w", err)
		}

		copies, err := q.ListGoldenCopies(ctx, g.ID)
		if err != nil {
			return fmt.Errorf("alloc: list golden %s's copies: %w", g.ID, err)
		}

		fingerprints, err := q.ListNodeFingerprintsFor(ctx, g.FingerprintKey())
		if err != nil {
			return fmt.Errorf("alloc: read fingerprints for golden %s: %w", g.ID, err)
		}

		for _, n := range eligible {
			host := GoldenHost{Name: n.name, Wire: n.wire, Fits: n.holdsOne(t)}

			for i := range nodes {
				if nodes[i].Name == n.name {
					host.Store, host.Builds = nodes[i].GoldenStore, nodes[i].BuildsGoldens == 1
					host.Cold = nodes[i].ColdRunners == 1
				}
			}

			for i := range copies {
				if copies[i].Node == n.name {
					host.Copy = workspace.CopyState(copies[i].State)
				}
			}

			for i := range fingerprints {
				if fingerprints[i].Node == n.name {
					host.Fingerprint = fingerprints[i].Fingerprint
				}
			}

			out = append(out, host)
		}

		off, err = holdersOff(ctx, q, t, eligible, copies)

		return err
	})

	return g, out, off, err
}

// holdersOff is what became of the hosts of copies that hold one and are not among eligible.
func holdersOff(ctx context.Context, q state.ReadOps, t config.Tier, eligible []nodeRow, copies []ledgerdb.GoldenCopy,
) (GoldenHoldersOff, error) {
	var (
		off     GoldenHoldersOff
		holders []string
	)

	for i := range copies {
		if workspace.CopyState(copies[i].State) == workspace.CopyPresent &&
			!slices.ContainsFunc(eligible, func(n nodeRow) bool { return n.name == copies[i].Node }) {
			holders = append(holders, copies[i].Node)
		}
	}

	if len(holders) == 0 {
		return off, nil
	}

	// EVERY HOST STILL EXPECTED, offline ones included, a decommissioned one not.
	expected, err := q.ListFleetHosts(ctx)
	if err != nil {
		return off, fmt.Errorf("alloc: list the fleet's hosts: %w", err)
	}

	for _, name := range holders {
		i := slices.IndexFunc(expected, func(h ledgerdb.ListFleetHostsRow) bool { return h.Name == name })

		if i >= 0 && expected[i].ColdRunners == 0 && (t.Node == "" || t.Node == name) && t.AllowsSite(expected[i].Site) &&
			t.AcceptsProvider(config.ProviderKind(expected[i].Provider)) {
			off.Away = true
		} else {
			off.Gone = true
		}
	}

	return off, nil
}

// RunnerGoldenOf says whether g is t's own runner golden: its image, its shape and its root's size
// (#1895) as the configuration says now. A golden of another is never restored for it, and is retired
// once one of the tier's is published.
func RunnerGoldenOf(t *config.Tier, g *workspace.Golden) bool {
	return g.Kind == workspace.GoldenRunner && g.Scope == workspace.RunnerScope(t.Label) &&
		g.Image == t.ImageFor(config.ProviderFirecracker) && g.VCPU == t.VCPU && g.Memory == t.Memory &&
		g.RootDisk == t.Disk
}

// RunnerGoldenHosts is the hosts a lease of runner golden g's tier could be placed on, by name, large enough for one:
// those that could yet be given a copy of it (#2397). None where g is not a tier's own as this configuration holds it,
// though still published until its replacement is: no host is copied it any more, and one may no longer hold its image.
func (a *Allocator) RunnerGoldenHosts(ctx context.Context, g workspace.Golden) (map[string]bool, error) {
	out := map[string]bool{}

	for label := range a.tiers {
		t := a.tiers[label]
		if !t.Forks() || !RunnerGoldenOf(&t, &g) {
			continue
		}

		err := a.db.View(ctx, func(tx querier) error {
			eligible, err := a.restoringNodes(ctx, tx, t)
			for _, n := range eligible {
				if n.holdsOne(t) {
					out[n.name] = true
				}
			}

			return err
		})
		if err != nil {
			return nil, err
		}
	}

	return out, nil
}

// WorkspaceNode is what a host's registration said it can do with workspaces.
type WorkspaceNode struct {
	Name     string
	Provider config.ProviderKind
	Runs     bool
	Builds   bool
	Store    string
	Wire     int
	// Browsers is whether it runs an application's browser sessions (#1022), which a
	// host may without running workspaces: a session takes no checkout.
	Browsers bool
	// ColdRunners is whether it can start no runner from a snapshot (#2498).
	ColdRunners bool
}

// WorkspaceNodes is every placeable host and its workspace capability.
func (a *Allocator) WorkspaceNodes(ctx context.Context) ([]WorkspaceNode, error) {
	var out []WorkspaceNode

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListWorkspaceNodes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the hosts that run workspaces: %w", err)
		}

		for i := range rows {
			r := &rows[i]
			out = append(out, WorkspaceNode{
				Name: r.Name, Provider: config.ProviderKind(r.Provider), Runs: r.RunsWorkspaces == 1,
				Browsers: r.RunsBrowsers == 1, ColdRunners: r.ColdRunners == 1,
				Builds: r.BuildsGoldens == 1, Store: r.GoldenStore, Wire: int(r.WireVersion),
			})
		}

		return nil
	})

	return out, err
}

func readGoldenTx(ctx context.Context, q state.ReadOps, id string) (workspace.Golden, error) {
	row, err := q.ReadGolden(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.Golden{}, fmt.Errorf("%w: %s", ErrGoldenNotFound, id)
	}

	if err != nil {
		return workspace.Golden{}, fmt.Errorf("alloc: read golden %s: %w", id, err)
	}

	return goldenFrom(row), nil
}

// RecordGoldenChrome records what a browser golden's builder said of Chrome's directory (#1109),
// as its node said it: only on a browser golden, only a word of the closed set, and only over
// nothing said, so a word once recorded is never changed. It answers whether it was written.
func (a *Allocator) RecordGoldenChrome(ctx context.Context, id string, chrome workspace.GoldenChrome) (bool, error) {
	if chrome != workspace.GoldenChromeVerified && chrome != workspace.GoldenChromeUnverified {
		return false, nil
	}

	var recorded bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		n, err := state.WriteQueries(tx).RecordGoldenChrome(ctx, ledgerdb.RecordGoldenChromeParams{
			Chrome: string(chrome), ID: id,
		})
		if err != nil {
			return fmt.Errorf("alloc: record what golden %s's builder said of Chrome: %w", id, err)
		}

		recorded = n == 1

		return nil
	})

	return recorded, err
}

// RecordGoldenRevision records the barrier revision every fork of golden id proves, as a node
// said it (#1321), over could-not-tell alone: a revision once recorded is never changed, and a
// zero records nothing. It answers whether it was recorded now; a golden that already holds a
// revision, or none at all, is no error.
func (a *Allocator) RecordGoldenRevision(ctx context.Context, id string, revision int) (bool, error) {
	if revision <= 0 {
		return false, nil
	}

	var recorded bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		n, err := state.WriteQueries(tx).RecordGoldenRevision(ctx, ledgerdb.RecordGoldenRevisionParams{
			BarrierRevision: int64(revision), ID: id,
		})
		if err != nil {
			return fmt.Errorf("alloc: record golden %s's revision: %w", id, err)
		}

		recorded = n == 1

		return nil
	})

	return recorded, err
}

// goldenFrom is a golden's row as billet reads it. A record of its components that does not
// read is that golden's could-not-tell, carried on it for the one start and display that
// read it, never an error of every read of the golden: its lifecycle, the lists every other
// golden is judged in and its builder's release read nothing of it.
func goldenFrom(r ledgerdb.Golden) workspace.Golden {
	// NULL IS A GOLDEN THAT RECORDS NONE, which adds no agent's hosts.
	var components workspace.GoldenComponents

	if r.Components.Valid {
		list, err := decodeComponents(r.Components.String)
		if err != nil {
			components = workspace.UnreadableComponents(fmt.Errorf("golden %s: %w", r.ID, err))
		} else {
			components = workspace.RecordedComponents(list)
		}
	}

	return workspace.Golden{
		ID: r.ID, Kind: workspace.GoldenKind(r.Kind), Scope: r.Scope, RepositoryID: r.RepositoryID, Image: r.Image, VCPU: int(r.Vcpu),
		Memory:   config.ByteSize(r.Memory),
		Provider: config.ProviderKind(r.Provider), BuilderCompute: r.BuilderCompute, Node: r.Node,
		StoreID: r.StoreID, Snapshot: r.Snapshot, State: workspace.GoldenState(r.State), Shared: r.Shared == 1,
		RequestedBy: r.RequestedBy, CreatedAt: r.CreatedAt, PublishedAt: r.PublishedAt,
		RetiredAt: r.RetiredAt, RemovedAt: r.RemovedAt, Detail: r.Detail, Network: r.Network,
		Application: r.Application, ApplicationCommit: r.ApplicationCommit, ApplicationDigest: r.ApplicationDigest,
		Rebuild: r.Rebuild, Sizes: r.Sizes, Components: components, BarrierRevision: int(r.BarrierRevision),
		Chrome:   workspace.GoldenChrome(r.Chrome),
		Passkeys: workspace.GoldenPasskeys(r.Passkeys), PasskeysProduct: r.PasskeysProduct,
		PasskeysRound: r.PasskeysRound,
		RootDisk:      config.ByteSize(r.RootBytes),
		DiskBytes:     r.DiskBytes,
		// WHAT ITS BUILD RESERVED, AND WHETHER ITS NODE HOLDS IT TO IT (#516 stage 4c).
		ReservedBytes: r.ReservedBytes, RootHeld: r.RootHeld == 1, RefusedRootBytes: r.RefusedRootBytes,
		RefusedReason: r.RefusedReason,
		Evidence: workspace.GoldenEvidence{
			Deployment: r.Deployment, Builder: r.BuilderCompute, Scope: r.Scope, Disk: r.Disk,
			Fingerprint: r.Fingerprint, Record: r.RecordDigest, State: r.StateDigest, Memory: r.MemoryDigest,
		},
	}
}

// encodeComponents is a golden's components as the ledger records them: NULL for nil, and
// otherwise their names sorted and once each, an unknown name refused.
func encodeComponents(components *[]config.ImageComponent) (sql.NullString, error) {
	if components == nil {
		return sql.NullString{}, nil
	}

	names := make([]string, 0, len(*components))

	for _, c := range *components {
		if !config.IsImageComponent(string(c)) {
			return sql.NullString{}, fmt.Errorf("%w: the golden's components name %q, which this billet does not "+
				"know", ErrEvidenceRefused, c)
		}

		if !slices.Contains(names, string(c)) {
			names = append(names, string(c))
		}
	}

	slices.Sort(names)

	raw, err := json.Marshal(names)
	if err != nil {
		return sql.NullString{}, fmt.Errorf("alloc: encode a golden's components: %w", err)
	}

	return sql.NullString{String: string(raw), Valid: true}, nil
}

// decodeComponents reads a value encodeComponents wrote, or refuses one that is not a JSON
// list of names: JSON's null, as the list or as an element, and anything outside a name's
// grammar among them, never read as none, as an empty list or as a list read past what it
// could not.
func decodeComponents(raw string) ([]config.ImageComponent, error) {
	unread := errors.New("its record of the components it carries does not read")

	var names []*string
	if err := json.Unmarshal([]byte(raw), &names); err != nil || names == nil {
		return nil, unread
	}

	out := make([]config.ImageComponent, 0, len(names))
	for _, n := range names {
		if n == nil || !componentName.MatchString(*n) {
			return nil, unread
		}

		out = append(out, config.ImageComponent(*n))
	}

	return out, nil
}

// componentName is the grammar of a component's name, as a generation's record holds it: a
// name a newer billet knows and this one does not still reads, and adds nothing.
var componentName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
