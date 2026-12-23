// Package hostmem reads how much memory this host can still give: the kernel's
// MemAvailable, for the node's memory guard and the ledger's read-ahead. A leaf:
// the standard library only.
package hostmem

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

// MeminfoPath is the kernel's memory accounting.
const MeminfoPath = "/proc/meminfo"

// Available is MemAvailable in the meminfo file at path, in bytes: what can be
// given without swapping, the page cache that can be dropped included. False
// where it cannot be told, which every host but Linux answers.
func Available(path string) (int64, bool) {
	file, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer func() { _ = file.Close() }()

	lines := bufio.NewScanner(file)
	for lines.Scan() {
		rest, found := strings.CutPrefix(lines.Text(), "MemAvailable:")
		if !found {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, false
		}
		kib, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || kib < 0 || kib > (1<<53)/1024 {
			return 0, false
		}

		return kib * 1024, true
	}

	return 0, false
}
