package app

import (
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// THE ACCEPTANCE LANE'S LIMIT ON A RENDERED PRELUDE LEAVES ROOM FOR THE REST OF THE BOOT:
// a prelude that packs to the size scripts/acceptance/matrix-host.sh accepts (#1558), with
// room beyond it for gzip's own build packing it a little larger than this one, wrapped
// and followed by the join's line with every init_arg the lane's pool hands its hosts and
// a full-length order, token and fingerprint, is a boot PoolBoot builds within EC2's user
// data. The scripts tests render the collection's own prelude under that limit, so
// between them a prelude that would not fit fails a pull request, never a dispatch.
func TestTheLanesPreludeLimitLeavesRoomForTheJoin(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile("../../scripts/acceptance/matrix-host.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`if \[ "\$size" -gt (\d+) \]`).FindSubmatch(script)
	if m == nil {
		t.Fatal("matrix-host.sh names no limit on the rendered prelude")
	}
	limit, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}

	// THE LARGEST PRELUDE THAT PACKS WITHIN THE LIMIT AND ITS SLACK, by bisection.
	const slack = 128
	packedLen := func(n int) int {
		packed, err := packPrelude(incompressible(n))
		if err != nil {
			t.Fatal(err)
		}

		return len(packed)
	}
	lo, hi := 0, 4*maxBootPayload
	for hi-lo > 1 {
		if mid := (lo + hi) / 2; packedLen(mid) <= limit+slack {
			lo = mid
		} else {
			hi = mid
		}
	}
	prelude := incompressible(lo)
	if packedLen(lo) < limit {
		t.Fatalf("the largest prelude found packs to %d bytes, under the lane's %d", packedLen(lo), limit)
	}
	cfg := &config.Config{GitHub: &config.GitHubConfig{Org: "billet-testbed"}, Server: &config.ServerConfig{
		BootstrapListen: "10.77.0.10:7718", Pool: &config.PoolConfig{JoinServer: "10.77.0.10:7717",
			InitArgs: []string{"--kernel-image=/var/lib/billet/kernels/vmlinux", "--ceph-user=billet",
				"--ceph-keyring=/etc/ceph/ceph.client.billet.keyring", "--site=aws-us-west-2a",
				"--ebs-s3-region=us-west-2", "--ebs-s3-availability-zone=us-west-2a",
				"--ebs-s3-bucket=acceptance-cache-123456789012", "--ebs-s3-prefix=billet-cache",
				"--ebs-s3-kms-key-id=arn:aws:kms:us-west-2:123456789012:key/00000000-0000-0000-0000-000000000000",
				"--cache-listen=10.240.0.1:7718", "--cache-guest-endpoint=http://10.240.0.1:7718"}}}}
	boot, err := PoolBoot(cfg, prelude, "SHA256:"+strings.Repeat("A", 43), "p0123456789ab", strings.Repeat("a", 32),
		// THE LANE RUNS A BUILD OF ONE COMMIT, whose hosts are held to its pseudo-version (#1558).
		PoolHostRelease{Version: "v0.58.1-0.20261205123456-abcdef123456"})
	if err != nil {
		t.Fatalf("a prelude packing to %d bytes, which the lane accepts, makes a boot the control plane "+
			"refuses: %v", packedLen(lo), err)
	}
	t.Logf("a prelude packing to %d bytes makes a %d-byte boot of EC2's %d", packedLen(lo), len(boot), maxBootPayload)
}

// THE LANE MEASURES AS THE PLANE PACKS, within the slack above: the collection's own
// prelude, rendered as the lane renders it (its comments and leading tabs gone), packed
// by the plane is no more than 128 bytes longer than `gzip -9n | base64` makes it, which
// is what scripts/acceptance/matrix-host.sh measures. Shell text is what the two
// compressors differ on most, and incompressible digests least.
func TestTheLanesPackerMeasuresAsThePlanePacks(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"gzip", "base64"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("this test measures with %s, which is not on PATH", tool)
		}
	}
	template, err := os.ReadFile("../../ansible_collections/junioryono/billet/examples/pool-host-prelude/prelude.sh")
	if err != nil {
		t.Fatal(err)
	}
	var rendered strings.Builder
	for i, line := range strings.Split(string(template), "\n") {
		if i == 0 || strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			continue
		}
		rendered.WriteString(strings.TrimLeft(line, "\t") + "\n")
	}
	ours, err := packPrelude(rendered.String())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "bash", "-c", "set -o pipefail; gzip -9n | base64")
	cmd.Stdin = strings.NewReader(rendered.String())
	theirs, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	// LINE BREAKS ASIDE, which base64 places differently on a Mac.
	o, g := len(strings.ReplaceAll(ours, "\n", "")), len(strings.ReplaceAll(string(theirs), "\n", ""))
	if o > g+128 {
		t.Fatalf("the plane packs the collection's prelude to %d bytes and the lane measures %d", o, g)
	}
	t.Logf("the collection's prelude packs to %d bytes here and %d by gzip", o, g)
}
