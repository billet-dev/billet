package guest

import (
	"strconv"
	"testing"

	"github.com/billet-dev/billet/internal/microvmimage"
)

// THE IMAGE MAKES THE ACCOUNTS THE SESSION RUNS, AND ITS ENTRYPOINT THE PORTS THE AGENT LISTENS
// ON BY DEFAULT: the image's build context and the agent spell them apart, so they are held equal.
func TestTheImageMakesTheAccountsAndPortsTheAgentUses(t *testing.T) {
	t.Parallel()

	made := map[string]bool{}
	for _, a := range microvmimage.Accounts {
		made[a.Name] = true
	}

	for _, name := range []string{microvmEngineUser, defaultBrowserUser, microvmForwarderUser} {
		if !made[name] {
			t.Errorf("the session runs %s, which the image does not make", name)
		}
	}

	if len(made) != 3 {
		t.Errorf("the image makes %d accounts, the session runs 3", len(made))
	}

	for flag, c := range map[string]struct {
		def  string
		port int
	}{"--hooks": {defaultMicroVMHooks, microvmimage.HooksPort}, "--bridge": {defaultMicroVMBridge, microvmimage.BridgePort}} {
		if c.def != ":"+strconv.Itoa(c.port) {
			t.Errorf("the agent's %s defaults to %s, the image names :%d", flag, c.def, c.port)
		}
	}
}
