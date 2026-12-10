package scripts_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// preludeRoom is the prelude's room function, cut from the script as it ships.
func preludeRoom(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "ansible_collections", "junioryono", "billet", "examples",
		"pool-host-prelude", "prelude.sh"))
	if err != nil {
		t.Fatal(err)
	}

	script := string(raw)

	start := strings.Index(script, "room() {")
	if start < 0 {
		t.Fatal("the prelude defines no room function")
	}

	end := strings.Index(script[start:], "\n}\n")
	if end < 0 {
		t.Fatal("the prelude's room function does not end")
	}

	return script[start : start+end+3]
}

// THE PARTS AN EARLIER PULL KEPT ARE ROOM (#1866): the prelude's room check counts them beside the
// staging disk's free space, since the pull takes or removes them, so a pull that gave up never
// stops the next from starting on a disk it fitted; and without them it judges the free space
// alone, as before.
func TestThePreludesRoomCountsThePartsAPullKept(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("this test runs the prelude's room function, which needs bash on PATH")
	}

	room := preludeRoom(t)

	for name, c := range map[string]struct {
		avail, kept int
		parts, ok   bool
	}{
		"room enough alone":           {avail: 120},
		"too little, no parts":        {avail: 90},
		"too little, parts kept":      {avail: 90, kept: 14, parts: true, ok: true},
		"too little even with parts":  {avail: 70, kept: 14, parts: true},
		"room enough, parts kept too": {avail: 120, kept: 14, parts: true, ok: true},
	} {
		t.Run(name, func(t *testing.T) {
			stage := t.TempDir()
			fake := t.TempDir()

			if c.parts {
				if err := os.Mkdir(filepath.Join(stage, "parts"), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			// df and du answer as GNU's do, in 10^9-byte blocks.
			for tool, body := range map[string]string{
				"df": fmt.Sprintf("#!/bin/sh\nprintf '  Avail\\n %s\\n'\n", fmt.Sprint(c.avail)),
				"du": fmt.Sprintf("#!/bin/sh\nprintf '%d\\t%%s\\n' \"$4\"\n", c.kept),
			} {
				if err := forkSafeWriteFile(filepath.Join(fake, tool), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			want := c.ok || (!c.parts && c.avail >= 100)

			cmd := exec.CommandContext(t.Context(), bash, "-c", "set -Eeuo pipefail\n"+room+"\nroom")
			cmd.Env = append(os.Environ(), "PATH="+fake+":"+os.Getenv("PATH"), "stage_dir="+stage, "need=100")

			out, err := cmd.CombinedOutput()
			if (err == nil) != want {
				t.Errorf("room answered %v (%s), want ok %t", err, out, want)
			}
		})
	}
}
