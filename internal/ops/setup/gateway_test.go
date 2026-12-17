package setup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
)

const checkedGateway = `listen: 10.0.1.5:3128
state_dir: /var/lib/billet-gateway
control_socket: /run/billet-gateway/control.sock
node_uid: 0
resolvers: [1.1.1.1:53]
control_listen: 10.0.1.5:7443
nodes:
  - name: browser-node-1
    keys: [aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa]
`

// `billet gateway check` SAYS WHETHER THE GATEWAY WOULD TAKE ITS FILE, as the unit's reload asks
// before it signals the gateway (#2200): a file it takes passes, naming its nodes; one it would
// refuse fails, saying why.
func TestTheGatewayCheckIsTheGatewaysOwnReading(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")

	check := func(body string) (string, error) {
		t.Helper()

		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer

		err := Gateway(t.Context(), cli.Env{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"check", "--config", path},
			func() error {
				t.Error("a check told the service manager it was ready")

				return nil
			})

		return out.String(), err
	}

	if out, err := check(checkedGateway); err != nil || !strings.Contains(out, "naming 1 nodes") {
		t.Errorf("a file the gateway takes: %q, %v", out, err)
	}

	if _, err := check(checkedGateway + "not_a_key: 1\n"); err == nil || !strings.Contains(err.Error(), "not_a_key") {
		t.Errorf("a file with a key it lacks: %v, want refused naming it", err)
	}

	// A RESOLVER ITS FILE TAKES AND ITS START REFUSES, by the stricter rule its sessions are held to.
	nat64 := strings.Replace(checkedGateway, "resolvers: [1.1.1.1:53]", `resolvers: ["[64:ff9b::a00:2]:53"]`, 1)
	if _, err := check(nat64); err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Errorf("a resolver the gateway's start refuses: %v", err)
	}

	broken := strings.Replace(checkedGateway, "name: browser-node-1", "name: Browser-Node", 1)
	if _, err := check(broken); err == nil || !strings.Contains(err.Error(), "not a node's name") {
		t.Errorf("a node's name the gateway refuses: %v", err)
	}
}
