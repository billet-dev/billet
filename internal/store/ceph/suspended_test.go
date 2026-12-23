package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testSuspendRoot   = "billet-00000000000000000000000000000001"
	testResumeRoot    = "billet-00000000000000000000000000000002"
	testSuspension    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testSuspendedDisk = SuspendedPrefix + testSuspension
	testDeployment    = "dep-a"
	testGoldenDisk    = GoldenPrefix + "0123456789abcdef0123456789abcdef"
)

// suspendImage is one image of suspendFake's pool or trash.
type suspendImage struct {
	name   string
	id     string
	meta   map[string]string
	snaps  []string
	parent string
}

// suspendFake is a cache pool, its trash and this host's kernel table of rbd devices,
// answering the rbd verbs a suspension's life uses and recording every call. A rename keeps
// a mapping under the name it was mapped by, as the kernel does (PublishRoot's measurement).
type suspendFake struct {
	mu     sync.Mutex
	t      *testing.T
	sysfs  string
	images map[string]*suspendImage
	trash  map[string]*suspendImage
	calls  [][]string
	next   int

	// written are images whose diff since any snapshot names an extent; watched answers a
	// watcher for an image's status.
	written, watched map[string]bool
	// failOn fails the first command beginning with each verb, and loseRename makes a rename
	// that answers an error after it happened.
	failOn     map[string]error
	loseRename bool
	// stickySnap answers a snapshot's removal ENOENT and keeps it, as rbd answers a parent it
	// could not open; failAlways fails every command beginning with each verb.
	stickySnap bool
	failAlways map[string]error
	// dropMetaSet answers a set of that key as done and stores nothing, keepMetaRemove a removal
	// of any key as done and keeps it, and mapLeaves a map that fails after it mapped.
	dropMetaSet    string
	keepMetaRemove bool
	mapLeaves      bool
	// beforeTrashMv runs once as a trash move begins, as another client's call racing it.
	beforeTrashMv func()
}

func newSuspendFake(t *testing.T) *suspendFake {
	t.Helper()

	sysfs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(sysfs, "bus", "rbd", "devices"), 0o755); err != nil {
		t.Fatal(err)
	}

	f := &suspendFake{t: t, sysfs: sysfs, next: 1, images: map[string]*suspendImage{}, trash: map[string]*suspendImage{},
		written: map[string]bool{}, watched: map[string]bool{}, failOn: map[string]error{}}

	f.images[testGoldenDisk] = &suspendImage{name: testGoldenDisk, id: "gold", meta: map[string]string{},
		snaps: []string{"g20261201000000"}, parent: "billet-images/ubuntu-2404-x64@g20261101000000"}
	f.images[testSuspendRoot] = &suspendImage{name: testSuspendRoot, id: "root1", meta: map[string]string{},
		parent: "billet-cache/" + testGoldenDisk + "@g20261201000000"}
	f.images[testWorkspaceVolume] = &suspendImage{name: testWorkspaceVolume, id: "vol",
		meta: map[string]string{workspaceDeploymentKey: testDeployment}}

	return f
}

// fakeArgs splits an rbd command into its words and its flags, knowing which take a value.
func fakeArgs(args []string) ([]string, map[string]string) {
	valued := map[string]bool{
		"--id": true, "--conf": true, "--keyring": true, "--format": true, "-p": true, "--image-id": true,
		"--from-snap": true, "-o": true, "--rbd_blocklist_on_break_lock": true, "--image-feature": true,
		"--snap": true, "-m": true,
	}

	var words []string

	flags := map[string]string{}

	for i := 0; i < len(args); i++ {
		switch {
		case valued[args[i]] && i+1 < len(args):
			flags[args[i]] = args[i+1]
			i++
		case strings.HasPrefix(args[i], "-"):
			flags[args[i]] = ""
		default:
			words = append(words, args[i])
		}
	}

	return words, flags
}

func (f *suspendFake) pooled(spec string) (*suspendImage, string) {
	name, _, _ := strings.Cut(strings.TrimPrefix(spec, "billet-cache/"), "@")

	return f.images[name], name
}

func (f *suspendFake) kernel(name string) []string {
	entries, err := os.ReadDir(filepath.Join(f.sysfs, "bus", "rbd", "devices"))
	if err != nil {
		f.t.Errorf("read the fake kernel table: %v", err)
	}

	var ids []string

	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(f.sysfs, "bus", "rbd", "devices", e.Name(), "name"))
		if err == nil && strings.TrimSpace(string(raw)) == name {
			ids = append(ids, e.Name())
		}
	}

	return ids
}

// mappedImage answers the kernel's mappings of the image whose id is imageID, whatever name it
// was mapped under.
func (f *suspendFake) mappedImage(imageID string) []string {
	entries, err := os.ReadDir(filepath.Join(f.sysfs, "bus", "rbd", "devices"))
	if err != nil {
		f.t.Errorf("read the fake kernel table: %v", err)
	}

	var ids []string

	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(f.sysfs, "bus", "rbd", "devices", e.Name(), "image_id"))
		if err == nil && strings.TrimSpace(string(raw)) == imageID {
			ids = append(ids, e.Name())
		}
	}

	return ids
}

func (f *suspendFake) mapAs(name, imageID string) string {
	id := fmt.Sprint(f.next)
	f.next++

	dir := filepath.Join(f.sysfs, "bus", "rbd", "devices", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Errorf("record the mapping %s: %v", id, err)
	}

	for attr, value := range map[string]string{
		"pool": "billet-cache", "pool_ns": "", "name": name, "current_snap": "-",
		"client_id": fmt.Sprintf("client%d", testKernelClient), "image_id": imageID, "cluster_fsid": fakeMonMapFSID,
	} {
		if err := os.WriteFile(filepath.Join(dir, attr), []byte(value+"\n"), 0o644); err != nil {
			f.t.Errorf("record the mapping %s's %s: %v", id, attr, err)
		}
	}

	return id
}

func (f *suspendFake) run(_ context.Context, _ string, args []string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, args)

	if out, ok := registryCall(args); ok {
		return out, nil
	}

	words, flags := fakeArgs(args)
	verb := strings.Join(words[:min(2, len(words))], " ")

	for prefix, err := range f.failOn {
		if strings.HasPrefix(strings.Join(words, " "), prefix) {
			delete(f.failOn, prefix)

			return nil, err
		}
	}

	for prefix, err := range f.failAlways {
		if strings.HasPrefix(strings.Join(words, " "), prefix) {
			return nil, err
		}
	}

	last := words[len(words)-1]
	img, name := f.pooled(last)

	if id, byID := flags["--image-id"]; byID {
		img, name = f.trash[id], ""
		if img != nil {
			name = img.name
		}
	}

	enoent := errors.New("rbd: error opening image " + name + ": (2) No such file or directory")

	switch {
	case words[0] == "ls":
		names := []string{}
		for n := range f.images {
			names = append(names, n)
		}

		return json.Marshal(names)
	case verb == "trash list":
		listed := []map[string]string{}
		for id, e := range f.trash {
			listed = append(listed, map[string]string{"id": id, "name": e.name})
		}

		return json.Marshal(listed)
	case verb == "image-meta list":
		if img == nil {
			return nil, enoent
		}

		return json.Marshal(img.meta)
	case verb == "image-meta set":
		if img, _ = f.pooled(words[2]); img == nil {
			return nil, enoent
		}

		if words[3] == f.dropMetaSet {
			return nil, nil
		}

		img.meta[words[3]] = words[4]

		return nil, nil
	case verb == "image-meta remove":
		if img, _ = f.pooled(words[2]); img != nil && !f.keepMetaRemove {
			delete(img.meta, words[3])
		}

		return nil, nil
	case verb == "snap ls":
		if img == nil {
			return nil, enoent
		}

		listed := []map[string]any{}
		for i, s := range img.snaps {
			listed = append(listed, map[string]any{"name": s, "id": i + 1, "namespace": map[string]string{"type": "user"}})
		}

		return json.Marshal(listed)
	case verb == "snap create":
		_, snap, _ := strings.Cut(last, "@")
		if img == nil {
			return nil, enoent
		}

		if slices.Contains(img.snaps, snap) {
			return nil, cacheExitError{code: 17, message: "rbd: failed to create snapshot: (17) File exists"}
		}

		img.snaps = append(img.snaps, snap)

		return nil, nil
	case verb == "snap rm":
		_, snap, _ := strings.Cut(last, "@")
		if img == nil || !slices.Contains(img.snaps, snap) || f.stickySnap {
			return nil, errors.New("rbd: failed to remove snapshot: (2) No such file or directory")
		}

		img.snaps = slices.DeleteFunc(img.snaps, func(s string) bool { return s == snap })

		return nil, nil
	case words[0] == "rename":
		from, fromName := f.pooled(words[1])
		_, toName := f.pooled(words[2])

		if from == nil {
			return nil, enoent
		}

		if f.images[toName] != nil {
			return nil, cacheExitError{code: 17, message: "rbd: rename error: (17) File exists"}
		}

		delete(f.images, fromName)
		from.name = toName
		f.images[toName] = from

		if f.loseRename {
			f.loseRename = false

			return nil, errors.New("rbd: the command was killed: signal: killed")
		}

		return nil, nil
	case words[0] == "diff":
		if img == nil || !slices.Contains(img.snaps, flags["--from-snap"]) {
			return nil, enoent
		}

		if f.written[name] {
			return []byte(`[{"offset":0,"length":4096,"exists":"true"}]` + "\n"), nil
		}

		return []byte("[]\n"), nil
	case words[0] == "info":
		if img == nil {
			return nil, enoent
		}

		parent := ""
		if pool, rest, found := strings.Cut(img.parent, "/"); found {
			image, snap, _ := strings.Cut(rest, "@")
			id, trashed := image, false

			for tid, e := range f.trash {
				if e.name == image && pool == "billet-cache" {
					id, trashed = tid, true
				}
			}

			if p := f.images[image]; p != nil && pool == "billet-cache" {
				id = p.id
			}

			parent = fmt.Sprintf(`,"parent":{"pool":%q,"pool_namespace":"","image":%q,"id":%q,"snapshot":%q,`+
				`"trash":%t,"overlap":1}`, pool, image, id, snap, trashed)
		}

		return fmt.Appendf(nil, `{"name":%q,"id":%q,"size":34359738368%s}`, img.name, img.id, parent), nil
	case words[0] == "children":
		if img == nil {
			return nil, enoent
		}

		// A CLONE IN THE TRASH IS LISTED ONLY WITH --all, as rbd lists one.
		children := []map[string]string{}
		pools := []map[string]*suspendImage{f.images}

		if _, all := flags["--all"]; all {
			pools = append(pools, f.trash)
		}

		for _, pool := range pools {
			for _, e := range pool {
				if strings.HasPrefix(e.parent, "billet-cache/"+name+"@") {
					children = append(children, map[string]string{"pool": "billet-cache", "image": e.name})
				}
			}
		}

		return json.Marshal(children)
	case words[0] == "status":
		if img == nil {
			return nil, enoent
		}

		// THE KERNEL CLIENT OF EVERY MAPPING OF THE IMAGE IS A WATCHER, as rbd names it
		// (MapWorkspaceVolume's reading), and watched adds another host's.
		watchers := []map[string]any{}
		for range f.mappedImage(img.id) {
			watchers = append(watchers, map[string]any{"address": "10.0.0.1:0/1", "client": testKernelClient})
		}

		if f.watched[name] {
			watchers = append(watchers, map[string]any{"address": "10.0.0.9:0/1", "client": 99})
		}

		return json.Marshal(map[string]any{"watchers": watchers})
	case verb == "device map":
		if img == nil {
			return nil, enoent
		}

		device := "/dev/rbd" + f.mapAs(name, img.id) + "\n"
		if f.mapLeaves {
			return nil, errors.New("rbd: map failed: the command was killed: signal: killed")
		}

		return []byte(device), nil
	case verb == "device list":
		entries, err := os.ReadDir(filepath.Join(f.sysfs, "bus", "rbd", "devices"))
		if err != nil {
			return nil, err
		}

		listed := []map[string]string{}

		for _, e := range entries {
			raw, err := os.ReadFile(filepath.Join(f.sysfs, "bus", "rbd", "devices", e.Name(), "name"))
			if err != nil {
				return nil, err
			}

			listed = append(listed, map[string]string{"id": e.Name(), "pool": "billet-cache", "namespace": "",
				"name": strings.TrimSpace(string(raw)), "snap": "-", "device": "/dev/rbd" + e.Name()})
		}

		return json.Marshal(listed)
	case verb == "device unmap":
		mapped := f.kernel(name)
		if id, byDevice := strings.CutPrefix(last, "/dev/rbd"); byDevice {
			mapped = []string{id}
			if _, err := os.Stat(filepath.Join(f.sysfs, "bus", "rbd", "devices", id)); err != nil {
				mapped = nil
			}
		}

		if len(mapped) == 0 {
			return nil, errors.New("rbd: sysfs write failed\nrbd: unmap failed: (22) Invalid argument")
		}

		_ = os.RemoveAll(filepath.Join(f.sysfs, "bus", "rbd", "devices", mapped[0]))

		return nil, nil
	case verb == "trash mv":
		if f.beforeTrashMv != nil {
			f.beforeTrashMv()
			f.beforeTrashMv = nil
			img = f.images[name]
		}

		if img == nil {
			return nil, enoent
		}

		delete(f.images, name)
		f.trash["t-"+img.id] = img

		return nil, nil
	}

	return nil, fmt.Errorf("unexpected rbd %v", args)
}

func (f *suspendFake) ran(verb string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	n := 0

	for _, call := range f.calls {
		words, _ := fakeArgs(call)
		if strings.HasPrefix(strings.Join(words, " "), verb) {
			n++
		}
	}

	return n
}

func suspendClient(t *testing.T, f *suspendFake) *Client {
	t.Helper()

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run),
		withSysfs(f.sysfs))
	if err != nil {
		t.Fatal(err)
	}

	noUndoBackoff(c)

	return c
}

// suspended takes testSuspension of the mapped root and renames it, as a suspension does.
func (f *suspendFake) suspended(t *testing.T, c *Client) {
	t.Helper()

	if err := c.SnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testWorkspaceID,
		testSuspension); err != nil {
		t.Fatal(err)
	}

	if err := c.RenameSuspension(t.Context(), testSuspendRoot, testDeployment, testSuspension); err != nil {
		t.Fatal(err)
	}
}

// A SUSPENSION IS SNAPSHOTTED, STAMPED AND RENAMED WHILE ITS ROOT IS MAPPED, AND THE TEARDOWN
// THAT FOLLOWS UNMAPS IT BY ITS OLD NAME AND REMOVES NOTHING: the kernel keeps the name it
// mapped, so DiscardRoot of the root's name lets go of the device and finds no root to move to
// the trash, while the suspended disk keeps its snapshot and stamp. A rename asked again is
// answered as made.
func TestARenamedSuspensionIsUnmappedByItsOldNameAndNotRemoved(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	f.mapAs(testSuspendRoot, "root1")
	f.suspended(t, c)

	disk := f.images[testSuspendedDisk]
	if disk == nil || f.images[testSuspendRoot] != nil || !slices.Equal(disk.snaps, []string{testSuspension}) ||
		disk.meta[suspendedWorkspaceKey] != testWorkspaceID || disk.meta[suspendedDeploymentKey] != testDeployment ||
		disk.meta[suspendedGenerationKey] != testSuspension {
		t.Fatalf("after the suspension the pool holds %v, the disk %+v", f.images, disk)
	}

	if err := c.RenameSuspension(t.Context(), testSuspendRoot, testDeployment, testSuspension); err != nil {
		t.Errorf("a rename asked again = %v, want it answered as made", err)
	}

	if err := c.DiscardRoot(t.Context(), testSuspendRoot); err != nil {
		t.Fatalf("the teardown's discard = %v", err)
	}

	if left := f.kernel(testSuspendRoot); len(left) != 0 {
		t.Errorf("the root is still mapped as %v after its teardown", left)
	}

	if len(f.trash) != 0 || f.images[testSuspendedDisk] == nil {
		t.Errorf("the teardown left the trash %v and the pool %v, want the suspended disk kept and nothing trashed",
			f.trash, f.images)
	}
}

// A SUSPENSION THAT CANNOT BE STAMPED UNDOES ITSELF, AND NONE IS TAKEN OVER ANOTHER: a write that
// fails removes the snapshot it made and every key; a root stamped with another suspension is
// refused before anything is made; a snapshot of the name already there is the suspension's own.
func TestASuspensionThatCannotBeStampedLeavesNothing(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	root := f.images[testSuspendRoot]

	f.failOn["image-meta set billet-cache/"+testSuspendRoot+" "+suspendedWorkspaceKey] = errors.New("rbd: timed out")

	if err := c.SnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testWorkspaceID,
		testSuspension); err == nil {
		t.Fatal("a suspension whose stamp failed was answered taken")
	}

	if len(root.snaps) != 0 || len(root.meta) != 0 {
		t.Errorf("a failed suspension left the snapshots %v and the metadata %v", root.snaps, root.meta)
	}

	root.meta[suspendedDeploymentKey], root.meta[suspendedWorkspaceKey], root.meta[suspendedGenerationKey] =
		testDeployment, testWorkspaceID, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	creates := f.ran("snap create")

	if err := c.SnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testWorkspaceID,
		testSuspension); err == nil || f.ran("snap create") != creates {
		t.Errorf("a suspension over another = %v, %d snapshots asked, want it refused before any", err,
			f.ran("snap create")-creates)
	}

	clear(root.meta)
	root.snaps = []string{testSuspension}

	if err := c.SnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testWorkspaceID,
		testSuspension); err != nil || root.meta[suspendedGenerationKey] != testSuspension {
		t.Errorf("a suspension whose snapshot was already taken = %v, stamped %v; want its own kept and stamped",
			err, root.meta)
	}
}

// A ROOT IS RENAMED ONLY AS A WHOLE SUSPENSION, AND A RENAME WHOSE ANSWER WAS LOST IS PROVED BY THE
// LISTING: one without the stamp or the snapshot is never renamed, and a rename that happened and
// answered an error is answered as made.
func TestARootIsRenamedOnlyAsAWholeSuspension(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	root := f.images[testSuspendRoot]

	if err := c.RenameSuspension(t.Context(), testSuspendRoot, testDeployment, testSuspension); err == nil ||
		f.ran("rename") != 0 {
		t.Errorf("a rename of a root with no suspension = %v, asked %d times", err, f.ran("rename"))
	}

	root.meta[suspendedDeploymentKey], root.meta[suspendedWorkspaceKey], root.meta[suspendedGenerationKey] =
		testDeployment, testWorkspaceID, testSuspension

	if err := c.RenameSuspension(t.Context(), testSuspendRoot, testDeployment, testSuspension); err == nil ||
		f.ran("rename") != 0 {
		t.Errorf("a rename of a root without its snapshot = %v, asked %d times", err, f.ran("rename"))
	}

	root.snaps = []string{testSuspension}

	if err := c.RenameSuspension(t.Context(), testSuspendRoot, "dep-b", testSuspension); err == nil ||
		f.ran("rename") != 0 {
		t.Errorf("a rename for another deployment = %v, asked %d times", err, f.ran("rename"))
	}

	f.loseRename = true

	if err := c.RenameSuspension(t.Context(), testSuspendRoot, testDeployment, testSuspension); err != nil ||
		f.images[testSuspendedDisk] == nil {
		t.Errorf("a rename whose answer was lost = %v, want it proved made", err)
	}
}

// A RESUME TAKES ONLY ITS OWN UNWRITTEN SUSPENSION, MAPS IT ONCE, AND A MAP THAT FAILS KEEPS ITS
// BYTES: a suspension written to since its snapshot, or another workspace's, is refused unrenamed;
// asked again after its map, it answers the device it mapped; a map that fails renames the disk back,
// unmapped, with its snapshot and stamp.
func TestAResumeTakesItsOwnUnwrittenSuspensionAndMapsItOnce(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (*suspendFake, *Client) {
		t.Helper()

		f := newSuspendFake(t)
		c := suspendClient(t, f)

		f.suspended(t, c)

		return f, c
	}

	f, c := setup(t)
	f.written[testSuspendedDisk] = true

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID, testResumeRoot); err == nil ||
		f.images[testSuspendedDisk] == nil {
		t.Errorf("a resume of a suspension written to = %v, want it refused and the disk left", err)
	}

	f, c = setup(t)

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, "ffffffffffffffffffffffffffffffff",
		testResumeRoot); err == nil || f.images[testSuspendedDisk] == nil {
		t.Errorf("a resume of another workspace's suspension = %v, want it refused and the disk left", err)
	}

	f, c = setup(t)

	device, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID, testResumeRoot)
	if err != nil || f.images[testResumeRoot] == nil || len(f.kernel(testResumeRoot)) != 1 {
		t.Fatalf("a resume = %q, %v; the pool %v, mapped %v", device, err, f.images, f.kernel(testResumeRoot))
	}

	again, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID, testResumeRoot)
	if err != nil || again != device || len(f.kernel(testResumeRoot)) != 1 {
		t.Errorf("a resume asked again = %q, %v, mapped %v; want %q and one mapping", again, err,
			f.kernel(testResumeRoot), device)
	}

	f, c = setup(t)
	f.failOn["device map"] = errors.New("rbd: map failed: (110) Connection timed out")

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID,
		testResumeRoot); err == nil {
		t.Fatal("a resume whose map failed was answered mapped")
	}

	if disk := f.images[testSuspendedDisk]; disk == nil || f.images[testResumeRoot] != nil ||
		!slices.Equal(disk.snaps, []string{testSuspension}) || disk.meta[suspendedGenerationKey] != testSuspension ||
		len(f.trash) != 0 {
		t.Errorf("a resume whose map failed left the pool %v and the trash %v, want the suspended disk back whole",
			f.images, f.trash)
	}
}

// A RESUME IS RENAMED BACK ONLY WHILE IT IS STILL ONE, AND ONCE ITS GUEST RUNS ITS SNAPSHOT GOES: the
// unwind lets go of the mapping and renames the disk back, again answered as made; after
// RemoveResumedSnapshot the root is an ordinary one, which is never renamed back, and whose
// snapshot is gone only as the listing says.
func TestAResumeIsReturnedOnlyWhileItIsOne(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	f.suspended(t, c)

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID, testResumeRoot); err != nil {
		t.Fatal(err)
	}

	if err := c.ReturnSuspendedRoot(t.Context(), testResumeRoot, "dep-b", testSuspension); err == nil ||
		f.images[testResumeRoot] == nil || len(f.kernel(testResumeRoot)) != 1 {
		t.Errorf("another deployment's unwind = %v; the pool %v, mapped %v; want it refused and the root kept",
			err, f.images, f.kernel(testResumeRoot))
	}

	for range 2 {
		if err := c.ReturnSuspendedRoot(t.Context(), testResumeRoot, testDeployment, testSuspension); err != nil ||
			f.images[testSuspendedDisk] == nil || len(f.kernel(testResumeRoot)) != 0 {
			t.Fatalf("a resume's unwind = %v; the pool %v, mapped %v", err, f.images, f.kernel(testResumeRoot))
		}
	}

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID, testResumeRoot); err != nil {
		t.Fatal(err)
	}

	f.stickySnap = true

	if err := c.RemoveResumedSnapshot(t.Context(), testResumeRoot, testDeployment, testSuspension); err == nil {
		t.Error("a snapshot rbd answered ENOENT for and still lists was answered removed")
	}

	f.stickySnap = false

	if err := c.RemoveResumedSnapshot(t.Context(), testResumeRoot, testDeployment, testSuspension); err != nil {
		t.Fatal(err)
	}

	if root := f.images[testResumeRoot]; len(root.snaps) != 0 || len(root.meta) != 0 {
		t.Errorf("after its guest ran the root carries %v and %v", root.snaps, root.meta)
	}

	if err := c.ReturnSuspendedRoot(t.Context(), testResumeRoot, testDeployment, testSuspension); err == nil ||
		f.images[testResumeRoot] == nil {
		t.Errorf("an unwind of a resume whose guest ran = %v, want it refused and the root kept", err)
	}
}

// A SUSPENDED DISK GOES TO THE TRASH ONLY WITHOUT ITS SNAPSHOT, AND ONLY ITS OWN DEPLOYMENT'S: the
// trash keeps no image with a snapshot, so one that cannot be proved gone keeps the disk out; one
// already gone is success.
func TestASuspendedDiskIsDiscardedOnlyWithoutItsSnapshot(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	f.suspended(t, c)

	if err := c.DiscardSuspended(t.Context(), testSuspension, "dep-b", testWorkspaceID); err == nil || len(f.trash) != 0 {
		t.Errorf("another deployment's discard = %v, trash %v", err, f.trash)
	}

	// NOR ANOTHER WORKSPACE'S, by the stamp the suspension wrote.
	if err := c.DiscardSuspended(t.Context(), testSuspension, testDeployment, "ffffffffffffffffffffffffffffffff"); err == nil ||
		!strings.Contains(err.Error(), "a suspension of workspace") || len(f.trash) != 0 {
		t.Errorf("another workspace's discard = %v, trash %v", err, f.trash)
	}

	f.stickySnap = true

	if err := c.DiscardSuspended(t.Context(), testSuspension, testDeployment, testWorkspaceID); err == nil || len(f.trash) != 0 {
		t.Errorf("a discard whose snapshot stays = %v, trash %v; want it kept out", err, f.trash)
	}

	f.stickySnap = false

	if err := c.DiscardSuspended(t.Context(), testSuspension, testDeployment, testWorkspaceID); err != nil {
		t.Fatal(err)
	}

	for _, e := range f.trash {
		if e.name != testSuspendedDisk || len(e.snaps) != 0 {
			t.Errorf("the trash holds %s with %v", e.name, e.snaps)
		}
	}

	if len(f.trash) != 1 || f.images[testSuspendedDisk] != nil {
		t.Errorf("after the discard the pool holds %v and the trash %v", f.images, f.trash)
	}

	if err := c.DiscardSuspended(t.Context(), testSuspension, testDeployment, testWorkspaceID); err != nil {
		t.Errorf("a discard asked again = %v", err)
	}
}

// A CHECKOUT'S SUSPENSION IS ITS OWN SNAPSHOT, CLEAN ONLY WHILE NOTHING WAS WRITTEN, AND GOES WITH
// ITS VOLUME: the trash keeps no image with a snapshot, so a volume's discard removes it first.
func TestACheckoutsSuspensionIsCleanOnlyUnwrittenAndGoesWithItsVolume(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	volume := f.images[testWorkspaceVolume]

	if err := c.SnapshotVolumeGeneration(t.Context(), testWorkspaceVolume, "dep-b", testSuspension); err == nil ||
		len(volume.snaps) != 0 {
		t.Errorf("another deployment's snapshot of the volume = %v, snapshots %v", err, volume.snaps)
	}

	for range 2 {
		if err := c.SnapshotVolumeGeneration(t.Context(), testWorkspaceVolume, testDeployment,
			testSuspension); err != nil {
			t.Fatal(err)
		}
	}

	if clean, err := c.VolumeGenerationClean(t.Context(), testWorkspaceVolume, testDeployment,
		testSuspension); err != nil || !clean {
		t.Errorf("an unwritten volume = %t, %v", clean, err)
	}

	f.written[testWorkspaceVolume] = true

	if clean, err := c.VolumeGenerationClean(t.Context(), testWorkspaceVolume, testDeployment,
		testSuspension); err != nil || clean {
		t.Errorf("a volume written to = %t, %v", clean, err)
	}

	if err := c.DiscardWorkspaceVolume(t.Context(), testWorkspaceVolume, testDeployment); err != nil {
		t.Fatal(err)
	}

	if len(f.trash) != 1 || f.images[testWorkspaceVolume] != nil {
		t.Fatalf("after its discard the pool holds %v and the trash %v", f.images, f.trash)
	}

	for _, e := range f.trash {
		if len(e.snaps) != 0 {
			t.Errorf("the volume went to the trash with %v", e.snaps)
		}
	}

	if err := c.RemoveVolumeGeneration(t.Context(), testWorkspaceVolume, testDeployment, testSuspension); err != nil {
		t.Errorf("a suspension's removal from a volume gone = %v", err)
	}
}

// A DIFF IS CLEAN ONLY AS EXACTLY AN EMPTY LIST: anything rbd says that is not a list of extents
// is could-not-tell, never clean.
func TestADiffIsCleanOnlyAsAnEmptyList(t *testing.T) {
	t.Parallel()

	for out, want := range map[string]string{
		"[]\n": "clean", `[{"offset":0,"length":512}]`: "written", "": "unknown", "null": "unknown", "{}": "unknown",
	} {
		c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"),
			withRunner(func(context.Context, string, []string) ([]byte, error) {
				return []byte(out), nil
			}))
		if err != nil {
			t.Fatal(err)
		}

		clean, err := c.diffClean(t.Context(), "billet-cache/x", "s")

		got := map[bool]string{true: "clean", false: "written"}[clean]
		if err != nil {
			got = "unknown"
		}

		if got != want {
			t.Errorf("a diff answering %q = %s, want %s", out, got, want)
		}
	}
}

// stampAs makes name a root disk carrying a suspension of its own, cloned from parent.
func (f *suspendFake) stampAs(name, parent string) {
	const generation = "cccccccccccccccccccccccccccccccc"

	f.images[name] = &suspendImage{name: name, id: "s-" + name, snaps: []string{generation},
		parent: parent, meta: map[string]string{
			suspendedDeploymentKey: testDeployment, suspendedWorkspaceKey: testWorkspaceID,
			suspendedGenerationKey: generation,
		}}
}

// A SUSPENSION KEEPS THE GENERATION ITS GOLDEN WAS CLONED FROM, THROUGH A GOLDEN IN THE TRASH: the
// parent chain is read by `rbd info`, a trashed parent by its id, never by `rbd children`, which
// leaves a child in the trash out. A root disk is one only by its stamp, another image's generation
// is not this image's, and a disk that vanished after it was listed is read again from a fresh
// listing; one still listed and unreadable is could-not-tell.
func TestASuspensionKeepsItsGenerationThroughATrashedGolden(t *testing.T) {
	t.Parallel()

	const image, generation = "ubuntu-2404-x64", "g20261101000000"

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	f.suspended(t, c)

	// A ROOT STAMPED AND NOT YET RENAMED, cloned straight from another generation, counts by its
	// stamp alone.
	const stampedGeneration = "g20261001000000"

	f.stampAs("billet-00000000000000000000000000000003",
		"billet-images/"+image+"@"+stampedGeneration)

	// THE GOLDEN IS RECLAIMED: its disk goes to the trash while its clones still read it.
	golden := f.images[testGoldenDisk]
	delete(f.images, testGoldenDisk)
	f.trash["t-gold"] = golden

	got, err := c.SuspendedGenerations(t.Context(), image)
	if err != nil || !slices.Equal(got, []string{stampedGeneration, generation}) {
		t.Fatalf("SuspendedGenerations = %v, %v, want [%s %s]", got, err, stampedGeneration, generation)
	}

	if f.ran("children") != 0 {
		t.Error("the suspensions' generations were read through rbd children")
	}

	if got, err := c.SuspendedGenerations(t.Context(), "another-image"); err != nil || len(got) != 0 {
		t.Errorf("another image's SuspendedGenerations = %v, %v, want none", got, err)
	}

	// THE CONTROL: with neither suspension, an unstamped root holds nothing.
	f = newSuspendFake(t)
	c = suspendClient(t, f)

	if got, err := c.SuspendedGenerations(t.Context(), image); err != nil || len(got) != 0 {
		t.Errorf("an unstamped root's SuspendedGenerations = %v, %v, want none", got, err)
	}

	enoent := errors.New("rbd: error opening image: (2) No such file or directory")

	f = newSuspendFake(t)
	c = suspendClient(t, f)
	f.suspended(t, c)
	f.failOn["info billet-cache/"+testSuspendedDisk] = enoent

	if got, err := c.SuspendedGenerations(t.Context(), image); err != nil || !slices.Equal(got, []string{generation}) {
		t.Errorf("a disk that vanished once: SuspendedGenerations = %v, %v, want it read again", got, err)
	}

	f.failAlways = map[string]error{"info billet-cache/" + testSuspendedDisk: enoent}

	if got, err := c.SuspendedGenerations(t.Context(), image); err == nil {
		t.Errorf("a disk listed and never readable: SuspendedGenerations = %v, want could-not-tell", got)
	}

	f.failAlways = map[string]error{"info billet-cache/" + testSuspendedDisk: errors.New("rbd: timed out")}

	if got, err := c.SuspendedGenerations(t.Context(), image); err == nil {
		t.Errorf("a disk that cannot be read: SuspendedGenerations = %v, want could-not-tell", got)
	}
}

// THE ORPHAN REPORT NAMES A SUSPENSION WITH ITS WORKSPACE, NOT AS FOREIGN: a suspended disk, and a
// root disk still stamped after a resume that could not be renamed back; an unstamped root is
// foreign as before, and one that cannot be read is could-not-tell. The eviction pass reads no
// root's metadata and keeps every such name.
func TestTheOrphanReportNamesASuspensionsWorkspace(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	f.suspended(t, c)

	const (
		stamped, unread = "billet-00000000000000000000000000000003", "billet-00000000000000000000000000000004"
		partial         = "billet-00000000000000000000000000000005"
		unopenableRoot  = "billet-00000000000000000000000000000008"
	)

	f.stampAs(stamped, "billet-cache/"+testGoldenDisk+"@g20261201000000")
	f.images[testResumeRoot] = &suspendImage{name: testResumeRoot, id: "r2", meta: map[string]string{}}
	f.images[unread] = &suspendImage{name: unread, id: "r4", meta: map[string]string{}}
	f.images[unopenableRoot] = &suspendImage{name: unopenableRoot, id: "r8", meta: map[string]string{}}
	f.images[partial] = &suspendImage{name: partial, id: "r5", meta: map[string]string{
		suspendedDeploymentKey: testDeployment,
	}}
	f.failAlways = map[string]error{
		"image-meta list billet-cache/" + unread: errors.New("rbd: timed out"),
		"image-meta list billet-cache/" + unopenableRoot: errors.New(
			"rbd: error opening image: (2) No such file or directory"),
	}

	opts := OrphanOptions{OlderThan: OrphanMinimumAge, Limit: 10, InSession: func(string) bool { return false }}

	report, err := c.ReclaimOrphans(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]OrphanImage{
		testSuspendedDisk: {Verdict: OrphanSuspended, Workspace: testWorkspaceID},
		stamped:           {Verdict: OrphanSuspended, Workspace: testWorkspaceID},
		testResumeRoot:    {Verdict: OrphanForeign},
		unread:            {Verdict: OrphanUnknown},
		partial:           {Verdict: OrphanSuspended},
		unopenableRoot:    {Verdict: OrphanForeign},
		testGoldenDisk:    {Verdict: OrphanForeign},
	}

	judged := 0

	for _, image := range report.Images {
		w, ok := want[image.Name]
		if !ok {
			continue
		}

		judged++

		if image.Verdict != w.Verdict || image.Workspace != w.Workspace || (w.Verdict == OrphanUnknown) != (image.Err != nil) {
			t.Errorf("%s = %s, workspace %q, %v; want %s, workspace %q", image.Name, image.Verdict, image.Workspace,
				image.Err, w.Verdict, w.Workspace)
		}
	}

	if judged != len(want) {
		t.Errorf("the report judged %d of the %d images it was given", judged, len(want))
	}

	reads := f.ran("image-meta list billet-cache/" + testSuspendedDisk)
	opts.suspensions = false

	report, err = c.judgeVolumes(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}

	if f.ran("image-meta list billet-cache/"+testSuspendedDisk) != reads {
		t.Error("the eviction pass read a suspended disk's metadata")
	}

	if !slices.ContainsFunc(report.Images, func(image OrphanImage) bool {
		return image.Name == testSuspendedDisk && image.Verdict == OrphanForeign
	}) {
		t.Errorf("the eviction pass judged the suspended disk otherwise than foreign: %+v", report.Images)
	}
}

// A SUSPENDED DISK IS LEFT AT MappingOther BY THE KERNEL-MAPPING SWEEP: it is never mapped, and
// none of its names is a writable volume's.
func TestASuspendedDiskIsNoMappingTheSweepJudges(t *testing.T) {
	t.Parallel()

	c := suspendClient(t, newSuspendFake(t))

	d := &mappedDevice{Pool: "billet-cache", Name: testSuspendedDisk, Snap: "-"}
	if got := c.mappingState(d, c.now(), func(string) bool { return false }); got != MappingOther {
		t.Errorf("a suspended disk's mapping = %s, want %s", got, MappingOther)
	}
}

// THE REAP KEEPS A GENERATION A SUSPENSION IS CLONED FROM, EVEN AMONG A CONTRACT'S ROLLBACKS GIVEN
// UP, and says why.
func TestAReapPlanKeepsWhatASuspensionResumesFrom(t *testing.T) {
	t.Parallel()

	gen := Generation{Name: "g20261101000000"}

	for name, keep := range map[string]Retention{
		"kept by count elsewhere": {Keep: 1, Suspended: []string{gen.Name}},
		"rollbacks given up":      {Keep: 1, Suspended: []string{gen.Name}, ContractsBelow: 9},
	} {
		plan := PlanReap([]Generation{gen}, map[string]bool{}, map[string]string{}, keep)
		if len(plan) != 1 || plan[0].Reason != suspendedReason || plan[0].GivenUp {
			t.Errorf("%s: the plan = %+v, want it kept as a suspension's", name, plan)
		}

		keep.Suspended = nil

		if plan := PlanReap([]Generation{gen}, map[string]bool{}, map[string]string{}, keep); plan[0].Reason != "" {
			t.Errorf("%s without the suspension: the plan = %+v, want it removed", name, plan)
		}
	}
}

// AN INTERRUPTED MOVE OF A SUSPENDED DISK INTO THE TRASH IS LEFT FOR AN OPERATOR: a resume's unwind
// makes the name again, so the purge never finishes a move by it.
func TestAnInterruptedMoveOfASuspendedDiskIsNotResumed(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	if err := c.resumeTrashMove(t.Context(), testSuspendedDisk, "t-x"); err == nil || f.ran("trash mv") != 0 {
		t.Errorf("resumeTrashMove of %s = %v, moved %d times; want it left", testSuspendedDisk, err, f.ran("trash mv"))
	}
}

// THE PURGE TAKES A SUSPENDED DISK, AND ITS GOING MAKES A GOLDEN IT HELD DUE: exactly
// suspended-<generation>, never a name that only begins so, and counted as a root disk's, so a
// reclaimed golden whose last clone it was is asked about again in the next pass.
func TestAPurgedSuspensionMakesItsHeldGoldenDue(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)

	clock := time.Now()
	c.clock = func() time.Time { return clock }

	f.trash["id-golden"] = testGoldenDisk
	f.parents["billet-cache/"+testSuspendedDisk] = "billet-cache/" + testGoldenDisk + "@g1"
	f.trash["id-odd"] = SuspendedPrefix + "not-a-generation"

	asks := func(id string) int { return f.countCalls("trash", "rm", "billet-cache/"+id) }

	if _, err := c.PurgeTrash(t.Context()); err != nil || asks("id-golden") != 1 {
		t.Fatalf("first pass: %v, asked %d times, want the golden held", err, asks("id-golden"))
	}

	// THE SUSPENSION IS DISCARDED, and the next pass purges it.
	f.trash["id-suspended"] = testSuspendedDisk
	delete(f.parents, "billet-cache/"+testSuspendedDisk)
	clock = clock.Add(20 * time.Second)

	if _, err := c.PurgeTrash(t.Context()); err != nil || asks("id-suspended") != 1 {
		t.Fatalf("second pass: %v, the suspension asked %d times, want it purged", err, asks("id-suspended"))
	}

	clock = clock.Add(time.Minute)

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, ok := f.trash["id-golden"]; ok {
		t.Error("the golden is still in the trash after the suspension that held it was purged")
	}

	if asks("id-odd") != 0 {
		t.Errorf("an entry only beginning %s was asked %d times", SuspendedPrefix, asks("id-odd"))
	}
}

// A GENERATION A SUSPENSION WAS TAKEN OF AFTER THE PREVIEW IS KEPT TOO: the suspensions are read
// again under the lock, as the goldens are.
func TestReapPreservesAGenerationASuspensionWasTakenOfAfterThePreview(t *testing.T) {
	gen := gens("g20260815000000")[0]
	plan := PlanReap([]Generation{gen}, map[string]bool{}, map[string]string{}, Retention{Keep: 0})
	f := &importFake{
		snapshots:  []string{gen.Name},
		poolImages: `["` + testSuspendedDisk + `"]`,
		infoJSON: `{"id":"s1","size":1,"parent":{"pool":"billet-images","pool_namespace":"",` +
			`"image":"ubuntu-2404-x64","id":"i1","snapshot":"` + gen.Name + `","trash":false,"overlap":1}}`,
	}

	removed, err := importClient(t, f).Reap(t.Context(), "ubuntu-2404-x64", plan, Retention{Keep: 0})
	if err != nil {
		t.Fatalf("reap: %v", err)
	}

	if len(removed) != 0 {
		t.Fatalf("removed a generation a suspension is cloned from: %v", removed)
	}
}

// AND SO DOES A SUSPENSION ANOTHER PURGE DELETED FIRST, once the listing proves it gone: the golden
// it held is due as surely as if this pass had deleted it.
func TestASuspensionProvedGoneMakesItsHeldGoldenDue(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)

	clock := time.Now()
	c.clock = func() time.Time { return clock }

	f.trash["id-golden"] = testGoldenDisk
	f.parents["billet-cache/"+testSuspendedDisk] = "billet-cache/" + testGoldenDisk + "@g1"

	asks := func() int { return f.countCalls("trash", "rm", "billet-cache/id-golden") }

	if _, err := c.PurgeTrash(t.Context()); err != nil || asks() != 1 {
		t.Fatalf("first pass: %v, asked %d times, want the golden held", err, asks())
	}

	f.trash["id-suspended"] = testSuspendedDisk
	f.trashTakenFirst = map[string]bool{"billet-cache/id-suspended": true}
	delete(f.parents, "billet-cache/"+testSuspendedDisk)
	clock = clock.Add(20 * time.Second)

	if _, err := c.PurgeTrash(t.Context()); err != nil || asks() != 1 {
		t.Fatalf("second pass: %v, asked %d times, want the suspension counted gone", err, asks())
	}

	clock = clock.Add(time.Minute)

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, ok := f.trash["id-golden"]; ok {
		t.Error("the golden is still in the trash after the suspension that held it was proved gone")
	}
}

// A ROOT DISK THAT STAYS UNOPENABLE HOLDS NO GENERATION AND REFUSES NO REAP, AND A PARTIAL STAMP
// KEEPS ITS GENERATION: an unopenable root's header or parent is gone, so nothing could resume
// from it; a stamp a write or a removal left partway is still a suspension's.
func TestARootThatCannotOpenRefusesNoReapAndAPartialStampKeeps(t *testing.T) {
	t.Parallel()

	const image, partialGeneration = "ubuntu-2404-x64", "g20261001000000"

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	const (
		unopenable = "billet-00000000000000000000000000000006"
		partial    = "billet-00000000000000000000000000000007"
	)

	f.images[unopenable] = &suspendImage{name: unopenable, id: "u6", meta: map[string]string{}}
	f.failAlways = map[string]error{"image-meta list billet-cache/" + unopenable: errors.New(
		"rbd: error opening image: (2) No such file or directory")}
	f.images[partial] = &suspendImage{name: partial, id: "p7", meta: map[string]string{
		suspendedGenerationKey: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
	}, parent: "billet-images/" + image + "@" + partialGeneration}

	got, err := c.SuspendedGenerations(t.Context(), image)
	if err != nil || !slices.Equal(got, []string{partialGeneration}) {
		t.Errorf("SuspendedGenerations = %v, %v; want [%s] with the unopenable root passed over", got, err,
			partialGeneration)
	}
}

// A SUSPENSION NOT UNDER ITS OWN NAME IS NOT DISCARDED WHILE A ROOT CARRIES IT: a resume in flight,
// or one whose rename back failed, holds it under its compute's name.
func TestASuspensionCarriedByARootIsNotDiscarded(t *testing.T) {
	t.Parallel()

	f, c := resumed(t)

	if err := c.DiscardSuspended(t.Context(), testSuspension, testDeployment, testWorkspaceID); err == nil {
		t.Error("a suspension a resumed root still carries was answered discarded")
	}

	if err := c.RemoveResumedSnapshot(t.Context(), testResumeRoot, testDeployment, testSuspension); err != nil {
		t.Fatal(err)
	}

	if err := c.DiscardSuspended(t.Context(), testSuspension, testDeployment, testWorkspaceID); err != nil {
		t.Errorf("a suspension no root carries = %v, want it gone", err)
	}

	if len(f.trash) != 0 {
		t.Errorf("the discard trashed %v", f.trash)
	}
}

// A SNAPSHOT ALREADY THERE IS ADOPTED ONLY AS THIS PAUSE'S, AND A WHOLE ONE IS NOT WRITTEN AGAIN: one
// written to since is refused and removed, and one already stamped is answered with no write.
func TestASuspensionAdoptsOnlyThisPausesSnapshot(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	root := f.images[testSuspendRoot]
	root.snaps = []string{testSuspension}
	f.written[testSuspendRoot] = true

	if err := c.SnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testWorkspaceID,
		testSuspension); err == nil || len(root.snaps) != 0 {
		t.Errorf("a suspension over a snapshot written to since = %v, snapshots %v", err, root.snaps)
	}

	f.written[testSuspendRoot] = false

	if err := c.SnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testWorkspaceID,
		testSuspension); err != nil {
		t.Fatal(err)
	}

	sets := f.ran("image-meta set")

	if err := c.SnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testWorkspaceID,
		testSuspension); err != nil || f.ran("image-meta set") != sets {
		t.Errorf("a whole suspension asked again = %v, %d keys written again", err, f.ran("image-meta set")-sets)
	}
}

// A STAMP THAT DOES NOT GO IS NOT ANSWERED GONE, AND A MAP THAT FAILED AFTER IT MAPPED IS LET GO OF
// BEFORE ITS RENAME BACK.
func TestARemovalReadsItsStampBackAndAFailedMapIsLetGoOf(t *testing.T) {
	t.Parallel()

	f, c := resumed(t)
	f.keepMetaRemove = true

	if err := c.RemoveResumedSnapshot(t.Context(), testResumeRoot, testDeployment, testSuspension); err == nil {
		t.Error("a stamp still there was answered removed")
	}

	f = newSuspendFake(t)
	c = suspendClient(t, f)
	f.suspended(t, c)
	f.mapLeaves = true

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID, testResumeRoot); err == nil {
		t.Fatal("a resume whose map failed was answered mapped")
	}

	if f.images[testSuspendedDisk] == nil || len(f.kernel(testResumeRoot)) != 0 {
		t.Errorf("a map that failed after it mapped left the pool %v, mapped %v", f.images, f.kernel(testResumeRoot))
	}
}

// A STAMPED ROOT WHOSE PARENTS CANNOT BE READ IS COULD-NOT-TELL, NEVER PASSED OVER: it opened, so
// it may hold a suspension, and only a root whose own metadata will not open holds nothing.
func TestAStampedRootsUnreadableChainRefusesTheReap(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	const stampedRoot = "billet-00000000000000000000000000000009"

	f.stampAs(stampedRoot, "billet-cache/"+testGoldenDisk+"@g20261201000000")
	f.failAlways = map[string]error{"info billet-cache/" + stampedRoot: errors.New(
		"rbd: error opening image: (2) No such file or directory")}

	if got, err := c.SuspendedGenerations(t.Context(), "ubuntu-2404-x64"); err == nil {
		t.Errorf("a stamped root whose parents cannot be read: SuspendedGenerations = %v, want could-not-tell", got)
	}
}

// A SUSPENSION IS CARRIED BY ITS DISK BACK UNDER ITS OWN NAME, AND BY A ROOT STAMPED PARTWAY THAT STILL
// HOLDS ITS SNAPSHOT; A ROOT THAT WILL NOT OPEN CARRIES NOTHING, AND ONE THAT CANNOT BE READ IS
// COULD-NOT-TELL.
func TestWhatCarriesASuspensionIsReadWhole(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	f.suspended(t, c)

	if err := c.noRootCarries(t.Context(), testSuspension); err == nil {
		t.Error("a suspension back under its own name was answered carried by nothing")
	}

	f = newSuspendFake(t)
	c = suspendClient(t, f)

	const partial = "billet-0000000000000000000000000000000a"

	f.images[partial] = &suspendImage{name: partial, id: "pa", snaps: []string{testSuspension},
		meta: map[string]string{suspendedDeploymentKey: testDeployment}}

	if err := c.noRootCarries(t.Context(), testSuspension); err == nil {
		t.Error("a root stamped partway holding the snapshot was answered carrying nothing")
	}

	f.images[partial].snaps = nil

	if err := c.noRootCarries(t.Context(), testSuspension); err != nil {
		t.Errorf("a root stamped partway holding no snapshot = %v, want nothing carried", err)
	}

	f.failAlways = map[string]error{"image-meta list billet-cache/" + partial: errors.New(
		"rbd: error opening image: (2) No such file or directory")}

	if err := c.noRootCarries(t.Context(), testSuspension); err != nil {
		t.Errorf("a root that will not open = %v, want nothing carried", err)
	}

	f.failAlways = map[string]error{"image-meta list billet-cache/" + partial: errors.New("rbd: timed out")}

	if err := c.noRootCarries(t.Context(), testSuspension); err == nil {
		t.Error("a root that could not be read was answered carrying nothing")
	}
}

// A CHECKOUT'S SNAPSHOT ALREADY THERE IS ADOPTED ONLY AS THIS PAUSE'S: one written to since is refused
// and removed.
func TestACheckoutsSnapshotIsAdoptedOnlyAsThisPauses(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	volume := f.images[testWorkspaceVolume]
	volume.snaps = []string{volumeSuspendPrefix + testSuspension}
	f.written[testWorkspaceVolume] = true

	if err := c.SnapshotVolumeGeneration(t.Context(), testWorkspaceVolume, testDeployment,
		testSuspension); err == nil || len(volume.snaps) != 0 {
		t.Errorf("a checkout's snapshot written to since = %v, snapshots %v", err, volume.snaps)
	}
}

// A DISCARD WHOSE MOVE FINDS ITS DISK GONE IS NOT ANSWERED DONE WHILE A RESUME CARRIES IT: one that
// renamed the disk between the discard's proof and its move holds the suspension under its
// compute's name.
func TestADiscardRacingAResumeIsNotAnsweredDone(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	f.suspended(t, c)

	f.beforeTrashMv = func() {
		disk := f.images[testSuspendedDisk]
		delete(f.images, testSuspendedDisk)
		disk.name = testResumeRoot
		disk.snaps = []string{testSuspension}
		f.images[testResumeRoot] = disk
	}

	if err := c.DiscardSuspended(t.Context(), testSuspension, testDeployment, testWorkspaceID); err == nil {
		t.Error("a discard whose disk a resume renamed meanwhile was answered done")
	}
}

// A ROOT THAT VANISHED ONCE IS READ AGAIN, NOT PASSED OVER: a stamped root rbd answered ENOENT for
// at one listing keeps its generation when the next reads it.
func TestARootThatVanishedOnceIsReadAgain(t *testing.T) {
	t.Parallel()

	const image, generation = "ubuntu-2404-x64", "g20261001000000"

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	const root = "billet-0000000000000000000000000000000b"

	f.stampAs(root, "billet-images/"+image+"@"+generation)
	f.failOn["image-meta list billet-cache/"+root] = errors.New("rbd: error opening image: (2) No such file or directory")

	if got, err := c.SuspendedGenerations(t.Context(), image); err != nil || !slices.Equal(got, []string{generation}) {
		t.Errorf("a root that vanished once: SuspendedGenerations = %v, %v, want [%s]", got, err, generation)
	}
}

// THE PROVIDER SPELLS THESE NAMES TOO (firecracker's generationNames), which may not import the
// store: each side pins the same literals, so a rename on one side fails its test.
func TestSuspensionNamesAreTheProvidersSpelling(t *testing.T) {
	t.Parallel()

	if SuspendedPrefix != "suspended-" || volumeSuspendPrefix != "suspend-" {
		t.Errorf("a suspension's names spelled %q and %q", SuspendedPrefix, volumeSuspendPrefix)
	}
}
