//go:build linux

package egress

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// A DORMANT TABLE IS WOKEN BY THE BASE SCRIPT, AND ONLY A DORMANT ONE CARRIES FLAGS (#1473), on the
// real kernel. A table set dormant keeps its chains while no hook runs them, and nft 1.0.9 lists the
// flag under a word that is not "dormant" (the table's family, on kernel 7.0, measured 2026-12-05), so
// parseRuleTable reads any flags member at all as one; an awake table lists none, or every table would
// read as could-not-tell. Writing baseScript again, as a repair and a close both do, wakes it.
func TestRealEgressWakesADormantTable(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	if _, ok := enterRealHost(t); !ok {
		return
	}

	dropTables(t)

	tables := []string{bridgeTable, routedTable, natTable}

	load := func(script string) {
		t.Helper()

		cmd := exec.CommandContext(t.Context(), "nft", "-f", "-")
		cmd.Stdin = strings.NewReader(script)

		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("nft -f: %v: %s", err, out)
		}
	}

	load(baseScript())

	for _, table := range tables {
		if parsed, raw := listedTable(t, table); parsed.flagged || strings.Contains(raw, `"flags"`) {
			t.Fatalf("%s is awake and lists flags: %s", table, raw)
		}
	}

	for _, table := range tables {
		load("add table " + table + " { flags dormant; }\n")
	}

	for _, table := range tables {
		parsed, raw := listedTable(t, table)
		if !parsed.flagged || !strings.Contains(raw, `"flags"`) {
			t.Fatalf("%s is dormant and reads as carrying no flags: %s", table, raw)
		}

		t.Logf("%s dormant: %s", table, raw)
	}

	load(baseScript())

	for _, table := range tables {
		parsed, raw := listedTable(t, table)
		if parsed.flagged || strings.Contains(raw, `"flags"`) {
			t.Fatalf("%s is still dormant after the base script was written again: %s", table, raw)
		}

		t.Logf("%s awake: %s", table, raw)
	}
}

// listedTable is table as parseRuleTable reads nft's listing of it, and the listing's table object
// as nft wrote it.
func listedTable(t *testing.T, table string) (ruleTable, string) {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "nft", append([]string{"-j", "list", "table"},
		strings.Fields(table)...)...).Output()
	if err != nil {
		t.Fatalf("nft -j list table %s: %v", table, err)
	}

	parsed, err := parseRuleTable(out)
	if err != nil {
		t.Fatalf("%s: %v", table, err)
	}

	var doc nftDocument
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}

	for _, entry := range doc.Nftables {
		if raw, ok := entry["table"]; ok {
			return parsed, string(raw)
		}
	}

	t.Fatalf("%s lists no table", table)

	return parsed, ""
}
