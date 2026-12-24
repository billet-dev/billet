package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
)

const (
	oldFSID  = "0b7e5a40-d93c-4e23-8289-ff75d0d39b85"
	oldPlace = "cephfs " + oldFSID + " homes/billet"
)

// fakeKeyReader is a cluster fsid whose keys are gone but where gone says otherwise; asked records each question.
type fakeKeyReader struct {
	fsid   string
	pinErr error
	gone   map[string]error
	asked  []string
}

func (f *fakeKeyReader) Pin(ctx context.Context) (context.Context, string, error) {
	return ctx, f.fsid, f.pinErr
}

func (f *fakeKeyReader) Gone(_ context.Context, place, entity, compute string) error {
	f.asked = append(f.asked, place+" "+entity+" "+compute)

	return f.gone[place]
}

// A KEY IS SETTLED BY HAND ONLY WHERE THE CONTROL PLANE CANNOT REVOKE IT, AND ONLY ON ITS CLUSTER'S WORD (#1280);
// every refusal leaves it owed.
func TestAHomeKeyIsSettledOnlyOnProofAndOnlyWhereTheControllerCannot(t *testing.T) {
	t.Parallel()

	const compute = "00112233445566778899aabbccddeeff"

	entity := fakeEntity(compute)
	group := "cephfs " + oldFSID + " homes/older"
	third := "cephfs 11115a40-d93c-4e23-8289-ff75d0d39b85 homes/billet"
	silent := errors.New("the monitors did not answer")

	for name, tc := range map[string]struct {
		places    []string
		own       *fakeCephHomes
		reader    fakeKeyReader
		says      string
		asked     int
		left      []string
		elsewhere int
		// controllers counts the keys left to the control plane.
		controllers int
	}{
		"the homes moved": {places: []string{oldPlace}, own: &fakeCephHomes{place: cephPlace},
			reader: fakeKeyReader{fsid: oldFSID}, asked: 1},
		"the homes turned off": {places: []string{oldPlace}, reader: fakeKeyReader{fsid: oldFSID}, asked: 1},
		"another name now": {places: []string{oldPlace}, own: &fakeCephHomes{place: oldPlace, renamed: true},
			reader: fakeKeyReader{fsid: oldFSID}, asked: 1},
		"two groups of one cluster, and another cluster": {places: []string{group, oldPlace, third},
			reader: fakeKeyReader{fsid: oldFSID}, asked: 2, left: []string{third}, elsewhere: 1},
		"the controller's own": {places: []string{oldPlace}, own: &fakeCephHomes{place: oldPlace},
			reader: fakeKeyReader{fsid: oldFSID}, says: "revokes client." + entity + " itself", left: []string{oldPlace},
			elsewhere: 1, controllers: 1},
		"the controller's beside one it left": {places: []string{group, oldPlace}, own: &fakeCephHomes{place: oldPlace},
			reader: fakeKeyReader{fsid: oldFSID}, asked: 1, left: []string{oldPlace}, elsewhere: 1, controllers: 1},
		"the controller's beside one on a cluster not named": {places: []string{oldPlace, third},
			own: &fakeCephHomes{place: oldPlace}, reader: fakeKeyReader{fsid: oldFSID},
			says: "key was given at " + third, left: []string{oldPlace, third}, elsewhere: 2, controllers: 1},
		"where the controller's are untold": {places: []string{oldPlace}, own: &fakeCephHomes{whereErr: silent},
			reader: fakeKeyReader{fsid: oldFSID}, says: "own homes are could not be told", left: []string{oldPlace}},
		"another cluster": {places: []string{oldPlace}, reader: fakeKeyReader{fsid: cephTestFSID},
			says: "the cluster named is " + cephTestFSID + ", and compute " + compute + "'s key was given at " + oldPlace,
			left: []string{oldPlace}, elsewhere: 1},
		"the cluster untold": {places: []string{oldPlace}, reader: fakeKeyReader{pinErr: silent},
			says: "which cluster was named could not be told", left: []string{oldPlace}},
		"one of two not proved gone": {places: []string{oldPlace, group},
			reader: fakeKeyReader{fsid: oldFSID, gone: map[string]error{group: silent}}, says: silent.Error(), asked: 2,
			left: []string{oldPlace, group}},
		"no key": {reader: fakeKeyReader{fsid: oldFSID}, says: "holds no home key of compute"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, _, _, _, a := cephHomesController(t)

			for _, p := range tc.places {
				if _, err := a.RecordForgottenHomeKeys(t.Context(), p, alloc.HomeOwner{Org: 9919, User: 583231},
					[]alloc.HomeKey{{Compute: compute, Entity: entity}}); err != nil {
					t.Fatalf("RecordForgottenHomeKeys: %v", err)
				}
			}

			var own controllerHomeKeys
			if tc.own != nil {
				own = tc.own
			}

			out, err := settleHomeKey(t.Context(), a, own, &tc.reader, compute, "operator ana")

			if tc.says == "" && err != nil {
				t.Fatalf("settleHomeKey: %v", err)
			}

			if tc.says != "" && (!errors.Is(err, ErrHomeKeyNotSettled) || !strings.Contains(err.Error(), tc.says)) {
				t.Fatalf("settleHomeKey = %v, want it refused saying %q", err, tc.says)
			}

			if len(tc.reader.asked) != tc.asked {
				t.Errorf("the cluster was asked %q, want %d questions", tc.reader.asked, tc.asked)
			}

			controllers := 0
			for i := range out.Left {
				if out.Left[i].Controllers {
					controllers++
				}
			}

			if controllers != tc.controllers {
				t.Errorf("%d keys left to the control plane, want %d", controllers, tc.controllers)
			}

			left := keysOwed(t, a, compute)
			slices.Sort(left)
			slices.Sort(tc.left)

			if !slices.Equal(left, tc.left) || len(out.Settled) != len(tc.places)-len(tc.left) ||
				len(out.Left) != tc.elsewhere {
				t.Errorf("owed at %q, settled %d and elsewhere %d; want owed at %q and elsewhere %d", left, len(out.Settled),
					len(out.Left), tc.left, tc.elsewhere)
			}

			if by, err := a.SettledComputeHomes(t.Context(), 10); err != nil || len(by) != len(out.Settled) ||
				len(by) > 0 && by[0].RevokedBy != "operator ana" {
				t.Errorf("SettledComputeHomes = %+v, %v, want the %d settled by ana", by, err, len(out.Settled))
			}
		})
	}
}

// A RUNNING COMPUTE'S KEY IS REFUSED BEFORE ANY CLUSTER IS ASKED, and one settled already is said as that.
func TestARunningComputesHomeKeyIsNeverSettled(t *testing.T) {
	t.Parallel()

	ctl, _, homes, _, a := cephHomesController(t)
	homes.set(func(f *fakeCephHomes) { f.place = oldPlace })
	c := runningWorkspace(t, ctl, a).CurrentCompute

	// ANOTHER COMPUTE'S KEY IS OWED AND CLOSED, which says nothing of the running one's.
	const gone = "00112233445566778899aabbccddeeff"

	if _, err := a.RecordForgottenHomeKeys(t.Context(), oldPlace, alloc.HomeOwner{Org: 9919, User: 583231},
		[]alloc.HomeKey{{Compute: gone, Entity: fakeEntity(gone)}}); err != nil {
		t.Fatalf("RecordForgottenHomeKeys: %v", err)
	}

	reader := &fakeKeyReader{fsid: oldFSID}
	if _, err := settleHomeKey(t.Context(), a, nil, reader, c, "operator ana"); !errors.Is(err,
		ErrHomeKeyNotSettled) || !strings.Contains(err.Error(), "is not proved gone") || len(reader.asked) != 0 {
		t.Fatalf("a running compute's key: %v after asking %q", err, reader.asked)
	}

	if got := keysOwed(t, a, c); len(got) != 1 {
		t.Fatalf("the running compute's key is owed at %v, want its place", got)
	}

	if _, err := settleHomeKey(t.Context(), a, nil, reader, gone, "operator ana"); err != nil {
		t.Fatalf("settleHomeKey: %v", err)
	}

	if _, err := settleHomeKey(t.Context(), a, nil, reader, gone, "operator bo"); err == nil ||
		!strings.Contains(err.Error(), "recorded revoked already") {
		t.Fatalf("a key settled twice: %v", err)
	}
}

// A LEDGER NOT PROVED THIS DEPLOYMENT'S SETTLES NOTHING.
func TestAHomeKeyIsSettledOnlyInThisDeploymentsLedger(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}

	if _, err := SettleHomeKey(t.Context(), cfg, nil, nil, cephCompute, HomeKeyCluster{}, "operator ana"); err == nil ||
		!strings.Contains(err.Error(), "holds no deployment identity") {
		t.Fatalf("a host with no identity: %v", err)
	}
}
