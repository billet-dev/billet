package firecracker

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/regularfile"
)

// A suspended workspace's generation on its node (#514): under the node's generations
// directory, <workspace>/<generation>/ holds the generation's state and memory, each sealed
// under the workspace's data key as it was written (GenerationSealer), the record of what the
// generation is, and the claim of the resume that runs it. Every name is made of ids alone,
// and every file is root's alone.
//
// THE RECORD IS WRITTEN ONCE AND IS WHAT "COMPLETE" MEANS: it is installed only once both
// sealed files are durable, never replaced, and a suspension whose record is durable is
// past its point of no return, whatever its jail says. The claim is the at-most-once of a
// resume (ADR-017): written durably before anything of the generation is loaded, and never
// taken back.

// The files of a generation's directory.
const (
	generationStateFile  = "state.sealed"
	generationMemoryFile = "memory.sealed"
	generationRecordFile = "record.json"
	generationClaimFile  = "claim.json"
)

// generationRecordFormat is the record's format, which a reader refuses any other of.
const generationRecordFormat = 1

// maxGenerationRecord bounds a record's or a claim's bytes as they are read back: a few
// hundred are written, and the bound is what keeps a reader from following a file that is
// not one.
const maxGenerationRecord = 64 << 10

// WithGenerations keeps suspended workspaces' generations under dir, which the node's state
// directory holds; without it this provider keeps none.
func WithGenerations(dir string) Option {
	return func(p *Provider) { p.generationsDir = dir }
}

// generationRecord is what one generation is: whose, of which VMM, captured on what, and
// where its disks are, each a fact the capture's host read from its own records, never from
// the guest. A resume is checked against it before anything is claimed.
type generationRecord struct {
	Format     int    `json:"format"`
	Deployment string `json:"deployment"`
	Workspace  string `json:"workspace"`
	Generation string `json:"generation"`
	// Source is the lease of the VMM the generation was captured from.
	Source string `json:"source"`
	// Host is the capturing host, guest kernel and VMM as a golden's record describes them,
	// and the generation's shape, the image its root was cloned from and the sealed files'
	// digests: what a resume's host must match, and the shape it must ask for again.
	Host compatibility `json:"host"`
	// RootSnap is the root disk's snapshot as it was taken (billet-<source>@<generation>),
	// Suspended the disk it was renamed to, and Volume and VolumeSnap the checkout and its
	// snapshot.
	RootSnap   string `json:"root_snap"`
	Suspended  string `json:"suspended"`
	Volume     string `json:"volume"`
	VolumeSnap string `json:"volume_snap"`
	// RootStore is the store the root disk was made in (#1285), empty for none recorded.
	RootStore string `json:"root_store,omitempty"`
	// RestoredFrom is the golden the source was restored from.
	RestoredFrom *restoredFrom `json:"restored_from,omitempty"`
	// Network is the source's workspace network as its jail recorded it, whose guest side a
	// resume recreates, since the guest's memory holds it.
	Network workspaceRecord `json:"network"`
	// Unique is the proof the source was made unique (#938), which a resume carries, since
	// its guest is the source's own and never passes a fork's barrier again.
	Unique *uniqueRecord `json:"unique"`
	// MountedHome is the home the source's guest held (#513), by its non-secret identity.
	MountedHome string `json:"mounted_home,omitempty"`
}

// generationNameSet is the store's names of one suspension: the root's snapshot as it was
// taken, the disk it was renamed to, and the checkout and its snapshot.
type generationNameSet struct {
	rootSnap, suspended, volume, volumeSnap string
}

// generationNames are the store's names of a suspension of source's root in workspace's
// checkout, as the store makes them (ceph.SuspendedPrefix, its volume's suspend- snapshot),
// spelled here because a provider imports no store; a test on each side pins them.
func generationNames(source, workspace, generation string) generationNameSet {
	volume := workspaceVolumePrefix + workspace

	return generationNameSet{
		rootSnap:   provider.InstanceName(source) + "@" + generation,
		suspended:  suspendedPrefix + generation,
		volume:     volume,
		volumeSnap: volume + "@" + volumeSuspendPrefix + generation,
	}
}

// The store's spelling of a suspended root disk's name and of a checkout's suspension
// snapshot (ceph.SuspendedPrefix, ceph's volumeSuspendPrefix).
const (
	suspendedPrefix     = "suspended-"
	volumeSuspendPrefix = "suspend-"
)

// check refuses a record a capture of this deployment would not write: any field missing, a
// format of another version, or a name not made of its ids.
func (r generationRecord) check(owner string) error {
	if r.Format != generationRecordFormat {
		return fmt.Errorf("firecracker: a generation's record is format %d, and this billet reads %d", r.Format,
			generationRecordFormat)
	}

	if r.Deployment != owner {
		return fmt.Errorf("firecracker: generation %s is deployment %s's, not this one's", bounded(r.Generation),
			bounded(r.Deployment))
	}

	if !isWorkspaceID(r.Workspace) || !isWorkspaceID(r.Generation) || !isWorkspaceID(r.Source) {
		return errors.New("firecracker: a generation's record does not name its workspace, generation and source by id")
	}

	if names := generationNames(r.Source, r.Workspace, r.Generation); r.RootSnap != names.rootSnap ||
		r.Suspended != names.suspended || r.Volume != names.volume || r.VolumeSnap != names.volumeSnap {
		return fmt.Errorf("firecracker: generation %s's record names disks that are not its own", r.Generation)
	}

	host := r.Host
	if host.Format != compatibilityFormat || host.CPU == "" || host.CPUFeatures == "" || host.HostKernel == "" ||
		host.VMM == "" || host.GuestKernel == "" || host.StateDigest == "" || host.MemoryDigest == "" ||
		host.Image == "" || host.VCPUs <= 0 || host.Memory <= 0 || !r.Unique.proved() {
		return fmt.Errorf("firecracker: generation %s's record is not whole", r.Generation)
	}

	// ITS FINGERPRINT RECOMPUTED, as a golden's record's is: one its host fields do not give
	// describes a host other than the one it claims.
	if host.fingerprint() != host.Fingerprint {
		return fmt.Errorf("firecracker: generation %s's record names a fingerprint its host fields do not give",
			r.Generation)
	}

	if r.Network.WorkspaceID != r.Workspace {
		return fmt.Errorf("firecracker: generation %s's record names another workspace's network", r.Generation)
	}

	if _, err := r.Network.parse(); err != nil {
		return fmt.Errorf("firecracker: generation %s's record names a network billet cannot make: %w", r.Generation,
			err)
	}

	return nil
}

// evidence is what a suspension answers of its record, whose bytes digest is.
func (r generationRecord) evidence(digest string) provider.GenerationEvidence {
	return provider.GenerationEvidence{
		Workspace: r.Workspace, Generation: r.Generation, Source: r.Source, Fingerprint: r.Host.Fingerprint,
		Record: digest, State: r.Host.StateDigest, Memory: r.Host.MemoryDigest,
		SystemSnap: r.RootSnap, VolumeSnap: r.VolumeSnap,
	}
}

// errNoGenerations is a node configured to keep no generations.
var errNoGenerations = errors.New("this node keeps no suspended workspaces' generations")

// generationDir is the directory of workspace's generation, refusing an id that is not one.
func (p *Provider) generationDir(workspace, generation string) (string, error) {
	if p.generationsDir == "" {
		return "", fmt.Errorf("firecracker: %w", errNoGenerations)
	}

	if !isWorkspaceID(workspace) || !isWorkspaceID(generation) {
		return "", fmt.Errorf("firecracker: %s and %s do not name a workspace's generation", bounded(workspace),
			bounded(generation))
	}

	return filepath.Join(p.generationsDir, workspace, generation), nil
}

// prepareGenerationDir makes workspace's generation's directory, root's alone, durably.
func (p *Provider) prepareGenerationDir(workspace, generation string) (string, error) {
	dir, err := p.generationDir(workspace, generation)
	if err != nil {
		return "", err
	}

	if err := (durablefile.Installer{}).MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("firecracker: make the directory of generation %s: %w", generation, err)
	}

	for _, d := range []string{p.generationsDir, filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o700); err != nil {
			return "", fmt.Errorf("firecracker: keep %s root's alone: %w", d, err)
		}
	}

	return dir, nil
}

// recordDigestOf is the digest a generation's record is answered by: the SHA-256 of its bytes
// as written.
func recordDigestOf(raw []byte) string {
	sum := sha256.Sum256(raw)

	return "sha256:" + hex.EncodeToString(sum[:])
}

// writeGenerationRecord installs rec, once: a record already there is answered only when its
// bytes are these, which an ask whose answer was lost finds, and refused otherwise. It
// answers the digest of the record's bytes.
func (p *Provider) writeGenerationRecord(rec generationRecord) (string, error) {
	if err := rec.check(p.owner); err != nil {
		return "", err
	}

	dir, err := p.generationDir(rec.Workspace, rec.Generation)
	if err != nil {
		return "", err
	}

	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return "", fmt.Errorf("firecracker: encode generation %s's record: %w", rec.Generation, err)
	}

	raw = append(raw, '\n')

	_, err = (durablefile.Installer{}).InstallNew(dir, generationRecordFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(raw)

		return err
	})

	if errors.Is(err, fs.ErrExist) {
		there, _, found, readErr := p.readGenerationRecord(rec.Workspace, rec.Generation)

		switch {
		case readErr != nil:
			return "", errors.Join(err, readErr)
		case !found:
			return "", fmt.Errorf("firecracker: generation %s's record was there and then not: %w", rec.Generation, err)
		case !bytes.Equal(there, raw):
			return "", fmt.Errorf("firecracker: generation %s already has another record, which is never replaced",
				rec.Generation)
		}

		// ITS NAME MADE DURABLE TOO: a write that linked it and crashed before its directory's
		// sync left one a power loss can take back.
		if err := p.syncGenerationDirs(dir); err != nil {
			return "", err
		}

		return recordDigestOf(raw), nil
	}

	if err != nil {
		return "", fmt.Errorf("firecracker: record generation %s: %w", rec.Generation, err)
	}

	return recordDigestOf(raw), nil
}

// readGenerationRecord reads workspace's generation's record, strictly and bounded, through a
// descriptor that follows no link: its bytes, the record and whether one is there. Only a
// directory or a record proved absent is not there; anything unread is an error.
func (p *Provider) readGenerationRecord(workspace, generation string) ([]byte, generationRecord, bool, error) {
	dir, err := p.generationDir(workspace, generation)
	if err != nil {
		return nil, generationRecord{}, false, err
	}

	raw, err := regularfile.ReadFile(filepath.Join(dir, generationRecordFile), maxGenerationRecord,
		regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, generationRecord{}, false, nil
	case err != nil:
		return nil, generationRecord{}, false, fmt.Errorf("firecracker: read generation %s's record: %w", generation, err)
	}

	var rec generationRecord

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&rec); err != nil || !atEnd(dec) {
		return nil, generationRecord{}, false, fmt.Errorf("firecracker: generation %s's record is not one billet "+
			"writes", generation)
	}

	if err := rec.check(p.owner); err != nil {
		return nil, generationRecord{}, false, err
	}

	if rec.Workspace != workspace || rec.Generation != generation {
		return nil, generationRecord{}, false, fmt.Errorf("firecracker: the record under generation %s names another",
			generation)
	}

	return raw, rec, true, nil
}

// atEnd reports whether dec has nothing left but white space: one JSON value and nothing after
// it, a stray closing bracket included.
func atEnd(dec *json.Decoder) bool {
	var rest json.RawMessage

	return errors.Is(dec.Decode(&rest), io.EOF)
}

// generationComplete reports whether workspace's generation's record is durable, and is the
// suspension of source's VMM: a suspension past its point of no return. Anything unread, or a
// record of another source, is an error, never "not complete"; and so is a generation whose
// directory is not there, since a suspension makes it before it begins (a state volume not
// mounted, or restored from before it, holds no record and says nothing of one).
//
// JUDGED BY ITS IDENTITY ALONE (identifyGenerationRecord): a teardown needs only whose
// suspension it is, and a record a later billet would read whole is still this one's, so a
// change to what a record holds never keeps a jail from its teardown.
func (p *Provider) generationComplete(workspace, generation, source string) (bool, error) {
	dir, err := p.generationDir(workspace, generation)
	if err != nil {
		return false, err
	}

	switch info, err := os.Lstat(dir); {
	case err != nil:
		return false, fmt.Errorf("firecracker: generation %s's directory is not there to say whether it is complete: "+
			"%w", generation, err)
	case !info.IsDir():
		return false, fmt.Errorf("firecracker: generation %s's directory is not one billet makes", generation)
	}

	raw, err := regularfile.ReadFile(filepath.Join(dir, generationRecordFile), maxGenerationRecord,
		regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("firecracker: read generation %s's record: %w", generation, err)
	}

	if err := p.identifyGenerationRecord(raw, workspace, generation, source); err != nil {
		return false, err
	}

	// COMPLETE ONLY ONCE DURABLE: a record a crashed write linked and never synced is made so
	// before anything is done on its word.
	if err := p.syncGenerationDirs(dir); err != nil {
		return false, err
	}

	return true, nil
}

// generationIdentity is what a generation's record says of whose suspension it is, read apart
// from the rest, which a later billet may change.
type generationIdentity struct {
	Deployment string `json:"deployment"`
	Workspace  string `json:"workspace"`
	Generation string `json:"generation"`
	Source     string `json:"source"`
}

// identifyGenerationRecord refuses raw unless it is one JSON object naming this deployment,
// workspace, generation and source.
func (p *Provider) identifyGenerationRecord(raw []byte, workspace, generation, source string) error {
	var id generationIdentity

	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&id); err != nil || !atEnd(dec) {
		return fmt.Errorf("firecracker: generation %s's record is not one billet writes", generation)
	}

	switch {
	case id.Deployment != p.owner:
		return fmt.Errorf("firecracker: generation %s's record is deployment %s's, not this one's", generation,
			bounded(id.Deployment))
	case id.Workspace != workspace || id.Generation != generation:
		return fmt.Errorf("firecracker: the record under generation %s names another", generation)
	case id.Source != source:
		return fmt.Errorf("firecracker: generation %s's record is the suspension of %s, not %s", generation,
			bounded(id.Source), bounded(source))
	}

	return nil
}

// syncGenerationDirs makes dir's entries durable, and its own name and its workspace's under
// the generations directory.
func (p *Provider) syncGenerationDirs(dir string) error {
	for _, d := range []string{dir, filepath.Dir(dir), p.generationsDir} {
		if err := (durablefile.Installer{}).SyncDirectory(d); err != nil {
			return fmt.Errorf("firecracker: make %s durable: %w", d, err)
		}
	}

	return nil
}

// claimPhase is how far a resume of a generation got, each phase durable before the step it
// permits. A closed set; no phase is ever taken back.
type claimPhase string

const (
	// claimClaimed is the generation spent on its resume's instance, before anything of it is
	// loaded; claimLoading is its VMM about to load it; claimWoken its guest released.
	claimClaimed claimPhase = "claimed"
	claimLoading claimPhase = "loading"
	claimWoken   claimPhase = "woken"
)

// claimPhases is the closed set, in the order a resume moves through it.
var claimPhases = []claimPhase{claimClaimed, claimLoading, claimWoken}

// generationClaim is a generation spent on the resume of instance.
type generationClaim struct {
	Instance string     `json:"instance"`
	Phase    claimPhase `json:"phase"`
}

// wellFormed is whether c names a workspace's compute by billet's instance name and a phase of
// the closed set.
func (c generationClaim) wellFormed() bool {
	lease, ours := provider.LeaseOf(c.Instance)

	return ours && isWorkspaceID(lease) && slices.Contains(claimPhases, c.Phase)
}

// writeGenerationClaim installs claim for workspace's generation, durably, refusing to move it
// back: a claim of another instance, or a phase before the one recorded, is never written.
func (p *Provider) writeGenerationClaim(workspace, generation string, claim generationClaim) error {
	if !claim.wellFormed() {
		return fmt.Errorf("firecracker: %s in phase %s is not a resume's claim", bounded(claim.Instance),
			bounded(string(claim.Phase)))
	}

	dir, err := p.generationDir(workspace, generation)
	if err != nil {
		return err
	}

	raw, err := json.Marshal(claim)
	if err != nil {
		return fmt.Errorf("firecracker: encode generation %s's claim: %w", generation, err)
	}

	raw = append(raw, '\n')

	// THE FIRST CLAIM IS EXCLUSIVE, by a hard link that refuses a name already there: two resumes
	// of one generation under two instances, each holding only its own lease's lock, can both read
	// none, and only one links. The other reads the claim that landed and is judged by it.
	for range 2 {
		there, found, err := p.readGenerationClaim(workspace, generation)

		switch {
		case err != nil:
			return err
		case found && there.Instance != claim.Instance:
			return fmt.Errorf("firecracker: generation %s is claimed by %s, never by another", generation,
				there.Instance)
		case found && slices.Index(claimPhases, there.Phase) > slices.Index(claimPhases, claim.Phase):
			return fmt.Errorf("firecracker: generation %s's claim is %s already, never moved back to %s", generation,
				there.Phase, claim.Phase)
		}

		install := durablefile.Installer{}.Install
		if !found {
			install = durablefile.Installer{}.InstallNew

			if p.beforeFirstClaim != nil {
				p.beforeFirstClaim()
			}
		}

		_, err = install(dir, generationClaimFile, 0o600, func(w io.Writer) error {
			_, err := w.Write(raw)

			return err
		})

		switch {
		case err == nil:
			return nil
		case !found && errors.Is(err, fs.ErrExist):
			continue
		default:
			return fmt.Errorf("firecracker: claim generation %s: %w", generation, err)
		}
	}

	return fmt.Errorf("firecracker: generation %s's claim kept changing while it was made", generation)
}

// readGenerationClaim reads workspace's generation's claim, strictly: whether there is one,
// absent only on proof, and anything unread an error.
func (p *Provider) readGenerationClaim(workspace, generation string) (generationClaim, bool, error) {
	dir, err := p.generationDir(workspace, generation)
	if err != nil {
		return generationClaim{}, false, err
	}

	raw, err := regularfile.ReadFile(filepath.Join(dir, generationClaimFile), maxGenerationRecord,
		regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return generationClaim{}, false, nil
	case err != nil:
		return generationClaim{}, false, fmt.Errorf("firecracker: read generation %s's claim: %w", generation, err)
	}

	var claim generationClaim

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&claim); err != nil || !atEnd(dec) {
		return generationClaim{}, false, fmt.Errorf("firecracker: generation %s's claim is not one billet writes",
			generation)
	}

	if !claim.wellFormed() {
		return generationClaim{}, false, fmt.Errorf("firecracker: generation %s's claim is not one billet writes",
			generation)
	}

	return claim, true, nil
}

// removeSealedFiles removes workspace's generation's sealed state and memory once its resumed
// guest is woken, keeping the record and the claim, which keep the generation spent; a file
// already gone is success, and the directory is flushed after.
func (p *Provider) removeSealedFiles(workspace, generation string) error {
	dir, err := p.generationDir(workspace, generation)
	if err != nil {
		return err
	}

	for _, name := range []string{generationStateFile, generationMemoryFile} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("firecracker: remove generation %s's %s: %w", generation, name, err)
		}
	}

	if err := (durablefile.Installer{}).SyncDirectory(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("firecracker: remove generation %s's sealed files: %w", generation, err)
	}

	return nil
}

// discardGenerationFiles removes workspace's generation's directory whole, the workspace's
// directory with it once it holds nothing: a discarded generation's, or an aborted suspension's
// before its record. A directory already gone is success.
func (p *Provider) discardGenerationFiles(workspace, generation string) error {
	dir, err := p.generationDir(workspace, generation)
	if err != nil {
		return err
	}

	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("firecracker: remove generation %s's files: %w", generation, err)
	}

	parent := filepath.Dir(dir)

	// ITS WORKSPACE'S DIRECTORY GOES ONCE EMPTY; one another generation holds stays.
	if err := os.Remove(parent); err != nil && !errors.Is(err, fs.ErrNotExist) && !isNotEmpty(err) {
		return fmt.Errorf("firecracker: remove workspace %s's generations directory: %w", workspace, err)
	}

	for _, d := range []string{parent, p.generationsDir} {
		if err := (durablefile.Installer{}).SyncDirectory(d); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("firecracker: remove generation %s's files: %w", generation, err)
		}
	}

	return nil
}

// isNotEmpty reports a removal refused because the directory holds something.
func isNotEmpty(err error) bool {
	return errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST)
}

// generationEndedFile is where a generation keeps the holders of its owner's home its suspension
// ended at its asking (#514 (d)), apart from its record, whose strict reader an earlier billet holds
// to the fields it knew: a node rolled back reads the record it wrote, and only this goes unread.
const generationEndedFile = "ended.json"

// maxEndedFile bounds ended.json's read: eight holders, each three names of workspace.MaxHolderName
// bytes that JSON may write six bytes a byte, and their pids and keys, well within.
const maxEndedFile = 64 << 10

// writeGenerationEnded keeps ended in workspace's generation's directory, durably, before its record
// is written, so a suspension asked again after its record answers them too.
func (p *Provider) writeGenerationEnded(workspace, generation string, ended homeHolders) error {
	dir, err := p.generationDir(workspace, generation)
	if err != nil {
		return err
	}

	raw, err := ended.Encode()
	if err != nil {
		return fmt.Errorf("firecracker: generation %s's ended holders: %w", generation, err)
	}

	_, err = (durablefile.Installer{}).Install(dir, generationEndedFile, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, raw)

		return err
	})

	return err
}

// generationEnded is the holders workspace's generation's suspension ended, nil for none, or for a
// file that cannot be read whole: the guest's words, which decide nothing, so one unread is none
// answered.
func (p *Provider) generationEnded(workspace, generation string) *homeHolders {
	dir, err := p.generationDir(workspace, generation)
	if err != nil {
		return nil
	}

	raw, err := regularfile.ReadFile(filepath.Join(dir, generationEndedFile), maxEndedFile, regularfile.Options{NoFollow: true})
	if err != nil {
		return nil
	}

	h, err := decodeHomeHolders(string(raw))
	if err != nil || h.Empty() {
		return nil
	}

	return &h
}
