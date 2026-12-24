package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/workspace"
)

const (
	// heldAskBound bounds one golden_held: a poll waiting in the queue of a node busy with
	// another build's capture, or of one that stopped polling, costs a pass this long and
	// never the pass, whose renewals of running workspaces' tokens wait behind it. Above
	// what a node spends on one: its push's 4 s and its hold's 30 s (two asks of the claim,
	// each a 5 s dial and the hold's 10 s exchange), each counting its wait for the lease.
	heldAskBound = 35 * time.Second
	// buildMintsMax bounds the tokens this process mints for one build, for liveness only: a
	// guest that takes none of them refuses at its hold for its token.
	buildMintsMax = 3
	// buildTokenMargin is how long a build's token must still live to be carried: what a
	// poll may wait in its node's queue and its guest's clone may take after it.
	buildTokenMargin = 20 * time.Minute
	// buildTokenLifeMax is the longest a token GitHub mints may live (github's mint refuses
	// one past it): a token not proved revoked is cleared only once this, and tokenSkew,
	// has passed on the monotonic clock since this process first saw it, whatever either
	// wall clock says of its expiry.
	buildTokenLifeMax = time.Hour + 5*time.Minute
)

// buildTokens is what this process minted for one golden build, by builder compute, and
// which of them GitHub proved ended, by fingerprint (agentauth.TokenFingerprint).
//
// NOT WHAT DECIDES A CAPTURE. The build's node records every token before it is pushed to
// the guest, whichever control plane minted it, and a capture is asked, and taken, only
// clearing every one it records: revoked here with proof, or past its expiry as GitHub gave
// it. What this process forgets, by a restart or a failover, costs a wait, never a token
// live in a golden.
type buildTokens struct {
	minted  []github.RepositoryToken
	revoked map[string]bool
	// heard is the node having answered this process at all, and tokenHeld its word, at
	// its last answer, that the guest holds a token: a process carries none before it has
	// heard, so a restart mints nothing for a guest that already holds one.
	heard, tokenHeld bool
	// seen is when this process first saw each token its node recorded, on a clock that
	// carries its monotonic reading: one not proved revoked is cleared only once it is past
	// its expiry by the wall and buildTokenLifeMax has passed since it was first seen, so a
	// clock stepped forward, before or after, clears nothing early.
	seen map[string]time.Time
}

// applicationOf is a golden's recorded application as the node wire carries it.
func applicationOf(g workspace.Golden) *nodeapi.GoldenApplication {
	return &nodeapi.GoldenApplication{Declaration: g.Application, Commit: g.ApplicationCommit,
		Digest: g.ApplicationDigest, Repository: g.Scope, RepositoryID: g.RepositoryID}
}

// buildTokenDelivery is a build's token as golden_held carries it.
func buildTokenDelivery(tok github.RepositoryToken) nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryGoldenBuildToken, Repository: tok.Repository,
		Token: nodeapi.NewCredential(tok.Bearer()), ExpiresAt: tok.ExpiresAt()}
}

// launchApplicationBuild is the launch of a golden build that brings its application up:
// refused, failing the golden, where nothing mints its token or its host's process could
// not build one.
func (c *Controller) launchApplicationBuild(ctx context.Context, g workspace.Golden, b workspace.Compute) error {
	if c.access == nil {
		return c.failUnlaunched(ctx, g, b,
			"it declares an application, and nothing here mints the token its build clones with")
	}

	// ITS BUILD'S NETWORK WITHIN THE CEILING NOW, as every workspace's is held at each start:
	// a ceiling narrowed since its admission fails the build rather than run it wider.
	spec, err := buildEgressWithin(c.cfg, g)
	if err != nil {
		return c.failUnlaunched(ctx, g, b, err.Error())
	}

	if target, ok := c.wire.WorkspaceTargetOf(b.Node); ok {
		switch {
		case target.Wire < nodeapi.VersionApplicationStarts:
			return c.failUnlaunched(ctx, g, b, fmt.Sprintf("its host's node process "+
				"speaks wire %d, below the %d an application's build needs", target.Wire,
				nodeapi.VersionApplicationStarts))
		case len(spec.Build.Registries) > 0 && target.Wire < nodeapi.VersionBuildRegistries:
			// A NODE BELOW IT WOULD REFUSE THE DECLARATION UNREAD, its registries a field it does
			// not know; this says why.
			return c.failUnlaunched(ctx, g, b, fmt.Sprintf("its declaration names "+
				"build.registries, and its host's node process speaks wire %d, below the %d that reaches them",
				target.Wire, nodeapi.VersionBuildRegistries))
		case target.Wire < nodeapi.VersionBuildRefusal:
			// A NODE BELOW IT READS THE BUILD'S LIST ALONE (#1454): neither its host's networks nor the
			// deny list would be refused it.
			return c.failUnlaunched(ctx, g, b, fmt.Sprintf("its host's node process "+
				"speaks wire %d, below the %d that refuses a build its host's networks and the deny list",
				target.Wire, nodeapi.VersionBuildRefusal))
		case spec.Build.NamesLevel() && target.Wire < nodeapi.VersionBuildLevel:
			// A NODE BELOW IT WOULD REFUSE THE DECLARATION UNREAD (#1454), its build's level a field it
			// does not know.
			return c.failUnlaunched(ctx, g, b, fmt.Sprintf("its declaration names "+
				"build.level or build.package_managers, and its host's node process speaks wire %d, below the %d "+
				"that reads them", target.Wire, nodeapi.VersionBuildLevel))
		}
	}

	// WHAT IT REACHES OF ITS REGISTRIES IS WHAT THIS PLANE CHECKED, carried to its node, which
	// compiles these rather than its own billet's (#1513); and only to a process at the wire
	// that reads them, whichever process the command reaches.
	app := applicationOf(g)

	// AND THE PACKAGE MANAGERS' HOSTS WHERE IT ADDS THEM (#1454), carried as the registries' are; a full
	// build's reach is every public destination, which no list says.
	if (len(spec.Build.Registries) > 0 || spec.Build.PackageManagers) &&
		spec.Build.Level.Effective() != config.EgressFull {
		app.BuildHosts = spec.Build.Hosts()
	}

	// AND WHAT THE OPERATOR DENIES, which its node refuses it beside its host's networks (#1454).
	app.Deny = deniedOf(c.cfg)

	if failed, err := c.buildBelowItsDiskWire(ctx, g, b); failed || err != nil {
		return err
	}

	_, _, err = c.StartAt(ctx, b, nodeapi.CommandGoldenBuild, heldRoot(g, nodeapi.WorkspaceCommand{
		Image: g.Image, VCPU: g.VCPU, Memory: g.Memory, Application: app,
	}), max(app.Wire(), nodeapi.VersionBuildRefusal, c.rootBytesWire(g)))

	return err
}

// applicationWireOf is the oldest wire a command carrying g's application is sent at
// (nodeapi.GoldenApplication.Wire).
func applicationWireOf(g workspace.Golden) int { return applicationOf(g).Wire() }

// buildEgressWithin is a golden's recorded declaration, refused when what its build reaches,
// its build.egress and its build.registries' hosts, the configured workspaces' network does
// not cover now: the rule its admission held it to (workspace.BuildWithin).
func buildEgressWithin(cfg *config.WorkspacesConfig, g workspace.Golden) (goldenspec.Spec, error) {
	spec, err := goldenspec.Decode([]byte(g.Application))
	if err != nil {
		return goldenspec.Spec{}, fmt.Errorf("its recorded application cannot be read: %w", err)
	}

	configured, err := configuredNetworkOf(cfg)
	if err != nil {
		return goldenspec.Spec{}, err
	}

	if err := workspace.BuildWithin(spec.Build.Egress, spec.Build.Registries, spec.Build.Level,
		spec.Build.PackageManagers, configured); err != nil {
		return goldenspec.Spec{}, fmt.Errorf("its build.egress is no longer within server.workspaces.network: %w", err)
	}

	if err := spec.Build.CheckReach(); err != nil {
		return goldenspec.Spec{}, err
	}

	// AND THE NETWORKS EVERY WORKSPACE IS REFUSED, as its admission held it to them: a deny list
	// that grew since then fails the build rather than launch it reaching what was denied.
	if err := buildWithinRefusals(spec.Build.Egress, deniedOf(cfg)); err != nil {
		return goldenspec.Spec{}, fmt.Errorf("its build.egress is no longer within server.workspaces.network: %w", err)
	}

	return spec, nil
}

// errRepositoryMoved is a build's token minted for a repository other than the one its
// golden was admitted for: the name now names another.
var errRepositoryMoved = errors.New("the repository its golden was admitted for is not the one its name names now")

// heldAndCleared carries an application's build from its launch to its capture (#518): its
// guest is asked where it is, handed a token while it holds none, and, once it is at its
// hold claiming the application it was admitted for, every token this process minted for
// it is revoked, each proved ended at GitHub. It answers the fingerprints a capture clears:
// every token the build's node recorded pushed, each revoked here or past its expiry. A
// guest unfit fails the golden. Nothing here is capture.
//
// A CAPTURE IS NEVER ASKED WHILE A TOKEN THE GUEST MAY HOLD MAY BE LIVE, and the node takes
// none that does not clear every token it recorded. The guest removes its token before
// anything of the repository runs, but its bytes may outlive that in the guest's memory,
// and so in the golden every fork restores.
//
// AN EXPIRY IS GITHUB'S, as recorded with the token at its push, read on this clock with
// tokenSkew to spare: GitHub's clock may be that far behind, as every token's renewal here
// allows.
func (c *Controller) heldAndCleared(ctx context.Context, g workspace.Golden, b workspace.Compute) (
	bool, []nodeapi.ClearedToken, error,
) {
	st := c.builds[b.ID]
	if st == nil {
		st = &buildTokens{revoked: map[string]bool{}, seen: map[string]time.Time{}}
		c.builds[b.ID] = st
	}

	hold, err := c.askHeld(ctx, g, b, st)
	if err != nil || hold.State != nodeapi.HoldHeld {
		return false, nil, err
	}

	// A REVOCATION GITHUB DID NOT CONFIRM leaves its token to be cleared as any other not
	// proved revoked, once it is past its expiry, rather than holding the build for ever.
	revokeErr := c.revokeBuildTokens(ctx, st)

	now := c.now()
	cleared := make([]nodeapi.ClearedToken, 0, len(hold.Tokens))
	waiting := false

	for _, t := range hold.Tokens {
		if st.revoked[t.Fingerprint] {
			cleared = append(cleared, nodeapi.ClearedToken{Fingerprint: t.Fingerprint, Revoked: true})

			continue
		}

		first, ok := st.seen[t.Fingerprint]
		if !ok {
			first = now
			st.seen[t.Fingerprint] = first
		}

		// PAST ITS EXPIRY BY THE WALL, AND PAST ANY TOKEN'S LIFE BY THE TIME THAT HAS PASSED
		// SINCE IT WAS FIRST SEEN: a clock stepped forward clears nothing early, before this
		// process first saw the token or after. The node holds it to its own clock too.
		if now.Before(t.ExpiresAt.Add(tokenSkew)) || c.since(first) < buildTokenLifeMax+tokenSkew {
			waiting = true

			continue
		}

		cleared = append(cleared, nodeapi.ClearedToken{Fingerprint: t.Fingerprint})
	}

	if waiting {
		// NEVER A FINGERPRINT: a token this process cannot prove ended is waited out.
		c.log.Info("an application's build holds a token this controller cannot prove revoked; its capture "+
			"waits for the token's expiry", "golden", g.ID, "builder", b.ID)

		return false, nil, revokeErr
	}

	return true, cleared, nil
}

// askHeld asks a build's node where its guest is, carrying a token while the guest holds
// none, and answers its hold only once the guest is held claiming the application it was
// admitted for; anything else that proves it is not is the golden failed.
func (c *Controller) askHeld(ctx context.Context, g workspace.Golden, b workspace.Compute, st *buildTokens) (
	nodeapi.GoldenHold, error,
) {
	var deliveries nodeapi.WorkspaceDeliveries

	// A TOKEN ONLY ONCE THE NODE HAS SAID ITS GUEST HOLDS NONE; a mint that fails is logged
	// and the guest's place read all the same, so a guest that gave up waiting is read.
	if st.heard && !st.tokenHeld {
		tok, carried, err := c.buildToken(ctx, g, b, st)

		switch {
		case errors.Is(err, errRepositoryMoved):
			return nodeapi.GoldenHold{}, c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding, err.Error())
		case err != nil:
			c.log.Warn("could not mint a golden build's token; its hold is read without one", "golden", g.ID,
				"builder", b.ID, "error", err)
		case carried:
			deliveries = nodeapi.WorkspaceDeliveries{buildTokenDelivery(tok)}
		}
	}

	askCtx, cancel := context.WithTimeout(ctx, heldAskBound)
	defer cancel()

	res, _, err := c.Ask(askCtx, b.Node, nodeapi.CommandGoldenHeld, nodeapi.WorkspaceCommand{
		Compute: b.ID, Provider: b.Provider, Application: applicationOf(g), Deliveries: deliveries,
	}, nodeplane.WorkspaceDispatch{Incarnation: b.HolderIncarnation, Provider: b.Provider,
		MinWire: applicationWireOf(g)})
	if err != nil {
		return nodeapi.GoldenHold{}, err
	}

	// WHAT THE NODE SAID IS NEVER QUOTED WITH THE TOKEN THE POLL CARRIED.
	if !res.OK || res.Workspace.Hold == nil {
		return nodeapi.GoldenHold{}, fmt.Errorf("%s did not say where builder %s's guest is: %s", b.Node, b.ID,
			scrubbed(res.Error, deliveries))
	}

	hold := *res.Workspace.Hold

	// WHAT ITS BUILD SAID IS MADE TEXT HERE TOO, by this process's own rule, before the answer is
	// held to it: a character its node's toolchain did not know as one an output may not hold
	// costs that character, never the whole answer and with it the build's end. Nothing decides
	// from it, and only an unfit build says any.
	hold.Output = nodeapi.OutputText([]byte(hold.Output))
	if hold.State != nodeapi.HoldUnfit {
		hold.Output = ""
	}

	if err := hold.Check(); err != nil {
		return nodeapi.GoldenHold{}, fmt.Errorf("%s's answer of where builder %s's guest is: %w", b.Node, b.ID, err)
	}

	st.heard, st.tokenHeld = true, hold.TokenHeld

	// EVERY TOKEN ITS NODE RECORDED, FIRST SEEN NOW if not before, whatever the guest's place.
	for _, t := range hold.Tokens {
		if _, ok := st.seen[t.Fingerprint]; !ok {
			st.seen[t.Fingerprint] = c.now()
		}
	}

	switch hold.State {
	case nodeapi.HoldHeld:
		// HELD CLAIMING THE APPLICATION IT WAS ADMITTED FOR, or it built none of it.
		if hold.Commit != g.ApplicationCommit || hold.Digest != g.ApplicationDigest {
			return nodeapi.GoldenHold{}, c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
				"its guest is at its hold claiming no build of the application it was admitted for")
		}
	case nodeapi.HoldUnfit:
		c.log.Warn("an application's build is unfit at its hold; the golden fails and its builder is stopped",
			"golden", g.ID, "builder", b.ID, "reason", hold.Reason)

		// WHAT ITS RESOLVER REFUSED IT NAMES NO TOKEN of the build's, whatever poll carried it:
		// the guest chose every name, and its resolver lower-cased each. Nor does what its build
		// said, which is kept beside the failure for its owner to read, or withheld whole.
		bearers, unknown := mintedBearers(st), unaccounted(hold, st)

		// THE WITHHOLDING IS ALWAYS SAID, its room kept from the detail's names, which are fitted
		// whole and counted as ever: an owner shown neither the output nor why would read it as a
		// build that said nothing.
		output, withheld := keptOutput(hold.Output, bearers, unknown)

		// WHAT ITS BUILD SAID LEADS, where it is kept (#1868): it says what failed, and the names its
		// resolver refused are often its guest's own background lookups, which pointed away from it.
		said := output != ""

		detail := unfitDetail(hold, said, bearers, unknown, maxGoldenDetail)
		if withheld {
			detail = unfitDetail(hold, said, bearers, unknown, maxGoldenDetail-len(outputWithheld)) + outputWithheld
		}

		return nodeapi.GoldenHold{}, c.alloc.FailGoldenWithOutput(ctx, g.ID, workspace.GoldenBuilding,
			scrubbed(detail, deliveries), scrubbed(output, deliveries))
	}

	return hold, nil
}

// nodeUnfitWords is what a golden's detail says of a build its node closed (#1487).
var nodeUnfitWords = map[string]string{
	nodeapi.UnfitEgressUnrestored: "its node closed its build's guest: something other than billet removed the " +
		"build's network rules and they could not be put back, so it may have run open (#1450)",
}

// outputWithheld is what a golden's detail says of what its build said where it is withheld.
const outputWithheld = "; what its build said is withheld, since it could carry a token"

// keptOutput is what a golden keeps of what its unfit build said (nodeapi.GoldenHold.Output):
// all of it, or nothing, withheld, where it could carry a token: one GitHub's tokens are shaped
// as, a run of minScrubbed bytes of a bearer this process minted for the build, or any where the
// build was handed a token this process did not mint (unaccounted), whose bearer nothing here
// can match; or an AWS access key id or a PEM private key (otherSecret). Its caller scrubs every token the poll delivered from what is kept besides.
//
// A GUEST THAT ENCODED A TOKEN ON PURPOSE would pass this, as with the refused names: what keeps
// a token from a build's guest is its removal before anything of the repository runs, and its
// revocation, never this.
func keptOutput(output string, bearers []string, unaccounted bool) (string, bool) {
	if output == "" {
		return "", false
	}

	if unaccounted || credentialLike(output, bearers, minScrubbed) || otherSecret.MatchString(output) {
		return "", true
	}

	return output, false
}

// maxGoldenDetail is what a golden's detail keeps (alloc's boundDetail), which unfitDetail
// fits within rather than have a name cut through.
const maxGoldenDetail = 512

// unfitDetail is a golden's failure for a build unfit at its hold: its reason, and what its
// build's resolver refused its guest (#1513), as its node's record names them, each quoted, so
// no name its guest chose reads as billet's own words, and a registry's host saying which
// registry build.registries would reach it by.
//
// A NAME HOLDING A TOKEN'S BYTES AS THEY STAND IS NOT QUOTED, only counted: one holding
// bearerRun bytes running of a bearer's body, in any case and across its labels (its resolver
// lower-cased what its guest asked, and a label ends at a dot), whatever order its names come
// in, or shaped as GitHub's tokens are. And when the guest's names together (every one but a
// registry's host) hold eight such bytes, or the build was handed a token none of bearers is
// (unaccounted: one this process did not mint, before its restart or another controller's),
// every name but a registry's host is counted.
// A registry's host, billet's own name, is always quoted. A guest that encoded a token on
// purpose would pass this; what keeps a token from a build's guest is its removal before
// anything of the repository runs, and its revocation, never this.
//
// Names that would take it past maxGoldenDetail are counted rather than named. A record that is
// a lower bound says so; one that names nothing and is a lower bound says that only where a
// refused name could explain the failure.
//
// WHERE ITS BUILD'S OUTPUT IS KEPT (said), the detail points at it first and names what the
// resolver refused after it, as what may be its guest's own background lookups (#1868): never
// the step that failed, which is the output's, and the guest's word, quoted nowhere in billet's.
func unfitDetail(hold nodeapi.GoldenHold, said bool, bearers []string, unaccounted bool, budget int) string {
	// A BUILD ITS NODE CLOSED IS SAID IN ITS NODE'S WORDS (#1487): its guest refused nothing, and
	// its node read nothing of its guest for it.
	if words, ok := nodeUnfitWords[hold.Reason]; ok {
		return words
	}

	detail := "its guest refused at its hold: " + hold.Reason
	refused := "its build's resolver refused "

	if said {
		detail += "; see what its build said, in billet workspaces goldens show"
		refused = "its build's resolver also refused, perhaps in its guest's own background lookups, "
	}

	// THE GUEST'S NAMES TOGETHER, as a guest could split a token across them; billet's own
	// registries' hosts are none of a guest's.
	var guests []string

	for _, name := range hold.Refused {
		if _, registry := config.RegistryOf(name); !registry {
			guests = append(guests, name)
		}
	}

	guarded := unaccounted || credentialLike(strings.Join(guests, ""), bearers, minScrubbed)

	names := make([]string, 0, len(hold.Refused))
	withheld := 0

	for _, name := range hold.Refused {
		// A REGISTRY'S HOST IS BILLET'S OWN NAME, which carries nothing of a guest's.
		_, registry := config.RegistryOf(name)
		if !registry && (guarded || credentialLike(name, bearers, bearerRun)) {
			withheld++

			continue
		}

		names = append(names, name)
	}

	incomplete := hold.RefusedIncomplete

	if len(names) == 0 {
		explains := hold.Reason == nodeapi.UnfitBuild || hold.Reason == nodeapi.UnfitTimedOut

		switch {
		case withheld > 0:
			at := ""
			if incomplete {
				at = "at least "
			}

			return detail + fmt.Sprintf("; %s%s%d %s it does not quote, since %s could carry a token", refused, at,
				withheld, plural(withheld, "name", "names"), plural(withheld, "it", "any"))
		case incomplete && explains:
			return detail + "; what its build's resolver refused is not known whole"
		default:
			return detail
		}
	}

	detail += "; " + refused

	for i, name := range names {
		named := fmt.Sprintf("%q", name)
		if r, ok := config.RegistryOf(name); ok {
			named += " (build.registries' " + string(r) + " reaches it)"
		}

		if i > 0 {
			named = ", " + named
		}

		// WHAT FOLLOWS THIS NAME IF IT IS THE LAST NAMED: each step keeps room for its own, so
		// the count that stops it always fits.
		if len(detail)+len(named)+len(unnamed(len(names)-i-1, withheld, incomplete)) > budget {
			return detail + unnamed(len(names)-i, withheld, incomplete)
		}

		detail += named
	}

	return detail + unnamed(0, withheld, incomplete)
}

// unnamed is what a detail says after its last name: how many it left out for its length, how
// many it does not quote, and whether more were refused than its node's record names.
func unnamed(left, withheld int, incomplete bool) string {
	var out string

	if left > 0 {
		out += fmt.Sprintf("; and %d more", left)
	}

	if withheld > 0 {
		out += fmt.Sprintf("; and %d %s it does not quote, since %s could carry a token", withheld,
			plural(withheld, "name", "names"), plural(withheld, "it", "any"))
	}

	switch {
	case incomplete && out == "":
		out = ", and perhaps more"
	case incomplete:
		out += "; and perhaps others"
	}

	return out
}

// plural is one or many, by n.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}

	return many
}

// unaccounted reports whether a build's node recorded pushing a token this process did not
// mint (one minted before this process restarted, or by another controller before a
// failover), whose bearer nothing here can match.
func unaccounted(hold nodeapi.GoldenHold, st *buildTokens) bool {
	minted := make(map[string]bool, len(st.minted))
	for _, tok := range st.minted {
		minted[agentauth.TokenFingerprint(tok.Bearer())] = true
	}

	for _, t := range hold.Tokens {
		if !minted[t.Fingerprint] {
			return true
		}
	}

	return false
}

// tokenShapes are the prefixes GitHub's tokens begin with, as a resolver lower-cases them.
var tokenShapes = []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"}

// otherSecret is the two other credentials a build is likeliest to print: an AWS access key id, a
// long-lived one's or a temporary one's, and either end of a PEM private key, whose first may be
// past what an output keeps. Of an output alone, never of a refused name, and in the case both are
// written in: a region such as asia-east1 is neither. A net, never a guarantee.
var otherSecret = regexp.MustCompile(`(?:AKIA|ASIA)[A-Z0-9]{16}|-----(?:BEGIN|END) [A-Z0-9 ]*PRIVATE KEY`)

// bearerRun is how many bytes of a bearer's body running make one name a token's: few enough
// that a name holding a piece of one is caught whatever order a guest's names are reported in,
// many enough that a host's own name seldom holds them by chance (a body is 36 random bytes, so
// about one name in a thousand would).
const bearerRun = 4

// credentialLike reports whether text could carry a token: it holds a token's prefix, or any
// run bytes running of a bearer's body, compared lower-cased and with every byte a guest could
// put between a token's pieces (a dot, a hyphen, an underscore) taken out of both.
func credentialLike(text string, bearers []string, run int) bool {
	lower := strings.ToLower(text)

	for _, shape := range tokenShapes {
		if strings.Contains(lower, shape) {
			return true
		}
	}

	joined := withoutSeparators(lower)

	for _, b := range bearers {
		_, body, found := strings.Cut(b, "_")
		if !found {
			body = b
		}

		body = withoutSeparators(strings.ToLower(body))

		// A BODY TOO SHORT TO BE A TOKEN'S (a test's) IS NONE TO MATCH.
		if len(body) < minScrubbed {
			continue
		}

		for i := 0; i+run <= len(body); i++ {
			if strings.Contains(joined, body[i:i+run]) {
				return true
			}
		}
	}

	return false
}

// withoutSeparators is s with every dot, hyphen and underscore taken out.
func withoutSeparators(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '.' || r == '-' || r == '_' {
			return -1
		}

		return r
	}, s)
}

// mintedBearers is every token this process minted for a build, whatever poll carried it.
func mintedBearers(st *buildTokens) []string {
	out := make([]string, 0, len(st.minted))
	for _, tok := range st.minted {
		out = append(out, tok.Bearer())
	}

	return out
}

// buildToken is the token a build's poll carries, and whether it carries one: the newest
// this process minted for it while it has buildTokenMargin left to live, or one minted now
// while fewer than buildMintsMax were, each held to the golden's repository by GitHub's id.
func (c *Controller) buildToken(ctx context.Context, g workspace.Golden, b workspace.Compute, st *buildTokens) (
	github.RepositoryToken, bool, error,
) {
	if n := len(st.minted); n > 0 && c.now().Add(buildTokenMargin).Before(st.minted[n-1].ExpiresAt()) {
		return st.minted[n-1], true, nil
	}

	if c.access == nil || len(st.minted) >= buildMintsMax {
		return github.RepositoryToken{}, false, nil
	}

	tok, err := c.access.MintBuildToken(ctx, g.Scope)

	// WHAT A REFUSED ANSWER CARRIED AND GITHUB DID NOT CONFIRM REVOKED is asked again until it
	// expires: it was never handed to anyone, and may reach more than was asked.
	if left, ok := errors.AsType[*github.UnrevokedTokens](err); ok {
		for _, unrevoked := range left.Tokens {
			c.queueRevocation(unrevoked, c.now())
		}
	}

	if err != nil {
		return github.RepositoryToken{}, false, fmt.Errorf("mint builder %s's token: %w", b.ID, err)
	}

	// ANOTHER REPOSITORY'S IS NEVER DELIVERABLE: revoked, and the golden fails.
	if tok.RepositoryID != g.RepositoryID {
		c.queueRevocation(tok, c.now())

		return github.RepositoryToken{}, false, fmt.Errorf("%w: %s is GitHub's repository %d, and the golden was "+
			"admitted for %d", errRepositoryMoved, g.Scope, tok.RepositoryID, g.RepositoryID)
	}

	st.minted = append(st.minted, tok)

	return tok, true, nil
}

// revokeBuildTokens revokes every token this process minted for a build that GitHub has not
// yet proved ended, failing on the first it cannot prove.
func (c *Controller) revokeBuildTokens(ctx context.Context, st *buildTokens) error {
	for _, tok := range st.minted {
		fingerprint := agentauth.TokenFingerprint(tok.Bearer())
		if st.revoked[fingerprint] {
			continue
		}

		revokeCtx, cancel := context.WithTimeout(ctx, tokenRevokeBound)
		err := c.access.Revoke(revokeCtx, tok)

		cancel()

		if err != nil {
			return fmt.Errorf("revoke a golden build's token: %w", err)
		}

		st.revoked[fingerprint] = true
	}

	return nil
}

// settleBuildTokens forgets the builds no golden is building any longer, every token minted
// for one and not proved revoked handed to the revocation queue, which asks again until it
// expires.
func (c *Controller) settleBuildTokens(building map[string]bool) {
	for id, st := range c.builds {
		if building[id] {
			continue
		}

		c.queueBuildTokens(st)
		delete(c.builds, id)
	}
}

// since is how long has passed since first, by the monotonic clock its reading carries.
func (c *Controller) since(first time.Time) time.Duration {
	if c.elapsed != nil {
		return c.elapsed(first)
	}

	return c.now().Sub(first)
}

// queueBuildTokens hands the revocation queue every token minted for a build and not proved
// revoked.
func (c *Controller) queueBuildTokens(st *buildTokens) {
	now := c.now()

	for _, tok := range st.minted {
		if !st.revoked[agentauth.TokenFingerprint(tok.Bearer())] {
			c.queueRevocation(tok, now)
		}
	}
}
