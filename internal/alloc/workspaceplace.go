package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// WorkspacesWireVersion is the oldest wire a node runs workspaces and golden builds
// on, mirrored from nodeapi.VersionWorkspaces as CacheAuthorityWireVersion is,
// because nodeapi imports this package. A test holds the two equal.
const WorkspacesWireVersion = 52

// WorkspaceWireVersion is the oldest wire a workspace's VMM is placed on, forked, suspended
// and resumed: the first whose node refuses every workspace, whatever its level, the
// networks its host is on and the operator's deny list, and applies a full one's every
// public destination (nodeapi.VersionWorkspacePublic, #1320, mirrored for the same reason
// and held equal by the same test), above the first that hands its repository token to the
// guest's root receiver, never its metadata (79, #1191), the first that takes the
// workspace's secrets (67, #1008), the first that takes its repository token, at its start
// and renewed (65), the first that never answers a start refused for its store as one that
// started nothing (64), claims its checkout only in the store it names (62), holds a fork's
// network (61), proves it (59) and carries its network (58). An older node would start a
// workspace that reaches its host's LAN where the LAN's addresses are public, drop its deny
// list, or start a full one reaching nothing; one whose token would reach its guest's
// metadata, or that could never be given its secrets or a token, fail a create whose
// checkout an earlier attempt attached, claim a checkout in a store the ledger does not
// name, let a fork reach the network before its proof, or release it unproved. A golden
// build boots, and is placed from WorkspacesWireVersion.
const WorkspaceWireVersion = 84

// WorkspaceRecoveryWireVersion is the oldest wire a node may register at on a host
// holding a workspace's VMM: the first that recovers one as the ledger says, its
// checkout in the store it names, its fork's network held until its proof, and a start
// refused for its store never answered as one that started nothing
// (nodeapi.VersionStartOnStore, mirrored and held equal by the same test). It is below
// WorkspaceWireVersion on purpose: a node below the token's receiver's wire recovers a
// running workspace correctly, and refusing it would stop every such node a server-first
// upgrade meets. What it cannot do until it is upgraded is take a token: a workspace
// running there goes without its renewal, so it has none once its token's hour is out,
// and a start of one there, never sent or with its answer lost, waits.
const WorkspaceRecoveryWireVersion = 64

// BrowserWireVersion is the oldest wire a browser session's VMM is placed on, and a node
// may register at on a host holding one: the first that runs a browser session and
// recovers its VMM as one (nodeapi.VersionBrowserSessions, mirrored and held equal by
// the same test). An older node would refuse its launch, never answering whether it
// started, and could neither dial its CDP nor tell its VMM from a workspace's.
const BrowserWireVersion = 66

// ContextWireVersion is the oldest wire a browser session started from a context is
// placed on (nodeapi.VersionBrowserContexts, mirrored and held equal by the same test):
// an older node is never sent the profile its start restores, nor the save its release
// asks, so its session would start fresh and its context would never be kept (#1023).
const ContextWireVersion = 68

// BrowserPublicWireVersion is the oldest wire any new browser session is placed on
// (nodeapi.VersionBrowserPublic, #1469, mirrored and held equal by the same test): an
// older node refuses a start naming its network, and would run one said open refused
// only what the host's rules around every workspace refuse, never the operator's deny
// list. It is above ContextWireVersion, so a context's session is held to it too.
const BrowserPublicWireVersion = 90

// KeepAliveWireVersion is the oldest wire a context's keep-alive session is placed on
// (nodeapi.VersionBrowserProbe, mirrored and held equal by the same test): an older node
// is never sent the probe the session is for, so its run could only end unknown (#1032).
const KeepAliveWireVersion = 91

// BrowserHostsWireVersion is the oldest wire a browser session held to a list of allowed hosts is
// placed on (nodeapi.VersionBrowserHosts, #1031, mirrored and held equal by the same test): an
// older node is never sent the list, and a session with one never runs reaching more.
const BrowserHostsWireVersion = 95

// GoldenFingerprintWireVersion is the oldest wire a host is asked its fingerprint for a golden that
// names its image by alias (nodeapi.VersionGoldenFingerprint, mirrored and held equal by the same
// test): the workspace controller asks one below it only for a golden pinned to a generation, so a
// listed session waits for a host's fingerprint only where it will be asked (#2279).
const GoldenFingerprintWireVersion = 105

// ApplicationGoldenWireVersion is the oldest wire a golden build that declares an
// application is placed on (nodeapi.VersionApplicationStarts, #518, mirrored and held equal
// by the same test): an older node would build the image alone, or take the claim of a
// guest that starts no stack in its workspaces, and a golden recording an application must
// never be either.
const ApplicationGoldenWireVersion = 86

// TaskWireVersion is the oldest wire a workspace whose create records a task is placed on
// (nodeapi.VersionScheduledRuns, #519, #1321, mirrored and held equal by the same test): only
// a launch from it carries a prompt, so one on an older node would be held and never asked.
const TaskWireVersion = 94

// RegistriesGoldenWireVersion is the oldest wire a golden build whose declaration names
// build.registries is placed on (nodeapi.VersionBuildRegistries, #1513, mirrored and held
// equal by the same test): an older node refuses the declaration unread, so its build would
// only ever fail there.
const RegistriesGoldenWireVersion = 88

// RefusedGoldenWireVersion is the oldest wire every golden build that declares an application
// is placed on (nodeapi.VersionBuildRefusal, #1454, mirrored and held equal by the same test): an
// older node would build it on its list alone, reaching its host's networks and what the operator
// denies, so its plane would only ever fail it there.
const RefusedGoldenWireVersion = 111

// LevelGoldenWireVersion is the oldest wire a golden build whose declaration names its build's
// own level or package managers' hosts is placed on (nodeapi.VersionBuildLevel, #1454, mirrored
// and held equal by the same test): an older node refuses the declaration unread, so its build
// would only ever fail there.
const LevelGoldenWireVersion = 112

// RootBytesGoldenWireVersion is the oldest wire a repository's or the base golden is built on under a
// storage limit (nodeapi.VersionRootBytes, #516, mirrored and held equal by the same test): an older
// node's capture says no size of its disk, so it would publish a golden every create from which the
// limit refuses, and a rebuild would retire the measured golden it replaced for it.
const RootBytesGoldenWireVersion = 134

// RunnerGoldenWireVersion is the oldest wire a runner golden's build is placed on (nodeapi.VersionRunnerGolden,
// mirrored and held equal by the same test): an older node restores none (#2397), so one it built could be left with
// no host its tier starts from it on.
const RunnerGoldenWireVersion = 114

// DiskGoldenWireVersion is the oldest wire a golden build naming its root's size is placed on
// (nodeapi.VersionGoldenDisk, #1895, mirrored and held equal by the same test): an older node
// would build it at the image's own size.
const DiskGoldenWireVersion = 117

// BaseWorkspaceWireVersion is the oldest node wire a workspace created from the deployment's
// base golden is placed on (#1588): its launch asks its guest to run its repository's setup,
// which an older host would drop unread. It is nodeapi.VersionWorkspaceSetup, which this
// package cannot import.
const BaseWorkspaceWireVersion = 98

// SuspendsWireVersion is the oldest wire a registration says it suspends at
// (nodeapi.VersionSealedSuspends, mirrored for the same reason and held equal by the same
// test): a claim from a pairing below it, or from a node that runs no workspace, is
// recorded as suspending nothing, so no suspend is placed where its generation would be
// written in the clear (#514).
const SuspendsWireVersion = 83

// SuspendHoldersWireVersion is the oldest wire a suspend asking to end the holders of its home is
// placed and sent at (nodeapi.VersionSuspendHolders, mirrored and held equal by the wire's tests,
// #514 (d)): a node below it would suspend without ending them, and be refused for them.
const SuspendHoldersWireVersion = 100

// SaidSuspendsWireVersion is the oldest wire at which a node's saying it suspends meant it
// forks too (nodeapi.VersionWorkspaceSuspends, mirrored and held equal by the wire's
// tests): below the sealed wire such a node suspends nothing, and still forks.
const SaidSuspendsWireVersion = 60

// forksWorkspaces is whether reg's node forks a workspace: it runs workspaces and says it
// suspends one at the wire that meant forking too, or forks one at the forking wire (a
// backend that suspends forks too).
func forksWorkspaces(reg NodeRegistration) bool {
	return reg.RunsWorkspaces && (((reg.SuspendsWorkspaces || reg.SaidSuspends) &&
		reg.WireVersion >= SaidSuspendsWireVersion) || (reg.ForksWorkspaces && reg.WireVersion >= ForksWireVersion))
}

// OwnAddressWireVersion is the oldest wire a registration says at whether its node refuses its
// own public address to every workspace (nodeapi.VersionOwnAddress, #1437, mirrored and held
// equal by the wire's tests): below it the answer is recorded unknown, and a deployment that
// requires one places such a node no workspace.
const OwnAddressWireVersion = 85

// ForksWireVersion is the oldest wire a registration says it forks at apart from
// suspending (nodeapi.VersionWorkspaceForks, mirrored and held equal by the wire's tests).
const ForksWireVersion = 72

// workspaceCaps is what a host's registration said it can do with workspaces.
type workspaceCaps struct {
	runs     bool
	builds   bool
	store    string
	suspends bool
	forks    bool
	browsers bool
	// ownAddress is what its registration said about refusing its own public address
	// (#1437), "" unknown.
	ownAddress string
	// coldRunners is its registration saying it can start no runner from a snapshot (#2498).
	coldRunners bool
	wire        int64
}

// ownAddressAdmits says whether c's host may be placed a workspace, a browser session or a
// golden build under the deployment's requirement: any host when nothing is required, and
// otherwise only one that said yes.
func (a *Allocator) ownAddressAdmits(c workspaceCaps) bool {
	return !a.requireOwnAddress || c.ownAddress == OwnAddressYes
}

// guestAdmits says whether c's host may be placed a routed guest, a workspace's VMM or a
// browser session's: never one that said it learns its own public address and has learned none
// yet, which refuses every one it is asked to start (#1511), whatever is required; and
// otherwise as ownAddressAdmits says. A golden build runs on the bridge and is held only to the
// requirement.
func (a *Allocator) guestAdmits(c workspaceCaps) bool {
	return c.ownAddress != OwnAddressCouldNotTell && a.ownAddressAdmits(c)
}

// guestWords is what a refused routed placement says of its host's own address.
func (a *Allocator) guestWords() string {
	if a.requireOwnAddress {
		return a.ownAddressWords()
	}

	return " that is not still learning its own public address (node.egress.own_address)"
}

// WorkspaceHostOwnAddresses is what each host in contact that runs workspaces or browser
// sessions or builds goldens said, at its newest registration, about refusing its own public
// address to every workspace (#1437, #1511): OwnAddressYes, OwnAddressNo,
// OwnAddressCouldNotTell, or "" for one too old to say. What `billet status` reports.
func (a *Allocator) WorkspaceHostOwnAddresses(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}

	err := a.db.View(ctx, func(q querier) error {
		caps, err := readWorkspaceCaps(ctx, q)
		if err != nil {
			return err
		}

		for name, c := range caps {
			if c.runs || c.browsers || c.builds {
				out[name] = c.ownAddress
			}
		}

		return nil
	})

	return out, err
}

// ownAddressWords is what a refused placement says of the requirement: nothing when there is
// none.
func (a *Allocator) ownAddressWords() string {
	if !a.requireOwnAddress {
		return ""
	}

	return " that said it refuses its own public address (server.workspaces.network.egress.require_own_address)"
}

// readWorkspaceCaps reads every placeable host's workspace capability.
func readWorkspaceCaps(ctx context.Context, tx querier) (map[string]workspaceCaps, error) {
	rows, err := state.ReadQueries(tx).ListWorkspaceNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("alloc: list the hosts that run workspaces: %w", err)
	}

	out := make(map[string]workspaceCaps, len(rows))
	for i := range rows {
		row := &rows[i]
		out[row.Name] = workspaceCaps{
			runs: row.RunsWorkspaces == 1, builds: row.BuildsGoldens == 1, store: row.GoldenStore,
			suspends: row.SuspendsWorkspaces == 1, forks: row.ForksWorkspaces == 1, browsers: row.RunsBrowsers == 1,
			ownAddress: row.OwnAddress, wire: row.WireVersion, coldRunners: row.ColdRunners == 1,
		}
	}

	return out, nil
}

// readCordonedSuspendCaps is what each host out of placement for an operator's cordon
// alone said it can do with workspaces (#1673), read in the caller's transaction. Only
// a suspend reads it: it ends a compute, which is what the cordon waits for.
func readCordonedSuspendCaps(ctx context.Context, tx querier) (map[string]workspaceCaps, error) {
	rows, err := state.ReadQueries(tx).ListCordonedWorkspaceNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("alloc: list the cordoned hosts that run workspaces: %w", err)
	}

	out := make(map[string]workspaceCaps, len(rows))
	for i := range rows {
		row := &rows[i]
		out[row.Name] = workspaceCaps{runs: row.RunsWorkspaces == 1, suspends: row.SuspendsWorkspaces == 1,
			wire: row.WireVersion}
	}

	return out, nil
}

// suspensionSealable refuses a suspend on a deployment with no sealing key (#514): its
// generation is sealed under a key wrapped under one, and nothing is written in the clear,
// so a suspend recorded without one could never be carried out. Read in the caller's
// transaction; a sealing key once made is never without a current one.
func suspensionSealable(ctx context.Context, tx querier) error {
	_, err := state.ReadQueries(tx).CurrentSealingKey(ctx)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: %w: this deployment has no sealing key to seal a suspension under; make one with "+
			"billet sealing key init", ErrWorkspaceRefused, ErrNoSealingKey)
	case err != nil:
		return fmt.Errorf("alloc: read the current sealing key: %w", err)
	}

	return nil
}

// hostSuspends refuses unless node is a host in contact that said it suspends a
// workspace (#1070), read in the caller's transaction: a host that did not, or that
// cannot be read, is never given a suspend, which would leave a generation nothing can
// discard. floor is the wire what is asked needs: a suspend, the one a workspace resumes
// at, since a generation is pinned to the host that made it.
//
// A HOST CORDONED, AND OUT FOR NOTHING ELSE, IS ASKED TOO (#1673): a suspend ends a compute
// on the host its operator is draining, and refusing it would leave the owner only a
// removal. Its suspension stays there, which only that host resumes, and the drain names it.
func hostSuspends(ctx context.Context, tx querier, node, what string, floor int64) error {
	err := hostDoes(ctx, tx, node, what, floor, func(c workspaceCaps) bool { return c.suspends })
	if err == nil || errors.Is(err, ErrHostCannot) {
		return err
	}

	cordoned, rerr := readCordonedSuspendCaps(ctx, tx)
	if rerr != nil {
		return rerr
	}

	if _, ok := cordoned[node]; !ok {
		return err
	}

	return judgeHost(cordoned, node, what, floor, func(c workspaceCaps) bool { return c.suspends })
}

// hostForks refuses unless node is a host in contact that said it takes views of a
// workspace and forks one (#1150), read in the caller's transaction: a host that did not
// is never given a view, which would leave one nothing can release. floor is the one that
// recovers the source's VMM, since the view starts nothing and the fork's own VMM is
// placed at the workspace's wire wherever it goes.
//
// A HOST CORDONED IS REFUSED AS ONE, never as one out of contact: a view adds to the host
// its operator is draining, until `billet resume --node` (#1673).
func hostForks(ctx context.Context, tx querier, node, what string, floor int64) error {
	err := hostDoes(ctx, tx, node, what, floor, func(c workspaceCaps) bool { return c.forks })
	if err == nil || errors.Is(err, ErrHostCannot) {
		return err
	}

	cordoned, rerr := readCordonedSuspendCaps(ctx, tx)
	if rerr != nil {
		return rerr
	}

	if _, ok := cordoned[node]; ok {
		return fmt.Errorf("%w: host %s is cordoned by its operator, so nothing is added to it until `billet "+
			"resume --node %s`, and a fork's view of its checkout would be", ErrWorkspaceRefused, node, node)
	}

	return err
}

// hostDoes refuses unless node is a host in contact whose capability can says it does
// what is asked, at floor or above.
func hostDoes(ctx context.Context, tx querier, node, what string, floor int64, can func(workspaceCaps) bool) error {
	caps, err := readWorkspaceCaps(ctx, tx)
	if err != nil {
		return err
	}

	return judgeHost(caps, node, what, floor, can)
}

// judgeHost is hostDoes's judgement of node among caps, the hosts it may be asked of.
func judgeHost(caps map[string]workspaceCaps, node, what string, floor int64, can func(workspaceCaps) bool) error {
	// A HOST NOT IN CONTACT, OR DRAINED, CANNOT SAY NOW: refused, never ErrHostCannot, which
	// only a host in contact that said it does not earns.
	c, ok := caps[node]

	switch {
	case !ok:
		return fmt.Errorf("%w: host %s is not in contact to say whether it can %s", ErrWorkspaceRefused, node, what)
	case !can(c):
		return fmt.Errorf("%w: %w: host %s said it does not %s", ErrWorkspaceRefused, ErrHostCannot, node, what)
	case c.wire < floor:
		// AND ONLY AT THE WIRE WHAT IS ASKED NEEDS: one below would hold a suspension
		// nothing can resume.
		return fmt.Errorf("%w: %w: host %s speaks wire %d, below the %d it needs, so it is not asked to %s",
			ErrWorkspaceRefused, ErrHostCannot, node, c.wire, floor, what)
	}

	return nil
}

// workspaceShape is the synthetic tier a workspace compute is placed as: its shape,
// on a Linux guest, charged to no tier.
func workspaceShape(vcpu int, memory config.ByteSize) config.Tier {
	return config.Tier{Label: "", VCPU: vcpu, Memory: memory, GuestOS: config.GuestLinux}
}

// placeWorkspaceCompute chooses the host a workspace or golden-build compute is
// charged to, inside the caller's transaction, through the same fleet measurement,
// floors and deployment ceiling a tier's escrow spends.
//
// THE SAME MACHINES, MEASURED THE SAME WAY. A workspace is charged to its host's
// room exactly as a lease is (the capacity queries read both), so it is placed by
// the placer that measures that room: a tier's escrow and a workspace cannot each
// find the same free slot. Every tier's unmet floor is held back first, because a
// workspace bought from a floor's room breaks a promise a tier was made.
//
// keep says which hosts may run it; nothing else narrows a candidate but its room.
func (a *Allocator) placeWorkspaceCompute(
	ctx context.Context, tx querier, vcpu int, memory config.ByteSize,
	keep func(n nodeRow, caps workspaceCaps) bool,
) (string, string, placementCost, bool, error) {
	return a.placeWorkspaceComputePreferring(ctx, tx, vcpu, memory, keep, nil)
}

// placeWorkspaceComputePreferring is placeWorkspaceCompute, a host prefer names chosen before any
// other with room, by the placer's own rule within each (#1565). A PREFERENCE CHOOSES A HOST AND
// DECIDES NOTHING ELSE: what keep admits, a host's room, its floors and the deployment's ceiling
// are the same, so a session placed with one is placed wherever it would be without it, or there.
func (a *Allocator) placeWorkspaceComputePreferring(
	ctx context.Context, tx querier, vcpu int, memory config.ByteSize,
	keep func(n nodeRow, caps workspaceCaps) bool, prefer func(node string) bool,
) (string, string, placementCost, bool, error) {
	wp, err := a.workspacePlacer(ctx, tx, vcpu, memory, keep)
	if err != nil {
		return "", "", placementCost{}, false, err
	}

	if prefer != nil {
		for _, n := range wp.p.order {
			if !prefer(n.name) {
				wp.p.rank[n.name] = 1
			}
		}
	}

	target, cost, ok := wp.p.next(wp.shape)
	if !ok {
		return "", "", placementCost{}, false, nil
	}

	return target, wp.p.siteOf(target), cost, true, nil
}

// preparedPlacement is the placer a workspace compute of one shape is placed by, its fleet
// measured once, over the hosts keep admitted: what a placement spends, and what a judgement
// of one host's room (roomOn) reads without spending it.
type preparedPlacement struct {
	p     *placer
	shape config.Tier
	caps  map[string]workspaceCaps
	// rows is each host admitted, by name.
	rows map[string]nodeRow
}

// roomOn says whether node is among the hosts admitted and has room for one more of the shape,
// its floors and the deployment's ceiling held back, as a placement would find it.
func (wp *preparedPlacement) roomOn(node string) bool {
	if _, ok := wp.rows[node]; !ok {
		return false
	}

	return wp.p.roomFor(node, wp.shape) > 0
}

// workspacePlacer measures the fleet once and prepares the placer for a workspace compute of
// vcpu and memory over every host that holds workspace computes, at a wire that carries the
// commands, admitting the guest's OS, that keep admits.
func (a *Allocator) workspacePlacer(
	ctx context.Context, tx querier, vcpu int, memory config.ByteSize,
	keep func(n nodeRow, caps workspaceCaps) bool,
) (*preparedPlacement, error) {
	if vcpu <= 0 || memory <= 0 {
		return nil, fmt.Errorf("alloc: a workspace compute of %d vCPU and %s "+
			"cannot be placed; both must be positive", vcpu, memory)
	}

	free, err := a.fleetResources(ctx, tx)
	if err != nil {
		return nil, err
	}

	floors, err := a.reserveFloors(ctx, tx, "", free, placementCost{})
	if err != nil {
		return nil, err
	}

	caps, err := readWorkspaceCaps(ctx, tx)
	if err != nil {
		return nil, err
	}

	shape := workspaceShape(vcpu, memory)

	p := &placer{
		freeVCPU:   free.vcpu,
		freeMemory: free.memory,
		freeMacOS:  free.macOS,
		cost:       map[string]placementCost{},
		rank:       map[string]int{},
		policy:     a.placement.Or(),
		committed:  Usage{VCPU: free.committedVCPU, Memory: free.committedMemory},
	}

	for _, n := range free.rows {
		c, known := caps[n.name]

		// ONLY A HOST THAT HOLDS WORKSPACE COMPUTES, at a wire that carries the commands, and
		// that the caller's rule admits: a backend that buys a shape per job holds none, and
		// lambda-microvm holds browser sessions against what it declares.
		if !known || n.wire < WorkspacesWireVersion || !n.provider.HoldsWorkspaceComputes() || !keep(n, c) {
			continue
		}

		if !a.allowsGuestOS(n.name, shape.GuestOS) {
			continue
		}

		p.order = append(p.order, n)
		p.cost[n.name] = placementCost{vcpu: vcpu, memory: memory}
		p.rank[n.name] = 0
	}

	if p.policy == config.PlacementTightest {
		p.sizes = make(map[string]nodeRow, len(p.order))
		for _, n := range p.order {
			p.sizes[n.name] = n
		}
	}

	p.deploymentVCPU = max(a.limits.MaxVCPU-p.committed.VCPU-floors.vcpu, 0)
	p.deploymentMemory = max(a.limits.MaxMemory-p.committed.Memory-floors.memory, 0)

	rows := make(map[string]nodeRow, len(p.order))
	for _, n := range p.order {
		rows[n.name] = n
	}

	return &preparedPlacement{p: p, shape: shape, caps: caps, rows: rows}, nil
}
