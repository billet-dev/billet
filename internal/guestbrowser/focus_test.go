package guestbrowser

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// WHAT THE PAGE SAYS OF ITS FIELD IS HELD TO THE VOCABULARIES, and anything else is
// reported empty.
func TestTheFocusedFieldIsHeldToItsVocabularies(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		payload string
		want    Focus
	}{
		"a password field": {`{"tag":"input","type":"password","inputmode":"","autocomplete":"current-password"}`,
			Focus{Tag: "input", Type: "password", Autocomplete: "current-password"}},
		"a one-time code": {`{"tag":"INPUT","type":"Text","inputmode":"Numeric","autocomplete":"one-time-code"}`,
			Focus{Tag: "input", Type: "text", InputMode: "numeric", Autocomplete: "one-time-code"}},
		"a section the page named": {`{"tag":"input","type":"email","autocomplete":"section-<b>x</b> shipping email email"}`,
			Focus{Tag: "input", Type: "email", Autocomplete: "shipping email"}},
		"an unknown type is text": {`{"tag":"input","type":"<script>","inputmode":"x"}`,
			Focus{Tag: "input", Type: "text"}},
		"where it is": {`{"tag":"input","type":"text","boxes":[[1,-2,30,40],[5,6,7,8]]}`,
			Focus{Tag: "input", Type: "text", Boxes: "[[1,-2,30,40],[5,6,7,8]]"}},
		"rectangles that are none, and one too many": {
			`{"tag":"input","type":"text","boxes":[[1,2,0,4],[1,2,3],[1,2,3,1e300],[1,2,3,4],[5,6,7,8]]}`,
			Focus{Tag: "input", Type: "text", Boxes: "[[1,2,3,4]]"}},
		"rectangles of another shape": {`{"tag":"input","type":"text","boxes":"<x>"}`, Focus{Tag: "input", Type: "text"}},
		"a textarea":                  {`{"tag":"textarea","type":"password"}`, Focus{Tag: "textarea"}},
		"an editable region":          {`{"tag":"contenteditable","inputmode":"email"}`, Focus{Tag: "contenteditable", InputMode: "email"}},
		"nothing focused":             {`{}`, Focus{}},
		"a tag there is not":          {`{"tag":"select","type":"text"}`, Focus{}},
		"not JSON":                    {`password`, Focus{}},
		"past the bound": {`{"tag":"input","type":"text","autocomplete":"` + strings.Repeat("email ", maxFocusPayload) + `"}`,
			Focus{}},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := parseFocus(c.payload); got != c.want {
				t.Errorf("parseFocus = %+v, want %+v", got, c.want)
			}
		})
	}
}

// THE REPORTER READS ATTRIBUTES, NEVER A VALUE.
func TestTheFocusReporterReadsAttributesAlone(t *testing.T) {
	t.Parallel()

	if strings.Contains(focusExpression, ".value") || strings.Contains(focusExpression, "innerText") ||
		strings.Contains(focusExpression, "textContent") {
		t.Error("the focus reporter reads what a field holds")
	}
}

// A PRESS IS LOST only when its page lost focus and did not see it (#2452): neither alone is, nor one
// in a frame, nor one just sent, nor one sent to a document since gone.
func TestAPressIsLostOnlyOnBothSigns(t *testing.T) {
	t.Parallel()

	type look struct {
		sent    bool
		world   int64
		payload string
		after   time.Duration
		lost    bool
	}

	const here, away = `{"seen":0,"away":false}`, `{"seen":0,"away":true}`

	for name, looks := range map[string][]look{
		"both signs":            {{false, 1, away, 0, false}, {true, 1, away, unheardAfter, true}},
		"focus back since":      {{false, 1, away, 0, false}, {true, 1, here, unheardAfter, true}},
		"just sent":             {{false, 1, away, 0, false}, {true, 1, away, unheardAfter - 1, false}},
		"focus kept":            {{false, 1, here, 0, false}, {true, 1, here, unheardAfter, false}},
		"no press":              {{false, 1, away, 0, false}, {false, 1, away, unheardAfter, false}},
		"seen":                  {{false, 1, away, 0, false}, {true, 1, `{"seen":1,"last":1000001,"away":true}`, unheardAfter, false}},
		"in a frame":            {{false, 1, away, 0, false}, {true, 1, `{"seen":0,"away":true,"framed":true}`, unheardAfter, false}},
		"no count":              {{false, 1, away, 0, false}, {true, 1, `{"away":true}`, unheardAfter, false}},
		"another document":      {{false, 1, away, 0, false}, {true, 2, away, unheardAfter, false}},
		"nothing readable":      {{false, 1, away, 0, false}, {true, 1, `x`, unheardAfter, false}},
		"reaching it once more": {{false, 1, away, 0, false}, {true, 1, away, unheardAfter, true}, {false, 1, `{"seen":1,"last":1001001,"away":true}`, 0, false}},
	} {
		var p presses

		now := time.Unix(1000, 0)

		for i, l := range looks {
			if l.sent {
				now = now.Add(time.Millisecond)
				p.send(now)
			}

			now = now.Add(l.after)

			if got := p.look(l.world, l.payload, now, now); got != l.lost {
				t.Errorf("%s: look %d says lost %v, want %v", name, i, got, l.lost)
			}
		}
	}
}

// A PRESS SEEN covers what was sent by then and nothing after it, however late its reading is
// answered, the oldest of those left is what says they are lost, and one never written is none.
func TestAPressSeenCoversNoLaterOne(t *testing.T) {
	t.Parallel()

	start := time.UnixMilli(1_000_000)
	at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
	seen := func(n, last int) string {
		return fmt.Sprintf(`{"seen":%d,"last":%d,"away":true}`, n, at(last).UnixMilli())
	}

	var p presses

	p.look(1, seen(0, 0), at(0), at(0))
	p.send(at(100))
	p.send(at(200))
	p.send(at(900))

	// The first was seen at 105, and the reading that says so is answered after all three.
	if p.look(1, seen(2, 105), at(110), at(950)) {
		t.Error("a press just sent is lost")
	}

	// ASKED A MOMENT TOO SOON and answered late, it says nothing yet.
	if p.look(1, seen(2, 105), at(1199), at(3000)) {
		t.Error("a press is lost on a reading asked for before its time")
	}

	if !p.look(1, seen(2, 105), at(1200), at(1201)) {
		t.Error("the second press was hidden by the first, or by the third")
	}

	p.look(1, seen(4, 1290), at(1300), at(1301))
	p.send(at(1290))

	if p.look(1, seen(4, 1290), at(6000), at(6001)) {
		t.Error("a press seen before it was noted is lost")
	}

	p.send(at(6100))
	p.unsend(at(6100))

	if p.look(1, seen(4, 1290), at(9000), at(9001)) {
		t.Error("a press never written is lost")
	}
}
