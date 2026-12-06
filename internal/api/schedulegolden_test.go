package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/schedule"
)

// A SCHEDULE WHOSE NEXT RUN'S GOLDEN IS TOO OLD SAYS SO IN ITS LIST AND ITS VIEW (#1321), as its
// backend says it, and one whose golden is not says nothing.
func TestAScheduleSaysItsGoldenIsTooOld(t *testing.T) {
	t.Parallel()

	for _, tooOld := range []bool{true, false} {
		f := newFakeSchedules()
		f.goldenTooOld = tooOld
		a := schedulesAPI(t, f)
		g := person(t, "")

		want := map[bool]string{true: schedule.GoldenTooOldNote}[tooOld]

		code, body := send(t, a, g, http.MethodGet, "/api/v1/schedules", "/api/v1/schedules", "")

		var list api.ScheduleList
		if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Schedules) != 1 ||
			list.Schedules[0].GoldenNote != want {
			t.Fatalf("too old %t: the list answered %d %s, want the note %q", tooOld, code, body, want)
		}

		code, body = send(t, a, g, http.MethodGet, "/api/v1/schedules/{id}", "/api/v1/schedules/"+list.Schedules[0].ID,
			"")

		var one api.ScheduleResponse
		if err := json.Unmarshal(body, &one); err != nil || code != http.StatusOK || one.GoldenNote != want {
			t.Errorf("too old %t: the view answered %d %s, want the note %q", tooOld, code, body, want)
		}
	}
}
