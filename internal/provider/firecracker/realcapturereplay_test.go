package firecracker

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// A REAL CAPTURE ASKED AGAIN AFTER IT PUBLISHED (#1434), THROUGH THE REAL JAILER AND A REAL
// CLUSTER: what the fix depends on, measured, and the fix.
//
// A golden build is launched and captured, which leaves its guest paused. Its hold is then
// dialled within a short bound, which a paused guest's vsock does not answer: the fact a retry
// used to wait on, said with how long it was given. The capture asked again answers the same
// evidence within seconds, asking nothing of the guest, and the hold an application's build is
// polled through answers the paused build held.
//
// It skips wherever requireRealHost does.
func TestRealFirecrackerACaptureAskedAgainAnswersWhatItPublished(t *testing.T) {
	env, ok := requireRealHost(t)
	if !ok {
		return
	}

	p, err := New(selftestDeployment, env.cfg, env.disk, WithBootWait(20*time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	builder := provider.InstanceName(env.lease)
	name := "selftest-replay-" + env.lease[:12]

	// IN REVERSE: the published snapshot, then the builder, then the golden's system disk,
	// which is the builder's clone renamed.
	t.Cleanup(func() {
		if err := env.disk.removeGolden(context.WithoutCancel(t.Context()), goldenDiskPrefix+env.lease); err != nil {
			t.Errorf("remove the golden's system disk: %v", err)
		}
	})

	t.Cleanup(func() { destroyWithin(t, p, builder, "cleanup the builder") })

	t.Cleanup(func() {
		if err := os.RemoveAll(filepath.Join(p.snapshotsDir(), name)); err != nil {
			t.Errorf("remove the published snapshot: %v", err)
		}
	})

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: builder, Image: env.image, VCPU: 2, Memory: 1 * config.GiB,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the builder: %v", err)
	}

	first, err := p.Capture(t.Context(), builder, name, theScope)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	// WHAT A RETRY USED TO WAIT ON: the paused guest's hold, dialled within a bound.
	const bound = 5 * time.Second

	dialCtx, cancel := context.WithTimeout(t.Context(), bound)
	dialStarted := time.Now()
	dialErr := p.askOnce(dialCtx, builder, holdExchange, func(io.Reader) error { return nil })

	cancel()

	t.Logf("MEASURED: the paused guest's hold, dialled within %s, answered %v after %s", bound, dialErr,
		time.Since(dialStarted).Round(time.Millisecond))

	if dialErr == nil {
		t.Errorf("a paused guest's hold answered a connection")
	}

	replayStarted := time.Now()

	replayCtx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	again, err := p.Capture(replayCtx, builder, name, theScope)
	if err != nil {
		t.Fatalf("Capture asked again: %v", err)
	}

	t.Logf("MEASURED: the capture asked again answered in %s", time.Since(replayStarted).Round(time.Millisecond))

	if !sameEvidence(first, again) {
		t.Errorf("the capture asked again answered %+v, want what it published, %+v", again, first)
	}

	hold, err := p.GoldenHold(t.Context(), builder)
	if err != nil || hold.State != provider.HoldHeld {
		t.Errorf("GoldenHold over the published, paused builder = %+v, %v, want held", hold, err)
	}
}
