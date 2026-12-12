package guesthold

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

// A PROVED FORK SAYS, AT ITS HOLD, HOW LONG EACH PART OF ITS SLOW STEPS TOOK (#1986), as the barrier
// timed them, in order; asking leaves it held. Before its proof it says none.
func TestAProvedForkSaysHowLongItsBarriersPartsTook(t *testing.T) {
	t.Parallel()

	want := []PartTime{{Step: "identity", Name: "ssh-keys", Took: 481 * time.Millisecond},
		{Step: "restart", Name: "systemd-reexec", Took: 40 * time.Millisecond},
		{Step: "restart", Name: "dbus.service", Took: 120 * time.Millisecond}}

	fork, _, _ := aFork(anIdentity)
	fork.Parts = func() []PartTime { return want }

	node, released := answer(t, fork)

	if parts, err := AskParts(node); err != nil || len(parts) != 0 {
		t.Fatalf("an unproved fork's parts = %v, %v, want none", parts, err)
	}

	_ = node.Close()

	if <-released {
		t.Fatal("asking the parts released the guest")
	}

	node, _ = answer(t, fork)

	if _, err := ProveUnique(node, time.Now); err != nil {
		t.Fatalf("ProveUnique: %v", err)
	}

	_ = node.Close()

	node, released = answer(t, fork)

	parts, err := AskParts(node)
	if err != nil {
		t.Fatalf("AskParts: %v", err)
	}

	if !slices.Equal(parts, want) {
		t.Fatalf("the parts = %v, want %v", parts, want)
	}

	_ = node.Close()

	if <-released {
		t.Fatal("asking the parts released the guest")
	}
}

// A FORK SAYS ONLY THE PARTS IT MAY NAME: a part of no step of the set, or a name past the grammar, is
// left out, and no more than MaxParts are said, each bounded.
func TestAForksAnswerNamesOnlyPartsItMay(t *testing.T) {
	t.Parallel()

	many := []PartTime{{Step: "sideways", Name: "dbus.service", Took: time.Second},
		{Step: "restart", Name: "a name\nwith a line", Took: time.Second},
		{Step: "restart", Name: "cron.service", Took: time.Hour},
		{Step: "restart", Name: "dbus.service", Took: -time.Second}}
	for i := range MaxParts + 5 {
		many = append(many, PartTime{Step: "restart", Name: fmt.Sprintf("u%d.service", i), Took: time.Millisecond})
	}

	fork, _, _ := aFork(anIdentity)
	fork.Parts = func() []PartTime { return many }

	node, _ := answer(t, fork)
	if _, err := ProveUnique(node, time.Now); err != nil {
		t.Fatalf("ProveUnique: %v", err)
	}

	_ = node.Close()

	node, _ = answer(t, fork)
	t.Cleanup(func() { _ = node.Close() })

	parts, err := AskParts(node)
	if err != nil {
		t.Fatalf("AskParts: %v", err)
	}

	if len(parts) != MaxParts || parts[0] != (PartTime{Step: "restart", Name: "cron.service",
		Took: maxStepMillis * time.Millisecond}) || parts[1] != (PartTime{Step: "restart", Name: "dbus.service"}) {
		t.Fatalf("the parts = %v; want %d, the first cron's bounded, then dbus's at none", parts, MaxParts)
	}

	// A PROVED FORK WHOSE HOLD TIMES NO PART answers none.
	bare, _, _ := aFork(anIdentity)

	node, _ = answer(t, bare)
	if _, err := ProveUnique(node, time.Now); err != nil {
		t.Fatalf("ProveUnique: %v", err)
	}

	_ = node.Close()

	node, _ = answer(t, bare)
	t.Cleanup(func() { _ = node.Close() })

	if parts, err := AskParts(node); err != nil || len(parts) != 0 {
		t.Fatalf("a fork timing no part answered %v, %v, want none", parts, err)
	}
}

// AN ANSWER IS READ WHOLE OR NOT AT ALL: an older guest's ended connection is ErrPartsUnanswered,
// could-not-tell; anything not parts of the set, in bounds, as many lines as it counted, is ErrNotHeld.
func TestPartsAreReadWholeOrNotAtAll(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		first  string
		answer []string
		want   error
	}{
		"an older guest":         {first: Held, want: ErrPartsUnanswered},
		"another word":           {first: Held, answer: []string{"steps 0"}, want: ErrNotHeld},
		"no count":               {first: Held, answer: []string{Parts}, want: ErrNotHeld},
		"past the bound":         {first: Held, answer: append([]string{Parts + " 65"}, slices.Repeat([]string{"restart/a.service=1"}, 65)...), want: ErrNotHeld},
		"a bare count":           {first: Held, answer: []string{"0"}, want: ErrNotHeld},
		"an empty name":          {first: Held, answer: []string{Parts + " 1", "restart/=1"}, want: ErrNotHeld},
		"a name past its length": {first: Held, answer: []string{Parts + " 1", "restart/" + strings.Repeat("a", 65) + "=1"}, want: ErrNotHeld},
		"a negative time":        {first: Held, answer: []string{Parts + " 1", "restart/a.service=-1"}, want: ErrNotHeld},
		"a signed time":          {first: Held, answer: []string{Parts + " 1", "restart/a.service=+1"}, want: ErrNotHeld},
		"a leading zero's time":  {first: Held, answer: []string{Parts + " 1", "restart/a.service=01"}, want: ErrNotHeld},
		"a leading zero":         {first: Held, answer: []string{Parts + " 01", "restart/a.service=1"}, want: ErrNotHeld},
		"short":                  {first: Held, answer: []string{Parts + " 2", "restart/a.service=1"}, want: ErrNotHeld},
		"a step of its own":      {first: Held, answer: []string{Parts + " 1", "sideways/a.service=1"}, want: ErrNotHeld},
		"a name past its rule":   {first: Held, answer: []string{Parts + " 1", "restart/a b=1"}, want: ErrNotHeld},
		"no step":                {first: Held, answer: []string{Parts + " 1", "a.service=1"}, want: ErrNotHeld},
		"not a number":           {first: Held, answer: []string{Parts + " 1", "restart/a.service=ten"}, want: ErrNotHeld},
		"past its time":          {first: Held, answer: []string{Parts + " 1", "restart/a.service=600001"}, want: ErrNotHeld},
		"a negative count":       {first: Held, answer: []string{Parts + " -1"}, want: ErrNotHeld},
		"a signed count":         {first: Held, answer: []string{Parts + " +1", "restart/a.service=1"}, want: ErrNotHeld},
		"a line past its bound": {first: Held, answer: []string{Parts + " 1", "restart/" + strings.Repeat("a", 130) + "=1"},
			want: ErrNotHeld},
		"a refusal": {first: Unfit + " " + RefusedServices, want: ErrUnfit},
		"not held":  {first: Released, want: ErrNotHeld},
	} {
		node, guest := net.Pipe()

		go func() {
			defer guest.Close()

			if _, err := io.WriteString(guest, c.first+"\n"); err != nil {
				return
			}

			if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil || len(c.answer) == 0 {
				return
			}

			// A NODE THAT STOPPED READING LEAVES THE REST UNWRITTEN, which is the case under test.
			if _, err := io.WriteString(guest, strings.Join(c.answer, "\n")+"\n"); err != nil {
				return
			}
		}()

		if parts, err := AskParts(node); !errors.Is(err, c.want) || parts != nil {
			t.Errorf("%s: AskParts = %v, %v, want %v", name, parts, err, c.want)
		}

		_ = node.Close()
	}
}
