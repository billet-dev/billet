package host

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// A LAMBDA-MICROVM NODE'S CHECK SAYS EACH PART, AND FAILS ON ONE UNPROVED: in a maintenance probe it
// asks AWS nothing and says so, proves its billet, and fails on a gateway that does not answer,
// since such a node serves no session.
func TestALambdaMicroVMNodesCheckSaysEachPartAndFailsOnOne(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	billet := filepath.Join(dir, "billet")

	header := make([]byte, 64)
	copy(header, []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
	binary.LittleEndian.PutUint16(header[16:], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(header[18:], uint16(elf.EM_X86_64))
	binary.LittleEndian.PutUint32(header[20:], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(header[52:], 64)

	if err := os.WriteFile(billet, header, 0o600); err != nil {
		t.Fatal(err)
	}

	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderLambdaMicroVM, StateDir: dir,
		LambdaMicroVM: &config.LambdaMicroVMConfig{
			Region: "us-west-2", EgressConnector: "arn:aws:lambda:us-west-2:111122223333:network-connector:nc-1",
			Gateway: config.LambdaMicroVMGateway{Address: "10.0.1.5:3128",
				ControlSocket: filepath.Join(dir, "no-gateway.sock"), Account: me.Username},
			Build: config.LambdaMicroVMBuild{Billet: billet,
				BuilderRole: "arn:aws:iam::111122223333:role/billet-image-builder"},
		}}}

	var out bytes.Buffer

	err = checkLambdaMicroVM(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg, true)
	if err == nil || !strings.Contains(err.Error(), "would serve no browser session") {
		t.Errorf("a gateway that does not answer: %v, want the check failed", err)
	}

	for _, want := range []string{
		"microvm  billet: " + billet + " is linux/amd64",
		"microvm  gateway: FAILED",
		"skipped during maintenance",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the check said no %q:\n%s", want, out.String())
		}
	}

	if strings.Contains(out.String(), "connector:") || strings.Contains(out.String(), "builder:") {
		t.Errorf("a maintenance probe judged AWS's parts:\n%s", out.String())
	}
}
