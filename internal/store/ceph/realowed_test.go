//go:build linux

package ceph

import (
	"context"
	"crypto/rand"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// A VERIFICATION OWED ON A REAL CLUSTER (#2416): recorded with its generation, read by the node that owes it and
// no other, paid once, and never paid after it was taken back or its image failed. Opt-in, as root, because it
// writes to a pool and maps devices: BILLET_REAL_CEPH_OWED=1, with BILLET_CEPH_RBD and BILLET_CEPH_CLI naming the
// rbd and ceph commands and the cluster and pools realsandbox.StoreCeph reads, never production's.
func TestARealVerificationIsPaidOnlyWhileItIsOwed(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_OWED") != "1" {
		t.Skip("BILLET_REAL_CEPH_OWED is unset; this test writes to a real Ceph pool and maps devices")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	// NEVER PRODUCTION'S CLUSTER OR POOLS (#1701), refused before anything is made.
	cfg := realsandbox.Ceph(t, realsandbox.StoreCeph)

	c, err := New(cfg, WithBinary(bin), WithCephBinary(os.Getenv("BILLET_CEPH_CLI")))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const contract = "7"

	image := "billet-test-owed-" + strings.ToLower(rand.Text())
	raw := filepath.Join(t.TempDir(), "root.raw")

	body := make([]byte, 8<<20)
	_, _ = rand.Read(body)

	if err := os.WriteFile(raw, body, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		for _, args := range [][]string{{"snap", "purge", cfg.ImagePool + "/" + image}, {"rm", cfg.ImagePool + "/" + image}} {
			if out, err := exec.CommandContext(ctx, bin, append(realsandbox.CephArgs(cfg), args...)...).CombinedOutput(); err != nil {
				t.Errorf("rbd %v: %v: %s", args, err, out)
			}
		}
	})

	began := time.Now()

	imported := func(after time.Duration) string {
		t.Helper()

		gen, err := c.ImportCompletedGeneration(t.Context(), image, raw, "x86_64", "2.336.0", "", contract, nil, "n1",
			began.Add(after))
		if err != nil {
			t.Fatalf("import: %v", err)
		}

		if owed, found, err := c.OwedVerification(t.Context(), image, contract, "n1"); err != nil || !found || owed.Name != gen {
			t.Fatalf("n1 owes %+v, %t (%v), want %s", owed, found, err, gen)
		}

		return gen
	}
	probe := func(gen string) Probed {
		t.Helper()

		probed, err := c.Probing(t.Context(), image, gen)
		if err != nil {
			t.Fatalf("probing %s: %v", gen, err)
		}

		return probed
	}
	record := func(probed Probed, node string) error {
		return c.RecordVerification(t.Context(), probed, "", contract, true, false, node, time.Now())
	}
	settled := func(gen string, verified bool) {
		t.Helper()

		if owed, found, err := c.OwedVerification(t.Context(), image, contract, "n1"); err != nil || found {
			t.Fatalf("n1 still owes %+v, %t (%v)", owed, found, err)
		}

		marked, err := c.VerifiedGenerations(t.Context(), image)
		if err != nil || marked[gen] != verified {
			t.Fatalf("the verified generations are %v (%v), want %s verified %t", marked, err, gen, verified)
		}
	}

	// PAID BY THE NODE THAT OWES IT ALONE.
	first := imported(0)

	if owed, found, err := c.OwedVerification(t.Context(), image, contract, "n2"); err != nil || found {
		t.Fatalf("n2 owes %+v, %t (%v), want nothing", owed, found, err)
	}

	if err := record(probe(first), "n2"); err == nil {
		t.Fatal("a node that owed nothing recorded it")
	}

	if err := record(probe(first), "n1"); err != nil {
		t.Fatalf("record: %v", err)
	}

	settled(first, true)

	// TAKEN BACK, or its image's own failure: never paid after.
	for i, settle := range []func(gen string) error{
		func(gen string) error { return c.UnmarkVerified(t.Context(), image+"@"+gen) },
		func(gen string) error { return c.ForgiveVerification(t.Context(), probe(gen)) },
	} {
		gen := imported(time.Duration(i+1) * time.Second)

		probed := probe(gen)

		if err := settle(gen); err != nil {
			t.Fatalf("settle %s: %v", gen, err)
		}

		if err := record(probed, "n1"); err == nil {
			t.Fatalf("%s was recorded though nothing is owed for it any more", gen)
		}

		settled(gen, false)
	}

	// TAKEN BACK WHILE A PROBE NOBODY OWED RAN (#2497): refused, and recorded by one begun after it.
	probed := probe(first)
	if err := c.UnmarkVerified(t.Context(), image+"@"+first); err != nil {
		t.Fatal(err)
	}

	if err := record(probed, ""); err == nil || !strings.Contains(err.Error(), "unpromoted while") {
		t.Fatalf("a probe an unpromote crossed answered %v", err)
	}

	settled(first, false)

	if again := probe(first); !again.Withdrawn() || record(again, "") != nil || probe(first).Withdrawn() {
		t.Fatal("a verification begun after the unpromote was not recorded over it")
	}

	settled(first, true)

	// A NAME LEFT WITH ITS FIELDS IS NOT USED AGAIN, and one used again is another generation.
	probed = probe(first)
	if _, err := c.rbdCmd(t.Context(), false, "-p", c.cfg.ImagePool, "snap", "rm", image+"@"+first); err != nil {
		t.Fatal(err)
	}

	if _, err := c.ImportCompletedGeneration(t.Context(), image, raw, "x86_64", "2.336.0", "", contract, nil, "n1",
		began); err == nil || !strings.Contains(err.Error(), "still records") {
		t.Fatalf("an import into a name with fields answered %v", err)
	}

	left, err := c.generationFields(t.Context(), image, first)
	if err != nil || len(left) == 0 {
		t.Fatalf("%s left %v (%v)", first, left, err)
	}

	c.removeGenerationMetadata(t.Context(), image, first, slices.Collect(maps.Keys(left))...)

	if again := imported(0); again != first {
		t.Fatalf("imported %s, want %s again", again, first)
	}

	if err := record(probed, ""); err == nil || !strings.Contains(err.Error(), "another generation") {
		t.Fatalf("a verdict of the earlier %s answered %v", first, err)
	}

	if err := c.ForgiveVerification(t.Context(), probed); err != nil {
		t.Fatal(err)
	}

	if owed, found, err := c.OwedVerification(t.Context(), image, contract, "n1"); err != nil || !found || owed.Name != first {
		t.Fatalf("n1 owes %+v, %t (%v), want %s still owed", owed, found, err, first)
	}
}
