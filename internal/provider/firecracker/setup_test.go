package firecracker

import (
	"testing"
)

// A CREATE FROM THE BASE GOLDEN ASKS ITS SETUP IN ITS GUEST'S METADATA WITH ITS CLONE (#1588),
// before the guest is told its checkout, as its clone is; a create that asks none writes the
// key empty, which the guest reads as none asked.
func TestACreatesSetupIsAskedWithItsClone(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup bool
		want  string
	}{
		{name: "asked", setup: true, want: workspaceSetupAsked},
		{name: "not asked", setup: false, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, _ := checkoutHarness(t)
			want := publishWorkspaceGolden(t, h)

			spec := aCloneSpec(t, "main")
			spec.Workspace.Clone.Setup = tc.setup

			vmm, err := launchWorkspace(t, h, spec, want)
			if err != nil {
				t.Fatalf("LaunchWorkspace: %v", err)
			}

			patches := patched(vmm)
			setup, clone, told := patchIndex(patches, workspaceSetupKey), patchIndex(patches, checkoutCloneKey),
				patchIndex(patches, checkoutBytesKey)

			if setup < 0 || clone < 0 || told < 0 || setup > told || clone > told {
				t.Fatalf("the setup was written at PATCH %d, the clone at %d and the checkout told at %d; want both "+
					"before the checkout", setup, clone, told)
			}

			if got := metadataValue(patches[setup].body, workspaceSetupKey); got != tc.want {
				t.Fatalf("the guest would read workspace-setup %q, want %q", got, tc.want)
			}
		})
	}
}

// A WITHDRAWN CLONE WITHDRAWS ITS SETUP: a launch that asks none, over a request an earlier one
// may have written, empties both keys before the guest is told its checkout.
func TestAWithdrawnCloneWithdrawsItsSetup(t *testing.T) {
	t.Parallel()

	h, vmm, _ := launchedFork(t)
	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.CheckoutMarked, res.CloneRequested, res.CloneAsked = false, true, false

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	before := len(patched(vmm))

	if err := h.p.askCloneLocked(t.Context(), j, &res, nil); err != nil {
		t.Fatalf("askCloneLocked: %v", err)
	}

	withdrawn := patched(vmm)[before:]

	i := patchIndex(withdrawn, workspaceSetupKey)
	if i < 0 || metadataValue(withdrawn[i].body, workspaceSetupKey) != "" {
		t.Fatalf("the setup was not withdrawn with the clone: %v", withdrawn)
	}
}
