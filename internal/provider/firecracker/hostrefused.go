package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// hostNetworksRecordName names the file under the chroot base that holds the host's networks the last
// proved write of the host's rules around workspaces refused (#2094): what rules kept while those
// networks cannot be read must still refuse, across this node's restarts.
const hostNetworksRecordName = ".billet-host-networks"

// hostNetworksHeader is the record's first line, its format.
const hostNetworksHeader = "billet host networks 1"

// hostNetworksRecord is the record's path.
func (p *Provider) hostNetworksRecord() string {
	return filepath.Join(p.cfg.ChrootBase, hostNetworksRecordName)
}

// provedNetworks is the host's networks the last proved write refused: this process's, or the record an
// earlier one left; none where nothing was ever recorded, and could-not-tell where the record cannot be
// read. Under hostRulesMu.
func (p *Provider) provedNetworks() ([]netip.Prefix, error) {
	if p.onLinkProvedKnown {
		return slices.Clone(p.onLinkProved), nil
	}

	raw, err := os.ReadFile(p.hostNetworksRecord())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("firecracker: read the host's networks last refused: %w", err)
	}

	networks, err := parseHostNetworks(raw)
	if err != nil {
		return nil, err
	}

	p.onLinkProved, p.onLinkProvedKnown, p.onLinkRecorded = networks, true, true

	return slices.Clone(networks), nil
}

// recordProvedNetworks keeps onLink as what the last proved write refused, and records it where it
// changed or was not recorded: this process holds it whatever becomes of the file, and a write that
// failed is tried again at the next proved write. Under hostRulesMu.
func (p *Provider) recordProvedNetworks(onLink []netip.Prefix) error {
	networks := slices.Clone(onLink)
	slices.SortFunc(networks, netip.Prefix.Compare)

	if p.onLinkProvedKnown && p.onLinkRecorded && slices.Equal(networks, p.onLinkProved) {
		return nil
	}

	p.onLinkProved, p.onLinkProvedKnown, p.onLinkRecorded = networks, true, false

	var s strings.Builder

	s.WriteString(hostNetworksHeader + "\n")

	for _, n := range networks {
		s.WriteString(n.String() + "\n")
	}

	path := p.hostNetworksRecord()

	if err := p.replaceFile(filepath.Dir(path), path, s.String(), "host networks record", "this node"); err != nil {
		return err
	}

	p.onLinkRecorded = true

	return nil
}

// parseHostNetworks reads the record strictly: its header, then one IPv4 network a line.
func parseHostNetworks(raw []byte) ([]netip.Prefix, error) {
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) == 0 || lines[0] != hostNetworksHeader {
		return nil, errors.New("firecracker: the record of the host's networks last refused is not one this billet " +
			"reads")
	}

	networks := make([]netip.Prefix, 0, len(lines)-1)

	for _, line := range lines[1:] {
		n, err := netip.ParsePrefix(line)
		if err != nil || !n.Addr().Is4() || n != n.Masked() {
			return nil, errors.New("firecracker: the record of the host's networks last refused names something " +
				"that is no IPv4 network")
		}

		networks = append(networks, n)
	}

	return networks, nil
}

// refusedInForce reads the host's set of what every workspace is refused by its content, and says whether
// it covers every one of want, and what it holds. A SET NO RULE OF THE FORWARD CHAIN NAMES IS NOT IN FORCE:
// an older billet's rules refuse by a set of their own, and leave this one as it was (a downgrade and an
// upgrade again), so it is could-not-tell, never what the rules refuse.
func (p *Provider) refusedInForce(ctx context.Context, want []netip.Prefix) (bool, []netip.Prefix, error) {
	family, table, name := workspacenet.HostRefusedSet()

	chain, err := p.run(ctx, nftBinary, []string{"-j", "list", "chain", family, table, "forward"})
	if err != nil {
		return false, nil, fmt.Errorf("firecracker: list the host's forward chain: %w", err)
	}

	if !strings.Contains(string(chain), `"@`+name+`"`) {
		return false, nil, errors.New("firecracker: no rule of the host's forward chain refuses its refused set, so " +
			"the set is not what is in force")
	}

	out, err := p.run(ctx, nftBinary, []string{"-j", "list", "set", family, table, name})
	if err != nil {
		return false, nil, fmt.Errorf("firecracker: list the host's refused set: %w", err)
	}

	return egress.SetCovers(out, want)
}
