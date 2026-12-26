package app

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/awsefs"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/efshome"
	"github.com/billet-dev/billet/internal/workspace"
)

const (
	claimOurs   = "0123456789abcdef0123456789abcdef"
	claimTheirs = "fedcba9876543210fedcba9876543210"
	claimWrites = "aws efs tag-resource --region us-west-2 --resource-id " + efsTestFS +
		" --tags Key=billet:deployment,Value=" + claimOurs
)

// claimedHome is owner 1/user's access point, as deployment made it.
func claimedHome(deployment string, user int64) efshome.AccessPoint {
	owner := agentauth.Owner{Org: 1, User: user}

	return efshome.AccessPoint{ID: "fsap-0", ClientToken: efshome.ClientToken(deployment, efsTestFS, owner, 0),
		RootPath: efshome.RootPath(owner), PosixUser: &efshome.PosixUser{UID: 1000000000, GID: 1000000000},
		Tags: map[string]string{efshome.TagDeployment: deployment, efshome.TagHome: efshome.HomeTag(owner)}}
}

// WHOSE HOMES A FILE SYSTEM KEEPS (#1209), in every state its tag and its access points may be
// in: each refusal and each warning by its own words.
func TestTheHomesFileSystemsClaim(t *testing.T) {
	t.Parallel()

	check := efshome.AccessPoint{ID: "fsap-1", RootPath: efshome.CheckRoot,
		ClientToken: efshome.CheckClientToken(claimOurs, efsTestFS),
		Tags:        map[string]string{efshome.TagDeployment: claimOurs}}

	// OURS BY ITS TAGS ALONE, which anyone may write, made under another's token.
	posed := claimedHome(claimTheirs, 1)
	posed.Tags[efshome.TagDeployment] = claimOurs

	tagged := func(v string) map[string]string { return map[string]string{efshome.TagDeployment: v} }
	untagged := map[string]string{efshome.TagName: "x"}

	for name, c := range map[string]struct {
		tags       map[string]string
		aps        []efshome.AccessPoint
		deployment string
		refused    []string
		warned     []string
	}{
		"ours":                {tags: tagged(claimOurs), deployment: claimOurs},
		"another's":           {tags: tagged(claimTheirs), deployment: claimOurs, refused: []string{claimTheirs, claimOurs, "a file system of its own"}},
		"another's, our home": {tags: tagged(claimTheirs), aps: []efshome.AccessPoint{claimedHome(claimOurs, 1)}, deployment: claimOurs, refused: []string{claimTheirs, claimOurs}},
		"an empty tag, our home": {tags: tagged(""), aps: []efshome.AccessPoint{claimedHome(claimOurs, 1)}, deployment: claimOurs,
			refused: []string{`tag is ""`, "another's claim", claimWrites}},
		"no identity":      {tags: tagged("acme"), deployment: claimOurs, refused: []string{`tag is "acme"`, "another's claim", claimWrites}},
		"in capitals":      {tags: tagged(strings.ToUpper(claimOurs)), deployment: claimOurs, refused: []string{"another's claim"}},
		"no tag list":      {tags: nil, aps: []efshome.AccessPoint{claimedHome(claimOurs, 1)}, deployment: claimOurs, refused: []string{"could not be told"}},
		"untagged, empty":  {tags: untagged, deployment: claimOurs, refused: []string{"no home is made there", claimWrites}},
		"untagged, a pose": {tags: untagged, aps: []efshome.AccessPoint{posed}, deployment: claimOurs, refused: []string{"no home is made there"}},
		"untagged, the check's alone": {tags: untagged, aps: []efshome.AccessPoint{check}, deployment: claimOurs,
			refused: []string{"no home is made there"}},
		"untagged, our home": {tags: untagged, aps: []efshome.AccessPoint{claimedHome(claimOurs, 1)}, deployment: claimOurs,
			warned: []string{"so they go on", "homes_deployment_id", claimWrites}},
		"untagged, both's": {tags: untagged, aps: []efshome.AccessPoint{claimedHome(claimOurs, 1), claimedHome(claimTheirs, 2)}, deployment: claimOurs,
			refused: []string{claimTheirs, claimOurs, "with 1 homes there"}},
		"untagged, another's": {tags: untagged, aps: []efshome.AccessPoint{claimedHome(claimTheirs, 2)}, deployment: claimOurs,
			refused: []string{claimTheirs, claimOurs, "with 0 homes there"}},
		"no host identity, claimed":   {tags: tagged(claimTheirs), warned: []string{claimTheirs, "no identity yet"}},
		"no host identity, untagged":  {tags: untagged, warned: []string{"no identity yet to name"}},
		"no host identity, malformed": {tags: tagged("acme"), refused: []string{"no deployment's identity"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			warning, err := JudgeEFSClaim(config.EFSHomesConfig{Region: "us-west-2", FileSystemID: efsTestFS},
				awsefs.FileSystem{ID: efsTestFS, Tags: c.tags}, c.aps, c.deployment)

			said := warning
			if err != nil {
				said = err.Error()
			}

			if (err != nil) != (c.refused != nil) || (warning != "") != (c.warned != nil) {
				t.Fatalf("answered %q, %v", warning, err)
			}

			for _, want := range slices.Concat(c.refused, c.warned) {
				if !strings.Contains(said, want) {
					t.Errorf("said %q, want it to say %q", said, want)
				}
			}
		})
	}
}

// A SECOND DEPLOYMENT POINTED AT A FILE SYSTEM ANOTHER CLAIMS IS REFUSED BEFORE IT GIVES ANY
// UID (#1209), on an empty file system, where no access point tells the two apart; and so is
// one pointed at a file system nobody claims. Neither makes an access point.
func TestADeploymentGivesNoUIDOnAFileSystemNotClaimedForIt(t *testing.T) {
	t.Parallel()

	for name, tags := range map[string]map[string]string{
		"another's": {efshome.TagDeployment: claimTheirs}, "nobody's": {}, "an empty claim": {efshome.TagDeployment: ""},
		"could not tell": nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, efs, sts, a := testEFSHomes(t)
			efs.fsTags = tags

			_, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{})
			if err == nil {
				t.Fatal("a home was made on a file system not claimed for its deployment")
			}

			// AND BELOW THE PROOF TOO, where the uid is given: the listing's own reading refuses.
			if _, _, err := h.Ensure(t.Context(), agentauth.Owner{Org: 42, User: 7}); err == nil {
				t.Error("an access point was made on a file system not claimed for its deployment")
			}

			if _, err := h.Probe(t.Context()); err == nil {
				t.Error("a probe was minted on a file system not claimed for its deployment")
			}

			if uid, given, err := a.ReadEFSHomeUID(t.Context(), 42, 7); err != nil || given {
				t.Errorf("the owner was given uid %d (%t, %v), want none", uid, given, err)
			}

			if efs.created != 0 || len(sts.policies) != 0 {
				t.Errorf("%d access points made and %d credentials minted, want none", efs.created, len(sts.policies))
			}
		})
	}
}

// THE CLAIM IS READ AT EACH ALLOCATION, never a proof's of minutes ago: one changed, or
// unreadable, inside the proof's life gives the next owner no uid and makes nothing, billet's
// check access point among it, and drops the proof, so the first owner's next credential
// waits too.
func TestAClaimChangedInsideAProofsLifeStopsTheNextAllocation(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*fakeEFS){
		"claimed for another": func(f *fakeEFS) { f.fsTags = map[string]string{efshome.TagDeployment: claimTheirs} },
		"could not be read":   func(f *fakeEFS) { f.fsErr = errors.New("efs: no answer") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, efs, _, a := testEFSHomes(t)

			if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err != nil {
				t.Fatalf("Home: %v", err)
			}

			change(efs)

			// THE PROOF STILL STANDS, so only the allocation's own reading can refuse.
			if _, err := h.proveFileSystem(t.Context()); err != nil {
				t.Fatalf("the proof did not outlive the change: %v", err)
			}

			if _, _, err := h.Ensure(t.Context(), agentauth.Owner{Org: 42, User: 8}); err == nil {
				t.Error("a second owner's home was made after the claim changed")
			}

			// DROPPED BY THAT READING, before anything else here could drop it.
			if !h.proved.at.IsZero() {
				t.Error("the proof was kept after the claim changed")
			}

			if _, err := h.createCheck(t.Context(), efshome.CheckSpec(efsTestFS, config.EFSCheckUID)); err == nil {
				t.Error("billet's check access point was made after the claim changed")
			}

			if uid, given, err := a.ReadEFSHomeUID(t.Context(), 42, 8); err != nil || given {
				t.Errorf("the second owner was given uid %d (%t, %v), want none", uid, given, err)
			}

			if efs.created != 1 {
				t.Errorf("%d access points made, want the first owner's alone", efs.created)
			}

			if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err == nil {
				t.Error("the first owner was minted a credential after the claim changed")
			}
		})
	}
}

// A FILE SYSTEM FROM BEFORE THE CLAIM GOES ON: its tag gone, or never written, this
// deployment's homes on it keep their owners' starts and admit new owners.
func TestAnUnclaimedFileSystemHoldingThisDeploymentsHomesGoesOn(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)

	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{}); err != nil {
		t.Fatalf("Home: %v", err)
	}

	efs.fsTags = map[string]string{}
	h.dropProof()

	// A FRESH LEDGER, so the homes are EFS's word and not the ledger's.
	h.ledger = newHomesAllocator(t)

	for _, user := range []int64{7, 8} {
		if _, err := h.Home(t.Context(), ownedWorkspace(42, user), workspace.Compute{}); err != nil {
			t.Errorf("owner 42/%d: %v", user, err)
		}
	}
}

// ANOTHER DEPLOYMENT'S HOME APPEARING INSIDE A PROOF'S LIFE refuses the next owner naming
// both deployments, the clash itself, though the listing's own judge would refuse it too.
func TestAnotherDeploymentsHomeOnAnUnclaimedFileSystemNamesBoth(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	h.deployment = claimOurs
	efs.fsTags = map[string]string{}
	ours, theirs := claimedHome(claimOurs, 1), claimedHome(claimTheirs, 2)
	efs.points = map[string]efshome.AccessPoint{ours.ClientToken: ours, theirs.ClientToken: theirs}

	_, err := h.listJudged(t.Context())
	if err == nil || !strings.Contains(err.Error(), claimOurs) || !strings.Contains(err.Error(), claimTheirs) {
		t.Errorf("refused with %v, want both deployments named", err)
	}
}
