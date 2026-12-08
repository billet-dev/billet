package app

import (
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider/firecracker"
)

// A FIRECRACKER NODE SAYS THE GUEST CONTRACT ITS BUILD BOOTS IMAGES BY, AND NO OTHER NODE SAYS ONE
// (#1555): only a Firecracker node boots the store's guest images, so only its contract is one
// `billet images reap --contracts-below` has to prove.
func TestOnlyAFirecrackerNodeSaysAGuestContract(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		cfg  *config.Config
		want string
	}{
		{&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}}, firecracker.GuestContract},
		{&config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}}, ""},
		{&config.Config{Node: &config.NodeConfig{Provider: config.ProviderTart}}, ""},
		{&config.Config{Node: &config.NodeConfig{Provider: config.ProviderEC2}}, ""},
		{&config.Config{}, ""},
	} {
		if got := NodeGuestContract(tc.cfg); got != tc.want {
			t.Errorf("NodeGuestContract(%+v) = %q, want %q", tc.cfg.Node, got, tc.want)
		}
	}

	if firecracker.GuestContract == "" {
		t.Fatal("firecracker.GuestContract is empty, so a Firecracker node would say none")
	}
}
