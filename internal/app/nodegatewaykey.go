package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
)

// The node's key for a gateway on another host (#2200), under node.state_dir in a directory of its
// own: the key it presents, and the next one while it is rotated.
const (
	nodeGatewayKeyDir  = "gateway-key"
	nodeGatewayKeyName = "key.pem"
	nodeGatewayKeyNext = "next.pem"
	nodeGatewayKeyWho  = "billet node's gateway key"
)

// ErrNoNodeGatewayKey is a node with no key for its gateway: `billet node gateway-key` makes it.
var ErrNoNodeGatewayKey = errors.New("this node has no key for its gateway: `billet node gateway-key` makes one, " +
	"whose digest the gateway's file lists under nodes")

// nodeGatewayKeyIn is the directory a node's gateway key is kept in under stateDir.
func nodeGatewayKeyIn(stateDir string) string { return filepath.Join(stateDir, nodeGatewayKeyDir) }

// nodeGatewayCert is the key a node presents to its gateway, read and never made: a node presenting
// a key it made on its own would present one its gateway lists nowhere.
func nodeGatewayCert(stateDir string) (tls.Certificate, error) {
	cert, _, err := ownKey(nodeGatewayKeyIn(stateDir), nodeGatewayKeyName, nodeGatewayKeyWho,
		x509.ExtKeyUsageClientAuth, false)
	if errors.Is(err, fs.ErrNotExist) {
		return cert, ErrNoNodeGatewayKey
	}

	return cert, err
}

// remoteGateway is the node's end of its gateway's control channel on another host.
func remoteGateway(stateDir string, c *config.LambdaMicroVMGatewayControl) (*browsergateway.RemoteControl, error) {
	pin, err := hex.DecodeString(c.Identity)
	if err != nil || len(pin) != 32 {
		return nil, fmt.Errorf("billet: node.lambda_microvm.gateway.control.identity %q is not a SHA-256", c.Identity)
	}

	rc := &browsergateway.RemoteControl{Address: c.Address, Key: func() (tls.Certificate, error) {
		return nodeGatewayCert(stateDir)
	}}
	copy(rc.Pin[:], pin)

	return rc, nil
}

// NodeGatewayKey is the SHA-256 of the key this node presents to its gateway, made if it has none
// (`billet node gateway-key`), and, if next is, of the next one while it is rotated, made if there
// is none: the digests a gateway's file lists under nodes.
func NodeGatewayKey(cfg *config.Config, next bool) ([32]byte, error) {
	if cfg == nil || cfg.Node == nil {
		return [32]byte{}, errors.New("billet: no node to make a gateway key for")
	}

	name := nodeGatewayKeyName
	if next {
		name = nodeGatewayKeyNext
	}

	_, digest, err := ownKey(nodeGatewayKeyIn(cfg.Node.StateDir), name, nodeGatewayKeyWho, x509.ExtKeyUsageClientAuth,
		true)

	return digest, err
}

// PromoteNodeGatewayKey makes the next key this node's own, once its gateway is proved to admit it:
// its identity asked over the channel presenting the next key, so a promotion never leaves the node
// presenting a key its gateway refuses. It answers the promoted key's digest.
func PromoteNodeGatewayKey(ctx context.Context, cfg *config.Config) ([32]byte, error) {
	var digest [32]byte

	b := cfg.Node.LambdaMicroVM
	if b == nil || b.Gateway.Control == nil {
		return digest, errors.New("billet: node.lambda_microvm.gateway names no remote control to promote a key for")
	}

	dir := nodeGatewayKeyIn(cfg.Node.StateDir)

	next, digest, err := ownKey(dir, nodeGatewayKeyNext, nodeGatewayKeyWho, x509.ExtKeyUsageClientAuth, false)
	if errors.Is(err, fs.ErrNotExist) {
		return digest, errors.New("billet: no next key to promote: `billet node gateway-key rotate` makes one")
	}

	if err != nil {
		return digest, err
	}

	rc, err := remoteGateway(cfg.Node.StateDir, b.Gateway.Control)
	if err != nil {
		return digest, err
	}

	rc.Key = func() (tls.Certificate, error) { return next, nil }

	if _, err := rc.Identity(ctx); err != nil {
		return digest, fmt.Errorf("billet: the gateway at %s does not admit the next key %x, so it stays next: %w",
			b.Gateway.Control.Address, digest, err)
	}

	if err := os.Rename(filepath.Join(dir, nodeGatewayKeyNext), filepath.Join(dir, nodeGatewayKeyName)); err != nil {
		return digest, fmt.Errorf("billet: promote the next key: %w", err)
	}

	if err := (durablefile.Installer{}).SyncDirectory(dir); err != nil {
		return digest, fmt.Errorf("billet: promote the next key: %w", err)
	}

	return digest, nil
}
