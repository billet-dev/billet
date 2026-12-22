package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/realsandbox"
)

// ONE DEPLOYMENT A VOLUME, ON A REAL CLUSTER (#2436): two deployments that mark one group at once are never both told
// it is theirs, over many rounds; one that finds the other's marker is refused and leaves none of its own; and once
// the other's is removed by its exact name, as the operator's page says, it is given its home.
//
// The cluster, the identity (with ceph.ProvisioningCaps and no more) and the variables are
// TestAnOwnersHomeIsClosedToAnotherOwner's, and BILLET_TEST_CEPHFS_CLAIM=1 asks for it, since the group must be
// one no other test uses meanwhile and hold no home.
func TestARealVolumeIsOneDeployments(t *testing.T) {
	if os.Getenv("BILLET_TEST_CEPHFS_CLAIM") != "1" {
		t.Skip("BILLET_TEST_CEPHFS_CLAIM is not 1; this test marks a real homes group as two deployments'")
	}

	fs, group := os.Getenv("BILLET_TEST_CEPHFS_FS"), os.Getenv("BILLET_TEST_CEPHFS_GROUP")

	user := os.Getenv("BILLET_TEST_CEPHFS_USER")
	if user == "" {
		user = config.DefaultHomesUser(fs, group)
	}

	cfg := config.CephFSHomesConfig{ConfPath: realsandbox.Homes(t), FS: fs, Group: group, User: user,
		KeyringPath: os.Getenv("BILLET_TEST_CEPHFS_KEYRING"), Size: 100 * config.MiB}

	client := func() *Homes {
		t.Helper()

		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			t.Fatal(err)
		}

		h, err := NewHomes(cfg, hex.EncodeToString(id[:]))
		if err != nil {
			t.Fatalf("NewHomes: %v", err)
		}

		return h
	}

	a, b := client(), client()
	ctx := t.Context()
	never := func(context.Context) error { return nil }

	if names, err := a.HomeNames(ctx); err != nil || len(names) != 0 {
		t.Fatalf("the group holds the homes %v, %v; this test needs one that holds none", names, err)
	}

	var both, one int

	for range 20 {
		var (
			wg   sync.WaitGroup
			errs [2]error
		)

		for i, h := range []*Homes{a, b} {
			wg.Go(func() { errs[i] = h.Claim(ctx, none, never) })
		}

		wg.Wait()

		refused := 0

		for _, err := range errs {
			switch {
			case errors.Is(err, ErrAnotherDeployment):
				refused++
			case err != nil:
				t.Fatalf("Claim: %v", err)
			}
		}

		switch refused {
		case 0:
			t.Fatal("two deployments that marked one group at once were both told it is theirs")
		case 1:
			one++
		default:
			both++
		}

		realsandbox.DropHomesMarkers(t)
	}

	t.Logf("MEASURED: of 20 rounds, both were refused in %d and one in %d", both, one)

	if err := a.Claim(ctx, none, never); err != nil {
		t.Fatalf("the first deployment's mark: %v", err)
	}

	owner := agentauth.Owner{Org: 2436, User: 1}

	if _, err := b.Ensure(ctx, owner, realComputeA); !errors.Is(err, ErrAnotherDeployment) {
		t.Fatalf("a home in another deployment's volume: %v, want it refused", err)
	}

	claims, err := a.Claims(ctx)
	if err != nil || !claims.Ours || len(claims.Others) != 0 || len(claims.homes) != 0 {
		t.Fatalf("after the refusal the group holds %+v, %v, want the first deployment's marker alone", claims, err)
	}

	// THE WAY OUT, by the exact name.
	if _, err := b.cmd(ctx, "fs", "subvolume", "rm", fs, deploymentMarker+a.deployment, "--group_name", group); err != nil {
		t.Fatalf("remove the first deployment's marker: %v", err)
	}

	t.Cleanup(func() {
		ctx := context.WithoutCancel(ctx)

		err := b.Revoke(ctx, owner, realComputeA)
		if err == nil {
			var state HomeState
			if state, err = b.State(ctx, owner); err == nil {
				err = b.Remove(ctx, owner, state, realRemoval, readyNow)
			}
		}

		if err != nil {
			t.Errorf("LEFT, the home %s: %v", b.Name(owner), err)
		}
	})

	if _, err := b.Ensure(ctx, owner, realComputeA); err != nil {
		t.Fatalf("a home once the other's marker is gone: %v", err)
	}

	names, err := b.HomeNames(ctx)
	if ours, cerr := b.Claimed(ctx); err != nil || cerr != nil || !ours || !slices.Equal(names, []string{b.Name(owner)}) {
		t.Errorf("claimed %v, %v; homes %v, %v; want it marked, and its one home listed without the marker", ours, cerr,
			names, err)
	}
}
