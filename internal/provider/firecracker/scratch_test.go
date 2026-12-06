package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// scratchHost is the commands a scratch is made with, answered and recorded: what each was
// asked, with its input, as losetup, dmsetup and mkfs.ext4 would see it.
type scratchHost struct {
	mu     sync.Mutex
	runs   [][]string
	inputs []string
	// loop is what losetup --find answers, and backing the file it lists that loop device as
	// backing; mkfsErr fails the filesystem.
	loop, backing string
	mkfsErr       error
}

func (s *scratchHost) run(_ context.Context, bin string, args []string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.runs = append(s.runs, append([]string{bin}, args...))

	switch {
	case bin == losetupBinary && slices.Contains(args, "--find"):
		s.backing = args[len(args)-1]

		return []byte(s.loop + "\n"), nil
	case bin == losetupBinary && slices.Contains(args, "--list"):
		if s.backing == "" {
			return nil, nil
		}

		return fmt.Appendf(nil, `{"loopdevices":[{"name":%q,"back-file":%q}]}`, s.loop, s.backing), nil
	case bin == losetupBinary && slices.Contains(args, "--detach"):
		s.backing = ""
	case bin == mkfsExt4Binary:
		return nil, s.mkfsErr
	}

	return nil, nil
}

func (s *scratchHost) runInput(_ context.Context, bin string, args []string, input []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.runs = append(s.runs, append([]string{bin}, args...))
	s.inputs = append(s.inputs, string(input))

	return nil, nil
}

func (s *scratchHost) asked() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.runs)
}

var scratchTable = regexp.MustCompile(`^0 [0-9]+ crypt aes-xts-plain64 ([0-9a-f]{128}) 0 /dev/loop7 0\n$`)

// A SCRATCH IS MADE UNDER ITS COMPUTE'S NAMES, ITS KEY ON dmsetup's STANDARD INPUT ALONE, DRAWN
// AFRESH EACH TIME: the file is sparse at its size, the table maps the loop device losetup
// answered, no argument of any command holds the key, and a failure removes what it made, the
// loop device by its file and the file by its path.
func TestAScratchIsMadeUnderItsNamesWithItsKeyOnStdinAlone(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.scratchDir = t.TempDir()

	host := &scratchHost{loop: "/dev/loop7"}
	h.p.run, h.p.runInput = host.run, host.runInput

	s, err := h.p.scratchFor(theInstance)
	if err != nil {
		t.Fatal(err)
	}

	if s.Mapper != scratchMapperPrefix+theLease || !strings.HasPrefix(s.File, h.p.scratchDir) {
		t.Fatalf("the scratch's names = %+v", s)
	}

	const size = 64 << 20

	var keys []string

	for range 2 {
		if err := h.p.makeScratch(t.Context(), s, size); err != nil {
			t.Fatalf("makeScratch: %v", err)
		}

		info, err := os.Stat(s.File)
		if err != nil || info.Size() != size || info.Mode().Perm() != 0o600 {
			t.Fatalf("the scratch file = %v, %v", info, err)
		}

		host.mu.Lock()
		input := host.inputs[len(host.inputs)-1]
		host.mu.Unlock()

		m := scratchTable.FindStringSubmatch(input)
		if m == nil {
			t.Fatalf("dmsetup was given the table %q", strings.ReplaceAll(input, input[min(40, len(input)):], "…"))
		}

		keys = append(keys, m[1])
	}

	if keys[0] == keys[1] {
		t.Error("two scratches were made under the same key")
	}

	for _, run := range host.asked() {
		for _, arg := range run {
			for _, key := range keys {
				if strings.Contains(arg, key) {
					t.Fatalf("the key is in an argument of %v", run[0])
				}
			}
		}
	}

	host.mu.Lock()
	host.mkfsErr = errors.New("mkfs.ext4: no space")
	host.mu.Unlock()

	if err := h.p.makeScratch(t.Context(), s, size); err == nil {
		t.Fatal("a scratch whose filesystem failed was made")
	}

	if _, err := os.Stat(s.File); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a failed scratch left its file: %v", err)
	}

	if !slices.ContainsFunc(host.asked(), func(run []string) bool {
		return slices.Equal(run, []string{losetupBinary, "--detach", "/dev/loop7"})
	}) {
		t.Error("a failed scratch's loop device was not detached by its file")
	}
}

// A HOST MAKES A SCRATCH ONLY WITH EVERYTHING IT NEEDS, AND SAYS WHAT IS MISSING.
func TestAScratchIsReadyOnlyWithEverythingItNeeds(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if err := h.p.ScratchReady(); err == nil {
		t.Error("a node with no scratch directory was ready")
	}

	h.p.scratchDir = t.TempDir()
	h.p.dmCrypt = t.TempDir()
	h.p.lookPath = func(bin string) (string, error) { return "/usr/sbin/" + bin, nil }

	if err := h.p.ScratchReady(); err != nil {
		t.Errorf("a node with everything = %v", err)
	}

	h.p.lookPath = func(bin string) (string, error) {
		if bin == dmsetupBinary {
			return "", errors.New("not found")
		}

		return "/usr/sbin/" + bin, nil
	}
	h.p.dmCrypt = "/nonexistent/dm_crypt"

	err := h.p.ScratchReady()
	if err == nil || !strings.Contains(err.Error(), dmsetupBinary) || !strings.Contains(err.Error(), "dm_crypt") {
		t.Errorf("a node without dmsetup or dm-crypt = %v, want both named", err)
	}
}

// A SCRATCH HOLDS THE GUEST'S MEMORY, ITS STATE AT ITS BOUND AND THE FILESYSTEM'S OWN, IN WHOLE MiB.
func TestAScratchHoldsTheMemoryAndTheStateAtItsBound(t *testing.T) {
	t.Parallel()

	for _, memory := range []int64{1 << 30, 3<<30 + 1} {
		size := scratchSize(memory)
		if size < memory+maxCapturedState || size%(1<<20) != 0 {
			t.Errorf("the scratch of a %d-byte guest is %d bytes", memory, size)
		}
	}
}
