package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fetchTimeout stands in for timeout(1): it records the limit it was given, runs the
// command, and answers as timeout does for one that would have outlived it (124, or 137
// where the kill was needed), which the fake apt says by its status.
const fetchTimeout = `#!/bin/sh
[ "$1 $2 $3" = "-v -k 10" ] || { echo "timeout $*" >&2; exit 125; }
bound=$4
shift 4
printf '%s ' "$bound" >>"$FETCH_CALLS"
status=0
"$@" || status=$?
case "$status" in
	70) exit 124 ;;
	71) exit 137 ;;
esac
exit "$status"
`

// fetchApt asks the list's first mirror, as apt's mirror method does, and does what
// FETCH_PLAN says that one does; a source with no list is named "none".
const fetchApt = `#!/bin/sh
mirror=none
[ ! -f "$BILLET_APT_LIST" ] || mirror=$(grep -v -e '^#' -e '^$' "$BILLET_APT_LIST" | head -n 1 | cut -f1)
{ printf '%s' "$mirror"; printf ' <%s>' "$@"; echo; } >>"$FETCH_CALLS"
for pair in $FETCH_PLAN; do
	[ "${pair%=*}" != "$mirror" ] || exit "${pair#*=}"
done
exit 0
`

// A MIRROR THAT CRAWLS COSTS ITS SLICE OF THE LIMIT AND NOT THE FETCH (#2475): apt never
// leaves a mirror that is still sending, so its limit puts it behind the others, which take
// turns until the total is spent; and a fetch that ended by itself, whatever it answered,
// is never asked again.
func TestAFetchLeavesAMirrorThatCrawlsForTheNext(t *testing.T) {
	t.Parallel()

	const (
		three   = "# the runner's\nazure\tpriority:1\n\narchive\tpriority:2\nsecurity\tpriority:3\n"
		turned  = "archive\tpriority:1\nsecurity\tpriority:2\nazure\tpriority:3\n"
		twice   = "security\tpriority:1\nazure\tpriority:2\narchive\tpriority:3\n"
		two     = "archive\tpriority:1\nkernel\tpriority:2\n"
		alone   = "# the only one\nports\tpriority:1\n\n"
		args    = "<install> <--download-only> <two words>"
		azure   = "azure had not served it in 150 s"
		archive = "archive had not served it in 150 s"
	)

	for name, c := range map[string]struct {
		list, plan   string
		slice, total string
		calls        []string
		code         int
		left         string
		says         string
	}{
		"the first serves":            {three, "", "150", "600", []string{"150 azure"}, 0, three, ""},
		"the first crawls":            {three, "azure=70", "150", "600", []string{"150 azure", "150 archive"}, 0, turned, azure},
		"the first has to be killed":  {three, "azure=71", "150", "600", []string{"150 azure", "150 archive"}, 0, turned, azure},
		"the last turn has the rest":  {three, "azure=70 archive=70", "150", "550", []string{"150 azure", "150 archive", "250 security"}, 0, twice, archive},
		"every one crawls":            {two, "archive=70 kernel=70", "150", "600", []string{"150 archive", "150 kernel", "150 archive", "150 kernel"}, 124, "kernel\tpriority:1\narchive\tpriority:2\n", "kernel had not served it in 150 s"},
		"the total ends it":           {three, "azure=70 archive=70", "150", "300", []string{"150 azure", "150 archive"}, 124, turned, azure},
		"no turn is under a slice":    {three, "azure=70", "150", "299", []string{"299 azure"}, 124, three, ""},
		"apt fails by itself":         {three, "azure=100", "150", "600", []string{"150 azure"}, 100, three, ""},
		"the limit itself could not":  {three, "azure=125", "150", "600", []string{"150 azure"}, 125, three, ""},
		"one mirror":                  {alone, "ports=70", "150", "600", []string{"600 ports"}, 124, alone, ""},
		"one mirror has to be killed": {alone, "ports=71", "150", "600", []string{"600 ports"}, 137, alone, ""},
		"no list":                     {"", "none=70", "150", "600", []string{"600 none"}, 124, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			list, calls := filepath.Join(dir, "mirrors.txt"), filepath.Join(dir, "calls")
			writeExecutable(t, filepath.Join(dir, "timeout"), fetchTimeout)
			writeExecutable(t, filepath.Join(dir, "apt-get"), fetchApt)

			if c.list != "" {
				if err := os.WriteFile(list, []byte(c.list), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			cmd := exec.CommandContext(t.Context(), "sh", "apt-fetch.sh", c.slice, c.total,
				"install", "--download-only", "two words")
			cmd.Env = []string{
				"PATH=" + dir + ":/usr/bin:/bin", "FETCH_CALLS=" + calls, "FETCH_PLAN=" + c.plan,
				"BILLET_APT_LIST=" + list,
			}

			// STANDARD ERROR ALONE: the rehearsals send an update's output to /dev/null.
			var said strings.Builder

			cmd.Stderr = &said

			err := cmd.Run()
			out := said.String()

			if cmd.ProcessState == nil {
				t.Fatalf("apt-fetch.sh did not run: %v", err)
			}

			if got := cmd.ProcessState.ExitCode(); got != c.code {
				t.Errorf("exit %d, want %d:\n%s", got, c.code, out)
			}

			want := make([]string, 0, len(c.calls))
			for _, call := range c.calls {
				want = append(want, call+" "+args)
			}

			if got := strings.Split(strings.TrimSpace(readFile(t, calls)), "\n"); !slices.Equal(got, want) {
				t.Errorf("asked %q, want %q", got, want)
			}

			if !strings.Contains(out, c.says) || strings.Count(out, "had not served") != len(c.calls)-1 {
				t.Errorf("said %q, want %q", out, c.says)
			}

			if c.list == "" {
				if _, err := os.Stat(list); !os.IsNotExist(err) {
					t.Errorf("a source with no list was given one: %v", err)
				}
			} else if got := readFile(t, list); got != c.left {
				t.Errorf("the list is left as %q, want %q", got, c.left)
			}
		})
	}
}

func TestAFetchRefusesLimitsThatAreNotSeconds(t *testing.T) {
	t.Parallel()

	const notSeconds = "is not a number of seconds"

	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{"150", "600"}, "usage: apt-fetch.sh"},
		{[]string{"150s", "600", "update"}, notSeconds},
		{[]string{"150", "", "update"}, notSeconds},
		{[]string{"", "600", "update"}, notSeconds},
		{[]string{"150", "0", "update"}, notSeconds},
	} {
		cmd := exec.CommandContext(t.Context(), "sh", append([]string{"apt-fetch.sh"}, c.args...)...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "BILLET_APT_GET=/bin/true", "BILLET_APT_LIST=" + filepath.Join(t.TempDir(), "none")}

		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), c.says) {
			t.Errorf("%q answered %v, want a refusal saying %q:\n%s", c.args, err, c.says, out)
		}
	}
}

// THE REHEARSALS AND THE LIFECYCLE'S CONTAINER FETCH THROUGH IT, over the list
// apt-mirrors.sh writes: called any other way, or reading another file, a mirror that
// crawls has the whole limit again and nothing says so until one does.
func TestTheGatesFetchThroughIt(t *testing.T) {
	t.Parallel()

	for file, wants := range map[string][]string{
		"apt-fetch.sh":                       {"list=${BILLET_APT_LIST:-/etc/apt/apt-mirrors.txt}\n"},
		"apt-mirrors.sh":                     {"uris=mirror+file:/etc/apt/apt-mirrors.txt\n"},
		"test-restore-rehearsal.sh":          {"/scripts/apt-fetch.sh:/usr/local/lib/billet-apt-fetch.sh:ro\" \\\n"},
		"test-postgres-restore-rehearsal.sh": {"/scripts/apt-fetch.sh:/usr/local/lib/billet-apt-fetch.sh:ro\" \\\n"},
		"test-systemd-lifecycle.sh": {
			"/scripts/apt-fetch.sh:/usr/local/lib/billet-apt-fetch.sh:ro\" \\\n",
			" sh -euc '\nAPT_FETCH=\"sh /usr/local/lib/billet-apt-fetch.sh\"\n",
			// WHOLE AND IN ORDER: with no list written first there is no next mirror, and a
			// step that hid its failure or its reason would leave systemd to start anyway.
			"\nsh /usr/local/lib/billet-apt-mirrors.sh / noble \"$(dpkg --print-architecture)\"\n" +
				"${APT_FETCH} 120 300 ${APT_OPTS} update -qq\n" +
				"ls /var/lib/apt/lists/*InRelease >/dev/null\n" +
				"${APT_FETCH} 150 600 ${APT_OPTS} install --yes -qq --download-only ${packages} >/dev/null\n" +
				"timeout -v -k 10 300 apt-get install --yes -qq --no-download ${packages} >/dev/null\n" +
				"exec /lib/systemd/systemd\n",
			// LONGER THAN THE BOOTSTRAP: a shorter wait calls one that moved on a failure.
			"\nwhile [ \"${i}\" -lt 450 ]; do\n", "\n    sleep 3\n",
		},
		"restore-rehearsal.sh": {
			"\nsh /usr/local/lib/billet-apt-mirrors.sh / noble ",
			"\nAPT_FETCH=\"sh /usr/local/lib/billet-apt-fetch.sh\"\n", "\n${APT_FETCH} 120 300 ${APT_OPTS} update ",
			"\n${APT_FETCH} 150 600 ${APT_OPTS} install --yes --download-only ", "grep -E '^(Fetched |apt-fetch: )' /tmp/apt-fetch.log",
		},
		"postgres-restore-rehearsal.sh": {
			"\nsh /usr/local/lib/billet-apt-mirrors.sh / noble ",
			"\nAPT_FETCH=\"sh /usr/local/lib/billet-apt-fetch.sh\"\n", "\n${APT_FETCH} 120 300 ${APT_OPTS} update ",
			"\n${APT_FETCH} 150 600 ${APT_OPTS} install --yes --download-only ", "grep -E '^(Fetched |apt-fetch: )' /tmp/apt-fetch.log",
		},
	} {
		body := readFile(t, file)
		for _, want := range wants {
			if strings.Count(body, want) != 1 {
				t.Errorf("%s holds %q %d times, want once", file, want, strings.Count(body, want))
			}
		}
	}
}
