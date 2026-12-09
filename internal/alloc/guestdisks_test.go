package alloc

import (
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// guestDisksHost registers a Firecracker host at wire, saying said of its guest-disks rules.
func guestDisksHost(t *testing.T, a *Allocator, name string, wire int, said config.GuestDisks) {
	t.Helper()

	reg := testRegistration(name, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 4, 8*config.GiB
	reg.WireMin, reg.WireVersion, reg.WireMax = 12, wire, wire
	reg.GuestDisks = said

	if _, err := a.RegisterNode(t.Context(), reg); err != nil {
		t.Fatalf("RegisterNode(%s): %v", name, err)
	}
}

// AN UNTRUSTED TIER'S RUNNER IS PLACED ON A FIRECRACKER HOST AT THE WIRE THAT SAYS ITS GUEST-DISKS
// RULES ONLY WHERE THEY HOLD (#1761): differs, absent, unread, not said and a value that is not a
// state all refuse it; a host below that wire is not judged and takes it as before; a trusted
// tier takes every host; and a host whose newest registration says the rules hold again is
// placed again.
func TestAnUntrustedRunnerIsPlacedOnlyWhereTheGuestDisksRulesHold(t *testing.T) {
	t.Parallel()

	trusted := tier("trusted", 4, 8*config.GiB)
	trusted.Trust = config.WorkloadTrusted
	trusted.Workflows = []string{"acme/api/.github/workflows/ci.yml@refs/heads/main"}
	trusted.RunnerGroup = "trusted"

	for name, tc := range map[string]struct {
		wire   int
		said   config.GuestDisks
		placed bool
	}{
		"holds":                        {GuestDisksWireVersion, config.GuestDisksHolds, true},
		"differs":                      {GuestDisksWireVersion, config.GuestDisksDiffers, false},
		"absent":                       {GuestDisksWireVersion, config.GuestDisksAbsent, false},
		"unread":                       {GuestDisksWireVersion, config.GuestDisksUnread, false},
		"not said":                     {GuestDisksWireVersion, "", false},
		"a word that is not a state":   {GuestDisksWireVersion, "fine", false},
		"not applicable, said wrongly": {GuestDisksWireVersion, config.GuestDisksNotApplicable, false},
		"below the wire, not judged":   {GuestDisksWireVersion - 1, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			untrusted := tier("untrusted", 4, 8*config.GiB)
			a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB},
				[]config.Tier{untrusted, trusted})
			guestDisksHost(t, a, "fc1", tc.wire, tc.said)

			if got := headroom(t, a, "untrusted") > 0; got != tc.placed {
				t.Fatalf("an untrusted tier placed on the host: %t, want %t", got, tc.placed)
			}
			if headroom(t, a, "trusted") == 0 {
				t.Fatal("a trusted tier was refused a host for its guest-disks rules")
			}

			hosts, err := a.GuestDisksHosts(t.Context())
			if err != nil {
				t.Fatalf("GuestDisksHosts: %v", err)
			}
			listed := slices.ContainsFunc(hosts, func(h GuestDisksHost) bool { return h.Node == "fc1" })
			judged := tc.wire >= GuestDisksWireVersion
			if want := !(judged && tc.placed); listed != want ||
				(listed && hosts[0].Judged != judged) {
				t.Fatalf("status lists %+v; want fc1 listed %t, judged %t", hosts, want, judged)
			}
		})
	}

	// THE NEWEST REGISTRATION DECIDES: a rule a converge installed is said by the next one.
	untrusted := tier("untrusted", 4, 8*config.GiB)
	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, []config.Tier{untrusted})
	guestDisksHost(t, a, "fc1", GuestDisksWireVersion, config.GuestDisksDiffers)
	if headroom(t, a, "untrusted") != 0 {
		t.Fatal("a host whose rules differ was placed an untrusted runner")
	}
	guestDisksHost(t, a, "fc1", GuestDisksWireVersion, config.GuestDisksHolds)
	if headroom(t, a, "untrusted") == 0 {
		t.Fatal("a host whose newest registration says its rules hold is still refused")
	}
	guestDisksHost(t, a, "fc1", GuestDisksWireVersion, config.GuestDisksDiffers)
	if headroom(t, a, "untrusted") != 0 {
		t.Fatal("a host whose newest registration says its rules differ kept what the one before said")
	}
}

// A HOST WHOSE PROVIDER HANDS GUESTS NO HOST BLOCK DEVICE IS NOT JUDGED (#1761): a Docker host at
// the wire, saying not_applicable, takes an untrusted tier's runner, and status names nothing;
// nor does it for a deployment with no untrusted tier on Firecracker.
func TestOnlyAFirecrackerHostIsJudgedForItsGuestDisksRules(t *testing.T) {
	t.Parallel()

	docker := tier("docker", 2, 4*config.GiB)
	docker.Provider = config.ProviderDocker
	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, []config.Tier{docker})

	reg := testRegistration("dk1", config.ProviderDocker)
	reg.VCPU, reg.Memory = 4, 8*config.GiB
	reg.WireMin, reg.WireVersion, reg.WireMax = 12, GuestDisksWireVersion, GuestDisksWireVersion
	reg.GuestDisks = config.GuestDisksNotApplicable
	if _, err := a.RegisterNode(t.Context(), reg); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if headroom(t, a, "docker") == 0 {
		t.Fatal("an untrusted docker tier was refused a docker host for guest-disks rules it has none of")
	}

	// AND A FIRECRACKER HOST THAT WOULD BE LISTED, in a deployment whose only untrusted tier is
	// docker's: no tier the rule places, so nothing to say.
	guestDisksHost(t, a, "fc1", GuestDisksWireVersion, config.GuestDisksDiffers)
	if hosts, err := a.GuestDisksHosts(t.Context()); err != nil || len(hosts) != 0 {
		t.Fatalf("GuestDisksHosts = %+v, %v; want none where no untrusted tier accepts Firecracker", hosts, err)
	}
}
