package hostarchive

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Archive is an archive's directory, verified.
type Archive struct {
	Dir         string
	Manifest    Manifest
	manifestSHA string
}

// Name is what an upload names the archive: when it was taken, and the start of its
// manifest's digest, so two taken in one second are still two names.
func (a *Archive) Name() string {
	created, err := a.Manifest.Created()
	if err != nil {
		return "unnamed-" + a.manifestSHA[:8]
	}

	return created.UTC().Format("20060102T150405Z") + "-" + a.manifestSHA[:8]
}

// Open verifies the archive in dir: the manifest, every part's size and digest, and
// every group's stream against the members the manifest declares, and nothing in the
// directory it does not declare. It is the one verifier: a fetch, an upload and a
// restore all believe an archive only through it.
func Open(dir string) (*Archive, error) {
	raw, err := readBounded(filepath.Join(dir, EntryManifest), maxManifest)
	if err != nil {
		return nil, err
	}

	m, err := decodeManifest(raw)
	if err != nil {
		return nil, err
	}

	a := &Archive{Dir: dir, Manifest: m, manifestSHA: digest(raw)}

	declared := map[string]bool{EntryManifest: true}

	for _, g := range m.Groups {
		for _, p := range g.Parts {
			declared[p.File] = true
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("hostarchive: read %s: %w", dir, err)
	}

	for _, e := range entries {
		if !declared[e.Name()] || !e.Type().IsRegular() {
			return nil, fmt.Errorf("hostarchive: %s is not something %s declares",
				filepath.Join(dir, e.Name()), EntryManifest)
		}
	}

	for _, g := range m.Groups {
		if err := a.stream(g, nil); err != nil {
			return nil, err
		}
	}

	return a, nil
}

// ReadManifest reads only the manifest of the archive in dir, checked as a manifest and
// nothing else: what it says about the archive, never that the archive is whole.
func ReadManifest(dir string) (Manifest, error) {
	raw, err := readBounded(filepath.Join(dir, EntryManifest), maxManifest)
	if err != nil {
		return Manifest{}, err
	}

	return decodeManifest(raw)
}

// stream reads a group's parts, after proving each, and hands each declared member to
// visit (when set) with a reader of its content, which visit may leave unread. Every
// header must be a member the manifest declares, as it declares it, every file's
// content its digest, and every member must be met once.
func (a *Archive) stream(g Group, visit func(mem Member, content io.Reader) error) error {
	files := make([]io.Reader, 0, len(g.Parts))
	opened := make([]*os.File, 0, len(g.Parts))

	defer func() {
		for _, f := range opened {
			_ = f.Close()
		}
	}()

	for _, p := range g.Parts {
		f, err := openPart(filepath.Join(a.Dir, p.File), p)
		if err != nil {
			return err
		}

		opened = append(opened, f)
		files = append(files, f)
	}

	gz, err := gzip.NewReader(io.MultiReader(files...))
	if err != nil {
		return fmt.Errorf("hostarchive: group %s's stream: %w", g.Name, err)
	}

	byPath := make(map[string]Member, len(g.Members))
	for i := range g.Members {
		byPath[g.Members[i].Path] = g.Members[i]
	}

	met := map[string]bool{}
	tr := tar.NewReader(gz)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return fmt.Errorf("hostarchive: group %s's stream: %w", g.Name, err)
		}

		name := strings.TrimSuffix(hdr.Name, "/")

		mem, ok := byPath[name]
		if !ok || met[name] {
			return fmt.Errorf("hostarchive: group %s's stream holds %q, which the manifest does not declare "+
				"(or declares once)", g.Name, hdr.Name)
		}

		met[name] = true

		if err := headerMatches(hdr, mem); err != nil {
			return fmt.Errorf("hostarchive: group %s: %w", g.Name, err)
		}

		var content io.Reader = strings.NewReader("")

		h := sha256.New()
		if mem.Type == TypeFile {
			content = io.TeeReader(tr, h)
		}

		if visit != nil {
			if err := visit(mem, content); err != nil {
				return err
			}
		}

		if mem.Type == TypeFile {
			// WHAT THE VISITOR LEFT UNREAD IS STILL DIGESTED, so a visitor that skips a
			// member cannot make a damaged one pass.
			if _, err := io.Copy(io.Discard, io.LimitReader(content, mem.Size)); err != nil {
				return fmt.Errorf("hostarchive: group %s: read %s: %w", g.Name, mem.Path, err)
			}

			if hex.EncodeToString(h.Sum(nil)) != mem.SHA256 {
				return fmt.Errorf("hostarchive: group %s: %s is not the file the manifest declares", g.Name, mem.Path)
			}
		}
	}

	// NOTHING AFTER THE TAR'S END but the gzip stream's own end.
	if n, err := io.Copy(io.Discard, io.LimitReader(gz, 1)); err != nil || n != 0 {
		return fmt.Errorf("hostarchive: group %s's stream continues past its end", g.Name)
	}

	if len(met) != len(byPath) {
		for p := range byPath {
			if !met[p] {
				return fmt.Errorf("hostarchive: group %s's stream does not hold %s, which the manifest declares",
					g.Name, p)
			}
		}
	}

	return nil
}

// headerMatches holds a tar header to its declared member.
func headerMatches(hdr *tar.Header, mem Member) error {
	want := map[Type]byte{TypeDir: tar.TypeDir, TypeFile: tar.TypeReg, TypeSymlink: tar.TypeSymlink}[mem.Type]

	switch {
	case hdr.Typeflag != want:
		return fmt.Errorf("%s is not the %s the manifest declares", mem.Path, mem.Type)
	case hdr.Mode&^0o7777 != 0 || uint32(hdr.Mode) != mem.Mode:
		return fmt.Errorf("%s's mode is not the one the manifest declares", mem.Path)
	case hdr.Uid != mem.UID || hdr.Gid != mem.GID:
		return fmt.Errorf("%s's owner is not the one the manifest declares", mem.Path)
	case mem.Type == TypeFile && hdr.Size != mem.Size:
		return fmt.Errorf("%s's size is not the one the manifest declares", mem.Path)
	case mem.Type == TypeSymlink && hdr.Linkname != mem.Target:
		return fmt.Errorf("%s's target is not the one the manifest declares", mem.Path)
	}

	return nil
}

// openPart proves a part's size and digest, then opens it to be read from its start.
func openPart(p string, want Part) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("hostarchive: open %s: %w", p, err)
	}

	h := sha256.New()

	n, err := io.Copy(h, io.LimitReader(f, PartSize+1))
	if err != nil || n != want.Size || hex.EncodeToString(h.Sum(nil)) != want.SHA256 {
		_ = f.Close()

		return nil, fmt.Errorf("hostarchive: %s is not the part the manifest declares", p)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()

		return nil, fmt.Errorf("hostarchive: read %s again: %w", p, err)
	}

	return f, nil
}

// readBounded reads a regular file, refusing one larger than limit.
func readBounded(p string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("hostarchive: open %s: %w", p, err)
	}

	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("hostarchive: %s is not a regular file", p)
	}

	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("hostarchive: read %s: %w", p, err)
	}

	if int64(len(body)) > limit {
		return nil, fmt.Errorf("hostarchive: %s is larger than any this writes", p)
	}

	return body, nil
}
