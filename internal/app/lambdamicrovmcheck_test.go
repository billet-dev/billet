package app

import (
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
)

// elfHeader is the smallest ELF a parser takes: its header alone, of class, type and machine.
func elfHeader(class elf.Class, typ elf.Type, machine elf.Machine) []byte {
	le := binary.LittleEndian

	if class == elf.ELFCLASS32 {
		b := make([]byte, 52)
		copy(b, []byte{0x7f, 'E', 'L', 'F', byte(class), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
		le.PutUint16(b[16:], uint16(typ))
		le.PutUint16(b[18:], uint16(machine))
		le.PutUint32(b[20:], uint32(elf.EV_CURRENT))
		le.PutUint16(b[40:], 52)

		return b
	}

	b := make([]byte, 64)
	copy(b, []byte{0x7f, 'E', 'L', 'F', byte(class), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
	le.PutUint16(b[16:], uint16(typ))
	le.PutUint16(b[18:], uint16(machine))
	le.PutUint32(b[20:], uint32(elf.EV_CURRENT))
	le.PutUint16(b[52:], 64)

	return b
}

// withOSABI is header for another ABI.
func withOSABI(header []byte, abi elf.OSABI) []byte {
	header[7] = byte(abi)

	return header
}

// THE BILLET EVERY GOLDEN'S IMAGE RUNS IS A LINUX/AMD64 EXECUTABLE: an image is x86_64 whatever
// the node's machine, and nothing installs that billet for a node on another, so anything else is
// refused by name before a build would run it.
func TestTheImagesBilletIsProvedLinuxAMD64(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	for name, tc := range map[string]struct {
		body []byte
		want string
	}{
		"amd64":       {body: elfHeader(elf.ELFCLASS64, elf.ET_EXEC, elf.EM_X86_64)},
		"amd64 pie":   {body: elfHeader(elf.ELFCLASS64, elf.ET_DYN, elf.EM_X86_64)},
		"arm64":       {body: elfHeader(elf.ELFCLASS64, elf.ET_EXEC, elf.EM_AARCH64), want: "not linux/amd64"},
		"386":         {body: elfHeader(elf.ELFCLASS32, elf.ET_EXEC, elf.EM_386), want: "not linux/amd64"},
		"freebsd":     {body: withOSABI(elfHeader(elf.ELFCLASS64, elf.ET_EXEC, elf.EM_X86_64), elf.ELFOSABI_FREEBSD), want: "not linux/amd64"},
		"an object":   {body: elfHeader(elf.ELFCLASS64, elf.ET_REL, elf.EM_X86_64), want: "is no executable"},
		"not an elf":  {body: []byte("#!/bin/sh\necho billet\n"), want: "is no executable"},
		"nothing yet": {want: "no such file"},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))

		if tc.body != nil {
			if err := os.WriteFile(path, tc.body, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		err := proveAMD64Billet(path)

		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v, want it proved", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// A PROOF THAT MAY NOT ASK AWS PROVES WHAT IS LOCAL AND ASKS NOTHING ELSE: the billet and the
// gateway are judged, the connector and the builder left unknown, and a gateway that does not
// answer is a failure, never a pass.
func TestAProofThatMayNotAskAWSProvesOnlyWhatIsLocal(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	billet := filepath.Join(dir, "billet")

	if err := os.WriteFile(billet, elfHeader(elf.ELFCLASS64, elf.ET_EXEC, elf.EM_X86_64), 0o600); err != nil {
		t.Fatal(err)
	}

	account := "nobody"

	if me, err := user.Current(); err != nil {
		t.Fatal(err)
	} else if me.Uid != "0" {
		account = me.Username
	}

	cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderLambdaMicroVM, StateDir: dir,
		LambdaMicroVM: &config.LambdaMicroVMConfig{
			Region: "us-west-2", EgressConnector: "arn:aws:lambda:us-west-2:111122223333:network-connector:nc-1",
			Gateway: config.LambdaMicroVMGateway{Address: "10.0.1.5:3128",
				ControlSocket: filepath.Join(dir, "no-gateway.sock"), Account: account},
			Build: config.LambdaMicroVMBuild{Billet: billet,
				BuilderRole: "arn:aws:iam::111122223333:role/billet-image-builder"},
		}}}

	proof, err := ProveLambdaMicroVMNode(t.Context(), cfg, "d", false)
	if err != nil {
		t.Fatal(err)
	}

	switch {
	case proof.Asked:
		t.Error("a proof told to ask AWS nothing says it asked")
	case proof.Billet != nil:
		t.Errorf("a linux/amd64 billet: %v", proof.Billet)
	case proof.Gateway == nil || !strings.Contains(proof.Gateway.Error(), "the gateway does not answer"):
		t.Errorf("a gateway with no socket: %v, want it asked and not answering", proof.Gateway)
	case proof.Connector != nil || proof.Builder != nil || proof.Version != "":
		t.Errorf("AWS's parts were judged without asking: %+v", proof)
	case proof.Err() == nil:
		t.Error("a proof with a gateway that does not answer has no error")
	}

	if _, err := ProveLambdaMicroVMNode(t.Context(), &config.Config{Node: &config.NodeConfig{}}, "d", false); err == nil {
		t.Error("a node with no lambda_microvm block was proved")
	}
}

// A CHECK RUN AS AN ACCOUNT THE LOCAL GATEWAY DOES NOT ADMIT says so, and which account to run it
// as, never that the gateway's message was out of bound (#2273).
func TestACheckAsAnAccountTheGatewayRefusesSaysWhichToRunAs(t *testing.T) {
	t.Parallel()

	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	if me.Uid == "0" {
		t.Skip("run unprivileged: the gateway's account is the test's own, which root's is not")
	}

	// A SHORT PATH, within a Unix socket's bound, under /tmp, which root holds as the proof requires of
	// every directory above the socket's (macOS's own temporary directory is the account's), its
	// links resolved as the proof also requires.
	dir, err := os.MkdirTemp("/tmp", "gw") //nolint:usetesting // a Unix socket's path bound, under root's
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	socket := filepath.Join(dir, "control.sock")

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan struct{})

	go func() {
		defer close(served)

		s := &browsergateway.ControlServer{Registry: browsergateway.NewRegistry(), Admit: func(int) bool { return false },
			Log: slog.New(slog.DiscardHandler)}
		_ = s.Serve(ctx, l.(*net.UnixListener)) //nolint:errcheck // the proof's word is what the test judges
	}()

	t.Cleanup(func() {
		cancel()
		<-served
	})

	billet := filepath.Join(dir, "billet")
	if err := os.WriteFile(billet, elfHeader(elf.ELFCLASS64, elf.ET_EXEC, elf.EM_X86_64), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderLambdaMicroVM, StateDir: dir,
		LambdaMicroVM: &config.LambdaMicroVMConfig{
			Region: "us-west-2", EgressConnector: "arn:aws:lambda:us-west-2:111122223333:network-connector:nc-1",
			Gateway: config.LambdaMicroVMGateway{Address: "10.0.1.5:3128", ControlSocket: socket, Account: me.Username},
			Build: config.LambdaMicroVMBuild{Billet: billet,
				BuilderRole: "arn:aws:iam::111122223333:role/billet-image-builder"},
		}}}

	proof, err := ProveLambdaMicroVMNode(t.Context(), cfg, "d", false)
	if err != nil {
		t.Fatal(err)
	}

	if !errors.Is(proof.Gateway, browsergateway.ErrAccountNotAdmitted) ||
		!strings.Contains(proof.Gateway.Error(), "run billet check as the account the node runs as") ||
		!strings.Contains(proof.Gateway.Error(), "(uid "+me.Uid+")") {
		t.Errorf("a check as an account the gateway refuses: %v, want it to name the account and whom to run as",
			proof.Gateway)
	}
}

// A MAINTENANCE PROOF ASKS NO GATEWAY ON ANOTHER HOST: it dials nothing, says the gateway unasked and
// its refusals unproved, never passed.
func TestAMaintenanceProofAsksNoRemoteGateway(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	billet := filepath.Join(dir, "billet")

	if err := os.WriteFile(billet, elfHeader(elf.ELFCLASS64, elf.ET_EXEC, elf.EM_X86_64), 0o600); err != nil {
		t.Fatal(err)
	}

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var dials atomic.Int32

	accepting := make(chan struct{})

	go func() {
		defer close(accepting)

		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			dials.Add(1)

			_ = c.Close()
		}
	}()

	t.Cleanup(func() {
		_ = l.Close()
		<-accepting
	})

	cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderLambdaMicroVM, StateDir: dir,
		LambdaMicroVM: &config.LambdaMicroVMConfig{
			Region: "us-west-2", EgressConnector: "arn:aws:lambda:us-west-2:111122223333:network-connector:nc-1",
			Gateway: config.LambdaMicroVMGateway{Address: "10.0.1.5:3128",
				Control: &config.LambdaMicroVMGatewayControl{Address: l.Addr().String(),
					Identity: strings.Repeat("ab", 32)}},
			Build: config.LambdaMicroVMBuild{Billet: billet,
				BuilderRole: "arn:aws:iam::111122223333:role/billet-image-builder"},
		}}}

	// A KEY TO PRESENT, so nothing short of a dial keeps a request from the listener.
	if _, err := NodeGatewayKey(cfg, false); err != nil {
		t.Fatal(err)
	}

	proof, err := ProveLambdaMicroVMNode(t.Context(), cfg, "d", false)
	if err != nil {
		t.Fatal(err)
	}

	asked := dials.Load()

	// THE CONTROL: the same gateway asked outside maintenance is dialled.
	control, err := remoteGateway(dir, cfg.Node.LambdaMicroVM.Gateway.Control)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	if _, err := control.Identity(ctx); err == nil {
		t.Error("a listener that closes every connection answered an identity")
	}

	if dials.Load() == 0 {
		t.Fatal("the gateway asked directly was never dialled: the test cannot see a dial")
	}

	switch {
	case asked != 0:
		t.Errorf("a maintenance proof dialled the gateway on another host %d times", asked)
	case !proof.Remote || !proof.RemoteUnasked:
		t.Errorf("a maintenance proof of a remote gateway: remote %v, unasked %v, want both", proof.Remote,
			proof.RemoteUnasked)
	case proof.Gateway == nil || proof.RefusalsErr == nil || proof.Err() == nil:
		t.Error("a gateway not asked is proved, or its refusals are")
	}
}

// AN OPEN HOST ADDRESS NAMES ITS REMEDY (#2286): the gateway's unit's IPAddressDeny drop-in, which its
// file's deny does not reach; another open refusal adds nothing.
func TestAnOpenHostAddressNamesItsRemedy(t *testing.T) {
	t.Parallel()

	for what, want := range map[string]bool{
		gatewayOwnAddressRefusal + " 1": true,
		gatewayPublicRefusal + " 1":     true,
		"loopback":                      false,
	} {
		refusals := []browsergateway.Refusal{
			{What: "the instance metadata service", Verdict: browsergateway.RefusalNoAnswer},
			{What: what, Verdict: browsergateway.RefusalOpen},
		}

		got := hostAddressRemedy(refusals)
		if (got != "") != want || (want && !strings.Contains(got, "IPAddressDeny=")) {
			t.Errorf("%s open: remedy %q, want one %v", what, got, want)
		}
	}

	held := []browsergateway.Refusal{{What: gatewayOwnAddressRefusal + " 1", Verdict: browsergateway.RefusalNoAnswer}}
	if got := hostAddressRemedy(held); got != "" {
		t.Errorf("a host address held: remedy %q, want none", got)
	}
}
