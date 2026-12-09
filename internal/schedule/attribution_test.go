package schedule

import (
	"strings"
	"testing"
)

// BILLET RECORDS A GRANT ONLY BY A CLIENT IT CAN READ BACK (#1656): named, within its bound, and
// printable ASCII; the zero value is no record.
func TestAnAttributionIsRecordedOnlyWithinItsBounds(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		a  Attribution
		ok bool
	}{
		"billet's command line":  {a: Attribution{Client: "billet-cli", OwnHand: true}, ok: true},
		"a registered client id": {a: Attribution{Client: "billet-client.eyJuIjoiQ2xhdWRlIn0"}, ok: true},
		"at its bound":           {a: Attribution{Client: strings.Repeat("a", MaxAttributionClient)}, ok: true},
		"no record":              {},
		"past its bound":         {a: Attribution{Client: strings.Repeat("a", MaxAttributionClient+1)}},
		"a space":                {a: Attribution{Client: "billet cli"}},
		"a control":              {a: Attribution{Client: "billet\x1b[2Jcli"}},
		"not ASCII":              {a: Attribution{Client: "billet-clï"}},
	} {
		if err := tc.a.Check(); (err == nil) != tc.ok {
			t.Errorf("%s: Check = %v, want ok %t", name, err, tc.ok)
		}

		if got := tc.a.Recorded(); got != (tc.a.Client != "") {
			t.Errorf("%s: Recorded %t", name, got)
		}
	}
}
