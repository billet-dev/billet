package config

import (
	"strings"
	"testing"
)

// A FIRECRACKER NODE WITH node.ebs_s3 RUNS WITH THE DEFAULT STATE DIRECTORY, beneath which
// the host's udev rule reads the marks of its cache volumes at a fixed path (#1719); an
// ec2 node, whose volumes attach to its jobs' instances, and a node without the store may
// keep their state anywhere, and the parse refuses none of them.
func TestAFirecrackerNodeWithEBSS3RunsWithTheDefaultStateDir(t *testing.T) {
	t.Parallel()

	store := &EBSS3Config{Region: "us-west-2", AvailabilityZone: "us-west-2a", Bucket: "billet-cache-example"}
	for name, tc := range map[string]struct {
		node    *NodeConfig
		refused bool
	}{
		"firecracker, the default":         {&NodeConfig{Provider: ProviderFirecracker, StateDir: "/var/lib/billet/node", EBSS3: store}, false},
		"firecracker, the default unclean": {&NodeConfig{Provider: ProviderFirecracker, StateDir: "/var/lib/billet/node/", EBSS3: store}, false},
		"firecracker, another directory":   {&NodeConfig{Provider: ProviderFirecracker, StateDir: "/srv/billet/node", EBSS3: store}, true},
		"firecracker, beneath the default": {&NodeConfig{Provider: ProviderFirecracker, StateDir: "/var/lib/billet/node/inner", EBSS3: store}, true},
		"firecracker, no ebs_s3":           {&NodeConfig{Provider: ProviderFirecracker, StateDir: "/srv/billet/node"}, false},
		"ec2, another directory":           {&NodeConfig{Provider: ProviderEC2, StateDir: "/srv/billet/node", EBSS3: store}, false},
		"no node":                          {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := CheckFirecrackerEBSS3StateDir(tc.node)
			if (err != nil) != tc.refused {
				t.Fatalf("the check answered %v; want a refusal: %v", err, tc.refused)
			}
			if err != nil && (!strings.Contains(err.Error(), FirecrackerEBSS3StateDir) ||
				!strings.Contains(err.Error(), tc.node.StateDir)) {
				t.Fatalf("the refusal names neither the directory to use nor the one given: %v", err)
			}
			if tc.node != nil {
				c := &Config{Node: tc.node}
				c.Node.Site = "metal"
				for _, err := range c.validateEBSS3Node() {
					if strings.Contains(err.Error(), "node.state_dir") {
						t.Fatalf("the parse refused the state_dir: %v", err)
					}
				}
			}
		})
	}
}
