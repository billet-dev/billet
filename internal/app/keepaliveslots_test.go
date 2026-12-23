package app

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// KEEP-ALIVES SHARE A WAKE ONLY WHERE A HOST STOPS WHEN IDLE (#2256), and on both sides that choose a
// slot: the edge's requests its first, the controller every one after.
func TestKeepAliveSlotsAreSharedWhereTheHostStops(t *testing.T) {
	for name, tc := range map[string]struct {
		server *config.ServerConfig
		want   int
	}{
		"no server":         {nil, 0},
		"never stops":       {&config.ServerConfig{}, 0},
		"judged, not stops": {&config.ServerConfig{IdleStop: &config.IdleStopConfig{}}, 0},
		"stops":             {&config.ServerConfig{IdleStop: &config.IdleStopConfig{Wake: &config.IdleStopWakeConfig{}}}, 1},
	} {
		if got := len(keepAliveSlots(&config.Config{Server: tc.server})); got != tc.want {
			t.Errorf("%s: %d options, want %d", name, got, tc.want)
		}
	}

	for file, fn := range map[string]string{"edge.go": "func edgeOptions(", "browsers.go": "func newBrowserController("} {
		if !strings.Contains(bodyOfFunc(t, file, fn), "keepAliveSlots(cfg)") {
			t.Errorf("%s's %s does not share keep-alive slots", file, fn)
		}
	}
}
