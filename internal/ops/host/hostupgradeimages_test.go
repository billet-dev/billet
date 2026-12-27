package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// stagedImagesFake stands in for the staged candidate binary: it records every
// invocation, answers `images compatible` with the status and result the test
// chose, and accepts every `images pull`.
func stagedImagesFake(t *testing.T, compatibleStatus int, names []string) (string, func() []string) {
	t.Helper()

	dir := t.TempDir()
	record := filepath.Join(dir, "record")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + record + "\n" +
		"if [ \"$2\" = compatible ]; then\n" +
		"  while [ $# -gt 0 ]; do if [ \"$1\" = --result-file ]; then shift; out=$1; fi; shift; done\n" +
		"  printf '" + strings.Join(names, "\\n") + "' > \"$out\"; [ -n \"$out\" ] && [ -s \"$out\" ] || true\n" +
		"  exit " + itoa(compatibleStatus) + "\n" +
		"fi\n" +
		"exit 0\n"
	staged := filepath.Join(dir, "billet.candidate")
	if err := forkSafeWriteFile(staged, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	return staged, func() []string {
		body, err := os.ReadFile(record)
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("read the fake's record: %v", err)
		}
		var lines []string
		for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
			if line != "" {
				lines = append(lines, line)
			}
		}
		return lines
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

func firecrackerHost(staged string) *systemdHost {
	return &systemdHost{
		ledgerHost: ledgerHost{
			env: processEnv(),
			cfg: &config.Config{Node: &config.NodeConfig{
				Provider: config.ProviderFirecracker,
				Ceph:     &config.CephConfig{},
			}},
			cfgPath: "/etc/billet/billet.yaml",
		},
		staged: staged,
	}
}

// THE CANDIDATE'S ANSWER IS ITS EXIT STATUS: 2 names the images that need a
// generation, and each one is pulled and verified through the staged binary.
func TestAnUpgradePullsEveryImageTheCandidateSaysNeedsAGeneration(t *testing.T) {
	staged, recorded := stagedImagesFake(t, 2, []string{"ubuntu-2404-x64", "ubuntu-2404-arm64"})

	if err := firecrackerHost(staged).PrepareImages(t.Context()); err != nil {
		t.Fatalf("PrepareImages: %v", err)
	}

	got := recorded()
	want := []string{
		"images compatible --config /etc/billet/billet.yaml --result-file " +
			filepath.Join(filepath.Dir(staged), "guest-images-to-refresh"),
		"images pull --verify --config /etc/billet/billet.yaml ubuntu-2404-x64",
		"images pull --verify --config /etc/billet/billet.yaml ubuntu-2404-arm64",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("the candidate was run as:\n  %s\nwant:\n  %s",
			strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// Status 0 is nothing to do, and nothing is pulled.
func TestAnUpgradePullsNothingWhenEveryImageIsCompatible(t *testing.T) {
	staged, recorded := stagedImagesFake(t, 0, nil)

	if err := firecrackerHost(staged).PrepareImages(t.Context()); err != nil {
		t.Fatalf("PrepareImages: %v", err)
	}

	for _, line := range recorded() {
		if strings.HasPrefix(line, "images pull") {
			t.Fatalf("a compatible image was pulled anyway: %v", recorded())
		}
	}
}

// ANY OTHER STATUS IS "COULD NOT TELL", which refuses the upgrade rather than
// reading as nothing to do: a candidate that cannot reach the cluster is not a
// candidate that proved its images.
func TestAnUpgradeRefusesWhenTheCandidateCannotJudgeItsImages(t *testing.T) {
	staged, recorded := stagedImagesFake(t, 1, nil)

	err := firecrackerHost(staged).PrepareImages(t.Context())
	if err == nil || !strings.Contains(err.Error(), "could not say whether") {
		t.Fatalf("PrepareImages = %v, want a refusal naming the unanswered question", err)
	}

	for _, line := range recorded() {
		if strings.HasPrefix(line, "images pull") {
			t.Fatalf("an image was pulled on an unanswered question: %v", recorded())
		}
	}
}

// A host that boots no firecracker guests runs nothing at all.
func TestAnUpgradeOnANonFirecrackerHostTouchesNoImages(t *testing.T) {
	staged, recorded := stagedImagesFake(t, 2, []string{"x"})
	h := firecrackerHost(staged)
	h.cfg.Node.Provider = config.ProviderDocker
	h.cfg.Node.Ceph = nil

	if err := h.PrepareImages(t.Context()); err != nil {
		t.Fatalf("PrepareImages: %v", err)
	}
	// SETTLED, so a node set to hand its remote compute over still does.
	if !h.DownloadImages(t.Context()) {
		t.Error("a host with no guest images did not settle them")
	}
	if len(recorded()) != 0 {
		t.Fatalf("the candidate was run on a host with no guest images: %v", recorded())
	}
}

// A CANDIDATE THAT DIES WITH THE REPLACEMENT'S STATUS, as a Go panic does, has named nothing,
// and the list an earlier question left is not its answer.
func TestAnEarlierQuestionsAnswerIsNotReadForThisOne(t *testing.T) {
	staged, _ := stagedImagesFake(t, 2, []string{"ubuntu-2404-x64"})
	h := firecrackerHost(staged)

	if names, err := h.imagesToRefresh(t.Context(), "images", "compatible"); err != nil || len(names) != 1 {
		t.Fatalf("the first question answered %q, %v", names, err)
	}
	if err := forkSafeWriteFile(staged, []byte("#!/bin/sh\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if names, err := h.imagesToRefresh(t.Context(), "images", "compatible"); err == nil {
		t.Errorf("a candidate that named nothing answered %q, want could-not-tell", names)
	}
}

// AN IMAGE STORE THAT DOES NOT ANSWER HOLDS THE UPGRADE FOR A BOUND ONLY, though what the
// candidate started for it outlives the candidate with its output open.
func TestAQuestionAheadOfTheStopIsBounded(t *testing.T) {
	bound, grace := aheadQuestionBound, stagedOutputGrace
	t.Cleanup(func() { aheadQuestionBound, stagedOutputGrace = bound, grace })
	aheadQuestionBound, stagedOutputGrace = 100*time.Millisecond, 100*time.Millisecond

	staged, _ := stagedImagesFake(t, 0, nil)
	if err := forkSafeWriteFile(staged, []byte("#!/bin/sh\nsleep 20 &\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	h := firecrackerHost(staged)
	h.env.Stdout = &out

	began := time.Now()
	if h.DownloadImages(t.Context()) {
		t.Error("a store that never answered settled the images")
	}
	// A FAILURE GUARD: far past both bounds and well short of what the store would take.
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("a store that never answered held the upgrade for %s", took)
	}
	if !strings.Contains(out.String(), "no guest image was downloaded ahead of the stop") {
		t.Errorf("the upgrade said %q", out.String())
	}
}

// AHEAD OF THE STOP THE CANDIDATE ONLY DOWNLOADS (#2558), and nothing it answers stops the
// upgrade: the pull after the stop asks again.
func TestAnUpgradeDownloadsItsImagesBeforeTheStop(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		breaks bool
		want   []string
		says   string
		never  string
	}{
		"the one download": {status: 2, want: []string{"ubuntu-2404-x64"},
			says: "ubuntu-2404-arm64 will be downloaded with the services stopped", never: "not downloaded"},
		"a candidate that cannot": {status: 2, breaks: true, want: []string{"ubuntu-2404-x64"},
			says: "ubuntu-2404-x64 was not downloaded ahead of the stop", never: "was downloaded before"},
		"nothing to do":  {status: 0, says: "the candidate has nothing to prepare", never: "downloaded"},
		"could not tell": {status: 1, says: "no guest image was downloaded ahead of the stop"},
	} {
		t.Run(name, func(t *testing.T) {
			staged, recorded := stagedImagesFake(t, tc.status, []string{"ubuntu-2404-x64", "ubuntu-2404-arm64"})
			if tc.breaks {
				body, err := os.ReadFile(staged)
				if err != nil {
					t.Fatal(err)
				}
				if err := forkSafeWriteFile(staged, []byte(strings.TrimSuffix(string(body), "exit 0\n")+"exit 2\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			var out strings.Builder
			h := firecrackerHost(staged)
			h.env.Stdout = &out
			if settled := h.DownloadImages(t.Context()); settled != (tc.status == 0) {
				t.Errorf("the images were settled: %v, on status %d", settled, tc.status)
			}

			var got []string
			for _, line := range recorded() {
				if name, ok := strings.CutPrefix(line, "images pull --download-only --config /etc/billet/billet.yaml "); ok {
					got = append(got, name)
				} else if !strings.HasPrefix(line, "images compatible --no-boot ") {
					t.Errorf("the candidate was run as %q before the stop", line)
				}
			}
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("downloaded %q, want %q", got, tc.want)
			}
			if !strings.Contains(out.String(), tc.says) {
				t.Errorf("the upgrade said %q, want %q", out.String(), tc.says)
			}
			if tc.never != "" && strings.Contains(out.String(), tc.never) {
				t.Errorf("the upgrade said %q, want nothing of %q", out.String(), tc.never)
			}
		})
	}
}
