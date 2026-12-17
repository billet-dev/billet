package host

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// A LAMBDA-MICROVM NODE'S CHECK SAYS EACH PART, AND FAILS ON ONE UNPROVED: it fails on a gateway that
// does not answer, since a session needs each part proved; a maintenance probe asks AWS nothing, says
// each part, and fails on none, so a gateway already down never rolls an upgrade back.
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

	account := gatewayAccount(t)

	cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderLambdaMicroVM, StateDir: dir,
		LambdaMicroVM: &config.LambdaMicroVMConfig{
			Region: "us-west-2", EgressConnector: "arn:aws:lambda:us-west-2:111122223333:network-connector:nc-1",
			Gateway: config.LambdaMicroVMGateway{Address: "10.0.1.5:3128",
				ControlSocket: filepath.Join(dir, "no-gateway.sock"), Account: account},
			Build: config.LambdaMicroVMBuild{Billet: billet,
				BuilderRole: "arn:aws:iam::111122223333:role/billet-image-builder"},
		}}}

	var out bytes.Buffer

	// A MAINTENANCE PROBE SAYS IT AND PASSES.
	if err := checkLambdaMicroVM(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg, true); err != nil {
		t.Errorf("a maintenance probe failed on the gateway: %v", err)
	}

	for _, want := range []string{
		"microvm  billet: " + billet + " is linux/amd64",
		"microvm  gateway: FAILED: the gateway does not answer",
		"skipped during maintenance",
		"said, not failed, during maintenance",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the check said no %q:\n%s", want, out.String())
		}
	}

	if strings.Contains(out.String(), "connector:") || strings.Contains(out.String(), "builder:") {
		t.Errorf("a maintenance probe judged AWS's parts:\n%s", out.String())
	}

	// A GATEWAY ON ANOTHER HOST, IN MAINTENANCE: said not asked, its refusals not proved, nothing failed.
	remote := *cfg.Node.LambdaMicroVM
	remote.Gateway = config.LambdaMicroVMGateway{Address: "10.0.1.5:3128",
		Control: &config.LambdaMicroVMGatewayControl{Address: "127.0.0.1:1", Identity: strings.Repeat("ab", 32)}}

	node := *cfg.Node
	node.LambdaMicroVM = &remote

	out.Reset()

	if err := checkLambdaMicroVM(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, &config.Config{Node: &node}, true); err != nil {
		t.Errorf("a maintenance probe failed on a gateway on another host: %v", err)
	}

	for _, want := range []string{
		"microvm  gateway: at 127.0.0.1:1 on another host, not asked during maintenance",
		"microvm  refusals: not proved, their gateway not asked during maintenance",
		"said, not failed, during maintenance",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the check said no %q:\n%s", want, out.String())
		}
	}

	if strings.Contains(out.String(), "FAILED") {
		t.Errorf("a maintenance probe of a gateway on another host said a failure:\n%s", out.String())
	}
}

// gatewayAccount is an account whose uid is not root's, which a gateway's account must be, so the
// check reaches the gateway's own answer: the caller's own, or nobody's when it runs as root.
func gatewayAccount(t *testing.T) string {
	t.Helper()

	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	if me.Uid != "0" {
		return me.Username
	}

	if _, err := user.Lookup("nobody"); err != nil {
		t.Skipf("run as root on a host with no nobody account: %v", err)
	}

	return "nobody"
}

// ONE PART UNPROVED FAILS THE CHECK, BUT NOT A MAINTENANCE PROBE, which says it; every part proved
// fails neither.
func TestALambdaMicroVMVerdictFailsOnAnyPartButInMaintenance(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out}
	failed := app.LambdaMicroVMProof{Builder: errors.New("not assumed"), Asked: true}

	if err := lambdaMicroVMVerdict(env, failed, false); err == nil || !strings.Contains(err.Error(), "not assumed") {
		t.Errorf("a builder not assumed: %v, want the check failed naming it", err)
	}

	if err := lambdaMicroVMVerdict(env, failed, true); err != nil || !strings.Contains(out.String(), "said, not failed") {
		t.Errorf("in maintenance: %v, said %q; want it passed and said", err, out.String())
	}

	if err := lambdaMicroVMVerdict(env, app.LambdaMicroVMProof{Asked: true}, false); err != nil {
		t.Errorf("every part proved: %v", err)
	}
}
