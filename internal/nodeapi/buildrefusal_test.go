package nodeapi

import (
	"fmt"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A BUILD'S DENY LIST IS ONE ITS NODE CAN REFUSE (#1454): masked IPv4 networks, each spelled as
// its node reads it, none twice, at most the configuration's bound; anything else is refused
// without quoting it.
func TestABuildsDenyListIsHeldToWhatItsNodeRefuses(t *testing.T) {
	t.Parallel()

	ok := agApplication(t)
	ok.Deny = []string{"198.51.100.0/24", "203.0.113.7/32"}

	if err := ok.Check(); err != nil {
		t.Fatalf("a build denying two networks = %v", err)
	}

	many := make([]string, config.MaxEgressDeny+1)
	for i := range many {
		many[i] = fmt.Sprintf("10.%d.0.0/16", i)
	}

	for name, deny := range map[string][]string{
		"unmasked":  {"198.51.100.7/24"},
		"ipv6":      {"2001:db8::/32"},
		"twice":     {"198.51.100.0/24", "198.51.100.0/24"},
		"no prefix": {"198.51.100.0"},
		"spelled":   {"198.051.100.0/24"},
		"too many":  many,
	} {
		bad := agApplication(t)
		bad.Deny = deny

		err := bad.Check()
		if err == nil {
			t.Errorf("%s: a build's deny list %v passed", name, deny)

			continue
		}

		if name != "too many" && strings.Contains(err.Error(), deny[0]) {
			t.Errorf("%s: the refusal quotes the entry: %v", name, err)
		}
	}
}
