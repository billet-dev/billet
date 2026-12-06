package hostarchive

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"
	"time"
)

// Source is one group to archive.
type Source struct {
	Name string
	// Root is where the group is restored to, and read from unless From is set.
	Root string
	// From is read in Root's place: the monitor's store is archived from its checkpoint
	// and restored to where the monitor keeps it.
	From   string
	Owners Owners
	// Select says whether rel (slash-separated, never ".") is archived and, for one that
	// is, where a restore puts it. A directory it does not take is not descended into,
	// and why, when it is not empty, is said in the manifest's LeftOut.
	Select func(rel string, d fs.DirEntry) (take bool, class Class, why string)
}

// Request is one archive to write.
type Request struct {
	// Dest is the archive's directory: absolute, and absent or empty.
	Dest       string
	Node       string
	Deployment string
	Hostname   string
	Ceph       *Ceph
	LeftOut    []string
	Sources    []Source
	Now        func() time.Time
}

// Write writes the archive req describes and returns its manifest. The caller opens
// the directory afterwards (Open), which is what verifies it.
func Write(req Request) (Manifest, error) {
	if req.Node == "" || req.Deployment == "" || req.Now == nil {
		return Manifest{}, errors.New("hostarchive: an archive needs its node, its deployment and a clock")
	}

	if err := prepareDest(req.Dest); err != nil {
		return Manifest{}, err
	}

	m := Manifest{
		Kind: Kind, Schema: Schema, CreatedAt: req.Now().UTC().Format(time.RFC3339),
		Hostname: req.Hostname, Node: req.Node, Deployment: req.Deployment, Ceph: req.Ceph,
		LeftOut: append([]string(nil), req.LeftOut...),
	}

	names := newOwnerNames()

	for _, src := range req.Sources {
		g, left, err := writeGroup(req.Dest, src, names)
		if err != nil {
			return Manifest{}, err
		}

		m.Groups = append(m.Groups, g)
		m.LeftOut = append(m.LeftOut, left...)
	}

	if err := m.check(); err != nil {
		return Manifest{}, err
	}

	body, err := m.encode()
	if err != nil {
		return Manifest{}, err
	}

	if err := writeFileSynced(filepath.Join(req.Dest, EntryManifest), body); err != nil {
		return Manifest{}, err
	}

	if err := syncDir(req.Dest); err != nil {
		return Manifest{}, err
	}

	return m, nil
}

// prepareDest makes the archive's directory, 0700, or takes an empty one.
func prepareDest(dest string) error {
	if !filepath.IsAbs(dest) || filepath.Clean(dest) != dest {
		return fmt.Errorf("hostarchive: %q is not an absolute, clean directory", dest)
	}

	switch info, err := os.Lstat(dest); {
	case errors.Is(err, fs.ErrNotExist):
		// THE DIRECTORIES ABOVE IT TOO, 0700: an archive holds the cluster's keys.
		if err := os.MkdirAll(dest, 0o700); err != nil {
			return fmt.Errorf("hostarchive: create %s: %w", dest, err)
		}
	case err != nil:
		return fmt.Errorf("hostarchive: read %s: %w", dest, err)
	case !info.IsDir():
		return fmt.Errorf("hostarchive: %s is not a directory", dest)
	default:
		entries, err := os.ReadDir(dest)
		if err != nil {
			return fmt.Errorf("hostarchive: read %s: %w", dest, err)
		}

		if len(entries) > 0 {
			return fmt.Errorf("hostarchive: %s is not empty, and an archive is one whole thing", dest)
		}
	}

	if err := os.Chmod(dest, 0o700); err != nil {
		return fmt.Errorf("hostarchive: tighten %s: %w", dest, err)
	}

	return syncDir(filepath.Dir(dest))
}

// writeGroup streams one group into its parts.
func writeGroup(dest string, src Source, names *ownerNames) (Group, []string, error) {
	if !groupName(src.Name) || !filepath.IsAbs(src.Root) || filepath.Clean(src.Root) != src.Root || src.Select == nil {
		return Group{}, nil, fmt.Errorf("hostarchive: group %q is not one an archive can hold", src.Name)
	}

	from := src.Root
	if src.From != "" {
		from = src.From
	}

	root, err := os.Lstat(from)
	if err != nil {
		return Group{}, nil, fmt.Errorf("hostarchive: read %s: %w", from, err)
	}

	if !root.IsDir() {
		return Group{}, nil, fmt.Errorf("hostarchive: %s is not a directory", from)
	}

	rootDev := statOf(root).dev

	parts := &partWriter{dir: dest, group: src.Name}
	gz := gzip.NewWriter(parts)
	tw := tar.NewWriter(gz)

	g := Group{Name: src.Name, Root: src.Root, Owners: src.Owners}

	var left []string

	walkErr := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		// AN ENTRY GONE SINCE ITS DIRECTORY WAS LISTED (a busy node's records come and go)
		// is said, never a failure of the whole archive; the root itself is not.
		if err != nil && errors.Is(err, fs.ErrNotExist) && p != from {
			left = append(left, p+": gone while it was archived")

			return nil
		}

		if err != nil {
			return fmt.Errorf("hostarchive: read %s: %w", p, err)
		}

		rel, err := filepath.Rel(from, p)
		if err != nil {
			return err
		}

		rel = filepath.ToSlash(rel)
		class := ClassLive

		if rel != "." {
			take, c, why := src.Select(rel, d)
			if !take {
				if why != "" {
					left = append(left, filepath.Join(src.Root, rel)+": "+why)
				}

				if d.IsDir() {
					return filepath.SkipDir
				}

				return nil
			}

			class = c
		}

		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			left = append(left, filepath.Join(src.Root, rel)+": gone while it was archived")

			return nil
		}

		if err != nil {
			return fmt.Errorf("hostarchive: read %s: %w", p, err)
		}

		st := statOf(info)
		mem := Member{
			Path: rel, Mode: recordedMode(info.Mode()), UID: st.uid, GID: st.gid,
			User: names.user(st.uid), Group: names.group(st.gid), Class: class,
		}

		hdr := &tar.Header{Name: rel, Mode: int64(mem.Mode), Uid: st.uid, Gid: st.gid, Uname: mem.User,
			Gname: mem.Group, ModTime: info.ModTime(), Format: tar.FormatPAX}

		switch {
		case info.IsDir():
			// A MOUNT IS NOT THE GROUP'S: a cache volume mapped under the node's state
			// directory is the store's, and is never archived as a file tree.
			if st.dev != rootDev {
				left = append(left, filepath.Join(src.Root, rel)+": another filesystem is mounted there")

				return filepath.SkipDir
			}

			mem.Type, hdr.Typeflag = TypeDir, tar.TypeDir
			hdr.Name = rel + "/"

			if err := tw.WriteHeader(hdr); err != nil {
				return fmt.Errorf("hostarchive: write %s: %w", p, err)
			}
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return fmt.Errorf("hostarchive: read the link %s: %w", p, err)
			}

			mem.Type, mem.Target = TypeSymlink, target
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, target

			if err := tw.WriteHeader(hdr); err != nil {
				return fmt.Errorf("hostarchive: write %s: %w", p, err)
			}
		case info.Mode().IsRegular():
			sum, size, err := writeFileMember(tw, hdr, p, info)
			if errors.Is(err, errVanished) {
				left = append(left, filepath.Join(src.Root, rel)+": gone while it was archived")

				return nil
			}

			if err != nil {
				return err
			}

			mem.Type, mem.Size, mem.SHA256 = TypeFile, size, sum
		default:
			left = append(left, fmt.Sprintf("%s: a %s, which no archive holds", filepath.Join(src.Root, rel), info.Mode().Type()))

			return nil
		}

		g.Members = append(g.Members, mem)

		return nil
	})
	if walkErr != nil {
		parts.abandon()

		return Group{}, nil, walkErr
	}

	if err := errors.Join(tw.Close(), gz.Close(), parts.close()); err != nil {
		return Group{}, nil, fmt.Errorf("hostarchive: finish group %s: %w", src.Name, err)
	}

	g.Parts = parts.parts
	sort.Strings(left)

	return g, left, nil
}

// errVanished is a file gone, or replaced, between the walk's listing and its open, before
// anything of it was written to the stream.
var errVanished = errors.New("hostarchive: the file is gone")

// writeFileMember copies one regular file into the stream through a descriptor that
// is the file the walk saw, and returns its digest and size.
func writeFileMember(tw *tar.Writer, hdr *tar.Header, p string, seen fs.FileInfo) (string, int64, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return "", 0, errVanished
	}

	if err != nil {
		return "", 0, fmt.Errorf("hostarchive: open %s: %w", p, err)
	}

	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", 0, fmt.Errorf("hostarchive: read %s: %w", p, err)
	}

	// THE FILE THE WALK SAW, or the walk's facts describe another one: a file replaced by a
	// rename since (a record rewritten) is gone as the walk saw it, and nothing has been
	// written of it yet.
	if !info.Mode().IsRegular() || !os.SameFile(info, seen) {
		return "", 0, errVanished
	}

	hdr.Typeflag, hdr.Size = tar.TypeReg, info.Size()

	if err := tw.WriteHeader(hdr); err != nil {
		return "", 0, fmt.Errorf("hostarchive: write %s: %w", p, err)
	}

	h := sha256.New()

	n, err := io.CopyN(io.MultiWriter(tw, h), f, info.Size())
	if err != nil {
		return "", 0, fmt.Errorf("hostarchive: %s held %d of the %d bytes it had when it was opened: %w", p, n,
			info.Size(), err)
	}

	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// partWriter cuts a stream into PartSize files, each digested as it is written.
type partWriter struct {
	dir   string
	group string
	parts []Part
	f     *os.File
	h     hash.Hash
	n     int64
}

func (w *partWriter) Write(b []byte) (int, error) {
	written := 0

	for len(b) > 0 {
		if w.f == nil || w.n == partSize {
			if err := w.next(); err != nil {
				return written, err
			}
		}

		chunk := b
		if room := partSize - w.n; int64(len(chunk)) > room {
			chunk = chunk[:room]
		}

		n, err := w.f.Write(chunk)
		_, _ = w.h.Write(chunk[:n])
		w.n += int64(n)
		written += n

		if err != nil {
			return written, fmt.Errorf("hostarchive: write %s: %w", w.f.Name(), err)
		}

		b = b[n:]
	}

	return written, nil
}

func (w *partWriter) next() error {
	if err := w.finish(); err != nil {
		return err
	}

	name := PartFile(w.group, len(w.parts))

	f, err := os.OpenFile(filepath.Join(w.dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("hostarchive: create %s: %w", name, err)
	}

	w.f, w.h, w.n = f, sha256.New(), 0
	w.parts = append(w.parts, Part{File: name})

	return nil
}

// finish closes the open part, durably, and records it.
func (w *partWriter) finish() error {
	if w.f == nil {
		return nil
	}

	f := w.f
	w.f = nil

	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("hostarchive: finish %s: %w", f.Name(), err)
	}

	last := &w.parts[len(w.parts)-1]
	last.Size, last.SHA256 = w.n, hex.EncodeToString(w.h.Sum(nil))

	return nil
}

// close finishes the stream; a group whose stream wrote nothing still has one part.
func (w *partWriter) close() error {
	if len(w.parts) == 0 {
		if err := w.next(); err != nil {
			return err
		}
	}

	return w.finish()
}

func (w *partWriter) abandon() {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
}

// stat is the part of a Stat_t an archive records, the same on Linux and macOS.
type stat struct {
	uid, gid int
	dev      uint64
}

func statOf(info fs.FileInfo) stat {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return stat{}
	}

	return stat{uid: int(st.Uid), gid: int(st.Gid), dev: widen(st.Dev)}
}

// widen is Stat_t.Dev as a uint64, whose width is the platform's (int32 on macOS).
func widen[T ~int32 | ~uint32 | ~int64 | ~uint64](v T) uint64 { return uint64(v) }

// ownerNames caches what the host calls each id; an id it has no name for is
// recorded without one.
type ownerNames struct {
	users, groups map[int]string
}

func newOwnerNames() *ownerNames {
	return &ownerNames{users: map[int]string{}, groups: map[int]string{}}
}

func (o *ownerNames) user(id int) string {
	if name, ok := o.users[id]; ok {
		return name
	}

	name := ""
	if u, err := user.LookupId(strconv.Itoa(id)); err == nil {
		name = u.Username
	}

	o.users[id] = name

	return name
}

func (o *ownerNames) group(id int) string {
	if name, ok := o.groups[id]; ok {
		return name
	}

	name := ""
	if g, err := user.LookupGroupId(strconv.Itoa(id)); err == nil {
		name = g.Name
	}

	o.groups[id] = name

	return name
}

// writeFileSynced writes a new file, 0600, and flushes it.
func writeFileSynced(p string, body []byte) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("hostarchive: create %s: %w", p, err)
	}

	_, werr := f.Write(body)

	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("hostarchive: write %s: %w", p, err)
	}

	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("hostarchive: open %s to flush it: %w", dir, err)
	}

	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("hostarchive: flush %s: %w", dir, err)
	}

	return nil
}
