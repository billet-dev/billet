package hostarchive

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/billet-dev/billet/internal/durablefile"
)

// Action is what a restore does with one member.
type Action string

const (
	// ActionInstall puts a member where nothing is.
	ActionInstall Action = "install"
	// ActionKeep leaves what is already there, because it is the member: the same
	// directory, the same bytes, the same link.
	ActionKeep Action = "keep"
)

// Step is one member's place in a restore.
type Step struct {
	Group  string
	Member Member
	// Target is the absolute path the member is restored to.
	Target string
	Action Action
	uid    int
	gid    int
}

// Refusal is a member a restore will not put back, and why. One refusal stops the
// whole restore before anything is written: nothing is ever overwritten.
type Refusal struct {
	Target string
	Reason string
}

// Plan is a restore, decided before anything is written.
type Plan struct {
	Archive *Archive
	// SideDir is where side members go.
	SideDir  string
	Steps    []Step
	Refusals []Refusal
	// Notes say what the operator should know: an owner that does not resolve here yet
	// and is restored as root.
	Notes []string
}

// Counts is how many steps install and how many keep.
func (p *Plan) Counts() (int, int) {
	install := 0

	for i := range p.Steps {
		if p.Steps[i].Action == ActionInstall {
			install++
		}
	}

	return install, len(p.Steps) - install
}

// PlanRestore decides, for every member of the archive, whether it is installed or
// already there, and refuses every one whose target holds something else. sideDir
// is absolute, and is where side members go.
func PlanRestore(a *Archive, sideDir string) (*Plan, error) {
	if !filepath.IsAbs(sideDir) || filepath.Clean(sideDir) != sideDir {
		return nil, fmt.Errorf("hostarchive: %q is not an absolute, clean directory", sideDir)
	}

	p := &Plan{Archive: a, SideDir: sideDir}
	owners := newOwnerIDs()

	for gi := range a.Manifest.Groups {
		g := &a.Manifest.Groups[gi]

		for mi := range g.Members {
			mem := g.Members[mi]
			target := filepath.Join(g.Root, filepath.FromSlash(mem.Path))
			if mem.Class == ClassSide {
				target = filepath.Join(sideDir, filepath.FromSlash(mem.Path))
			}

			uid, gid, note := owners.resolve(g.Owners, mem)
			if note != "" {
				p.Notes = append(p.Notes, target+": "+note)
			}

			action, reason, err := judge(target, mem)
			if err != nil {
				return nil, err
			}

			if reason != "" {
				p.Refusals = append(p.Refusals, Refusal{Target: target, Reason: reason})

				continue
			}

			p.Steps = append(p.Steps, Step{Group: g.Name, Member: mem, Target: target, Action: action, uid: uid, gid: gid})
		}
	}

	return p, nil
}

// judge says what is at target against the member: nothing (install), the member
// itself (keep), or something else (a refusal's reason). A target it cannot read is
// an error: could-not-tell is never "nothing there".
func judge(target string, mem Member) (Action, string, error) {
	info, err := os.Lstat(target)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ActionInstall, "", nil
	case err != nil:
		return "", "", fmt.Errorf("hostarchive: read %s: %w", target, err)
	}

	switch mem.Type {
	case TypeDir:
		if info.IsDir() {
			return ActionKeep, "", nil
		}

		return "", fmt.Sprintf("is a %s, and the archive's is a directory", kind(info)), nil
	case TypeSymlink:
		if info.Mode()&fs.ModeSymlink == 0 {
			return "", fmt.Sprintf("is a %s, and the archive's is a link to %s", kind(info), mem.Target), nil
		}

		have, err := os.Readlink(target)
		if err != nil {
			return "", "", fmt.Errorf("hostarchive: read the link %s: %w", target, err)
		}

		if have != mem.Target {
			return "", fmt.Sprintf("links to %s, and the archive's to %s", have, mem.Target), nil
		}

		return ActionKeep, "", nil
	default:
		if !info.Mode().IsRegular() {
			return "", fmt.Sprintf("is a %s, and the archive's is a file", kind(info)), nil
		}

		same, err := sameFile(target, mem)
		if err != nil {
			return "", "", err
		}

		if !same {
			return "", "holds other bytes than the archive's", nil
		}

		return ActionKeep, "", nil
	}
}

func kind(info fs.FileInfo) string {
	switch {
	case info.IsDir():
		return "directory"
	case info.Mode()&fs.ModeSymlink != 0:
		return "link"
	case info.Mode().IsRegular():
		return "file"
	default:
		return info.Mode().Type().String()
	}
}

// sameFile reports whether the regular file at p is the member's bytes.
func sameFile(p string, mem Member) (bool, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, fmt.Errorf("hostarchive: open %s: %w", p, err)
	}

	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("hostarchive: read %s: %w", p, err)
	}

	if !info.Mode().IsRegular() || info.Size() != mem.Size {
		return false, nil
	}

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, fmt.Errorf("hostarchive: read %s: %w", p, err)
	}

	return hex.EncodeToString(h.Sum(nil)) == mem.SHA256, nil
}

// ErrRefused is a plan with refusals, which is never executed.
var ErrRefused = errors.New("hostarchive: the restore is refused")

// Execute carries the plan out, group by group in the archive's order, each member
// from the archive's stream as Open verified it. A member planned for installing
// whose target has since been filled is kept if it is the member and fails the
// restore if it is not; a restore cut short is finished by planning and running it
// again, since everything it installed is then kept.
func (p *Plan) Execute() error {
	if len(p.Refusals) > 0 {
		return ErrRefused
	}

	steps := map[string]Step{}
	for i := range p.Steps {
		steps[p.Steps[i].Group+"\x00"+p.Steps[i].Member.Path] = p.Steps[i]
	}

	for gi := range p.Archive.Manifest.Groups {
		g := &p.Archive.Manifest.Groups[gi]

		err := p.Archive.stream(*g, func(mem Member, content io.Reader) error {
			s, ok := steps[g.Name+"\x00"+mem.Path]
			if !ok {
				return fmt.Errorf("hostarchive: %s of group %s is in no step of the plan", mem.Path, g.Name)
			}

			if s.Action == ActionKeep {
				return nil
			}

			// THE SIDE DIRECTORY'S OWN ROOT, made for the first side member.
			if mem.Class == ClassSide {
				if err := (durablefile.Installer{}).MkdirAll(p.SideDir, 0o700); err != nil {
					return fmt.Errorf("hostarchive: make %s: %w", p.SideDir, err)
				}
			}

			return install(s, content)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// install puts one member at its target.
func install(s Step, content io.Reader) error {
	parent := filepath.Dir(s.Target)

	// A GROUP'S ROOT MAY BE ITS FIRST DIRECTORY ON A NEW HOST (/var/lib/ceph/<fsid>), and
	// what holds it is the host's, root's and 0755, as a package would leave it.
	if s.Member.Path == "." {
		if err := (durablefile.Installer{}).MkdirAll(parent, 0o755); err != nil {
			return fmt.Errorf("hostarchive: make %s: %w", parent, err)
		}
	}

	var err error

	switch s.Member.Type {
	case TypeDir:
		err = installDir(s)
	case TypeSymlink:
		err = installLink(s)
	default:
		err = installFile(s, content)
	}

	if err != nil {
		return err
	}

	return syncDir(parent)
}

func installDir(s Step) error {
	if err := os.Mkdir(s.Target, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return keptSince(s)
		}

		return fmt.Errorf("hostarchive: make %s: %w", s.Target, err)
	}

	f, err := os.OpenFile(s.Target, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("hostarchive: open %s: %w", s.Target, err)
	}

	defer func() { _ = f.Close() }()

	// THE OWNER BEFORE THE MODE: chown clears setuid and setgid.
	if err := errors.Join(f.Chown(s.uid, s.gid), f.Chmod(fileMode(s.Member.Mode)), f.Sync()); err != nil {
		return fmt.Errorf("hostarchive: give %s its owner and mode: %w", s.Target, err)
	}

	return nil
}

func installLink(s Step) error {
	if err := os.Symlink(s.Member.Target, s.Target); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return keptSince(s)
		}

		return fmt.Errorf("hostarchive: link %s: %w", s.Target, err)
	}

	if err := os.Lchown(s.Target, s.uid, s.gid); err != nil {
		return fmt.Errorf("hostarchive: give %s its owner: %w", s.Target, err)
	}

	return nil
}

func installFile(s Step, content io.Reader) error {
	inst := durablefile.Installer{
		// THE OWNER BEFORE THE MODE, on the staged file, before it has its name.
		SetMode: func(f *os.File, mode fs.FileMode) error {
			return errors.Join(f.Chown(s.uid, s.gid), f.Chmod(mode))
		},
	}

	_, err := inst.InstallNew(filepath.Dir(s.Target), filepath.Base(s.Target), fileMode(s.Member.Mode),
		func(w io.Writer) error {
			h := sha256.New()

			n, err := io.Copy(io.MultiWriter(w, h), content)
			if err != nil {
				return fmt.Errorf("hostarchive: write %s: %w", s.Target, err)
			}

			// REFUSED BEFORE IT HAS ITS NAME.
			if n != s.Member.Size || hex.EncodeToString(h.Sum(nil)) != s.Member.SHA256 {
				return fmt.Errorf("hostarchive: %s is not the file the manifest declares", s.Target)
			}

			return nil
		})
	if errors.Is(err, fs.ErrExist) {
		return keptSince(s)
	}

	if err != nil {
		return fmt.Errorf("hostarchive: install %s: %w", s.Target, err)
	}

	return nil
}

// keptSince judges a target filled since the plan: the member, or a failure.
func keptSince(s Step) error {
	action, reason, err := judge(s.Target, s.Member)
	if err != nil {
		return err
	}

	if action != ActionKeep {
		return fmt.Errorf("hostarchive: %s was filled since the restore was planned, and %s", s.Target, reason)
	}

	return nil
}

// ownerIDs resolves a member's owner on this host.
type ownerIDs struct {
	users, groups map[string]int
}

func newOwnerIDs() *ownerIDs {
	return &ownerIDs{users: map[string]int{}, groups: map[string]int{}}
}

// resolve answers the ids a member is given, and a note when a name does not resolve
// here and root is used instead, which is never wider than the archive's owner.
func (o *ownerIDs) resolve(owners Owners, mem Member) (int, int, string) {
	if owners == OwnersNumeric {
		return mem.UID, mem.GID, ""
	}

	uid, uok := o.lookup(o.users, mem.User, mem.UID, func(name string) (string, error) {
		u, err := user.Lookup(name)
		if err != nil {
			return "", err
		}

		return u.Uid, nil
	})

	gid, gok := o.lookup(o.groups, mem.Group, mem.GID, func(name string) (string, error) {
		g, err := user.LookupGroup(name)
		if err != nil {
			return "", err
		}

		return g.Gid, nil
	})

	var note bytes.Buffer

	if !uok {
		fmt.Fprintf(&note, "its owner %s is not on this host yet, so it is root's", orID(mem.User, mem.UID))
	}

	if !gok {
		if note.Len() > 0 {
			note.WriteString("; ")
		}

		fmt.Fprintf(&note, "its group %s is not on this host yet, so it is root's", orID(mem.Group, mem.GID))
	}

	return uid, gid, note.String()
}

// lookup answers a name's id here: root's for root, the recorded one's name's, and 0
// with false for a name this host does not know, or none recorded for an id but root.
func (o *ownerIDs) lookup(cache map[string]int, name string, recorded int, find func(string) (string, error)) (int, bool) {
	if recorded == 0 {
		return 0, true
	}

	if name == "" {
		return 0, false
	}

	if id, ok := cache[name]; ok {
		return id, id >= 0
	}

	id := -1

	if s, err := find(name); err == nil {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			id = n
		}
	}

	cache[name] = id

	if id < 0 {
		return 0, false
	}

	return id, true
}

func orID(name string, id int) string {
	if name != "" {
		return name
	}

	return "uid/gid " + strconv.Itoa(id)
}
