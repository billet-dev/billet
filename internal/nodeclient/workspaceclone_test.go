package nodeclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// refusingCompute answers every workspace command as a fork refused for good.
type refusingCompute struct{ workspaceCompute }

func (r *refusingCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{Error: "the fork cannot be made",
		Workspace: &nodeapi.WorkspaceResult{ForkRefused: nodeapi.ForkNotSameOwner}}
}

// A FORK REFUSED FOR GOOD SAYS WHY ONLY ON THE WIRE THAT CARRIES IT (#1150): a plane below
// it would refuse the whole answer, so it is given the error alone, which it asks again;
// at it, the reason.
func TestAForkRefusalIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "f1", Kind: nodeapi.CommandWorkspaceFork,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	for wire, want := range map[int]nodeapi.ForkRefusal{
		nodeapi.VersionForkRefusals - 1: "", nodeapi.VersionForkRefusals: nodeapi.ForkNotSameOwner,
	} {
		res := execute(t.Context(), &refusingCompute{}, cmd, false, wire)
		if res.OK || res.Error == "" || res.Workspace == nil || res.Workspace.ForkRefused != want {
			t.Errorf("a refused fork on wire %d answered %+v (%s), want refused for %q", wire, res.Workspace,
				res.Error, want)
		}
	}
}

// unheldCompute answers every workspace command done, its guest holding no token.
type unheldCompute struct {
	workspaceCompute

	// failed is an error the answer carries beside it.
	failed string
}

func (u *unheldCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: u.failed == "", Error: u.failed,
		Workspace: &nodeapi.WorkspaceResult{TokenUnsupported: true}}
}

// A GUEST THAT HOLDS NO TOKEN IS SAID SO ONLY ON THE WIRE THAT CARRIES IT (#1191): a plane
// below it would refuse the whole answer, so it is answered as the error it is, which that
// plane reads as could-not-tell; at it, done and unsupported.
func TestAnUnheldTokenIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "d1", Kind: nodeapi.CommandWorkspaceDeliver,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &unheldCompute{}, cmd, false, nodeapi.VersionTokenReceiver-1)
	if below.OK || !strings.Contains(below.Error, "golden built again") || below.Workspace == nil ||
		below.Workspace.TokenUnsupported {
		t.Errorf("below the receiver's wire answered %+v (%s), want the error alone", below.Workspace, below.Error)
	}

	// AN ERROR THE ANSWER ALREADY CARRIES IS KEPT, the token's beside it.
	failed := execute(t.Context(), &unheldCompute{failed: "the set could not be handed over"}, cmd, false,
		nodeapi.VersionTokenReceiver-1)
	if failed.OK || !strings.HasPrefix(failed.Error, "the set could not be handed over; and ") ||
		!strings.Contains(failed.Error, "golden built again") {
		t.Errorf("below the receiver's wire an answer carrying an error answered %q, want both", failed.Error)
	}

	at := execute(t.Context(), &unheldCompute{}, cmd, false, nodeapi.VersionTokenReceiver)
	if !at.OK || at.Workspace == nil || !at.Workspace.TokenUnsupported {
		t.Errorf("at the receiver's wire answered %+v (%s), want done and unsupported", at.Workspace, at.Error)
	}
}

// A CLONE, AND THE QUESTION OF WHAT BECAME OF ONE, ARE TAKEN ONLY ON THE WIRE THAT CARRIES
// THEM (#1150): from a pairing that negotiated below VersionWorkspaceClone each is refused
// by name and never reaches the runtime, and at it each does.
func TestACloneIsTakenOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", 32)

	for name, cmd := range map[string]nodeapi.Command{
		"a launch carrying a clone": {ID: "l1", Kind: nodeapi.CommandWorkspaceLaunch,
			Workspace: &nodeapi.WorkspaceCommand{Compute: compute, Clone: &nodeapi.WorkspaceClone{Ref: "main"}}},
		"a question of a clone": {ID: "q1", Kind: nodeapi.CommandWorkspaceClone,
			Workspace: &nodeapi.WorkspaceCommand{Compute: compute}},
	} {
		older := &workspaceCompute{}
		if res := execute(t.Context(), older, cmd, false, nodeapi.VersionWorkspaceClone-1); res.OK ||
			!strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionWorkspaceClone)) ||
			len(older.asked) != 0 {
			t.Errorf("%s on wire %d answered %+v after asking the runtime %v", name,
				nodeapi.VersionWorkspaceClone-1, res, older.asked)
		}

		current := &workspaceCompute{}
		if res := execute(t.Context(), current, cmd, false, nodeapi.VersionWorkspaceClone); !res.OK ||
			len(current.asked) != 1 {
			t.Errorf("%s on wire %d answered %+v after asking the runtime %v", name, nodeapi.VersionWorkspaceClone,
				res, current.asked)
		}
	}
}

// A CLONE ASKING ITS REPOSITORY'S SETUP IS TAKEN ONLY ON THE WIRE THAT CARRIES THE ASK
// (#1588): below VersionWorkspaceSetup it is refused by name, said not attempted, and never
// reaches the runtime, which would start the workspace with no setup and say nothing; at it,
// it does.
func TestASetupIsTakenOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "l1", Kind: nodeapi.CommandWorkspaceLaunch,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32),
			Clone: &nodeapi.WorkspaceClone{Ref: "main", Setup: true}}}

	older := &workspaceCompute{}

	res := execute(t.Context(), older, cmd, false, nodeapi.VersionWorkspaceSetup-1)
	if res.OK || !strings.Contains(res.Error, fmt.Sprintf("which needs protocol %d", nodeapi.VersionWorkspaceSetup)) ||
		res.Workspace == nil || !res.Workspace.NotAttempted || len(older.asked) != 0 {
		t.Errorf("a setup on wire %d answered %+v (%+v) after asking the runtime %v",
			nodeapi.VersionWorkspaceSetup-1, res, res.Workspace, older.asked)
	}

	current := &workspaceCompute{}
	if res := execute(t.Context(), current, cmd, false, nodeapi.VersionWorkspaceSetup); !res.OK ||
		len(current.asked) != 1 {
		t.Errorf("a setup on wire %d answered %+v after asking the runtime %v", nodeapi.VersionWorkspaceSetup,
			res, current.asked)
	}
}

// componentsCompute answers every workspace command done, naming a generation's components.
type componentsCompute struct{ workspaceCompute }

func (componentsCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	components := []string{"claude-code"}

	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{GoldenComponents: &components}}
}

// WHAT A GOLDEN'S GENERATION CARRIES IS SAID ONLY ON THE WIRE THAT CARRIES IT (#1230): a plane
// below it would refuse the whole answer, so the field is left out there, the capture still
// answered done.
func TestAGoldensComponentsAreSaidOnlyOnTheWireThatCarriesThem(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "c1", Kind: nodeapi.CommandGoldenCapture,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &componentsCompute{}, cmd, false, nodeapi.VersionGoldenComponents-1)
	if !below.OK || below.Workspace == nil || below.Workspace.GoldenComponents != nil {
		t.Errorf("below the components' wire answered %+v (%s), want done and none named", below.Workspace,
			below.Error)
	}

	at := execute(t.Context(), &componentsCompute{}, cmd, false, nodeapi.VersionGoldenComponents)
	if !at.OK || at.Workspace == nil || at.Workspace.GoldenComponents == nil ||
		len(*at.Workspace.GoldenComponents) != 1 {
		t.Errorf("at the components' wire answered %+v (%s), want them named", at.Workspace, at.Error)
	}
}

// persistlessCompute answers every workspace command done, its home persisting nothing.
type persistlessCompute struct{ workspaceCompute }

func (persistlessCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{HomePersistUnsupported: true}}
}

// A HOME'S PERSISTED DIRECTORIES ARE TAKEN ONLY ON THE WIRE THAT CARRIES THEM (#1339): a start
// naming them on a registration below it is refused, the runtime never asked, and said so.
func TestAHomesPersistedDirectoriesAreTakenOnlyOnTheirWire(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "l1", Kind: nodeapi.CommandWorkspaceLaunch,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32), Deliveries: nodeapi.WorkspaceDeliveries{
			{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{Backend: config.HomesEFS,
				Owner: nodeapi.HomeOwner{Org: 42, User: 7}, Persist: []string{".aws/sso"}}},
		}}}

	older := &workspaceCompute{}
	if res := execute(t.Context(), older, cmd, false, nodeapi.VersionHomePersist-1); res.OK ||
		!strings.Contains(res.Error, fmt.Sprintf("need protocol %d", nodeapi.VersionHomePersist)) ||
		res.Workspace == nil || !res.Workspace.NotAttempted || len(older.asked) != 0 {
		t.Errorf("a launch naming persisted directories below their wire answered %+v (%s) after asking %v",
			res.Workspace, res.Error, older.asked)
	}

	current := &workspaceCompute{}
	if res := execute(t.Context(), current, cmd, false, nodeapi.VersionHomePersist); !res.OK ||
		len(current.asked) != 1 {
		t.Errorf("a launch naming persisted directories at their wire answered %+v (%s) after asking %v",
			res.Workspace, res.Error, current.asked)
	}
}

// A HOME THAT PERSISTS NOTHING IS SAID ONLY ON THE WIRE THAT CARRIES IT (#1339): a plane below
// it would refuse the whole answer, so the field is left out there, the start still done.
func TestAHomeThatPersistsNothingIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "l1", Kind: nodeapi.CommandWorkspaceLaunch,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &persistlessCompute{}, cmd, false, nodeapi.VersionHomePersist-1)
	if !below.OK || below.Workspace == nil || below.Workspace.HomePersistUnsupported {
		t.Errorf("below the persisted directories' wire answered %+v (%s), want done and nothing said",
			below.Workspace, below.Error)
	}

	at := execute(t.Context(), &persistlessCompute{}, cmd, false, nodeapi.VersionHomePersist)
	if !at.OK || at.Workspace == nil || !at.Workspace.HomePersistUnsupported {
		t.Errorf("at the persisted directories' wire answered %+v (%s), want it said", at.Workspace, at.Error)
	}
}

// sizedCompute answers every workspace command done, its checkout read at 32 GiB.
type sizedCompute struct{ workspaceCompute }

func (sizedCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{CheckoutBytes: 1 << 35,
		RootBytes: 1 << 33, Disks: []nodeapi.GoldenDisk{{Builder: "a", Bytes: 1 << 33}}, Listed: true}}
}

// A CHECKOUT'S SIZE IS SAID ONLY ON THE WIRE THAT CARRIES IT (#516): a plane below it would refuse
// the whole answer, so the field is left out there, the start still done.
func TestACheckoutsSizeIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "l1", Kind: nodeapi.CommandWorkspaceLaunch,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &sizedCompute{}, cmd, false, nodeapi.VersionWorkspaceVolumeBytes-1)
	if !below.OK || below.Workspace == nil || below.Workspace.CheckoutBytes != 0 {
		t.Errorf("below the checkout size's wire answered %+v (%s), want done and nothing said",
			below.Workspace, below.Error)
	}

	at := execute(t.Context(), &sizedCompute{}, cmd, false, nodeapi.VersionWorkspaceVolumeBytes)
	if !at.OK || at.Workspace == nil || at.Workspace.CheckoutBytes != 1<<35 || at.Workspace.RootBytes != 0 {
		t.Errorf("at the checkout size's wire answered %+v (%s), want it said and no root", at.Workspace, at.Error)
	}

	// A ROOT'S SIZE ONLY ON THE WIRE THAT CARRIES IT (#516): the one just below it says none.
	justBelow := execute(t.Context(), &sizedCompute{}, cmd, false, nodeapi.VersionRootBytes-1)
	if !justBelow.OK || justBelow.Workspace == nil || justBelow.Workspace.CheckoutBytes != 1<<35 ||
		justBelow.Workspace.RootBytes != 0 {
		t.Errorf("just below the root size's wire answered %+v (%s), want its checkout and nothing of its root",
			justBelow.Workspace, justBelow.Error)
	}

	root := execute(t.Context(), &sizedCompute{}, cmd, false, nodeapi.VersionRootBytes)
	if !root.OK || root.Workspace == nil || root.Workspace.RootBytes != 1<<33 {
		t.Errorf("at the root size's wire answered %+v (%s), want it said", root.Workspace, root.Error)
	}

	// A GOLDEN FAMILY'S SIZE ONLY ON THE WIRE THAT CARRIES IT (#516 stage 4): a listing just below it says
	// none, as a plane of that wire's strict decoder reads it, and keeps the family itself.
	listing := nodeapi.Command{ID: "l2", Kind: nodeapi.CommandGoldenDisks, Workspace: &nodeapi.WorkspaceCommand{}}
	storageBelow := execute(t.Context(), &sizedCompute{}, listing, false, nodeapi.VersionGoldenStorage-1)

	encoded, err := json.Marshal(storageBelow.Workspace)
	if err != nil {
		t.Fatalf("encode the listing: %v", err)
	}

	var earlier struct {
		Disks []struct {
			Builder string `json:"builder"`
		} `json:"disks"`
		CheckoutBytes int64 `json:"checkout_bytes"`
		RootBytes     int64 `json:"root_bytes"`
	}

	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&earlier); err != nil || len(earlier.Disks) != 1 || earlier.Disks[0].Builder != "a" {
		t.Errorf("just below the family size's wire the listing %s decodes strictly as %+v (%v), want the family "+
			"and no size", encoded, earlier, err)
	}

	// A LISTING'S WORD THAT IT WAS WHOLE ONLY ON THE WIRE THAT CARRIES IT (#516 stage 4b).
	if below := execute(t.Context(), &sizedCompute{}, listing, false, nodeapi.VersionGoldenListingProof-1); !below.OK ||
		below.Workspace == nil || below.Workspace.Listed {
		t.Errorf("just below the listing proof's wire answered %+v (%s), want nothing said whole", below.Workspace,
			below.Error)
	}

	if at := execute(t.Context(), &sizedCompute{}, listing, false, nodeapi.VersionGoldenListingProof); !at.OK ||
		at.Workspace == nil || !at.Workspace.Listed {
		t.Errorf("at the listing proof's wire answered %+v (%s), want it said whole", at.Workspace, at.Error)
	}

	storage := execute(t.Context(), &sizedCompute{}, listing, false, nodeapi.VersionGoldenStorage)
	if !storage.OK || storage.Workspace == nil || len(storage.Workspace.Disks) != 1 ||
		storage.Workspace.Disks[0].Bytes != 1<<33 {
		t.Errorf("at the family size's wire answered %+v (%s), want it said", storage.Workspace, storage.Error)
	}
}

// holdingCompute answers every workspace command as a suspend aborted, naming holders.
type holdingCompute struct{ workspaceCompute }

func (h *holdingCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	named := []nodeapi.WorkspaceHolder{{PID: 41, User: "runner", Command: "vim", Path: "/home/x"}}

	return nodeapi.CommandResult{Error: "the suspend failed and the workspace runs on: 1 processes hold its home",
		Workspace: &nodeapi.WorkspaceResult{Aborted: true, Holders: &nodeapi.WorkspaceHolders{Named: named},
			EndedHolders: &nodeapi.WorkspaceHolders{Named: named}, AbortedFor: nodeapi.AbortedForAgent}}
}

// WHY A SUSPEND WAS REFUSED IS SAID ONLY ON THE WIRE THAT CARRIES IT (#1682): a plane below it would
// refuse the whole answer, so it hears the abort alone; at it, the reason.
func TestASuspendsRefusalForItsAgentIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "s1", Kind: nodeapi.CommandWorkspaceSuspend,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &holdingCompute{}, cmd, false, nodeapi.VersionSuspendAgentBusy-1)
	if below.Workspace == nil || !below.Workspace.Aborted || below.Workspace.AbortedFor != "" ||
		below.Workspace.Holders == nil {
		t.Errorf("below the agent's wire answered %+v, want aborted with its holders and no reason", below.Workspace)
	}

	at := execute(t.Context(), &holdingCompute{}, cmd, false, nodeapi.VersionSuspendAgentBusy)
	if at.Workspace == nil || !at.Workspace.Aborted || at.Workspace.AbortedFor != nodeapi.AbortedForAgent {
		t.Errorf("at the agent's wire answered %+v, want aborted for its agent", at.Workspace)
	}
}

// notReadyCompute answers every workspace command as a suspend aborted because its guest was not ready.
type notReadyCompute struct{ workspaceCompute }

func (notReadyCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{Error: "the suspend failed and the workspace runs on: the guest's barrier was not asked",
		Workspace: &nodeapi.WorkspaceResult{Aborted: true, AbortedFor: nodeapi.AbortedForGuest}}
}

// A GUEST NOT READY IS SAID ONLY ON THE WIRE THAT NAMES IT (#2186): a plane below it, even one that reads
// the agent's reason, hears the abort with no reason and asks nothing again; at it, the reason. And the
// agent's reason is still said between the two wires.
func TestASuspendsRefusalForAGuestNotReadyIsSaidOnlyOnTheWireThatNamesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "s1", Kind: nodeapi.CommandWorkspaceSuspend,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &notReadyCompute{}, cmd, false, nodeapi.VersionSuspendGuestNotReady-1)
	if below.Workspace == nil || !below.Workspace.Aborted || below.Workspace.AbortedFor != "" {
		t.Errorf("below the guest's wire answered %+v, want aborted with no reason", below.Workspace)
	}

	at := execute(t.Context(), &notReadyCompute{}, cmd, false, nodeapi.VersionSuspendGuestNotReady)
	if at.Workspace == nil || !at.Workspace.Aborted || at.Workspace.AbortedFor != nodeapi.AbortedForGuest {
		t.Errorf("at the guest's wire answered %+v, want aborted for a guest not ready", at.Workspace)
	}

	between := execute(t.Context(), &holdingCompute{}, cmd, false, nodeapi.VersionSuspendGuestNotReady-1)
	if between.Workspace == nil || between.Workspace.AbortedFor != nodeapi.AbortedForAgent {
		t.Errorf("between the two wires the agent's refusal answered %+v, want its reason kept", between.Workspace)
	}
}

// THE HOLDERS OF A HOME ARE NAMED ONLY ON THE WIRE THAT CARRIES THEM (#514 (d)): a plane below it would
// refuse the whole answer, so it hears only the error, which counts them; at it, the holders.
func TestAHomesHoldersAreNamedOnlyOnTheWireThatCarriesThem(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "s1", Kind: nodeapi.CommandWorkspaceSuspend,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &holdingCompute{}, cmd, false, nodeapi.VersionSuspendHolders-1)
	if below.Workspace == nil || !below.Workspace.Aborted || below.Workspace.Holders != nil ||
		below.Workspace.EndedHolders != nil || !strings.Contains(below.Error, "1 processes hold") {
		t.Errorf("below the holders' wire answered %+v (%s), want aborted with the count alone", below.Workspace,
			below.Error)
	}

	at := execute(t.Context(), &holdingCompute{}, cmd, false, nodeapi.VersionSuspendHolders)
	if at.Workspace == nil || at.Workspace.Holders == nil || at.Workspace.EndedHolders == nil {
		t.Errorf("at the holders' wire answered %+v, want the holders", at.Workspace)
	}
}

// endedCompute answers every workspace command as a find of an instance proved ended.
type endedCompute struct{ workspaceCompute }

func (endedCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Found: true, Ended: true}}
}

// AN INSTANCE PROVED ENDED IS SAID SO ONLY ON THE WIRE THAT CARRIES IT (#1798): a plane below it would
// refuse the whole answer, so it hears the instance found, as before.
func TestAnEndedInstanceIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "f1", Kind: nodeapi.CommandWorkspaceFind,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), endedCompute{}, cmd, false, nodeapi.VersionVMMEnded-1)
	if below.Workspace == nil || !below.Workspace.Found || below.Workspace.Ended {
		t.Errorf("below the wire answered %+v, want found and not said ended", below.Workspace)
	}

	at := execute(t.Context(), endedCompute{}, cmd, false, nodeapi.VersionVMMEnded)
	if at.Workspace == nil || !at.Workspace.Ended {
		t.Errorf("at the wire answered %+v, want said ended", at.Workspace)
	}
}

// endedAbortCompute answers every workspace command as a suspend aborted because its VMM ended.
type endedAbortCompute struct{ workspaceCompute }

func (endedAbortCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{Error: "the VMM has ended", Workspace: &nodeapi.WorkspaceResult{Aborted: true,
		Ended: true, AbortedFor: nodeapi.AbortedForAgent}}
}

// A SUSPEND ABORTED FOR ITS VMM'S END IS NO ABORT BELOW THE WIRE THAT SAYS SO (#1800): a plane below it
// would read the abort as its VMM running on, so it hears could-not-tell, and asks again.
func TestASuspendAbortedForItsVMMsEndIsNoAbortBelowItsWire(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "s1", Kind: nodeapi.CommandWorkspaceSuspend,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), endedAbortCompute{}, cmd, false, nodeapi.VersionVMMEnded-1)
	if below.Workspace == nil || below.Workspace.Aborted || below.Workspace.Ended || below.Workspace.AbortedFor != "" {
		t.Errorf("below the wire answered %+v, want neither aborted nor ended", below.Workspace)
	}

	at := execute(t.Context(), endedAbortCompute{}, cmd, false, nodeapi.VersionVMMEnded)
	if at.Workspace == nil || !at.Workspace.Aborted || !at.Workspace.Ended {
		t.Errorf("at the wire answered %+v, want aborted and said ended", at.Workspace)
	}
}

// deniedCompute answers every workspace command as a resume its deny list refused, not attempted.
type deniedCompute struct{ workspaceCompute }

func (deniedCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{Error: "egress: the deny list's 10.20.0.0/16 covers 10.20.0.0/24",
		Workspace: &nodeapi.WorkspaceResult{NotAttempted: true,
			StorageDenied: &nodeapi.StorageDenial{Deny: "10.20.0.0/16", Storage: "10.20.0.0/24"}}}
}

// WHICH DENY ENTRY COVERS A HOME'S STORAGE IS SAID ONLY ON THE WIRE THAT CARRIES IT (#1470): a plane
// below it would refuse the whole answer, so it hears the resume not attempted, its reason in its error.
func TestAStorageDenialIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "r1", Kind: nodeapi.CommandWorkspaceResume,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), deniedCompute{}, cmd, false, nodeapi.VersionStorageDenied-1)
	if below.Workspace == nil || !below.Workspace.NotAttempted || below.Workspace.StorageDenied != nil ||
		!strings.Contains(below.Error, "covers 10.20.0.0/24") {
		t.Errorf("below the wire answered %+v (%s), want not attempted with its reason in the error alone",
			below.Workspace, below.Error)
	}

	at := execute(t.Context(), deniedCompute{}, cmd, false, nodeapi.VersionStorageDenied)
	if at.Workspace == nil || at.Workspace.StorageDenied == nil {
		t.Errorf("at the wire answered %+v, want the denial said", at.Workspace)
	}
}
