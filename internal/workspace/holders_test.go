package workspace

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func someHolders(n int) []Holder {
	out := make([]Holder, n)
	for i := range out {
		out[i] = Holder{PID: 100 + i, User: "runner", Command: "vim " + string(rune('a'+i)), Path: "/home/runner/notes.txt"}
	}

	return out
}

// HOLDERS ARE THE GUEST'S WORDS, HELD TO THE BOUNDS ITS SERVICE ANSWERS WITHIN (#514): each refused
// by its own clause, and what Encode writes DecodeHolders reads back the same, strictly.
func TestHoldersAreHeldToTheGuestsBounds(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		h  Holders
		ok bool
	}{
		"none":                            {Holders{}, true},
		"one":                             {Holders{Named: someHolders(1)}, true},
		"all named and more counted":      {Holders{Named: someHolders(MaxHolders), More: 3}, true},
		"too many named":                  {Holders{Named: someHolders(MaxHolders + 1)}, false},
		"more counted with fewer named":   {Holders{Named: someHolders(2), More: 1}, false},
		"a negative count":                {Holders{More: -1}, false},
		"a count past its bound":          {Holders{Named: someHolders(MaxHolders), More: MaxHoldersMore + 1}, false},
		"a pid that is none":              {Holders{Named: []Holder{{PID: 0, User: "u", Command: "c", Path: "/p"}}}, false},
		"a pid past Linux's":              {Holders{Named: []Holder{{PID: maxHolderPID + 1, User: "u", Command: "c", Path: "/p"}}}, false},
		"an empty user":                   {Holders{Named: []Holder{{PID: 1, Command: "c", Path: "/p"}}}, false},
		"a control character":             {Holders{Named: []Holder{{PID: 1, User: "u", Command: "c\x1b[2J", Path: "/p"}}}, false},
		"a name past its bound":           {Holders{Named: []Holder{{PID: 1, User: "u", Command: "c", Path: strings.Repeat("p", MaxHolderName+1)}}}, false},
		"a name of invalid UTF-8":         {Holders{Named: []Holder{{PID: 1, User: "u\xff", Command: "c", Path: "/p"}}}, false},
		"a name at its bound":             {Holders{Named: []Holder{{PID: 1, User: "u", Command: "c", Path: strings.Repeat("p", MaxHolderName)}}}, true},
		"a C1 control character in UTF-8": {Holders{Named: []Holder{{PID: 1, User: "u", Command: "c\u0085", Path: "/p"}}}, false},
		"a DEL":                           {Holders{Named: []Holder{{PID: 1, User: "u", Command: "c\x7f", Path: "/p"}}}, false},
		"the largest pid":                 {Holders{Named: []Holder{{PID: maxHolderPID, User: "u", Command: "c", Path: "/p"}}}, true},
		"the most counted":                {Holders{Named: someHolders(MaxHolders), More: MaxHoldersMore}, true},
	} {
		err := c.h.Check()
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, ErrHolders)) {
			t.Errorf("%s: Check = %v, want ok %t", name, err, c.ok)

			continue
		}

		if !c.ok {
			if _, err := c.h.Encode(); !errors.Is(err, ErrHolders) {
				t.Errorf("%s: Encode = %v, want refused", name, err)
			}

			continue
		}

		raw, err := c.h.Encode()
		if err != nil {
			t.Errorf("%s: Encode = %v", name, err)

			continue
		}

		if c.h.Empty() != (raw == "") {
			t.Errorf("%s: Encode = %q, want it empty only for none", name, raw)
		}

		back, err := DecodeHolders(raw)
		if err != nil || back.Count() != c.h.Count() || !slices.Equal(back.Named, c.h.Named) {
			t.Errorf("%s: DecodeHolders(%q) = %+v, %v; want %+v", name, raw, back, err, c.h)
		}
	}

	for _, raw := range []string{`{"named":[],"more":0,"extra":1}`, `{"more":1}`, `{}{}`, `[]`, `not json`} {
		if _, err := DecodeHolders(raw); !errors.Is(err, ErrHolders) {
			t.Errorf("DecodeHolders(%q) = %v, want refused", raw, err)
		}
	}
}
