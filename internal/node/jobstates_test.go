package node

import (
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/provider"
)

// stateOf is what r knows of lease id, as testdata/jobstates.md names it.
func stateOf(r *Runner, id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()

	switch c, rec := r.custody[id], r.unlisted.records[id]; {
	case r.launching[id] != nil:
		return "Starting"
	// WITH NO RECORD BESIDE IT, which would hold a drain for a machine that is over.
	case r.unlisted.stopped[id] && rec == nil:
		return "Over"
	case c != nil && c.discard:
		return "Ending"
	case c != nil:
		return "Held"
	case r.runsLocked(id):
		return "Running"
	case rec == nil:
		return "None"
	case rec.state == recordGone:
		return "Gone"
	case rec.state == recordHere:
		return "Unheld"
	case errors.Is(rec.why, provider.ErrMayRun):
		return "May run"
	default:
		return "Missing"
	}
}

func (r *Runner) runsLocked(id string) bool {
	for _, inst := range r.running {
		if inst.Name == provider.InstanceName(id) {
			return true
		}
	}

	return false
}

// moves is the table: by event, and by the state a job is in, the states it may go to.
type moves map[string]map[string][]string

// always are the events that move a job whenever its cell names a state: no answer of theirs comes too late.
var always = map[string]bool{"a new round": true, "stop confirmed": true}

// allow says whether a job may go from one state to another on what its node was told, in that order. Any event but
// those of always may also move it nowhere.
func (m moves) allow(from, to string, given []string) bool {
	reached := map[string]bool{from: true}

	for _, event := range given {
		next := make(map[string]bool)

		for state := range reached {
			if m[event] == nil {
				return false
			}

			for _, to := range m[event][state] {
				next[to] = true
			}

			if len(m[event][state]) == 0 || !always[event] {
				next[state] = true
			}
		}

		reached = next
	}

	return reached[to]
}

var readMoves = sync.OnceValues(func() (moves, error) {
	raw, err := os.ReadFile("testdata/jobstates.md")
	if err != nil {
		return nil, err
	}

	return parseMoves(string(raw))
})

func jobMoves(t *testing.T) moves {
	t.Helper()

	m, err := readMoves()
	if err != nil {
		t.Fatal(err)
	}

	return m
}

func parseMoves(doc string) (moves, error) {
	_, table, found := strings.Cut(doc, "\n## The moves\n")
	if !found {
		return nil, errors.New("no table of moves")
	}

	var states []string

	m := make(moves)

	for line := range strings.Lines(table) {
		if !strings.HasPrefix(line, "|") || strings.HasPrefix(line, "|---") {
			continue
		}

		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}

		if states == nil {
			states = cells[1:]

			continue
		}

		if len(cells) != len(states)+1 || m[cells[0]] != nil {
			return nil, errors.New("a row that is short, long or there twice: " + cells[0])
		}

		row := make(map[string][]string)

		for i, cell := range cells[1:] {
			if cell == "=" {
				continue
			}

			for next := range strings.SplitSeq(cell, ", ") {
				if !slices.Contains(states, next) {
					return nil, errors.New("no state " + next)
				}

				row[states[i]] = append(row[states[i]], next)
			}
		}

		m[cells[0]] = row
	}

	return m, nil
}

// A MOVE THE TABLE LEAVES OUT IS REFUSED, and so is any on nothing the node was told.
func TestTheTableOfMovesRefusesOthers(t *testing.T) {
	t.Parallel()

	m := jobMoves(t)

	for _, tc := range []struct {
		from, to string
		given    []string
		want     bool
	}{
		{"Missing", "Gone", []string{"not there"}, true},
		{"Missing", "Held", []string{"shown by a list", "taken up"}, true},
		{"Missing", "Missing", []string{"not there", "a new round"}, true},
		{"Missing", "Gone", []string{"not there", "a new round"}, false},
		{"Gone", "Gone", []string{"a new round"}, false},
		{"Missing", "Gone", nil, false},
		{"Missing", "Gone", []string{"not there, too late"}, false},
		{"May run", "None", []string{"its lease is over"}, false},
		{"May run", "Missing", []string{"no answer"}, false},
		{"Over", "Missing", []string{"a new round", "no answer"}, false},
		{"Ending", "Held", []string{"a new round", "shown by a list", "taken up"}, false},
	} {
		for _, event := range tc.given {
			if m[event] == nil {
				t.Errorf("the table has no event %q", event)
			}
		}

		if got := m.allow(tc.from, tc.to, tc.given); got != tc.want {
			t.Errorf("from %s to %s on %v: allowed %v, want %v", tc.from, tc.to, tc.given, got, tc.want)
		}
	}
}
