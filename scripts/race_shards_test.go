package scripts_test

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// raceShards runs scripts/race-shards.sh with args in dir and answers its standard
// output, its standard error and whether it succeeded.
func raceShards(t *testing.T, dir string, args ...string) (stdout, stderr string, ok bool) {
	t.Helper()

	script, err := filepath.Abs("race-shards.sh")
	if err != nil {
		t.Fatal(err)
	}

	var out, errs strings.Builder

	cmd := exec.CommandContext(t.Context(), script, args...)
	cmd.Dir = dir
	cmd.Stdout = &out
	cmd.Stderr = &errs
	err = cmd.Run()

	return out.String(), errs.String(), err == nil
}

// EVERY TEST THE LIST SPLITS A PACKAGE BY IS ONE OF THAT PACKAGE'S, and internal/replay,
// which CI races only as shards, is listed: each run asks this of the names itself, but
// only a run of that package, after a quarter of an hour.
func TestEveryRaceShardNamesATestOfItsPackage(t *testing.T) {
	t.Parallel()

	dirs, errs, ok := raceShards(t, "..", "dirs")
	if !ok {
		t.Fatalf("the list could not be read: %s", errs)
	}

	listed := strings.Fields(dirs)
	if !strings.Contains("\n"+dirs, "\ninternal/replay\n") {
		t.Errorf("the list names %q, not internal/replay", listed)
	}

	for _, dir := range listed {
		pattern, errs, ok := raceShards(t, "..", "pattern", dir)
		if !ok {
			t.Errorf("no pattern for %s: %s", dir, errs)

			continue
		}

		files, err := filepath.Glob(filepath.Join("..", filepath.FromSlash(dir), "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}

		var source strings.Builder
		for _, file := range files {
			source.WriteString(readFile(t, file))
		}

		names := strings.Split(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(pattern), "^("), ")$"), "|")
		for _, name := range names {
			if !regexp.MustCompile(`(?m)^func ` + regexp.QuoteMeta(name) + `\(`).MatchString(source.String()) {
				t.Errorf("race-shards.tsv names %s, which %s does not have", name, dir)
			}
		}
	}
}

// A LIST THAT IS NOT WHOLLY READ GIVES NO PATTERN, since an empty or a short one would
// move tests between the shards, or run them all in one, with nothing to say so.
func TestRaceShardsRefusesAListItCannotRead(t *testing.T) {
	t.Parallel()

	const good = "a/b\tTestOne\na/b\tTestTwo\nc\tTestThree\n"

	for name, tt := range map[string]struct {
		list, dir, want, refusal string
	}{
		"two tests of one package": {good, "a/b", "^(TestOne|TestTwo)$\n", ""},
		"one test":                 {"# why\n\n" + good, "c", "^(TestThree)$\n", ""},
		"a package it lacks":       {good, "a", "", "names no test of a\n"},
		"spaces for the tab":       {good + "d TestFour\n", "c", "", "line 4 is not a package directory, a tab and a test"},
		"a pattern for a name":     {good + "d\tTest.*\n", "c", "", "line 4 is not a package directory, a tab and a test"},
		"a name twice":             {good + "c\tTestThree\n", "c", "", "line 4 is named twice"},
		"comments alone":           {"# nothing\n", "c", "", "the list names no test"},
		"no list":                  {"", "c", "", "could not be read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if tt.list != "" {
				hookWrite(t, dir, "scripts/race-shards.tsv", tt.list)
			}

			out, errs, ok := raceShards(t, dir, "pattern", tt.dir)
			if ok != (tt.refusal == "") || out != tt.want || !strings.Contains(errs, tt.refusal) {
				t.Errorf("pattern %s answered %q (ok %v) and said %q; want %q and a refusal of %q",
					tt.dir, out, ok, errs, tt.want, tt.refusal)
			}
		})
	}
}
