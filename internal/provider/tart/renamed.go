package tart

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/regularfile"
)

// leaseMarker is the file inside a VM's directory that holds the lease the VM was launched for, whatever somebody names
// the VM afterwards: tart renamed a running one until 2.42.
//
// A FILE OF ITS OWN, not a second line of the owner's: an older billet refuses an owner's file that holds anything but
// the deployment's id, and every list with it, so a node rolled back would read nothing.
const leaseMarker = "billet-lease"

// startedMarker is the file inside a VM's directory that says a launch has seen the VM running, so that tart's "stopped"
// says that it has ended and not that it is yet to start.
const startedMarker = "billet-started"

// errUnknownLease is a VM of this deployment's under a name that is not billet's, from a billet that wrote no lease into
// its directory: it may be the one that was asked about.
var errUnknownLease = errors.New("a VM of this deployment's that says no lease has been renamed")

// errRenamedGuest is a job's VM under a name that billet gives something else.
var errRenamedGuest = errors.New("a job's VM has been renamed to this")

// strays is what the store holds of this deployment's under names that billet did not give it.
type strays struct {
	// mayRun is each lease's VM found under another name and not stopped, by the name billet gave it.
	mayRun map[string]error
	// taken is each of billet's own names that another lease's VM has.
	taken map[string]error
	// unknown is each VM, not stopped, that is this deployment's or may be, and does not say its lease.
	unknown []string
	// kept is each of them that is stopped: it holds nothing but its disk.
	kept []string
}

// about is why nothing can be said of the VM of name, which is not in the store under it.
func (s strays) about(name string) error {
	switch {
	case s.mayRun[name] != nil:
		return s.mayRun[name]
	case s.taken[name] != nil:
		return s.taken[name]
	case len(s.unknown) > 0:
		return fmt.Errorf("%w: %q may be %s; give it back its name, or stop it if its job is over", errUnknownLease,
			s.unknown, name)
	default:
		return nil
	}
}

// stopped says that tart itself reports the VM as stopped, the proof a destroy takes. A suspended one, or one in a state
// billet does not know, can run on.
func (vm listedVM) stopped() bool { return !vm.Running && strings.EqualFold(vm.State, "stopped") }

// straysOf looks for this deployment's VMs under other names than billet's, given tart's own list. It reads the
// directories after that list, so that one renamed meanwhile is seen here under its new name.
func (p *Provider) straysOf(vms []listedVM) (strays, error) {
	out := strays{mayRun: make(map[string]error), taken: make(map[string]error)}

	entries, err := os.ReadDir(filepath.Join(p.home, "vms"))
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}

	if err != nil {
		return strays{}, fmt.Errorf("tart: enumerate VM directories: %w", err)
	}

	rows := make(map[string]listedVM, len(vms))
	for _, vm := range vms {
		rows[vm.Name] = vm
	}

	there := make(map[string]bool, len(entries))

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		there[entry.Name()] = true

		row, listed := rows[entry.Name()]
		if err := p.stray(&out, entry.Name(), row, listed); err != nil {
			return strays{}, err
		}
	}

	// ONE THAT WENT AWAY SINCE THE LIST may be somewhere that this reading had passed already.
	for _, vm := range vms {
		if !vm.stopped() && !there[vm.Name] {
			return strays{}, fmt.Errorf("tart: the VM %q went away while billet read whose it is", vm.Name)
		}
	}

	return out, nil
}

// stray adds the VM of name to out where it is one. row is what tart's list says of it, where that has it.
func (p *Provider) stray(out *strays, name string, row listedVM, listed bool) error {
	_, billets := provider.LeaseOf(strings.TrimSuffix(name, stagingSuffix))
	staging := strings.HasSuffix(name, stagingSuffix)
	named := billets && !staging
	stopped := listed && row.stopped()

	// A CLONE UNDER BILLET'S OWN STAGING NAME WAS NEVER LAUNCHED, one that tart cannot read or that has its image's saved
	// state too. Only one that runs is somebody's renamed VM.
	if billets && staging && !row.Running {
		return nil
	}

	lease, leaseErr := p.leaseIn(name)
	said := leaseErr == nil && lease != ""

	// A BASE OR A PROBE is billet's own and has no lease.
	if leaseErr == nil && !said &&
		(strings.HasPrefix(name, basePrefix+p.owner+"-") || strings.HasPrefix(name, probePrefix+p.owner+"-")) {
		return nil
	}

	owner, err := p.ownerOf(name)
	unmarked := errors.Is(err, fs.ErrNotExist)
	unreadable := err != nil && !unmarked

	switch {
	case named && (unmarked || unreadable):
		// List refuses over it, and so does a destroy of it.
		return nil
	case stopped && !named:
		// IT RUNS NOTHING, whoever's it is, and is left to whoever renamed it.
		if err == nil && owner == p.owner {
			out.kept = append(out.kept, name)
		}

		return nil
	case unmarked:
		// NOT BILLET'S, if it is still there: one renamed since the directories were read is somewhere else now.
		if _, err := os.Lstat(p.vmDir(name)); err != nil {
			return fmt.Errorf("tart: the VM %q went away while billet read whose it is: %w", name, err)
		}

		return nil
	case !unreadable && owner != p.owner:
		return nil
	case named && leaseErr != nil:
		return fmt.Errorf("tart: %s has billet's name, and the file that says which lease it was launched for cannot be "+
			"read: %w", name, leaseErr)
	case named && (!said || provider.InstanceName(lease) == name):
		// NOT IN THE LIST, which was read before: launched since, or given back its name.
		if !listed {
			out.mayRun[name] = fmt.Errorf("the VM %s came into the store after tart listed it: %w", name, provider.ErrMayRun)
		}

		return nil
	case unreadable || !said:
		out.unknown = append(out.unknown, name)

		return nil
	}

	launched := provider.InstanceName(lease)

	if named {
		out.taken[name] = fmt.Errorf("the VM called %s now is not that lease's: it was launched as %s; give it back its "+
			"name", name, launched)
	}

	if stopped {
		out.kept = append(out.kept, name)
	} else {
		out.mayRun[launched] = fmt.Errorf("the VM launched as %s is called %q now and is not stopped; give it back its "+
			"name, or stop it if its job is over: %w", launched, name, provider.ErrMayRun)
	}

	return nil
}

// sayKept logs each renamed VM that is stopped, once while it is there: billet leaves it alone, and it fills the disk.
func (p *Provider) sayKept(kept []string) {
	p.keptMu.Lock()
	defer p.keptMu.Unlock()

	said := make(map[string]bool, len(kept))

	for _, name := range kept {
		said[name] = true

		if !p.keptSaid[name] {
			p.log.Warn("a VM of this deployment's has been renamed and is stopped. It holds no job's room, and billet leaves "+
				"it alone, but its disk is still in use: remove it with `tart delete` if it is not wanted", "vm", name)
		}
	}

	p.keptSaid = said
}

// leasesHeld is billet's own name of each VM in a store that says its lease, whatever the VM is called now.
func leasesHeld(home string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(home, "vms"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	var out []string

	for _, entry := range entries {
		// ONE THAT CANNOT BE READ SAYS NOTHING, and its guest stays unaccounted for.
		if lease, err := readLease(filepath.Join(home, "vms", entry.Name())); err == nil && lease != "" {
			out = append(out, provider.InstanceName(lease))
		}
	}

	return out, nil
}

// writeLease records in a VM's directory which lease it is launched for.
func (p *Provider) writeLease(dir, name string) error {
	lease, ok := provider.LeaseOf(name)
	if !ok {
		return fmt.Errorf("%s is not a billet instance name", name)
	}

	return p.writeMarker(dir, leaseMarker, lease)
}

// leaseIn is the lease that the VM of name was launched for, empty where a billet that wrote none made it.
func (p *Provider) leaseIn(name string) (string, error) { return readLease(p.vmDir(name)) }

func readLease(dir string) (string, error) {
	raw, err := regularfile.ReadFile(filepath.Join(dir, leaseMarker), markerLimit, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}

	if err != nil {
		return "", err
	}

	lease := strings.TrimSpace(string(raw))
	if lease == "" || strings.ContainsFunc(lease, func(r rune) bool {
		return r == '/' || unicode.IsSpace(r) || !unicode.IsPrint(r)
	}) {
		return "", errors.New("it does not hold a lease")
	}

	return lease, nil
}

// checkLease refuses the VM of name where it says that it was launched for another lease.
func (p *Provider) checkLease(name string) error {
	lease, err := p.leaseIn(name)
	if err != nil {
		return fmt.Errorf("which lease it was launched for cannot be read: %w", err)
	}

	if own, _ := provider.LeaseOf(strings.TrimSuffix(name, stagingSuffix)); lease != "" && lease != own {
		return fmt.Errorf("it was launched for lease %s and has been renamed", lease)
	}

	return nil
}
