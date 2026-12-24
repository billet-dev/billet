package images

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/imagesource"
	"github.com/billet-dev/billet/internal/provider/firecracker"
)

// someParts is n assets whose bytes are their index's, with their digests and sizes.
func someParts(n int) ([]imagesource.Asset, map[string][]byte) {
	assets := make([]imagesource.Asset, 0, n)
	bodies := map[string][]byte{}

	for i := range n {
		body := []byte(strings.Repeat(fmt.Sprintf("part %03d;", i), 100))
		sum := sha256.Sum256(body)
		name := fmt.Sprintf("rootfs.img.zst.part%03d", i)
		assets = append(assets, imagesource.Asset{Name: name, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])})
		bodies[name] = body
	}

	return assets, bodies
}

// writeParts is a download that writes each part's bytes into dir, as a verified download
// places it, and records each name; it fails, as no transfer is asked again, on failOn.
func writeParts(dir string, bodies map[string][]byte, failOn string, asked *[]string) func(context.Context, imagesource.Asset) error {
	return func(_ context.Context, a imagesource.Asset) error {
		*asked = append(*asked, a.Name)

		if a.Name == failOn {
			return errors.New("the line dropped")
		}

		return os.WriteFile(filepath.Join(dir, a.Name), bodies[a.Name], 0o600)
	}
}

func quietEnv() cli.Env { return cli.Env{Stdout: &strings.Builder{}, Stderr: &strings.Builder{}} }

// A PULL THAT GAVE UP RESUMES AT ITS FIRST UNFINISHED PART (#1866): the parts it verified are
// kept beyond its own staging, and the next pull takes them, each only once its bytes hash to the
// digest its manifest names, and downloads only what was not; once its image is in they go.
func TestAPullThatGaveUpResumesAtItsFirstUnfinishedPart(t *testing.T) {
	t.Parallel()

	staging := t.TempDir()
	assets, bodies := someParts(4)

	first, err := openPartStore(staging)
	if err != nil || first == nil {
		t.Fatalf("openPartStore = %v, %v", first, err)
	}

	dir := t.TempDir()

	var asked []string

	err = downloadInto(t.Context(), quietEnv(), first, assets, dir, writeParts(dir, bodies, assets[2].Name, &asked))
	if err == nil {
		t.Fatal("a pull whose third part failed went on")
	}

	// ITS OWN STAGING GOES AS IT RETURNS, as a pull's cleanup removes it.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}

	first.release()

	next, err := openPartStore(staging)
	if err != nil || next == nil {
		t.Fatalf("openPartStore again = %v, %v", next, err)
	}
	defer next.release()

	again := t.TempDir()
	asked = nil

	if err := downloadInto(t.Context(), quietEnv(), next, assets, again, writeParts(again, bodies, "", &asked)); err != nil {
		t.Fatal(err)
	}

	if want := []string{assets[2].Name, assets[3].Name}; !slices.Equal(asked, want) {
		t.Errorf("the next pull downloaded %v, want only %v", asked, want)
	}

	for _, a := range assets {
		got, err := os.ReadFile(filepath.Join(again, a.Name))
		if err != nil || !bytes.Equal(got, bodies[a.Name]) {
			t.Errorf("%s was placed as %d bytes (%v), want its own", a.Name, len(got), err)
		}
	}

	next.forget()

	if _, err := os.Stat(filepath.Join(staging, partsDirName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the parts kept outlived their image's pull: %v", err)
	}
}

// A KEPT PART IS TAKEN ONLY WHOLE AND ITS OWN (#1866): one whose bytes changed, or whose size is
// not its manifest's, is removed and downloaded again; one no manifest names now is pruned.
func TestAKeptPartIsTakenOnlyWholeAndItsOwn(t *testing.T) {
	t.Parallel()

	staging := t.TempDir()
	assets, bodies := someParts(3)

	store, err := openPartStore(staging)
	if err != nil || store == nil {
		t.Fatalf("openPartStore = %v, %v", store, err)
	}
	defer store.release()

	// DAMAGED, SHORT AND ANOTHER IMAGE'S.
	damaged := append([]byte{}, bodies[assets[0].Name]...)
	damaged[0] ^= 0xff

	for name, body := range map[string][]byte{
		assets[0].SHA256:        damaged,
		assets[1].SHA256:        bodies[assets[1].Name][:10],
		strings.Repeat("e", 64): []byte("another image's part"),
	} {
		if err := os.WriteFile(filepath.Join(store.dir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(store.dir, assets[2].SHA256), bodies[assets[2].Name], 0o600); err != nil {
		t.Fatal(err)
	}

	store.prune(assets)

	dir := t.TempDir()

	var asked []string

	if err := downloadInto(t.Context(), quietEnv(), store, assets, dir, writeParts(dir, bodies, "", &asked)); err != nil {
		t.Fatal(err)
	}

	if want := []string{assets[0].Name, assets[1].Name}; !slices.Equal(asked, want) {
		t.Errorf("downloaded %v, want the damaged and the short part again, %v", asked, want)
	}

	if _, err := os.Stat(filepath.Join(store.dir, strings.Repeat("e", 64))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("another image's part was kept: %v", err)
	}

	for _, a := range assets {
		got, err := os.ReadFile(filepath.Join(store.dir, a.SHA256))
		if err != nil || !bytes.Equal(got, bodies[a.Name]) {
			t.Errorf("the store holds %s as %d bytes (%v), want its verified bytes", a.Name, len(got), err)
		}
	}
}

// ONE PULL AT A TIME HOLDS THE PARTS (#1866): another pull meanwhile is answered none, and
// downloads as before.
func TestOnePullAtATimeHoldsTheParts(t *testing.T) {
	t.Parallel()

	staging := t.TempDir()

	first, err := openPartStore(staging)
	if err != nil || first == nil {
		t.Fatalf("openPartStore = %v, %v", first, err)
	}

	if second, err := openPartStore(staging); !errors.Is(err, errPartsHeld) || second != nil {
		t.Errorf("a second pull meanwhile was given the parts: %v, %v", second, err)
	}

	first.release()

	third, err := openPartStore(staging)
	if err != nil || third == nil {
		t.Fatalf("the parts were not given back: %v, %v", third, err)
	}

	third.release()
}

// A TAKEN PART IS THE KEPT FILE, NOT A COPY (#1866): linked into the pull's directory, so keeping
// parts never doubles what a staging disk holds.
func TestATakenPartIsTheKeptFileNotACopy(t *testing.T) {
	t.Parallel()

	staging := t.TempDir()
	assets, bodies := someParts(2)

	store, err := openPartStore(staging)
	if err != nil || store == nil {
		t.Fatalf("openPartStore = %v, %v", store, err)
	}
	defer store.release()

	for _, a := range assets {
		if err := os.WriteFile(filepath.Join(store.dir, a.SHA256), bodies[a.Name], 0o600); err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()

	var asked []string

	if err := downloadInto(t.Context(), quietEnv(), store, assets, dir, writeParts(dir, bodies, "", &asked)); err != nil {
		t.Fatal(err)
	}

	if len(asked) != 0 {
		t.Errorf("parts kept whole were downloaded again: %v", asked)
	}

	for _, a := range assets {
		placed, err := os.Lstat(filepath.Join(dir, a.Name))
		if err != nil {
			t.Fatal(err)
		}

		kept, err := os.Lstat(filepath.Join(store.dir, a.SHA256))
		if err != nil || !os.SameFile(placed, kept) {
			t.Errorf("%s was placed as another file than the one kept (%v)", a.Name, err)
		}
	}
}

// A KEPT PART IS TAKEN ONLY IF IT IS THE PULL'S ACCOUNT'S ALONE (#1866): a link to the right bytes,
// a part another account could write to, and a part something else still links are each refused
// and downloaded again; a store another account can write to keeps nothing.
func TestAKeptPartIsTakenOnlyIfItIsThePullsAlone(t *testing.T) {
	t.Parallel()

	staging := t.TempDir()
	assets, bodies := someParts(3)

	store, err := openPartStore(staging)
	if err != nil || store == nil {
		t.Fatalf("openPartStore = %v, %v", store, err)
	}

	elsewhere := t.TempDir()

	// A LINK to the right bytes.
	target := filepath.Join(elsewhere, "the right bytes")
	if err := os.WriteFile(target, bodies[assets[0].Name], 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, filepath.Join(store.dir, assets[0].SHA256)); err != nil {
		t.Fatal(err)
	}

	// ANOTHER CAN WRITE TO IT.
	if err := os.WriteFile(filepath.Join(store.dir, assets[1].SHA256), bodies[assets[1].Name], 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(filepath.Join(store.dir, assets[1].SHA256), 0o666); err != nil {
		t.Fatal(err)
	}

	// SOMETHING ELSE STILL LINKS IT.
	if err := os.WriteFile(filepath.Join(store.dir, assets[2].SHA256), bodies[assets[2].Name], 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Link(filepath.Join(store.dir, assets[2].SHA256), filepath.Join(elsewhere, "still linked")); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()

	var asked []string

	if err := downloadInto(t.Context(), quietEnv(), store, assets, dir, writeParts(dir, bodies, "", &asked)); err != nil {
		t.Fatal(err)
	}

	if want := []string{assets[0].Name, assets[1].Name, assets[2].Name}; !slices.Equal(asked, want) {
		t.Errorf("downloaded %v, want every part refused downloaded again, %v", asked, want)
	}

	store.release()

	// A STORE ANOTHER CAN WRITE TO keeps nothing.
	if err := os.Chmod(filepath.Join(staging, partsDirName), 0o777); err != nil {
		t.Fatal(err)
	}

	if open, err := openPartStore(staging); err == nil || open != nil {
		t.Errorf("a store another account can write to was opened: %v, %v", open, err)
	}
}

// THE PARTS GO ONLY ONCE THE WHOLE THEY MAKE IS VERIFIED (#1866): an assembly whose image does not
// hash to its digest keeps them for a pull that tries again, and a verified one lets them go, before
// anything is decompressed.
func TestThePartsGoOnlyOnceTheWholeTheyMakeIsVerified(t *testing.T) {
	t.Parallel()

	rootfs := []byte("a root filesystem, for the purposes of this test")
	sum := sha256.Sum256(rootfs)

	manifest := &imagesource.Manifest{
		Schema: imagesource.SchemaV1, GuestContract: firecracker.GuestContract, Arch: hostArch(),
		Rootfs: imagesource.Asset{Name: "rootfs.img", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(rootfs))},
	}

	for name, body := range map[string][]byte{"damaged": []byte(strings.Repeat("x", len(rootfs))), "whole": rootfs} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "rootfs.img"), body, 0o600); err != nil {
			t.Fatal(err)
		}

		forgotten := 0

		_, err := unpackRootfs(t.Context(), quietEnv(), manifest, dir, func() { forgotten++ })

		switch {
		case name == "damaged" && (err == nil || forgotten != 0):
			t.Errorf("a damaged assembly answered %v and let the parts go %d times, want refused and kept", err, forgotten)
		case name == "whole" && (err != nil || forgotten != 1):
			t.Errorf("a verified assembly answered %v and let the parts go %d times, want once", err, forgotten)
		}
	}
}
