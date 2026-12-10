package firecracker

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/junioryono/billet/internal/provider"
)

// minPageReportingVersion is the first Firecracker whose balloon takes
// free_page_reporting (v1.14.0, #5491). An older VMM refuses the field, so every
// launch on its host would fail at configuration.
var minPageReportingVersion = [3]int{1, 14, 0}

// vmmVersionTimeout bounds one `firecracker --version`, which a start with free page reporting and
// a suspension's gate each run.
const vmmVersionTimeout = 10 * time.Second

// firecrackerVersion is a release's number and whatever follows it, a prerelease's
// suffix such as "-rc.1" included.
var firecrackerVersion = regexp.MustCompile(`\bv(\d+)\.(\d+)\.(\d+)(\S*)`)

// balloon is the device every guest gets on a node with free page reporting
// (#753): left at zero, since the point is the guest giving freed pages back,
// never the host taking them; statistics off, since nothing billet decides may
// read what a guest's driver says. Hinting stays off: Firecracker marks it a
// developer preview that can free a page the guest has already taken back.
func balloon() map[string]any {
	return map[string]any{
		"amount_mib":               0,
		"deflate_on_oom":           true,
		"stats_polling_interval_s": 0,
		"free_page_reporting":      true,
	}
}

// RequirePageReporting refuses a provider asked for free page reporting whose
// installed VMM would refuse the balloon's field, so every launch would fail at its
// configuration; a provider not asked refuses nothing. It asks the binary the jailer
// is given (execPath, resolved at construction), never the configured link, which may
// have moved since. A version line it cannot read is refused rather than guessed new
// enough, and so is a prerelease of the minimum, which comes before its release.
func (p *Provider) RequirePageReporting(ctx context.Context) error {
	if !p.cfg.FreePageReporting {
		return nil
	}

	line, atLeast, err := p.vmmAtLeast(ctx, minPageReportingVersion)

	switch {
	case errors.Is(err, errVMMVersionUnreported):
		return fmt.Errorf("node.firecracker.free_page_reporting is on, and %w (%s)", err, p.execPath)
	case errors.Is(err, errVMMVersionUnread):
		return fmt.Errorf("node.firecracker.free_page_reporting is on, and %s reported a "+
			"version billet cannot read (%q), so it cannot tell whether the VMM takes it",
			p.execPath, line)
	case err != nil:
		return err
	case !atLeast:
		return fmt.Errorf("node.firecracker.free_page_reporting is on, and %s is %s: free page "+
			"reporting needs Firecracker v%d.%d.%d or later", p.execPath, line,
			minPageReportingVersion[0], minPageReportingVersion[1], minPageReportingVersion[2])
	}

	return nil
}

// errVMMVersionUnreported is a VMM binary that would not answer --version, and errVMMVersionUnread
// one whose answer billet cannot read as a release's number.
var (
	errVMMVersionUnreported = errors.New("the VMM would not report its version")
	errVMMVersionUnread     = errors.New("the VMM reported a version billet cannot read")
)

// vmmAtLeast asks the binary the jailer is given (execPath) its version, once, bounded, and answers
// its first line and whether it is floor or later: a prerelease of floor comes before its release. A
// version that cannot be had or read is an error, never taken as new enough.
func (p *Provider) vmmAtLeast(ctx context.Context, floor [3]int) (string, bool, error) {
	line, got, release, err := p.vmmVersion(ctx)
	if err != nil {
		return line, false, err
	}

	order := slices.Compare(got[:], floor[:])

	return line, order > 0 || (order == 0 && release), nil
}

// vmmVersion asks the binary the jailer is given (execPath) its version, once, bounded, and
// answers its first line, its number, and whether it is a release rather than a prerelease. A
// version that cannot be had or read is an error.
func (p *Provider) vmmVersion(ctx context.Context) (string, [3]int, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, vmmVersionTimeout)
	defer cancel()

	out, err := p.run(ctx, p.execPath, []string{"--version"})
	if err != nil {
		return "", [3]int{}, false, fmt.Errorf("%w: %w", errVMMVersionUnreported, err)
	}

	line := firstLine(string(out))

	m := firecrackerVersion.FindStringSubmatch(line)
	if m == nil {
		return line, [3]int{}, false, errVMMVersionUnread
	}

	var got [3]int
	for i := range got {
		if got[i], err = strconv.Atoi(m[i+1]); err != nil {
			return line, [3]int{}, false, fmt.Errorf("%w: %w", errVMMVersionUnread, err)
		}
	}

	return line, got, m[4] == "", nil
}

// minSuspendVersion is the first Firecracker a suspension may run on (#514): before v1.16.2 a bare
// pause and resume leaves its guest's vsock refusing every host-initiated connection for good
// (firecracker#6100; measured on v1.16.1 on the reference node, 2026-12-07), so a suspension undone
// after its pause would leave a workspace its node can no longer reach.
var minSuspendVersion = [3]int{1, 16, 2}

// SuspendReady refuses a host whose VMM a suspension may not run on: one older than v1.16.2, or one
// that answers a version billet cannot read, which is how that binary answers every time, are each
// provider.ErrSuspendUnsupported and its node says it does not suspend; one that would not answer (a
// timeout, a failed exec) could not be told, which refuses the suspension that asked and leaves what
// its node says alone.
func (p *Provider) SuspendReady(ctx context.Context) error {
	line, atLeast, err := p.vmmAtLeast(ctx, minSuspendVersion)

	switch {
	case errors.Is(err, errVMMVersionUnread):
		return fmt.Errorf("firecracker: %w: %s answered a version billet cannot read (%q), so a suspension "+
			"cannot tell it is Firecracker v%d.%d.%d or later", provider.ErrSuspendUnsupported, p.execPath, line,
			minSuspendVersion[0], minSuspendVersion[1], minSuspendVersion[2])
	case err != nil:
		return fmt.Errorf("firecracker: whether %s is one a suspension may run on could not be told: %w",
			p.execPath, err)
	case !atLeast:
		return fmt.Errorf("firecracker: %w: %s is %s, and a suspension needs Firecracker v%d.%d.%d or later "+
			"(firecracker#6100)", provider.ErrSuspendUnsupported, p.execPath, line, minSuspendVersion[0],
			minSuspendVersion[1], minSuspendVersion[2])
	}

	return nil
}

var _ provider.SuspendGate = (*Provider)(nil)
