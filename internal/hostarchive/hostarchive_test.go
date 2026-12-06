package hostarchive

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/deployarchive"
)

// tree is a directory tree as a test compares it: each path's type, mode and content
// or target.
type tree map[string]string

func snapshot(t *testing.T, root string) tree {
	t.Helper()

	out := tree{}

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}

		info, err := d.Info()
		if err != nil {
			return err
		}

		switch {
		case info.IsDir():
			out[rel] = "dir " + info.Mode().String()
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}

			out[rel] = "link " + target
		default:
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}

			out[rel] = "file " + info.Mode().String() + " " + string(body)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("read %s: %v", root, err)
	}

	return out
}

func diff(t *testing.T, want, got tree) {
	t.Helper()

	var keys []string
	for k := range want {
		keys = append(keys, k)
	}

	for k := range got {
		if _, ok := want[k]; !ok {
			keys = append(keys, k)
		}
	}

	sort.Strings(keys)

	for _, k := range keys {
		if want[k] != got[k] {
			t.Errorf("%s: want %q, got %q", k, want[k], got[k])
		}
	}
}

func write(t *testing.T, p, body string, mode fs.FileMode) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// fixture is a host with two groups' worth of files: a configuration tree and a node's
// state directory, whose entries the selector classes as the node backup does in kind.
type fixture struct {
	etc, state, archive, side string
}

func newFixture(t *testing.T) fixture {
	t.Helper()

	root := t.TempDir()
	f := fixture{
		etc: filepath.Join(root, "etc", "billet"), state: filepath.Join(root, "var", "node"),
		archive: filepath.Join(root, "archive"), side: filepath.Join(root, "var", "node", "restored"),
	}

	write(t, filepath.Join(f.etc, "billet.yaml"), "node: {}\n", 0o640)
	write(t, filepath.Join(f.etc, "tls", "node.key"), "KEY", 0o600)
	write(t, filepath.Join(f.etc, "backup.env"), "AWS_SECRET_ACCESS_KEY=x\n", 0o600)
	write(t, filepath.Join(f.etc, "empty"), "", 0o644)

	if err := os.Symlink("tls/node.key", filepath.Join(f.etc, "current.key")); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(filepath.Join(f.etc, "tls"), 0o750|fs.ModeSetgid); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(f.state, "deployment-id"), "dep\n", 0o600)
	write(t, filepath.Join(f.state, "endings.json"), "{}\n", 0o600)
	write(t, filepath.Join(f.state, "usage", "a.json"), "[]", 0o600)
	write(t, filepath.Join(f.state, "git-mirrors", "big"), "MIRROR", 0o600)

	return f
}

func (f fixture) sources() []Source {
	return []Source{
		{Name: "etc-billet", Root: f.etc, Owners: OwnersNamed,
			Select: func(rel string, _ fs.DirEntry) (bool, Class, string) {
				if rel == "backup.env" {
					return false, "", "a credential"
				}

				return true, ClassLive, ""
			}},
		{Name: "node-state", Root: f.state, Owners: OwnersNumeric,
			Select: func(rel string, _ fs.DirEntry) (bool, Class, string) {
				top, _, _ := strings.Cut(rel, "/")

				switch top {
				case "git-mirrors":
					return false, "", "refills"
				case "deployment-id":
					return true, ClassLive, ""
				default:
					return true, ClassSide, ""
				}
			}},
	}
}

func (f fixture) write(t *testing.T) *Archive {
	t.Helper()

	_, err := Write(Request{Dest: f.archive, Node: "node-1", Deployment: "dep", Hostname: "host",
		Sources: f.sources(), Now: func() time.Time { return time.Date(2026, 12, 6, 5, 16, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatalf("write the archive: %v", err)
	}

	a, err := Open(f.archive)
	if err != nil {
		t.Fatalf("open the archive just written: %v", err)
	}

	return a
}

// A HOST THAT LOST ITS DRIVE GETS BACK WHAT WAS ARCHIVED, AS IT WAS: every file's bytes
// and mode, a setgid directory, a link's target; what the selector left out stays out
// and is said; and a side member lands beside the state, never live.
func TestARestoreGivesBackWhatWasArchived(t *testing.T) {
	f := newFixture(t)
	etcBefore := snapshot(t, f.etc)
	a := f.write(t)

	if !slicesContain(a.Manifest.LeftOut, f.etc+"/backup.env: a credential") ||
		!slicesContain(a.Manifest.LeftOut, f.state+"/git-mirrors: refills") {
		t.Errorf("the manifest does not say what was left out: %v", a.Manifest.LeftOut)
	}

	if err := os.RemoveAll(f.etc); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(f.state); err != nil {
		t.Fatal(err)
	}

	plan, err := PlanRestore(a, f.side)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	if install, keep := plan.Counts(); install == 0 || keep != 0 || len(plan.Refusals) != 0 {
		t.Fatalf("a restore onto nothing plans %d installs, %d keeps, refusals %v", install, keep, plan.Refusals)
	}

	if err := plan.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	delete(etcBefore, "backup.env")
	diff(t, etcBefore, snapshot(t, f.etc))

	diff(t, tree{
		".":                     "dir drwxr-xr-x",
		"deployment-id":         "file -rw------- dep\n",
		"restored":              "dir drwx------",
		"restored/endings.json": "file -rw------- {}\n",
		"restored/usage":        "dir drwxr-xr-x",
		"restored/usage/a.json": "file -rw------- []",
	}, snapshot(t, f.state))

	// RUN AGAIN, IT KEEPS EVERYTHING AND WRITES NOTHING: a restore cut short is
	// finished by running it again.
	again, err := PlanRestore(a, f.side)
	if err != nil {
		t.Fatalf("plan again: %v", err)
	}

	if install, _ := again.Counts(); install != 0 || len(again.Refusals) != 0 {
		t.Errorf("a second restore plans %d installs and refusals %v", install, again.Refusals)
	}
}

// NOTHING IS OVERWRITTEN: a file holding other bytes, a directory where a file was and
// a link elsewhere each refuse, and a refused plan writes nothing at all.
func TestARestoreOverwritesNothing(t *testing.T) {
	f := newFixture(t)
	a := f.write(t)

	write(t, filepath.Join(f.etc, "billet.yaml"), "another host's\n", 0o640)

	if err := os.Remove(filepath.Join(f.etc, "current.key")); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("elsewhere", filepath.Join(f.etc, "current.key")); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(f.etc, "empty")); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(f.etc, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	// SOMETHING THE PLAN WOULD INSTALL, to prove a refused plan installs it not.
	if err := os.Remove(filepath.Join(f.state, "deployment-id")); err != nil {
		t.Fatal(err)
	}

	plan, err := PlanRestore(a, f.side)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	var refused []string
	for _, r := range plan.Refusals {
		refused = append(refused, filepath.Base(r.Target)+": "+r.Reason)
	}

	sort.Strings(refused)

	want := []string{
		"billet.yaml: holds other bytes than the archive's",
		"current.key: links to elsewhere, and the archive's to tls/node.key",
		"empty: is a directory, and the archive's is a file",
	}
	if strings.Join(refused, "\n") != strings.Join(want, "\n") {
		t.Errorf("the refusals are\n%s\nwant\n%s", strings.Join(refused, "\n"), strings.Join(want, "\n"))
	}

	if err := plan.Execute(); !errors.Is(err, ErrRefused) {
		t.Fatalf("a refused plan executed: %v", err)
	}

	if _, err := os.Lstat(filepath.Join(f.state, "deployment-id")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused plan installed deployment-id: %v", err)
	}
}

// ONLY WHAT THE MANIFEST DECLARES, AS IT DECLARES IT, IS BELIEVED: a part changed by a
// byte, a file the manifest does not name, a member the stream lacks or holds beyond
// the manifest, and a path that leaves its group are each refused.
func TestAnArchiveIsBelievedOnlyAsItsManifestDeclaresIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, dir string)
		want   string
	}{{
		name: "a part changed",
		damage: func(t *testing.T, dir string) {
			t.Helper()

			p := filepath.Join(dir, PartFile("etc-billet", 0))

			body, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}

			body[len(body)/2] ^= 0xff
			write(t, p, string(body), 0o600)
		},
		want: "is not the part the manifest declares",
	}, {
		name: "an undeclared file",
		damage: func(t *testing.T, dir string) {
			t.Helper()
			write(t, filepath.Join(dir, "extra"), "x", 0o600)
		},
		want: "is not something manifest.json declares",
	}, {
		name: "a member the stream lacks",
		damage: func(t *testing.T, dir string) {
			t.Helper()

			editManifest(t, dir, func(m *Manifest) {
				m.Groups[0].Members = append(m.Groups[0].Members, Member{Path: "ghost", Type: TypeFile, Mode: 0o600,
					SHA256: strings.Repeat("0", 64), Class: ClassLive})
			})
		},
		want: "does not hold ghost",
	}, {
		name: "a member the manifest lacks",
		damage: func(t *testing.T, dir string) {
			t.Helper()

			editManifest(t, dir, func(m *Manifest) {
				var kept []Member
				for _, mem := range m.Groups[0].Members {
					if mem.Path != "billet.yaml" {
						kept = append(kept, mem)
					}
				}

				m.Groups[0].Members = kept
			})
		},
		want: `holds "billet.yaml", which the manifest does not declare`,
	}, {
		name: "a path out of its group",
		damage: func(t *testing.T, dir string) {
			t.Helper()

			editManifest(t, dir, func(m *Manifest) { m.Groups[0].Members[1].Path = "../escape" })
		},
		want: "is not a path inside its group",
	}, {
		name: "a mode a member's header does not carry",
		damage: func(t *testing.T, dir string) {
			t.Helper()

			editManifest(t, dir, func(m *Manifest) {
				for i := range m.Groups[0].Members {
					if m.Groups[0].Members[i].Path == "billet.yaml" {
						m.Groups[0].Members[i].Mode = 0o666
					}
				}
			})
		},
		want: "billet.yaml's mode is not the one the manifest declares",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.write(t)
			tc.damage(t, f.archive)

			if _, err := Open(f.archive); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Open answered %v, want a refusal saying %q", err, tc.want)
			}
		})
	}
}

func editManifest(t *testing.T, dir string, edit func(*Manifest)) {
	t.Helper()

	p := filepath.Join(dir, EntryManifest)

	body, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}

	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}

	edit(&m)

	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	write(t, p, string(out), 0o600)
}

// A STREAM LARGER THAN A PART IS CUT, every part declared and proved, and restored
// whole.
func TestAStreamIsCutIntoParts(t *testing.T) {
	saved := partSize
	partSize = 4096

	t.Cleanup(func() { partSize = saved })

	f := newFixture(t)

	big := make([]byte, 64<<10)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(f.etc, "big"), string(big), 0o600)

	a := f.write(t)

	if n := len(a.Manifest.Groups[0].Parts); n < 2 {
		t.Fatalf("a %d-byte group was written in %d part", len(big), n)
	}

	if err := os.RemoveAll(f.etc); err != nil {
		t.Fatal(err)
	}

	plan, err := PlanRestore(a, f.side)
	if err != nil {
		t.Fatal(err)
	}

	if err := plan.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(f.etc, "big"))
	if err != nil || !bytes.Equal(got, big) {
		t.Errorf("the restored file is not the archived one (%v)", err)
	}
}

// memStore is an object store that refuses to replace, as S3's no-clobber put does,
// and records the order of its puts.
type memStore struct {
	objects map[string][]byte
	order   []string
}

func (s *memStore) Put(_ context.Context, key string, body []byte) error {
	if _, ok := s.objects[key]; ok {
		return deployarchive.ErrObjectExists
	}

	s.objects[key] = append([]byte(nil), body...)
	s.order = append(s.order, key)

	return nil
}

func (s *memStore) Get(_ context.Context, key string) ([]byte, error) {
	body, ok := s.objects[key]
	if !ok {
		return nil, errors.New("no such object")
	}

	return append([]byte(nil), body...), nil
}

// THE MANIFEST GOES LAST, A RETRY FINISHES, AND A FETCH BELIEVES ONLY WHAT VERIFIES.
func TestAnArchiveTravelsThroughAStore(t *testing.T) {
	f := newFixture(t)
	a := f.write(t)
	store := &memStore{objects: map[string][]byte{}}
	prefix := "billet-backups/dep/hosts/node-1/" + a.Name()

	keys, err := Upload(t.Context(), a, store, prefix)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}

	if last := store.order[len(store.order)-1]; last != path.Join(prefix, EntryManifest) || keys[len(keys)-1] != last {
		t.Errorf("the manifest was not the last object put: %v", store.order)
	}

	if _, err := Upload(t.Context(), a, store, prefix); err != nil {
		t.Errorf("a second upload of the same archive was refused: %v", err)
	}

	held, err := a.HeldBy(t.Context(), store, prefix)
	if err != nil || !held {
		t.Errorf("the store holds the archive by its manifest: %v, %v", held, err)
	}

	got, err := Fetch(t.Context(), store, prefix, filepath.Join(t.TempDir(), "fetched"))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}

	if got.Name() != a.Name() {
		t.Errorf("the fetched archive is %s, want %s", got.Name(), a.Name())
	}

	// A PART CHANGED IN THE STORE IS REFUSED ON ITS WAY IN.
	part := path.Join(prefix, PartFile("node-state", 0))
	store.objects[part][10] ^= 0xff

	if _, err := Fetch(t.Context(), store, prefix, filepath.Join(t.TempDir(), "fetched")); err == nil ||
		!strings.Contains(err.Error(), "is not the part the manifest declares") {
		t.Errorf("a fetch of a changed part answered %v", err)
	}
}

// AN ARCHIVE IS NEVER WRITTEN INTO A DIRECTORY HOLDING SOMETHING.
func TestAnArchiveIsWrittenOnlyIntoAnEmptyDirectory(t *testing.T) {
	f := newFixture(t)
	write(t, filepath.Join(f.archive, "something"), "x", 0o600)

	_, err := Write(Request{Dest: f.archive, Node: "node-1", Deployment: "dep", Sources: f.sources(), Now: time.Now})
	if err == nil || !strings.Contains(err.Error(), "is not empty") {
		t.Errorf("a write into a directory holding something answered %v", err)
	}
}

func slicesContain(list []string, s string) bool {
	for _, l := range list {
		if l == s {
			return true
		}
	}

	return false
}
