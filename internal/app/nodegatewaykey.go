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
	"strings"
	"syscall"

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

// nodeGatewayKeySync syncs a node's key directory before its digest is printed; a test alone, run
// before any parallel one, replaces it.
var nodeGatewayKeySync = durablefile.Installer{}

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
	// THE CONFIGURATION'S RULE, and never quoted: what was pasted in its place may be a key.
	pin, err := hex.DecodeString(c.Identity)
	if err != nil || len(pin) != 32 || strings.ToLower(c.Identity) != c.Identity {
		return nil, errors.New("billet: node.lambda_microvm.gateway.control.identity is not a SHA-256 in lower-case hex")
	}

	rc := &browsergateway.RemoteControl{Address: c.Address, Key: func() (tls.Certificate, error) {
		return nodeGatewayCert(stateDir)
	}}
	copy(rc.Pin[:], pin)

	return rc, nil
}

// lockNodeGatewayKey takes the lock every change to a node's gateway keys holds, so a key made, a
// rotation begun and a promotion are each whole to the others: the key directory itself, which it
// makes, opened following no link and proved this account's alone before it is locked, so nothing
// is made through a directory that is not its own.
func lockNodeGatewayKey(stateDir string) (func(), error) {
	dir := nodeGatewayKeyIn(stateDir)
	if err := (durablefile.Installer{}).MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("%s: its directory: %w", nodeGatewayKeyWho, err)
	}

	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: its directory %s, which must be a directory and no link: %w", nodeGatewayKeyWho, dir, err)
	}

	info, err := f.Stat()

	switch st, ok := statOf(info); {
	case err != nil:
		_ = f.Close()

		return nil, fmt.Errorf("%s: its directory: %w", nodeGatewayKeyWho, err)
	case !ok || int(st.Uid) != os.Geteuid() || info.Mode().Perm()&0o022 != 0:
		_ = f.Close()

		return nil, fmt.Errorf("%s: %s is not this account's, or another account may change it", nodeGatewayKeyWho, dir)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()

		return nil, fmt.Errorf("%s: its lock: %w", nodeGatewayKeyWho, err)
	}

	return func() { _ = f.Close() }, nil
}

// statOf is info's system record, where it has one.
func statOf(info os.FileInfo) (*syscall.Stat_t, bool) {
	if info == nil {
		return nil, false
	}

	st, ok := info.Sys().(*syscall.Stat_t)

	return st, ok
}

// NodeGatewayKey is the SHA-256 of the key this node presents to its gateway, made if it has none
// (`billet node gateway-key`), and, if next is, of the next one while it is rotated, made if there
// is none: the digests a gateway's file lists under nodes.
func NodeGatewayKey(cfg *config.Config, next bool) ([32]byte, error) {
	if cfg == nil || cfg.Node == nil {
		return [32]byte{}, errors.New("billet: no node to make a gateway key for")
	}

	unlock, err := lockNodeGatewayKey(cfg.Node.StateDir)
	if err != nil {
		return [32]byte{}, err
	}
	defer unlock()

	name := nodeGatewayKeyName
	if next {
		name = nodeGatewayKeyNext

		// A ROTATION IS OF A KEY THE NODE HOLDS: a next key beside none could never be promoted.
		if _, err := nodeGatewayCert(cfg.Node.StateDir); err != nil {
			return [32]byte{}, err
		}
	}

	dir := nodeGatewayKeyIn(cfg.Node.StateDir)

	_, digest, err := ownKey(dir, name, nodeGatewayKeyWho, x509.ExtKeyUsageClientAuth, true)
	if next && errors.Is(err, errNotAKey) {
		return digest, fmt.Errorf("%w (remove %s to begin the rotation again)", err, filepath.Join(dir, name))
	}

	if err != nil {
		return digest, err
	}

	// ITS DIRECTORY SYNCED, whoever made the key: one a promotion renamed, or an install cut short,
	// is printed only once its name lasts a power cut, since the gateway's file is changed by it.
	if err := nodeGatewayKeySync.SyncDirectory(dir); err != nil {
		return digest, fmt.Errorf("%s: whether the key lasts a power cut could not be told: %w", nodeGatewayKeyWho, err)
	}

	return digest, nil
}

// PromoteNodeGatewayKey makes the next key this node's own, once its gateway is proved to admit it
// under the name it admits the current key under: asked presenting each, so a promotion never leaves
// the node presenting a key its gateway refuses, or one it holds another node's sessions under. A
// gateway that cannot be asked proves nothing, and the next key stays next. It answers the promoted
// key's digest.
func PromoteNodeGatewayKey(ctx context.Context, cfg *config.Config) ([32]byte, error) {
	var digest [32]byte

	if cfg == nil || cfg.Node == nil || cfg.Node.LambdaMicroVM == nil {
		return digest, errors.New("billet: no lambda-microvm node to promote a gateway key for")
	}

	b := cfg.Node.LambdaMicroVM
	if b.Gateway.Control == nil {
		return digest, errors.New("billet: node.lambda_microvm.gateway names no remote control to promote a key for")
	}

	unlock, err := lockNodeGatewayKey(cfg.Node.StateDir)
	if err != nil {
		return digest, err
	}
	defer unlock()

	dir := nodeGatewayKeyIn(cfg.Node.StateDir)

	// THE CURRENT KEY FIRST, which reads the directory both keys are in: a next key that fails after
	// it is next.pem's own fault, which removing it begins again.
	current, err := nodeGatewayCert(cfg.Node.StateDir)
	if err != nil {
		return digest, err
	}

	next, digest, err := ownKey(dir, nodeGatewayKeyNext, nodeGatewayKeyWho, x509.ExtKeyUsageClientAuth, false)
	if errors.Is(err, fs.ErrNotExist) {
		return digest, errors.New("billet: no next key to promote: `billet node gateway-key rotate` makes one")
	}

	if errors.Is(err, errNotAKey) {
		return digest, fmt.Errorf("%w (remove %s to begin the rotation again)", err, filepath.Join(dir, nodeGatewayKeyNext))
	}

	if err != nil {
		return digest, err
	}

	// A NEXT KEY THAT IS THE CURRENT ONE rotates nothing, though the gateway admits it: the current
	// key's digest from its one read, never a second that could fail and let it through.
	leaf, err := x509.ParseCertificate(current.Certificate[0])
	if err != nil {
		return digest, fmt.Errorf("billet: this node's key: %w", err)
	}

	if browsergateway.KeyDigest(leaf) == digest {
		return digest, fmt.Errorf("billet: the next key %x is this node's key already; remove %s and rotate again",
			digest, filepath.Join(dir, nodeGatewayKeyNext))
	}

	rc, err := remoteGateway(cfg.Node.StateDir, b.Gateway.Control)
	if err != nil {
		return digest, err
	}

	at := b.Gateway.Control.Address

	rc.Key = func() (tls.Certificate, error) { return current, nil }

	as, err := rc.Admitted(ctx)

	switch {
	case errors.Is(err, browsergateway.ErrNotAdmitted):
		return digest, fmt.Errorf("billet: the gateway at %s no longer admits this node's current key, so the next "+
			"key cannot be proved this node's; it stays next: list both keys under this node and reload: %w", at, err)
	case err != nil:
		return digest, fmt.Errorf("billet: could not tell whether the gateway at %s admits this node; the next key "+
			"stays next: %w", at, err)
	}

	rc.Key = func() (tls.Certificate, error) { return next, nil }

	nextAs, err := rc.Admitted(ctx)

	switch {
	case errors.Is(err, browsergateway.ErrNotAdmitted):
		return digest, fmt.Errorf("billet: the gateway at %s does not admit the next key %x; it stays next: list it "+
			"beside this node's key and reload: %w", at, digest, err)
	case err != nil:
		return digest, fmt.Errorf("billet: could not tell whether the gateway at %s admits the next key %x; it stays "+
			"next: %w", at, digest, err)
	case nextAs != as:
		return digest, fmt.Errorf("billet: the gateway at %s admits the next key %x as %q, not as this node, %q; it "+
			"stays next", at, digest, nextAs, as)
	}

	if err := os.Rename(filepath.Join(dir, nodeGatewayKeyNext), filepath.Join(dir, nodeGatewayKeyName)); err != nil {
		return digest, fmt.Errorf("billet: promote the next key: %w", err)
	}

	if err := (durablefile.Installer{}).SyncDirectory(dir); err != nil {
		return digest, fmt.Errorf("billet: the next key is this node's own, but whether that lasts a power cut could "+
			"not be told: %w", err)
	}

	return digest, nil
}
