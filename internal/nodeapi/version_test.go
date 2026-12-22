package nodeapi

import (
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestbrowser"
)

// THE HIGHEST VERSION BOTH BUILDS SPEAK, and nothing else.
//
// Picking the node's preference would put a new node's semantics on an old
// server; picking the server's would do the reverse. Both are the mismatch the
// version log records as producing silent wrong answers rather than errors, so
// the only safe choice is the top of the overlap.
func TestNegotiatePicksTheHighestVersionBothSpeak(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		node  Range
		self  Range
		want  int
		agree bool
	}{
		{"identical", Range{12, 13}, Range{12, 13}, 13, true},
		{"an older node against a bridge server", Range{12, 12}, Range{12, 13}, 12, true},
		{"a newer node against a bridge server", Range{12, 14}, Range{12, 13}, 13, true},
		{"overlapping at exactly one version", Range{10, 12}, Range{12, 14}, 12, true},
		{"the node is entirely too old", Range{9, 11}, Range{12, 13}, 0, false},
		{"the control plane is entirely too old", Range{14, 15}, Range{12, 13}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := Negotiate(tc.node, tc.self)

			if ok != tc.agree {
				t.Fatalf("Negotiate(%s, %s) agreed=%v, want %v", tc.node, tc.self, ok, tc.agree)
			}

			if got != tc.want {
				t.Errorf("Negotiate(%s, %s) = %d, want %d", tc.node, tc.self, got, tc.want)
			}
		})
	}
}

// AN ABSENT MINIMUM IS EXACTLY ONE VERSION, NEVER A FLOOR OF ZERO.
//
// A build from before the wire was a range sends only the version it speaks. It
// implements that one version and no other, so reading the missing minimum as
// zero records a range that build never had — and the report deciding when an
// old protocol may be RETIRED reads those numbers straight off the ledger. A
// zero there says a host is holding open versions nobody has ever run.
func TestAnAbsentMinimumMeansExactlyOneVersion(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		min, max int
		want     Range
		declared bool
	}{
		{"a build that declared no floor", 0, 12, Range{12, 12}, true},
		{"a build that declared one", 12, 13, Range{12, 13}, true},
		{"a build that speaks exactly one version", 13, 13, Range{13, 13}, true},

		// CONTRADICTORY IS ITS OWN ANSWER, and this is the half the first version
		// got wrong: it normalised each of these to "speaks exactly max", so a peer
		// declaring a floor of 14 was served 12 — a version it had just said it
		// does not implement. Absent, valid and impossible are three facts, and
		// collapsing the third into the first admits the pairing MinVersion exists
		// to refuse.
		{"a floor above the ceiling is not a range", 14, 12, Range{}, false},
		{"a negative floor is not a floor", -3, 12, Range{}, false},
		{"no version at all is not a range", 0, 0, Range{}, false},
		{"a negative newest is not a range", 12, -1, Range{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, declared := DeclaredRange(tc.min, tc.max)

			if declared != tc.declared {
				t.Fatalf("DeclaredRange(%d, %d) declared=%v, want %v",
					tc.min, tc.max, declared, tc.declared)
			}

			if got != tc.want {
				t.Errorf("DeclaredRange(%d, %d) = %s, want %s", tc.min, tc.max, got, tc.want)
			}
		})
	}
}

// AND A CONTRADICTORY DECLARATION NEVER NEGOTIATES ANYTHING.
//
// Asserting `declared == false` above proves the classifier; it does not prove
// that the answer cannot still be used. This walks the pair the way the plane
// does and checks that what comes back is unusable rather than plausible.
func TestAContradictoryDeclarationCannotNegotiate(t *testing.T) {
	t.Parallel()

	node, declared := DeclaredRange(Version+1, MinVersion)
	if declared {
		t.Fatalf("a floor of %d with a newest of %d was accepted as a range",
			Version+1, MinVersion)
	}

	if _, ok := Negotiate(node, Self()); ok {
		t.Errorf("the empty range from a contradictory declaration still negotiated a "+
			"version against %s", Self())
	}
}

// THE FLOOR MUST NEVER REACH A VERSION THE VERSION LOG CALLS UNSAFE.
//
// MinVersion is a promise about SEMANTICS, not about decoding: version 11 and
// below decide a pooled runner's trust from the assignment that caused it to
// launch, and GitHub may hand that runner a different job. Lowering the floor
// past 12 to make an old fleet connect would be offering to be wrong, and it is
// exactly the change somebody makes under upgrade pressure.
func TestTheFloorDoesNotReachAVersionThatIsUnsafe(t *testing.T) {
	t.Parallel()

	if MinVersion < 12 {
		t.Errorf("MinVersion is %d; 12 is the oldest wire whose pool trust is decided "+
			"correctly, so a lower floor offers to speak a version this build knows is wrong",
			MinVersion)
	}

	if Version < MinVersion {
		t.Errorf("this build speaks %s, which is not a range", Self())
	}

	if !Self().Speaks(VersionNodeRelease) {
		t.Errorf("VersionNodeRelease is %d, outside the range this build speaks (%s); a "+
			"requirement keyed to a version nobody can negotiate can never be applied",
			VersionNodeRelease, Self())
	}

	if !Self().Speaks(VersionComputeBarrier) {
		t.Errorf("VersionComputeBarrier is %d, outside the range this build speaks (%s); a "+
			"command keyed to a version nobody can negotiate can never be sent",
			VersionComputeBarrier, Self())
	}

	if !Self().Speaks(VersionNodeWithdrawal) {
		t.Errorf("VersionNodeWithdrawal is %d, outside the range this build speaks (%s); a "+
			"message keyed to a version nobody can negotiate is never sent, and every clean "+
			"stop goes back to waiting out the silence window",
			VersionNodeWithdrawal, Self())
	}
}

// THE SAME NUMBER IN TWO PACKAGES, PINNED RATHER THAN TRUSTED.
//
// internal/alloc cannot import this package — the dependency already runs the
// other way — so the version at which a host can answer an inventory command is
// declared in both. They decide opposite halves of one rule: nodeapi's decides
// whether the command is SENT, alloc's decides whether a host that never gets it
// is reported as unprovable. Drift makes those disagree, and the shape of the
// disagreement is a host that is never asked and never reported, which reads
// exactly like a host that answered.
func TestBarrierVersionsAgree(t *testing.T) {
	t.Parallel()

	if VersionCacheAuthority != alloc.CacheAuthorityWireVersion {
		t.Errorf("nodeapi.VersionCacheAuthority = %d, alloc.CacheAuthorityWireVersion = %d",
			VersionCacheAuthority, alloc.CacheAuthorityWireVersion)
	}
	if VersionRefQuota != alloc.RefScopedCachesWireVersion {
		t.Errorf("nodeapi.VersionRefQuota = %d, alloc.RefScopedCachesWireVersion = %d: a host between the "+
			"two would be placed a ref-scoped tier's job the plane then refuses to send it",
			VersionRefQuota, alloc.RefScopedCachesWireVersion)
	}
	if VersionEgress != alloc.EgressWireVersion {
		t.Errorf("nodeapi.VersionEgress = %d, alloc.EgressWireVersion = %d", VersionEgress, alloc.EgressWireVersion)
	}
	if VersionWindowsGuests != alloc.WindowsGuestsWireVersion {
		t.Errorf("nodeapi.VersionWindowsGuests = %d, alloc.WindowsGuestsWireVersion = %d",
			VersionWindowsGuests, alloc.WindowsGuestsWireVersion)
	}
	if VersionTartVerified != alloc.TartVerifiedWireVersion {
		t.Errorf("nodeapi.VersionTartVerified = %d, alloc.TartVerifiedWireVersion = %d",
			VersionTartVerified, alloc.TartVerifiedWireVersion)
	}
	if VersionDockerVerified != alloc.DockerVerifiedWireVersion {
		t.Errorf("nodeapi.VersionDockerVerified = %d, alloc.DockerVerifiedWireVersion = %d",
			VersionDockerVerified, alloc.DockerVerifiedWireVersion)
	}
	if VersionGuestDisks != alloc.GuestDisksWireVersion {
		t.Errorf("nodeapi.VersionGuestDisks = %d, alloc.GuestDisksWireVersion = %d: a host between the two "+
			"would be judged on a state its wire does not carry, or not judged on one it does",
			VersionGuestDisks, alloc.GuestDisksWireVersion)
	}
	if VersionWorkspaces != alloc.WorkspacesWireVersion {
		t.Errorf("nodeapi.VersionWorkspaces = %d, alloc.WorkspacesWireVersion = %d: a host between the two "+
			"would be placed a workspace it is never sent", VersionWorkspaces, alloc.WorkspacesWireVersion)
	}
	if VersionWorkspaceForks != alloc.ForksWireVersion {
		t.Errorf("nodeapi.VersionWorkspaceForks = %d, alloc.ForksWireVersion = %d: a host between the two "+
			"would be recorded forking at a wire that never says it", VersionWorkspaceForks, alloc.ForksWireVersion)
	}
	if VersionOwnAddress != alloc.OwnAddressWireVersion {
		t.Errorf("nodeapi.VersionOwnAddress = %d, alloc.OwnAddressWireVersion = %d: a host between the two "+
			"would be recorded saying whether it refuses its own address at a wire that does not say it",
			VersionOwnAddress, alloc.OwnAddressWireVersion)
	}
	if OwnAddressRefused != alloc.OwnAddressYes || OwnAddressUnlearned != alloc.OwnAddressCouldNotTell {
		t.Errorf("the wire's own-address words %q and %q are not the ledger's %q and %q", OwnAddressRefused,
			OwnAddressUnlearned, alloc.OwnAddressYes, alloc.OwnAddressCouldNotTell)
	}

	if VersionWorkspaceSuspends != alloc.SaidSuspendsWireVersion {
		t.Errorf("nodeapi.VersionWorkspaceSuspends = %d, alloc.SaidSuspendsWireVersion = %d: a host saying it "+
			"suspends between the two would be recorded forking as the plane does not say", VersionWorkspaceSuspends,
			alloc.SaidSuspendsWireVersion)
	}

	if VersionSealedSuspends != alloc.SuspendsWireVersion {
		t.Errorf("nodeapi.VersionSealedSuspends = %d, alloc.SuspendsWireVersion = %d: a host between the two "+
			"would be placed a suspend it is never sent sealed", VersionSealedSuspends, alloc.SuspendsWireVersion)
	}
	if VersionWorkspacePublic != alloc.WorkspaceWireVersion || VersionTokenReceiver > alloc.WorkspaceWireVersion ||
		VersionWorkspaceSecrets > alloc.WorkspaceWireVersion {
		t.Errorf("nodeapi.VersionWorkspacePublic = %d, VersionTokenReceiver = %d, VersionWorkspaceSecrets = %d, "+
			"alloc.WorkspaceWireVersion = %d: a host below the first would be placed a workspace that reaches its "+
			"host's networks, one below the second a workspace it could never give its token, and one below the "+
			"third one it could never give its secrets", VersionWorkspacePublic, VersionTokenReceiver,
			VersionWorkspaceSecrets, alloc.WorkspaceWireVersion)
	}
	if VersionScheduledRuns != alloc.TaskWireVersion {
		t.Errorf("nodeapi.VersionScheduledRuns = %d, alloc.TaskWireVersion = %d: a host between the two would be "+
			"placed a workspace with a task whose launch can never carry it", VersionScheduledRuns,
			alloc.TaskWireVersion)
	}
	if VersionApplicationStarts != alloc.ApplicationGoldenWireVersion {
		t.Errorf("nodeapi.VersionApplicationStarts = %d, alloc.ApplicationGoldenWireVersion = %d: a host between "+
			"the two would be placed an application's build whose guest's claim it takes without the stack's start",
			VersionApplicationStarts, alloc.ApplicationGoldenWireVersion)
	}
	// THE REGISTRIES' NAMES ARE VersionBuildRegistries' (#1513): a node holds a declaration to
	// them strictly, so a billet naming another takes a wire step for it, and Wire answers that
	// step for it.
	if got := config.Registries(); !slices.Equal(got, []config.Registry{config.RegistryDockerHub,
		config.RegistryGHCR, config.RegistryQuay, config.RegistryECRPublic}) {
		t.Errorf("config.Registries() = %v, wire %d's are docker-hub, ghcr, quay and ecr-public: a registry "+
			"added or removed takes a wire step of its own, which GoldenApplication.Wire answers for it", got,
			VersionBuildRegistries)
	}
	if VersionBuildRegistries != alloc.RegistriesGoldenWireVersion {
		t.Errorf("nodeapi.VersionBuildRegistries = %d, alloc.RegistriesGoldenWireVersion = %d: a host between the "+
			"two would be placed a build naming registries it refuses unread", VersionBuildRegistries,
			alloc.RegistriesGoldenWireVersion)
	}
	if VersionRunnerGolden != alloc.RunnerGoldenWireVersion {
		t.Errorf("nodeapi.VersionRunnerGolden = %d, alloc.RunnerGoldenWireVersion = %d: a host between the two would "+
			"be placed a runner golden's build it restores nothing from", VersionRunnerGolden,
			alloc.RunnerGoldenWireVersion)
	}
	if VersionGoldenDisk != alloc.DiskGoldenWireVersion {
		t.Errorf("nodeapi.VersionGoldenDisk = %d, alloc.DiskGoldenWireVersion = %d: a host between the two would "+
			"be placed a build naming its root's size it builds at the image's own", VersionGoldenDisk,
			alloc.DiskGoldenWireVersion)
	}

	if VersionGoldenRootHold != alloc.GoldenRootHoldWireVersion {
		t.Errorf("nodeapi.VersionGoldenRootHold = %d, alloc.GoldenRootHoldWireVersion = %d: a build would be admitted "+
			"on a node that does not hold its root to it", VersionGoldenRootHold, alloc.GoldenRootHoldWireVersion)
	}

	if VersionGoldenListingProof != alloc.GoldenListingProofWireVersion {
		t.Errorf("nodeapi.VersionGoldenListingProof = %d, alloc.GoldenListingProofWireVersion = %d: a failed "+
			"golden would be settled by a listing no store was held to", VersionGoldenListingProof,
			alloc.GoldenListingProofWireVersion)
	}

	if VersionGoldenStorage != alloc.GoldenDisksWireVersion {
		t.Errorf("nodeapi.VersionGoldenStorage = %d, alloc.GoldenDisksWireVersion = %d: a refusal would name a "+
			"wire whose host of a store says no golden's size", VersionGoldenStorage, alloc.GoldenDisksWireVersion)
	}

	if VersionRootBytes != alloc.RootBytesGoldenWireVersion {
		t.Errorf("nodeapi.VersionRootBytes = %d, alloc.RootBytesGoldenWireVersion = %d: a host between the two "+
			"would be placed, under a storage limit, a build whose capture says no size of its disk",
			VersionRootBytes, alloc.RootBytesGoldenWireVersion)
	}

	if VersionBuildLevel != alloc.LevelGoldenWireVersion {
		t.Errorf("nodeapi.VersionBuildLevel = %d, alloc.LevelGoldenWireVersion = %d: a host between the two would "+
			"be placed a build naming its own level it refuses unread", VersionBuildLevel, alloc.LevelGoldenWireVersion)
	}
	if VersionBuildRefusal != alloc.RefusedGoldenWireVersion {
		t.Errorf("nodeapi.VersionBuildRefusal = %d, alloc.RefusedGoldenWireVersion = %d: a host between the two "+
			"would be placed an application's build its plane then fails, or one it builds unrefused",
			VersionBuildRefusal, alloc.RefusedGoldenWireVersion)
	}
	if VersionSuspendHolders != alloc.SuspendHoldersWireVersion {
		t.Errorf("nodeapi.VersionSuspendHolders = %d, alloc.SuspendHoldersWireVersion = %d: a host between the two "+
			"would be asked a suspend ending its holders it reads as one that does not", VersionSuspendHolders,
			alloc.SuspendHoldersWireVersion)
	}
	if VersionWorkspaceSetup != alloc.BaseWorkspaceWireVersion {
		t.Errorf("nodeapi.VersionWorkspaceSetup = %d, alloc.BaseWorkspaceWireVersion = %d: a host between the two "+
			"would be placed a create from the base golden whose setup it drops unread", VersionWorkspaceSetup,
			alloc.BaseWorkspaceWireVersion)
	}
	if VersionBrowserSessions != alloc.BrowserWireVersion {
		t.Errorf("nodeapi.VersionBrowserSessions = %d, alloc.BrowserWireVersion = %d: a host between the two "+
			"would be placed a browser session it is never sent", VersionBrowserSessions, alloc.BrowserWireVersion)
	}

	if VersionBrowserPublic != alloc.BrowserPublicWireVersion {
		t.Errorf("nodeapi.VersionBrowserPublic = %d, alloc.BrowserPublicWireVersion = %d: a host between the two "+
			"would be placed a browser session it would refuse, or run one refused less than a workspace is",
			VersionBrowserPublic, alloc.BrowserPublicWireVersion)
	}

	if VersionGuestImages != alloc.GuestImagesWireVersion {
		t.Errorf("nodeapi.VersionGuestImages = %d, alloc.GuestImagesWireVersion = %d: a host between the two "+
			"would be held from work for images it is never asked about, or placed it unasked",
			VersionGuestImages, alloc.GuestImagesWireVersion)
	}

	if VersionBrowserContexts != alloc.ContextWireVersion {
		t.Errorf("nodeapi.VersionBrowserContexts = %d, alloc.ContextWireVersion = %d: a host between the two "+
			"would be placed a context's session whose profile it is never sent", VersionBrowserContexts,
			alloc.ContextWireVersion)
	}

	if VersionBrowserProbe != alloc.KeepAliveWireVersion {
		t.Errorf("nodeapi.VersionBrowserProbe = %d, alloc.KeepAliveWireVersion = %d: a host between the two "+
			"would be placed a keep-alive session whose probe it is never sent", VersionBrowserProbe,
			alloc.KeepAliveWireVersion)
	}

	if VersionGoldenFingerprint != alloc.GoldenFingerprintWireVersion {
		t.Errorf("nodeapi.VersionGoldenFingerprint = %d, alloc.GoldenFingerprintWireVersion = %d: a listed session "+
			"would wait on a host's fingerprint for an alias golden it is never asked", VersionGoldenFingerprint,
			alloc.GoldenFingerprintWireVersion)
	}

	if VersionBrowserHosts != alloc.BrowserHostsWireVersion {
		t.Errorf("nodeapi.VersionBrowserHosts = %d, alloc.BrowserHostsWireVersion = %d: a host between the two "+
			"would be placed a listed session whose start it is never sent", VersionBrowserHosts,
			alloc.BrowserHostsWireVersion)
	}
	if VersionBrowserRecordHosts != alloc.RecordHostsWireVersion {
		t.Errorf("nodeapi.VersionBrowserRecordHosts = %d, alloc.RecordHostsWireVersion = %d: a host between the two "+
			"would be placed a recording session it starts recording nothing", VersionBrowserRecordHosts,
			alloc.RecordHostsWireVersion)
	}

	if VersionBrowserStrictEgress != alloc.StrictEgressWireVersion {
		t.Errorf("nodeapi.VersionBrowserStrictEgress = %d, alloc.StrictEgressWireVersion = %d: a host between the "+
			"two would be placed a strict session it runs whatever its address", VersionBrowserStrictEgress,
			alloc.StrictEgressWireVersion)
	}

	if MaxBrowserHosts != guestbrowser.MaxRecordedHosts {
		t.Errorf("nodeapi.MaxBrowserHosts = %d, guestbrowser.MaxRecordedHosts = %d: a record the engine keeps "+
			"whole would be refused by the plane, or the plane would read one the engine never keeps",
			MaxBrowserHosts, guestbrowser.MaxRecordedHosts)
	}

	if MaxProfile != guestbrowser.MaxPack {
		t.Errorf("nodeapi.MaxProfile = %d, guestbrowser.MaxPack = %d: a profile the engine packs would be "+
			"refused on the wire, or the wire would carry one the engine refuses", MaxProfile, guestbrowser.MaxPack)
	}
	if VersionStartOnStore != alloc.WorkspaceRecoveryWireVersion {
		t.Errorf("nodeapi.VersionStartOnStore = %d, alloc.WorkspaceRecoveryWireVersion = %d: a node between the "+
			"two would recover a workspace's VMM it cannot account for", VersionStartOnStore,
			alloc.WorkspaceRecoveryWireVersion)
	}
	if VersionComputeBarrier != alloc.BarrierWireVersion {
		t.Errorf("nodeapi says a host can answer a barrier from wire %d and alloc says %d; "+
			"a host between the two is neither asked nor reported",
			VersionComputeBarrier, alloc.BarrierWireVersion)
	}
}
