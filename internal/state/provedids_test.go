package state

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// provedCase is the one spelling of a job's proved repository ids in a query (#519), alloc's provedIDs
// rule: the ids read from the record of the run the job names now, its positive github_run_id, each
// id positive, else zero. Each proved column is this CASE with its id, under h, the job's row.
func provedCase(column string) string {
	return "CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 " +
		"AND h.owner_id > 0 THEN h." + column + " ELSE 0 END AS BIGINT) AS proved_" + column
}

// provedColumn is a proved column named in a query, with whatever precedes it back to its CAST.
var provedColumn = regexp.MustCompile(`(?s)CAST\(CASE WHEN[^;]*?END AS BIGINT\) AS proved_(repository_id|owner_id)\b`)

// A JOB'S PROVED IDS ARE SPELLED ONE WAY IN EVERY QUERY (#519): a query a reader is admitted by states
// provedIDs' rule word for word, so no query admits by a weaker one; and a proved column named any other
// way fails here.
func TestEveryQuerySpellsAJobsProvedIDsOneWay(t *testing.T) {
	found := 0
	for _, path := range queryFiles(t) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(string(raw)), " ")
		named := strings.Count(text, "AS proved_repository_id") + strings.Count(text, "AS proved_owner_id")
		spelled := 0
		for _, m := range provedColumn.FindAllStringSubmatch(text, -1) {
			// THE SHORTEST CAST BEFORE THE NAME, so a CASE of the line above is not taken for it.
			cast := m[0][strings.LastIndex(m[0], "CAST(CASE WHEN"):]
			if cast != provedCase(m[1]) {
				t.Errorf("%s spells proved_%s as %q; want %q", path, m[1], cast, provedCase(m[1]))
			}
			spelled++
		}
		if spelled != named {
			t.Errorf("%s names %d proved columns and spells %d by a CASE", path, named, spelled)
		}
		found += named
	}
	if found < 16 {
		t.Errorf("found %d proved columns across the queries; want the list's, the run's, the counts' and the facts'", found)
	}
}
