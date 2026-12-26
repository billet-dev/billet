package hostmem

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAvailable(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		body string
		want int64
		ok   bool
	}{
		"the kernel's own":     {body: "MemTotal:  1879560 kB\nMemFree:  70000 kB\nMemAvailable:  1327104 kB\n", want: 1327104 << 10, ok: true},
		"no such line":         {body: "MemTotal:  1879560 kB\n"},
		"another unit":         {body: "MemAvailable:  12 MB\n"},
		"not a number":         {body: "MemAvailable:  lots kB\n"},
		"a negative one":       {body: "MemAvailable:  -1 kB\n"},
		"more than can be had": {body: "MemAvailable:  9007199254740992 kB\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "meminfo")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}

			if got, ok := Available(path); got != tc.want || ok != tc.ok {
				t.Errorf("Available = %d, %v, want %d, %v", got, ok, tc.want, tc.ok)
			}
		})
	}

	if got, ok := Available(filepath.Join(t.TempDir(), "absent")); ok || got != 0 {
		t.Errorf("an absent file answered %d, %v", got, ok)
	}
}
