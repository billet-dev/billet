package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// appGateStubs are npm, npx and node as app.sh calls them, each writing what FAKE_BUILD holds
// where the real one writes it: npm run api the API's types, npx expo export the export, and
// node scripts/bundled.mjs the notices; node --version answers the fixture's pin.
func appGateStubs() map[string]string {
	return map[string]string{
		"bin/npm": "#!/bin/sh\n[ \"$1 $2 $3\" = 'run --silent api' ] && mkdir -p src/api && " +
			"cp \"$FAKE_BUILD/schema.ts\" src/api/schema.ts\nexit 0\n",
		"bin/npx": "#!/bin/sh\nout=\nwhile [ \"$#\" -gt 0 ]; do [ \"$1\" = --output-dir ] && out=$2; shift; done\n" +
			"mkdir -p \"$out\" && cp -R \"$FAKE_BUILD/dist/.\" \"$out/\"\n",
		"bin/node": "#!/bin/sh\ncase \"$1\" in --version) echo v99.0.0 ;; scripts/bundled.mjs) " +
			"cp \"$FAKE_BUILD/bundled.json\" \"$3\" ;; esac\n",
	}
}

// THE APP'S GATE HOLDS THE BUILD TO WHAT THE CHANGE HOLDS, NEVER TO GIT'S INDEX (#1649): in the
// pre-merge gate's own repository the index is the change's base, so a change that writes the
// API's types again, as it must, passes; a damaged output the build writes over, whatever the
// index says, fails; and a file the build writes that the change does not hold fails.
func TestTheAppsGateHoldsTheBuildToWhatTheChangeHolds(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		tree, build map[string]string
		pass        bool
		says        string
	}{
		"a change that wrote the types again": {
			tree:  map[string]string{"app/src/api/schema.ts": "new\n"},
			build: map[string]string{"schema.ts": "new\n"},
			pass:  true,
		},
		"a damaged output the build writes over": {
			tree:  map[string]string{"app/src/api/schema.ts": "damaged\n"},
			build: map[string]string{"schema.ts": "old\n"},
		},
		"a file the build writes that the change does not hold": {
			build: map[string]string{"dist/extra.js": "x\n"},
		},
		"the types not written again": {
			build: map[string]string{"schema.ts": "new\n"},
		},
		"an output the build stops writing": {
			build: map[string]string{"dist/index.html": ""},
		},
		// THE SAME BYTES ON BOTH SIDES, so only the ignore rules can refuse it: a file the commit
		// would leave out, and so the binary.
		"a written file git ignores": {
			tree:  map[string]string{"app/.gitignore": "*.lock\n", "app/dist/x.lock": "l\n"},
			build: map[string]string{"dist/x.lock": "l\n"},
			says:  "!! app/dist/x.lock",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := gateFixture(t, []string{"app.sh"}, true, appGateStubs())
			fakeNodePin(t, root)

			for rel, body := range map[string]string{"app/package.json": "{}\n", "app/src/api/schema.ts": "old\n",
				"app/dist/index.html": "old\n", "app/bundled.json": "old\n"} {
				hookWrite(t, root, rel, body)
			}

			hookGit(t, root, "init", "-q", "-b", "main")
			hookGit(t, root, "config", "user.email", "test@example.com")
			hookGit(t, root, "config", "user.name", "test")
			hookGit(t, root, "config", "commit.gpgsign", "false")
			hookGit(t, root, "add", ".")
			hookGit(t, root, "commit", "-q", "-m", "base")

			// THE CHANGE, in the working tree alone: the index stays the base, as premerge.sh's.
			for rel, body := range c.tree {
				hookWrite(t, root, rel, body)
			}

			build := t.TempDir()
			for rel, body := range map[string]string{"schema.ts": "old\n", "dist/index.html": "old\n",
				"bundled.json": "old\n"} {
				hookWrite(t, build, rel, body)
			}

			for rel, body := range c.build {
				if body == "" {
					if err := os.Remove(filepath.Join(build, rel)); err != nil {
						t.Fatal(err)
					}

					continue
				}

				hookWrite(t, build, rel, body)
			}

			out, err := gateCommand(t, root, "scripts/gates/app.sh", "FAKE_BUILD="+build).CombinedOutput()
			exit, exited := errors.AsType[*exec.ExitError](err)

			switch {
			case c.pass && err != nil:
				t.Errorf("app.sh check = %v, want it passed\n%s", err, out)
			case !c.pass && (err == nil || !exited || exit.ExitCode() != 1):
				t.Errorf("app.sh check = %v, want it failed with 1\n%s", err, out)
			case !c.pass && !strings.Contains(string(out), "differs from what the change holds"):
				t.Errorf("app.sh failed without saying what differs:\n%s", out)
			case c.says != "" && !strings.Contains(string(out), c.says):
				t.Errorf("app.sh did not say %q:\n%s", c.says, out)
			}

			// A CHECK CHANGES NOTHING IT HOLDS: what the change held is there after it, passed or
			// failed.
			for rel, body := range map[string]string{"app/src/api/schema.ts": "old\n", "app/dist/index.html": "old\n"} {
				if changed, ok := c.tree[rel]; ok {
					body = changed
				}

				if c.pass {
					continue
				}

				if got, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(got) != body {
					t.Errorf("after a failed check %s holds %q (%v), want the change's %q", rel, got, err, body)
				}
			}
		})
	}
}
