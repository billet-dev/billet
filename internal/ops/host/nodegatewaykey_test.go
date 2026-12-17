package host

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

var digestLine = regexp.MustCompile(`^[0-9a-f]{64}$`)

func gatewayKeyEnv() (cli.Env, *bytes.Buffer) {
	var out bytes.Buffer

	return cli.Env{Stdout: &out, Stderr: &bytes.Buffer{}}, &out
}

// gatewayKeyLoader is a node whose gateway is on another host when remote, else on its own.
func gatewayKeyLoader(stateDir string, remote bool) func(string) (*config.Config, error) {
	return func(string) (*config.Config, error) {
		g := config.LambdaMicroVMGateway{ControlSocket: "/run/billet-gateway/control.sock", Account: "billet-gateway"}
		if remote {
			g = config.LambdaMicroVMGateway{Control: &config.LambdaMicroVMGatewayControl{Address: "127.0.0.1:1",
				Identity: strings.Repeat("a", 64)}}
		}

		return &config.Config{Node: &config.NodeConfig{StateDir: stateDir,
			LambdaMicroVM: &config.LambdaMicroVMConfig{Gateway: g}}}, nil
	}
}

// `billet node gateway-key` PRINTS THE NODE'S KEY'S DIGEST, made once and the same at every asking;
// `rotate` prints the next one's, another; and a node whose gateway is on its own host has none.
func TestTheNodesGatewayKeyIsMadeOnceAndRotatedApart(t *testing.T) {
	t.Parallel()

	state := t.TempDir()
	load := gatewayKeyLoader(state, true)

	ask := func(args ...string) string {
		t.Helper()

		env, out := gatewayKeyEnv()
		if err := nodeGatewayKey(t.Context(), env, args, load); err != nil {
			t.Fatalf("%v: %v", args, err)
		}

		return strings.SplitN(out.String(), "\n", 2)[0]
	}

	first := ask()
	if !digestLine.MatchString(first) {
		t.Fatalf("the key's digest printed as %q", first)
	}

	if again := ask(); again != first {
		t.Errorf("asked again, the digest is %s, want the same %s", again, first)
	}

	info, err := os.Stat(filepath.Join(state, "gateway-key", "key.pem"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the key: %v, %v, want a file of its account's alone", info, err)
	}

	// THE PROMOTION IT PRINTS CARRIES ITS CONFIGURATION, quoted for a shell, a quote in it among it.
	env, out := gatewayKeyEnv()
	if err := nodeGatewayKey(t.Context(), env, []string{"rotate", "--config", "/etc/bil'let/billet.yaml"}, load); err != nil {
		t.Fatal(err)
	}

	if want := `rotate --promote --config '/etc/bil'\''let/billet.yaml'`; !strings.Contains(out.String(), want) {
		t.Errorf("the rotation printed %q, want its promotion with %s", out.String(), want)
	}

	next := ask("rotate")
	if !digestLine.MatchString(next) || next == first {
		t.Errorf("the next key's digest is %q, want another than %s", next, first)
	}

	if again := ask(); again != first {
		t.Errorf("after a rotation is begun the node presents %s, want still %s", again, first)
	}

	// A PROMOTION THE GATEWAY CANNOT ANSWER LEAVES THE KEY AS IT WAS.
	env, _ = gatewayKeyEnv()
	if err := nodeGatewayKey(t.Context(), env, []string{"rotate", "--promote"}, load); err == nil ||
		!strings.Contains(err.Error(), "stays next") || !strings.Contains(err.Error(), "could not tell") {
		t.Errorf("a promotion no gateway admitted: %v", err)
	}

	if again := ask(); again != first {
		t.Errorf("a refused promotion changed the node's key to %s", again)
	}

	// A NODE WHOSE GATEWAY SHARES ITS HOST PRESENTS NO KEY, and none is made for it.
	local := t.TempDir()

	env, _ = gatewayKeyEnv()
	if err := nodeGatewayKey(t.Context(), env, nil, gatewayKeyLoader(local, false)); err == nil ||
		!strings.Contains(err.Error(), "names no control on another host") {
		t.Errorf("a node whose gateway shares its host: %v", err)
	}

	if _, err := os.Stat(filepath.Join(local, "gateway-key")); !os.IsNotExist(err) {
		t.Errorf("a key directory was made for a node whose gateway shares its host: %v", err)
	}
}

// A ROTATION TAKES NO ARGUMENT: a promotion asked without its dashes is refused, never read as a rotate.
func TestARotationTakesNoArgument(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	err := nodeGatewayKeyRotate(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{"promote"},
		func(string) (*config.Config, error) {
			t.Error("a rotation with a stray argument read its configuration")

			return nil, errors.New("not read")
		})
	if err == nil || !strings.Contains(err.Error(), "unexpected argument") {
		t.Errorf("a rotation given an argument: %v, want refused", err)
	}
}
