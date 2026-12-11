package config

import (
	"strings"
	"testing"
)

// A NODE DRAINS UNLESS IT SAYS OTHERWISE, AND SAYS ONLY ONE OTHER THING (#374).
// Absent and "drain" are the drain every node always did; "handoff" leaves the
// compute for the next node process; anything else is refused when the file is
// read, not at the stop that needed it.
func TestANodeDrainsOnStopUnlessItSaysHandoff(t *testing.T) {
	t.Parallel()

	for key, want := range map[string]bool{
		"drain_timeout: 6h": false,
		"stop: drain":       false,
		"stop: handoff":     true,
	} {
		cfg, err := Load(writeConfig(t, withNodeKey(key)))
		if err != nil {
			t.Fatalf("Load %q: %v", key, err)
		}
		got, err := cfg.Node.HandsOverOnStop()
		if err != nil || got != want {
			t.Errorf("%q: hands over = %v, %v; want %v", key, got, err, want)
		}
	}

	if _, err := Load(writeConfig(t, withNodeKey("stop: sideways"))); err == nil ||
		!strings.Contains(err.Error(), "node.stop") {
		t.Errorf("an unknown node.stop was accepted: %v", err)
	}
}

// AND ONLY A NODE WHOSE COMPUTE OUTLIVES ITS SERVICE MAY HAND OVER: Firecracker's VMMs, and
// an EC2 instance or a CodeBuild build, which are not on its host (#1880); a container or a
// Tart VM ends with the service. An EC2 node's configuration that hands over loads.
func TestOnlyANodeWhoseComputeOutlivesItMayHandOver(t *testing.T) {
	t.Parallel()

	for provider, want := range map[ProviderKind]bool{
		ProviderFirecracker: true, ProviderEC2: true, ProviderCodeBuild: true,
		ProviderDocker: false, ProviderTart: false,
	} {
		if got := HandsOverCompute(provider); got != want {
			t.Errorf("%s hands over compute: %v, want %v", provider, got, want)
		}
	}

	ec2 := cloudConfig(t, "  state_dir: /var/lib/billet/node\n", "  state_dir: /var/lib/billet/node\n  stop: handoff\n")

	cfg, err := Load(writeConfig(t, ec2))
	if err != nil {
		t.Fatalf("an EC2 node set to hand over was refused: %v", err)
	}

	if handOver, err := cfg.Node.HandsOverOnStop(); err != nil || !handOver {
		t.Errorf("an EC2 node set to hand over hands over %v, %v", handOver, err)
	}

	docker := `
node:
  name: epyc-1
  server_addr: 127.0.0.1:7717
  provider: docker
  state_dir: /var/lib/billet/node
  stop: handoff
`
	if _, err := Load(writeConfig(t, docker)); err == nil ||
		!strings.Contains(err.Error(), "node.stop: handoff needs node.provider: firecracker, ec2 or codebuild") {
		t.Errorf("a docker node set to hand over was accepted: %v", err)
	}
	if _, err := Load(writeConfig(t, strings.Replace(docker, "  stop: handoff\n", "  stop: drain\n", 1))); err != nil {
		t.Errorf("a docker node that drains was refused: %v", err)
	}
}
