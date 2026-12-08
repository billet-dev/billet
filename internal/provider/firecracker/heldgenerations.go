package firecracker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/regularfile"
)

// GenerationsDir is where a node whose state directory is stateDir keeps its suspended workspaces'
// generations (WithGenerations): the one spelling the node's assembly and its host's commands share.
func GenerationsDir(stateDir string) string { return filepath.Join(stateDir, "generations") }

// HeldGeneration is a suspension this node holds, as its record says the host it was captured on
// was: a generation whose record is durable and whose resume has not woken its guest. Its VMM, its
// host kernel and its guest kernel are what a resume's host must match (#514 (e)).
type HeldGeneration struct {
	Workspace, Generation string
	// VMM is the SHA-256 of the Firecracker binary it was captured under, HostKernel the host
	// kernel's release and version as uname gave them, and GuestKernel its guest kernel's SHA-256.
	VMM, HostKernel, GuestKernel string

	host compatibility
}

// HeldGenerations reads the generations dir holds, the node's own records, for the suspensions a
// change of the host's VMM or kernel would strand. A directory that is not there holds none. Every
// record or claim that cannot be read whole, and every suspension inFlight names (by its jail) that has
// no record yet, is an error, never a generation not held: what holds a host back is could-not-tell as much as
// a record read (#514 (e)). A generation's directory with no record that no jail names is what a
// suspension undone or torn down left, and holds nothing.
func HeldGenerations(dir string, inFlight map[string]string) ([]HeldGeneration, error) {
	workspaces, err := os.ReadDir(dir)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("firecracker: read this node's generations: %w", err)
	}

	var held []HeldGeneration

	for _, ws := range workspaces {
		if !ws.IsDir() || !isWorkspaceID(ws.Name()) {
			return nil, fmt.Errorf("firecracker: this node's generations hold %s, which billet does not write",
				bounded(ws.Name()))
		}

		generations, err := os.ReadDir(filepath.Join(dir, ws.Name()))
		if err != nil {
			return nil, fmt.Errorf("firecracker: read workspace %s's generations: %w", ws.Name(), err)
		}

		for _, gen := range generations {
			if !gen.IsDir() || !isWorkspaceID(gen.Name()) {
				return nil, fmt.Errorf("firecracker: workspace %s's generations hold %s, which billet does not write",
					ws.Name(), bounded(gen.Name()))
			}

			one, isHeld, err := heldAt(filepath.Join(dir, ws.Name(), gen.Name()), ws.Name(), gen.Name(),
				inFlight[ws.Name()+"/"+gen.Name()])
			if err != nil {
				return nil, err
			}

			if isHeld {
				held = append(held, one)
			}
		}
	}

	return held, nil
}

// heldAt reads one generation's directory: held when its record is durable and its claim, if any, has
// not woken its guest. Without a record, a suspension a jail still records (jailID, "" for none) may
// yet write one under the build the node runs now, so it is could-not-tell; any other holds nothing.
func heldAt(dir, workspace, generation, jailID string) (HeldGeneration, bool, error) {
	raw, err := regularfile.ReadFile(filepath.Join(dir, generationRecordFile), maxGenerationRecord,
		regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist) && jailID != "":
		return HeldGeneration{}, false, fmt.Errorf("firecracker: workspace %s's suspension %s is being captured "+
			"or undone by %s, whose jail records it", workspace, generation, jailID)
	case errors.Is(err, fs.ErrNotExist):
		return HeldGeneration{}, false, nil
	case err != nil:
		return HeldGeneration{}, false, fmt.Errorf("firecracker: read generation %s's record: %w", generation, err)
	}

	var rec generationRecord

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&rec); err != nil || !atEnd(dec) || rec.Format != generationRecordFormat ||
		rec.Workspace != workspace || rec.Generation != generation {
		return HeldGeneration{}, false, fmt.Errorf("firecracker: generation %s's record is not one billet writes",
			generation)
	}

	claim, err := regularfile.ReadFile(filepath.Join(dir, generationClaimFile), maxGenerationRecord,
		regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return HeldGeneration{}, false, fmt.Errorf("firecracker: read generation %s's claim: %w", generation, err)
	default:
		var c generationClaim

		cdec := json.NewDecoder(bytes.NewReader(claim))
		cdec.DisallowUnknownFields()

		if err := cdec.Decode(&c); err != nil || !atEnd(cdec) || !c.wellFormed() {
			return HeldGeneration{}, false, fmt.Errorf("firecracker: generation %s's claim is not one billet writes",
				generation)
		}

		// A RESUME THAT WOKE ITS GUEST SPENT THE GENERATION: nothing of it is resumed again.
		if c.Phase == claimWoken {
			return HeldGeneration{}, false, nil
		}
	}

	return HeldGeneration{Workspace: workspace, Generation: generation, VMM: rec.Host.VMM,
		HostKernel: rec.Host.HostKernel, GuestKernel: rec.Host.GuestKernel, host: rec.Host}, true, nil
}

// HeldDrift is what this host's held suspensions say of it: those it holds, and those captured on a
// host this one no longer is (its Firecracker binary, its kernel or its CPU), which cannot resume here
// (#514 (e)).
type HeldDrift struct {
	Held, Stranded []HeldGeneration
	// Why is, for each stranded generation in order, the first field its record and this host differ
	// in, both values billet's own.
	Why []string
}

// HeldDrift reads the suspensions this node holds and judges each by the host fields a resume's
// admission compares (the CPU and its features, the host kernel and the Firecracker build), never its
// guest kernel, which a resume resolves from its image when it runs. A record unread, or a host whose
// binary, kernel or CPU cannot be read, is an error: could-not-tell, never none stranded.
func (p *Provider) HeldDrift() (HeldDrift, error) {
	if p.generationsDir == "" {
		return HeldDrift{}, nil
	}

	// THE JAILS BEFORE THE GENERATIONS: read the other way, a suspension that completed and was torn
	// down between the two reads would be seen with no record and then with no jail, and held by
	// neither.
	inFlight, err := SuspensionsInFlight(p.cfg.ChrootBase)
	if err != nil {
		return HeldDrift{}, err
	}

	held, err := HeldGenerations(p.generationsDir, inFlight)
	if err != nil || len(held) == 0 {
		return HeldDrift{Held: held}, err
	}

	drift := HeldDrift{Held: held}

	for i := range held {
		g := &held[i]

		here, err := p.hostCompatibility(g.GuestKernel)
		if err != nil {
			return HeldDrift{Held: held}, err
		}

		if why := g.host.mismatch(here); why != "" {
			drift.Stranded = append(drift.Stranded, *g)
			drift.Why = append(drift.Why, why)
		}
	}

	return drift, nil
}

// StrandedByVMM reads the suspensions dir holds, beside the jails under chrootBase, and names those a
// Firecracker binary at vmm would strand: each captured under another build, which a resume on it
// refuses (#514 (e)). The role asks it before it links Firecracker onto a node's PATH. A record or a
// jail unread, a suspension still being captured, or a binary that cannot be read whole, is an error:
// could-not-tell, never none stranded.
func StrandedByVMM(dir, chrootBase, vmm string) (HeldDrift, error) {
	// THE JAILS BEFORE THE GENERATIONS, as HeldDrift reads them.
	inFlight, err := SuspensionsInFlight(chrootBase)
	if err != nil {
		return HeldDrift{}, err
	}

	held, err := HeldGenerations(dir, inFlight)
	if err != nil || len(held) == 0 {
		return HeldDrift{Held: held}, err
	}

	var digests fileDigests

	digest, err := digests.of(vmm)
	if err != nil {
		return HeldDrift{Held: held}, fmt.Errorf("firecracker: digest the Firecracker binary %s: %w", vmm, err)
	}

	drift := HeldDrift{Held: held}

	for i := range held {
		if g := &held[i]; g.VMM != digest {
			drift.Stranded = append(drift.Stranded, *g)
			drift.Why = append(drift.Why, fmt.Sprintf("the Firecracker build: the snapshot's is %s, %s's is %s",
				bounded(g.VMM), vmm, digest))
		}
	}

	return drift, nil
}

// SuspensionsInFlight names, as "<workspace>/<generation>" to the jail that records it, every suspension a
// jail under chrootBase records: a suspension records itself in its VMM's jail just after it makes its
// generation's directory, and that jail goes only once its VMM is proved gone, so a suspension still
// being captured is named here even before its directory holds anything, and one undone or torn down is
// not. No base, or a base that is not there, has no jails; a jail with no record yet (mid-launch) is not
// suspending. A record that cannot be read whole, as this release writes it (strictly, so a later
// release's record a rollback leaves is could-not-tell, never "not suspending"), or that names a
// suspension billet would not write, is an error.
func SuspensionsInFlight(chrootBase string) (map[string]string, error) {
	if chrootBase == "" {
		return map[string]string{}, nil
	}

	execs, err := os.ReadDir(chrootBase)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return map[string]string{}, nil
	case err != nil:
		return nil, fmt.Errorf("firecracker: list the chroot base %s: %w", chrootBase, err)
	}

	inFlight := map[string]string{}

	for _, exec := range execs {
		// THE JAILER'S OWN RULE bounds this to directories it made, as execDirs reads them.
		if !exec.IsDir() || !strings.Contains(exec.Name(), "firecracker") {
			continue
		}

		jails, err := os.ReadDir(filepath.Join(chrootBase, exec.Name()))
		if err != nil {
			return nil, fmt.Errorf("firecracker: list the jails under %s: %w", exec.Name(), err)
		}

		for _, entry := range jails {
			if _, ours := provider.LeaseOf(entry.Name()); !ours || !entry.IsDir() {
				continue
			}

			s, suspending, err := jailSuspension(jail{base: chrootBase, execName: exec.Name(), id: entry.Name()})
			if err != nil {
				return nil, err
			}

			if suspending {
				inFlight[s.Workspace+"/"+s.Generation] = entry.Name()
			}
		}
	}

	return inFlight, nil
}

// jailSuspension reads the suspension j records, strictly and bounded, and whether it records one: a
// jail with no record yet records none.
func jailSuspension(j jail) (suspendRecord, bool, error) {
	raw, err := regularfile.ReadFile(j.resourceFile(), maxGenerationRecord, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return suspendRecord{}, false, nil
	case err != nil:
		return suspendRecord{}, false, fmt.Errorf("firecracker: read what %s was allocated: %w", j.id, err)
	}

	var res resources

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&res); err != nil || !atEnd(dec) {
		return suspendRecord{}, false, fmt.Errorf("firecracker: %s does not hold a resource record this billet "+
			"writes", j.resourceFile())
	}

	s := res.Suspend
	if s == nil {
		return suspendRecord{}, false, nil
	}

	if !isWorkspaceID(s.Workspace) || !isWorkspaceID(s.Generation) || !slices.Contains(suspendPhases, s.Phase) {
		return suspendRecord{}, false, fmt.Errorf("firecracker: %s's record of a suspension is not one billet "+
			"writes", j.id)
	}

	return *s, true, nil
}
