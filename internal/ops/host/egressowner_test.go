package host

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
)

// THE CHECK SAYS WHO OWNS THIS NETWORK NAMESPACE'S EGRESS TABLES, AND WHICH RULES THIS NODE
// HOLDS NO RECORD OF (#1197), changing nothing. It fails, where a tier has a list, when this
// node would not own the tables: another node owns them, another node's running guest still
// holds rules there while nobody does, or either could not be told, which never reads as
// free.
func TestTheCheckSaysWhoOwnsTheEgressTables(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{StateDir: "/var/lib/billet/node"}}
	own := app.EgressStateDir(cfg)
	listed := []config.Tier{{Label: "locked", Network: &config.TierNetwork{Egress: &config.TierEgress{}}}}
	mine := egress.ExclusionState{Held: true, Holder: egress.Holder{PID: 7, StateDir: own}}
	theirs := egress.ExclusionState{Held: true, Holder: egress.Holder{PID: 9, StateDir: "/srv/other/egress"}}
	running := egress.ForeignRule{Key: "billet-0123456789abcdef", Interface: "bt-7", Present: true}

	for name, tc := range map[string]struct {
		owned    egressOwnership
		tiers    []config.Tier
		wantIs   error
		wantErr  bool
		wantSaid []string
	}{
		"this node": {
			owned: egressOwnership{state: mine}, tiers: listed,
			wantSaid: []string{"this node owns this network namespace's egress tables", "pid 7"},
		},
		"nobody": {
			tiers:    listed,
			wantSaid: []string{"no node owns this network namespace's egress tables now"},
		},
		"another node, with a list": {
			owned: egressOwnership{state: theirs}, tiers: listed, wantErr: true, wantIs: egress.ErrExclusionHeld,
			wantSaid: []string{"another node owns", "pid 9", "/srv/other/egress"},
		},
		"another node, no list": {
			owned:    egressOwnership{state: theirs},
			wantSaid: []string{"another node owns"},
		},
		"could not tell, with a list": {
			owned: egressOwnership{stateErr: errors.New("permission denied")}, tiers: listed, wantErr: true,
			wantSaid: []string{"could not be told", "permission denied"},
		},
		"another's guest running while nobody owns them": {
			owned: egressOwnership{foreign: []egress.ForeignRule{running}}, tiers: listed, wantErr: true,
			wantIs:   egress.ErrTablesInUse,
			wantSaid: []string{"bt-7 carries the rules of billet-0123456789abcdef", own, "a device holds it"},
		},
		"another's guest running while nobody owns them, this node last": {
			owned: egressOwnership{state: egress.ExclusionState{Last: egress.Holder{PID: 7, StateDir: own}},
				foreign: []egress.ForeignRule{running}}, tiers: listed,
			wantSaid: []string{"this one owned them last", "a launch given that name is refused while it runs"},
		},
		"the last owner's guest still a device after a flush": {
			owned: egressOwnership{state: egress.ExclusionState{Last: egress.Holder{PID: 9, StateDir: "/srv/other/egress"}},
				lastGuests: []egress.ForeignRule{running}}, tiers: listed, wantErr: true, wantIs: egress.ErrTablesInUse,
			wantSaid: []string{"bt-7 is still a device of billet-0123456789abcdef", "/srv/other/egress"},
		},
		"the last owner's records that could not be read": {
			owned: egressOwnership{state: egress.ExclusionState{Last: egress.Holder{PID: 9, StateDir: "/srv/other/egress"}},
				lastErr: errors.New("permission denied")}, tiers: listed, wantErr: true,
			wantSaid: []string{"the last owner, /srv/other/egress, holds a record of could not be told"},
		},
		"another's guest running while this node owns them": {
			owned: egressOwnership{state: mine, foreign: []egress.ForeignRule{running}}, tiers: listed,
			wantSaid: []string{"a launch given that name is refused while it runs"},
		},
		"rules on a name no device holds": {
			owned: egressOwnership{foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef", Interface: "bt-7"}}},
			tiers: listed, wantSaid: []string{"no device holds it", "takes them off"},
		},
		"a device that could not be told, by the owner": {
			owned: egressOwnership{state: mine, foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef",
				Interface: "bt-7", PresentErr: errors.New("netlink: permission denied")}}},
			tiers: listed, wantSaid: []string{"netlink: permission denied"},
		},
		"a device that could not be told, by a node that would take them": {
			owned: egressOwnership{foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef",
				Interface: "bt-7", PresentErr: errors.New("netlink: permission denied")}}},
			tiers: listed, wantErr: true, wantSaid: []string{"netlink: permission denied"},
		},
		"rules that could not be read": {
			owned: egressOwnership{state: mine, foreignErr: errors.New("nft: permission denied")}, tiers: listed,
			wantErr: true, wantSaid: []string{"holds no record of could not be told", "nft: permission denied"},
		},
		// ONE RECORD THAT COULD NOT BE READ IS ITS OWN RULE'S COULD-NOT-TELL (#1297): a node that
		// would take the tables judges it by its device; the owner refuses only its name.
		"a record that could not be read, its device there, by a node that would take them": {
			owned: egressOwnership{foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef", Interface: "bt-7",
				Present: true, RecordErr: errors.New("unexpected end of JSON input")}}},
			tiers: listed, wantErr: true, wantIs: egress.ErrTablesInUse,
			wantSaid: []string{"whose record here could not be read", "unexpected end of JSON input"},
		},
		"a record that could not be read, its device gone, by a node that would take them": {
			owned: egressOwnership{foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef", Interface: "bt-7",
				RecordErr: errors.New("unexpected end of JSON input")}}},
			tiers: listed, wantSaid: []string{"whose record here could not be read"},
		},
		"a record that could not be read, by the owner": {
			owned: egressOwnership{state: mine, foreign: []egress.ForeignRule{{Key: "billet-0123456789abcdef",
				Interface: "bt-7", Present: true, RecordErr: errors.New("unexpected end of JSON input")}}},
			tiers: listed, wantSaid: []string{"a launch given that name is refused"},
		},
		// THE BOUND A NODE'S START APPLIES TO ITS RECORD (#1297).
		"a state directory the record cannot name": {
			owned: egressOwnership{state: mine, recordErr: errors.New("too long to name in the exclusion's record")},
			tiers: listed, wantErr: true, wantSaid: []string{"could not take the egress tables", "too long"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

			c := *cfg
			c.Tiers = tc.tiers

			err := judgeEgressOwner(env, &c, tc.owned)
			if tc.wantErr != (err != nil) {
				t.Fatalf("judgeEgressOwner = %v, want an error: %v", err, tc.wantErr)
			}

			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("the failure %v is not %v", err, tc.wantIs)
			}

			for _, want := range tc.wantSaid {
				if !strings.Contains(out.String(), want) {
					t.Errorf("the check said %q, want %q in it", out.String(), want)
				}
			}
		})
	}
}

// THE CHECK ASKS WHAT IT JUDGES OF THE RIGHT THINGS, AND FAILS BY EVERY ANSWER (#1344): the last
// owner's guests only when nobody holds the tables and the last owner named another state directory
// than this node's; the rules this node holds no record of, of its own state directory; and the
// bound a node's start applies to that directory's record. Where a tier has a list, a host that
// cannot apply one, another's guest still running, and every could-not-tell each fail the check by
// their own error, never read as nothing.
func TestTheCheckAsksTheLastOwnersGuestsAndTheRecordsBound(t *testing.T) {
	t.Parallel()

	rel := &config.Config{Node: &config.NodeConfig{StateDir: "node-state"},
		Tiers: []config.Tier{{Label: "locked", Network: &config.TierNetwork{Egress: &config.TierEgress{}}}}}

	own, err := filepath.Abs(app.EgressStateDir(rel))
	if err != nil {
		t.Fatal(err)
	}

	another := egress.Holder{PID: 9, StateDir: "/srv/other/egress"}
	running := []egress.ForeignRule{{Key: "billet-0123456789abcdef", Interface: "bt-7", Present: true}}
	tooLong, cannot, unread := errors.New("too long"), errors.New("no nftables"), errors.New("permission denied")

	type answers struct {
		checkErr, lookErr, foreignErr, lastErr, recordErr error
		state                                             egress.ExclusionState
		foreign, last                                     []egress.ForeignRule
	}

	for name, tc := range map[string]struct {
		answers
		asked  bool
		wantIs error
	}{
		"another last owner": {answers: answers{state: egress.ExclusionState{Last: another}}, asked: true},
		"this node last, by its absolute path": {
			answers: answers{state: egress.ExclusionState{Last: egress.Holder{PID: 7, StateDir: own}}},
		},
		"a holder now": {
			answers: answers{state: egress.ExclusionState{Held: true, Holder: another, Last: another}},
			wantIs:  egress.ErrExclusionHeld,
		},
		"a record too long to name":        {answers: answers{recordErr: tooLong}, wantIs: tooLong},
		"a host that cannot apply a list":  {answers: answers{checkErr: cannot}, wantIs: cannot},
		"who owns the tables unread":       {answers: answers{lookErr: unread}, wantIs: unread},
		"another's guest running":          {answers: answers{foreign: running}, wantIs: egress.ErrTablesInUse},
		"the rules without records unread": {answers: answers{foreignErr: unread}, wantIs: unread},
		"the last owner's guest running": {
			answers: answers{state: egress.ExclusionState{Last: another}, last: running}, asked: true,
			wantIs: egress.ErrTablesInUse,
		},
		"the last owner's records unread": {
			answers: answers{state: egress.ExclusionState{Last: another}, lastErr: unread}, asked: true, wantIs: unread,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				asked   []egress.Holder
				bound   []string
				foreign []string
				stdout  bytes.Buffer
			)

			err := checkEgressWith(t.Context(), cli.Env{Stdout: &stdout, Stderr: &stdout}, rel, egressReads{
				check: func(context.Context) error { return tc.checkErr },
				look:  func() (egress.ExclusionState, error) { return tc.state, tc.lookErr },
				foreign: func(_ context.Context, dir string) ([]egress.ForeignRule, error) {
					foreign = append(foreign, dir)

					return tc.foreign, tc.foreignErr
				},
				lastGuests: func(h egress.Holder) ([]egress.ForeignRule, error) {
					asked = append(asked, h)

					return tc.last, tc.lastErr
				},
				record: func(dir string) error {
					bound = append(bound, dir)

					return tc.recordErr
				},
			})

			if (len(asked) == 1 && asked[0] == another) != tc.asked || (!tc.asked && len(asked) != 0) {
				t.Errorf("the last owner's guests were asked of %v, want them asked %v", asked, tc.asked)
			}

			if len(bound) != 1 || bound[0] != own {
				t.Errorf("the record's bound was asked of %v, want once of %s", bound, own)
			}

			if len(foreign) != 1 || foreign[0] != app.EgressStateDir(rel) {
				t.Errorf("the rules without records were asked of %v, want once of %s", foreign, app.EgressStateDir(rel))
			}

			if (err != nil) != (tc.wantIs != nil) || (tc.wantIs != nil && !errors.Is(err, tc.wantIs)) {
				t.Errorf("the check = %v, want %v", err, tc.wantIs)
			}
		})
	}
}
