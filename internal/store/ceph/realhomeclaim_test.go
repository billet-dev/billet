package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

		deployment := hex.EncodeToString(id[:])

		t.Cleanup(func() {
			if err := realsandbox.DropHomesMarkers(t, deployment); err != nil {
				t.Errorf("%v", err)
			}
		})

		h, err := NewHomes(cfg, deployment)
		if err != nil {
			t.Fatalf("NewHomes: %v", err)
		}

		return h
	}

	a, b := client(), client()
	ctx := t.Context()
	never := func(context.Context) error { return nil }

	// NOTHING OF ANYONE'S THERE BEFORE EACH ROUND, or a marker left by the last would decide it.
	empty := func() {
		t.Helper()

		if claims, err := a.Claims(ctx); err != nil || claims.Ours || len(claims.Others)+len(claims.Homes) != 0 {
			t.Fatalf("the group holds %+v, %v; this test needs one with no home and no marker", claims, err)
		}
	}

	var both, one int

	for range 20 {
		empty()

		var (
			wg   sync.WaitGroup
			errs [2]error
		)

		// BOTH FOUND NO MARKER before either makes its own, or the round proves nothing of two at once.
		var met atomic.Int32

		together := make(chan struct{})

		ready := func(ctx context.Context) error {
			if met.Add(1) == 2 {
				close(together)
			}

			select {
			case <-together:
				return nil
			case <-time.After(time.Minute):
				return errors.New("the other deployment never came to make its marker")
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		for i, h := range []*Homes{a, b} {
			wg.Go(func() { _, errs[i] = h.Claim(ctx, none, ready) })
		}

		wg.Wait()

		refused := 0

		if got := met.Load(); got != 2 {
			t.Fatalf("%d deployments came to mark the group, want both: %v", got, errs)
		}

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

		if err := realsandbox.DropHomesMarkers(t, a.deployment, b.deployment); err != nil {
			t.Fatal(err)
		}
	}

	t.Logf("MEASURED: of 20 rounds, both were refused in %d and one in %d", both, one)

	if _, err := a.Claim(ctx, none, never); err != nil {
		t.Fatalf("the first deployment's mark: %v", err)
	}

	owner := agentauth.Owner{Org: 2436, User: 1}

	if _, err := b.Ensure(ctx, owner, realComputeA); !errors.Is(err, ErrAnotherDeployment) {
		t.Fatalf("a home in another deployment's volume: %v, want it refused", err)
	}

	claims, err := a.Claims(ctx)
	if err != nil || !claims.Ours || len(claims.Others) != 0 || len(claims.Homes) != 0 {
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

	if claims, err := b.Claimed(ctx); err != nil || !claims.Ours || !slices.Equal(claims.Homes, []string{b.Name(owner)}) {
		t.Errorf("the group holds %+v, %v; want it marked, and its one home listed without the marker", claims, err)
	}
}
