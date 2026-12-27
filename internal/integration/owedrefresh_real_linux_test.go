package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/imageaccept"
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// THE NEXT REFRESH BOOTS A GENERATION AN INTERRUPTED ONE LEFT UNVERIFIED, on a real host (#2416): the billet binary's
// own `images refresh`, over an image of the test's own holding one generation this node owes a verification, whose
// guest boots, runs its container and is marked verified, with nothing left owed. A second refresh boots nothing. The
// generation is an RBD clone of one the cluster already holds, so nothing is downloaded: the channel is made
// unreachable, which each refresh reports after it has paid what it owes. Run in a sandbox of its own
// (internal/realsandbox). Needs:
//
//   - BILLET_REAL_OWED_IMAGE: a generation the cluster holds, image@generation, of this billet's guest contract; it is
//     only cloned from;
//   - BILLET_REAL_OWED_BINARY: the billet to run;
//   - BILLET_TEST_KERNEL: the kernel that generation records, by the name it records;
//   - the throwaway cluster's variables (realsandbox.TestCeph), and a -timeout of 40m or longer.
func TestRealRefreshVerifiesWhatAnInterruptedOneLeft(t *testing.T) {
	const (
		refreshBound, cleanupBound = 12 * time.Minute, 8 * time.Minute
		budget                     = 2*refreshBound + cleanupBound + 5*time.Minute
	)

	if os.Geteuid() != 0 {
		t.Skip("not root: a verification boots a microVM")
	}

	source := requiredEnv(t, "BILLET_REAL_OWED_IMAGE", "a generation the cluster holds, image@generation")
	binary := requiredEnv(t, "BILLET_REAL_OWED_BINARY", "the billet to run")
	kernel := requiredEnv(t, "BILLET_TEST_KERNEL", "the kernel that generation records")

	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skipf("no /dev/kvm: %v", err)
	}

	cephCfg := purgeableCeph(t)

	sandbox, ok := realsandbox.Enter(t)
	if !ok {
		return
	}

	if sandbox.RBD == "" {
		t.Fatal("the sandbox has no rbd, and this host's ceph pools were named")
	}

	if deadline, ok := t.Deadline(); ok && time.Until(deadline) < budget {
		t.Fatalf("this test may need %s, its cleanup included, and has %s; run it with a longer -timeout", budget,
			time.Until(deadline).Round(time.Minute))
	}

	from, generation, _ := strings.Cut(source, "@")
	image, deployment := "billet-real-owed-"+sandbox.Tag(), freshLease(t)
	spec := cephCfg.ImagePool + "/" + image

	rbd := func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, sandbox.OwnRBD(), append(realsandbox.CephArgs(cephCfg), args...)...)
		cmd.WaitDelay = 10 * time.Second

		return cmd.Output()
	}
	must := func(args ...string) []byte {
		t.Helper()

		out, err := rbd(t.Context(), args...)
		if err != nil {
			t.Fatalf("rbd %s: %v", strings.Join(args, " "), err)
		}

		return out
	}

	client, err := ceph.New(cephCfg, ceph.WithDeployment(deployment), ceph.WithBinary(sandbox.RBD),
		ceph.WithCephBinary(sandbox.Ceph))
	if err != nil {
		t.Fatal(err)
	}

	// THE PROBES' ROOTS FIRST, then the image they were cloned from, by its own name and never while it is mapped.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), cleanupBound)
		defer cancel()

		if _, err := client.PurgeTrash(ctx); err != nil {
			t.Errorf("purge the probes' discards: %v", err)
		}

		if !imageListed(ctx, t, rbd, cephCfg.ImagePool, image) {
			return
		}

		for device, mapped := range mappedIn(ctx, t, rbd, cephCfg) {
			if mapped == spec {
				t.Errorf("%s is still mapped at %s, so it is left; remove it by hand once nothing maps it", spec, device)

				return
			}
		}

		for _, args := range [][]string{{"snap", "purge", spec}, {"rm", spec}} {
			if _, err := rbd(ctx, append([]string{"--rbd_blocklist_on_break_lock", "false"}, args...)...); err != nil {
				t.Errorf("rbd %s: %v", strings.Join(args, " "), err)
			}
		}
	})

	// THE IMAGE AS AN INTERRUPTED REFRESH LEFT IT: everything the source records of the generation, and the debt.
	must("clone", cephCfg.ImagePool+"/"+source, spec)

	var recorded map[string]string
	if err := json.Unmarshal(must("--format", "json", "image-meta", "list", cephCfg.ImagePool+"/"+from),
		&recorded); err != nil {
		t.Fatalf("what %s records: %v", from, err)
	}

	for key, value := range recorded {
		field, ok := strings.CutSuffix(key, "."+generation)
		if ok && field != ceph.VerifiedKey && field != ceph.OwedKey {
			must("image-meta", "set", spec, key, value)
		}
	}

	node := "real-pull-" + sandbox.Tag()
	must("image-meta", "set", spec, ceph.OwedKey+"."+generation, node)
	must("snap", "create", spec+"@"+generation)

	// THE NODE: the deployment accepts exactly what the generation was completed with, or it is a pull's to replace.
	dir := t.TempDir()
	cfgPath, _ := writePullHost(t, dir, deployment, sandbox, cephCfg)

	components, _, err := client.Components(t.Context(), image, generation)
	if err != nil {
		t.Fatal(err)
	}

	if err := imageaccept.Write(filepath.Join(dir, "state"), deployment, true,
		slices.Sorted(maps.Keys(components.Installed)), time.Now()); err != nil {
		t.Fatal(err)
	}

	kernelName, paired, err := client.Kernel(t.Context(), image, generation)
	if err != nil || !paired {
		t.Fatalf("%s records the kernel %q, %t (%v); this test boots it as a node would", source, kernelName, paired, err)
	}

	if filepath.Base(kernel) != kernelName {
		t.Fatalf("BILLET_TEST_KERNEL is %s, and %s records %s", kernel, source, kernelName)
	}

	bytes, err := os.ReadFile(kernel)
	if err != nil {
		t.Fatal(err)
	}

	// READABLE BY ANYONE, as a pull installs it: a jail's kernel is a link to this file, which its VMM opens as the
	// jail's own uid.
	copied := filepath.Join(dir, "kernels", kernelName)
	if err := os.WriteFile(copied, bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(copied, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := os.OpenFile(cfgPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = fmt.Fprintf(cfg, "tiers:\n  - label: real-owed\n    provider: firecracker\n    vcpu: 2\n    memory: 4GiB\n"+
		"    image: %s@verified\n", image)
	if closeErr := cfg.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}

	before := mappedIn(t.Context(), t, rbd, cephCfg)
	refresh := func() string {
		t.Helper()

		ctx, cancel := context.WithTimeout(t.Context(), refreshBound)
		defer cancel()

		cmd := exec.CommandContext(ctx, binary, "images", "refresh", "--config", cfgPath)
		// NOTHING IS PULLED: the channel, and GitHub's word on the runner, are asked through a proxy nothing answers at.
		cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"),
			"HTTPS_PROXY=http://127.0.0.1:9", "HTTP_PROXY=http://127.0.0.1:9", "NO_PROXY=")
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 2 * time.Minute

		started := time.Now()
		out, err := cmd.CombinedOutput()
		t.Logf("the refresh ran %s (%v) and said:\n%s", time.Since(started).Round(time.Second), err, out)

		// THE CHANNEL'S FAILURE IS THE ONLY ONE.
		if err == nil || !strings.Contains(string(out), "127.0.0.1:9") {
			t.Errorf("the refresh answered %v, want the channel it could not reach", err)
		}

		return string(out)
	}

	const paying = "which an earlier pull imported and did not verify"

	if out := refresh(); !strings.Contains(out, paying) || !strings.Contains(out, "recorded "+image+"@"+generation+" as verified") {
		t.Fatal("the refresh did not verify what it owed")
	}

	if owed, found, err := client.OwedVerification(t.Context(), image, realGuestContract(t, client, image, generation),
		node); err != nil || found {
		t.Errorf("the node still owes %+v, %t (%v)", owed, found, err)
	}

	if verified, err := client.VerifiedGenerations(t.Context(), image); err != nil || !verified[generation] {
		t.Errorf("the verified generations are %v (%v), want %s", verified, err, generation)
	}

	if out := refresh(); strings.Contains(out, paying) || strings.Contains(out, "as verified") {
		t.Error("a second refresh verified it again")
	}

	for device, mapped := range mappedIn(t.Context(), t, rbd, cephCfg) {
		if before[device] != mapped {
			t.Errorf("the refreshes left %s mapped at %s", mapped, device)
		}
	}
}

// realGuestContract is the contract a generation records, which this test's billet must speak.
func realGuestContract(t *testing.T, client *ceph.Client, image, generation string) string {
	t.Helper()

	contract, recorded, err := client.GuestContract(t.Context(), image, generation)
	if err != nil || !recorded {
		t.Fatalf("%s@%s records the contract %q, %t (%v)", image, generation, contract, recorded, err)
	}

	return contract
}
