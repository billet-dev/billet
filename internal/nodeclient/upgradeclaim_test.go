package nodeclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// claimPlane answers a registration at version and records each claim report.
type claimPlane struct {
	version int
	// question, where set, is what it asks of the next report.
	question string

	mu      sync.Mutex
	reports []nodeapi.UpgradeClaimRequest
	// answers is whether each report's body named the member an answer is carried in.
	answers []bool
}

func (p *claimPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/v1/register":
		if err := json.NewEncoder(w).Encode(nodeapi.RegisterResponse{
			Version: p.version, LeaseTTLSeconds: 60, PollSeconds: 30,
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	case "/v1/nodes/n1/upgrade-claim":
		var (
			report nodeapi.UpgradeClaimRequest
			raw    json.RawMessage
			named  map[string]json.RawMessage
		)

		err := json.NewDecoder(r.Body).Decode(&raw)
		if err = errors.Join(err, json.Unmarshal(raw, &report), json.Unmarshal(raw, &named)); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}
		p.mu.Lock()
		p.reports = append(p.reports, report)
		_, answers := named["answers"]
		p.answers = append(p.answers, answers)
		p.mu.Unlock()

		if p.question != "" {
			if err := json.NewEncoder(w).Encode(nodeapi.UpgradeClaimResponse{Question: p.question}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}

			return
		}

		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
	}
}

func (p *claimPlane) sent() []nodeapi.UpgradeClaimRequest {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]nodeapi.UpgradeClaimRequest(nil), p.reports...)
}

// A CLAIM REPORT GOES ONLY TO A PLANE WITH THE ROUTE (#1256), and before a
// registration it is said to be unregistered, never lost silently.
func TestAnUpgradeClaimGoesOnlyToAPlaneWithTheRoute(t *testing.T) {
	t.Parallel()

	held := nodeapi.UpgradeClaimRequest{State: "held", Kind: "host-upgrade", Step: "rolled_back"}

	for version, want := range map[int]int{nodeapi.VersionUpgradeClaim - 1: 0, nodeapi.VersionUpgradeClaim: 1} {
		plane := &claimPlane{version: version}
		srv := httptest.NewServer(plane)
		t.Cleanup(srv.Close)

		c, err := New(Options{Base: srv.URL, Node: "n1"})
		if err != nil {
			t.Fatalf("new client: %v", err)
		}

		if _, err := c.ReportUpgradeClaim(t.Context(), held); !errors.Is(err, errUnregistered) {
			t.Fatalf("v%d: before registering: %v", version, err)
		}

		if err := c.Register(t.Context(), Registration{}); err != nil {
			t.Fatalf("register: %v", err)
		}

		if _, err := c.ReportUpgradeClaim(t.Context(), held); err != nil {
			t.Fatalf("v%d: ReportUpgradeClaim: %v", version, err)
		}

		if got := plane.sent(); len(got) != want || (want == 1 && got[0] != held) {
			t.Fatalf("v%d: the plane heard %+v, want %d of %+v", version, got, want, held)
		}
	}
}

// scriptedReporter answers each report with the next of its answers, then nil.
type scriptedReporter struct {
	mu      sync.Mutex
	answers []error
	reports []time.Time
}

func (r *scriptedReporter) ReportUpgradeClaim(context.Context, nodeapi.UpgradeClaimRequest) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.reports = append(r.reports, time.Now())

	if len(r.answers) == 0 {
		return "", nil
	}

	err := r.answers[0]
	r.answers = r.answers[1:]

	return "", err
}

func (r *scriptedReporter) times() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]time.Time(nil), r.reports...)
}

// AGAIN SOON ONLY FOR AN ANSWER THAT MAY CHANGE SOON: no answer, or not registered
// yet. A refusal and a superseded process wait the whole interval.
func TestTheLoopReportsAgainSoonOnlyWhenAnAnswerMayChange(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		answer error
		wait   time.Duration
	}{
		{"refused", ErrRefused, 30 * time.Second},
		{"superseded", ErrSuperseded, 30 * time.Second},
		{"not registered", errUnregistered, 5 * time.Second},
		{"no answer", errors.New("connection reset"), 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				plane := &scriptedReporter{answers: []error{tc.answer}}
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})

				go func() {
					defer close(done)

					reportUpgradeClaim(ctx, plane, slog.New(slog.DiscardHandler), LoopOptions{
						UpgradeClaimEvery: 30 * time.Second,
						ReadUpgradeClaim: func() nodeapi.UpgradeClaimRequest {
							return nodeapi.UpgradeClaimRequest{State: "none"}
						},
					})
				}()

				time.Sleep(31 * time.Second)
				synctest.Wait()
				cancel()
				<-done

				got := plane.times()
				if len(got) < 2 || got[1].Sub(got[0]) != tc.wait {
					t.Fatalf("after %v the next report came %v later (%d reports), want %v", tc.answer,
						func() time.Duration {
							if len(got) < 2 {
								return 0
							}

							return got[1].Sub(got[0])
						}(), len(got), tc.wait)
				}
			})
		})
	}
}

// answeringReporter refuses the first reports as unregistered, then takes them.
type answeringReporter struct {
	mu      sync.Mutex
	refuse  int
	reports []time.Time
}

func (r *answeringReporter) ReportUpgradeClaim(context.Context, nodeapi.UpgradeClaimRequest) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.reports = append(r.reports, time.Now())

	if r.refuse > 0 {
		r.refuse--

		return "", errUnregistered
	}

	return "", nil
}

func (r *answeringReporter) times() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]time.Time(nil), r.reports...)
}

// THE LOOP REPORTS AT ONCE, AGAIN EVERY SIXTH OF THE INTERVAL UNTIL A REPORT IS
// TAKEN, AND THEN EVERY INTERVAL, so a registration the plane holds no report for
// gets one soon and a released claim stops refusing within the interval.
func TestTheLoopReportsTheClaimSoonAndThenEveryInterval(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &answeringReporter{refuse: 2}
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})

		go func() {
			defer close(done)

			reportUpgradeClaim(ctx, plane, slog.New(slog.DiscardHandler), LoopOptions{
				UpgradeClaimEvery: 30 * time.Second,
				ReadUpgradeClaim: func() nodeapi.UpgradeClaimRequest {
					return nodeapi.UpgradeClaimRequest{State: "none"}
				},
			})
		}()

		time.Sleep(71 * time.Second)
		synctest.Wait()
		cancel()
		<-done

		var offsets []time.Duration
		for _, at := range plane.times() {
			offsets = append(offsets, at.Sub(start))
		}

		want := []time.Duration{0, 5 * time.Second, 10 * time.Second, 40 * time.Second, 70 * time.Second}
		if len(offsets) != len(want) {
			t.Fatalf("reports at %v, want %v", offsets, want)
		}

		for i := range want {
			if offsets[i] != want[i] {
				t.Fatalf("reports at %v, want %v", offsets, want)
			}
		}
	})
}

// A QUESTION AND ITS ANSWER GO ONLY ON A WIRE THAT CARRIES THEM (#2346): below it the plane, which
// decodes strictly, is sent no answer.
func TestAnAnswerGoesOnlyOnAWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	// AN OLDER PLANE refuses a member it does not know, an empty one too, and answers no body.
	for version, c := range map[int]struct {
		answers, question string
		named             bool
	}{
		nodeapi.VersionClaimQuestion - 1: {}, nodeapi.VersionClaimQuestion: {"earlier", "next", true},
	} {
		want := c
		plane := &claimPlane{version: version, question: want.question}
		srv := httptest.NewServer(plane)
		t.Cleanup(srv.Close)

		c, err := New(Options{Base: srv.URL, Node: "n1"})
		if err != nil {
			t.Fatalf("new client: %v", err)
		}

		if err := c.Register(t.Context(), Registration{}); err != nil {
			t.Fatalf("register: %v", err)
		}

		next, err := c.ReportUpgradeClaim(t.Context(), nodeapi.UpgradeClaimRequest{State: "none", Answers: "earlier"})
		if err != nil || next != want.question {
			t.Fatalf("v%d: ReportUpgradeClaim = %q, %v; want %q", version, next, err, want.question)
		}

		if got := plane.sent(); len(got) != 1 || got[0].Answers != want.answers || plane.answers[0] != want.named {
			t.Errorf("v%d: the plane heard %+v, its answer named %t; want %q, named %t", version, got, plane.answers,
				want.answers, want.named)
		}
	}
}

// askingReporter asks each report the next of its questions, and keeps in order what the loop did.
type askingReporter struct {
	mu        sync.Mutex
	questions []string
	fail      map[int]error
	did       []string
	at        []time.Time
	reads     int
}

// read is a claim no other read answers, by its reason, so a report says which read it carries.
func (r *askingReporter) read() nodeapi.UpgradeClaimRequest {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.reads++
	r.did = append(r.did, fmt.Sprintf("read %d", r.reads))

	return nodeapi.UpgradeClaimRequest{State: "unreadable", Reason: strconv.Itoa(r.reads)}
}

func (r *askingReporter) ReportUpgradeClaim(_ context.Context, report nodeapi.UpgradeClaimRequest) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	n := len(r.at)
	r.at = append(r.at, time.Now())

	if err := r.fail[n]; err != nil {
		r.did = append(r.did, "report "+report.Reason+" for "+report.Answers+", failed")

		return "", err
	}

	question := ""
	if n < len(r.questions) {
		question = r.questions[n]
	}

	r.did = append(r.did, "report "+report.Reason+" for "+report.Answers+", asked "+question)

	return question, nil
}

// A CLAIM CARRIES ONLY A QUESTION THE NODE HELD BEFORE IT READ IT (#2346): a new question is answered
// by a read begun after it came, at once; while the plane goes on asking the node reports every
// UpgradeClaimAsked; asked no more, it goes back to its own cadence; and a report that failed drops its
// question.
func TestAQuestionIsAnsweredByAReadBegunAfterIt(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &askingReporter{
			questions: []string{"a", "a", "b", "", "", "c"}, fail: map[int]error{6: errors.New("connection reset")},
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})

		go func() {
			defer close(done)

			reportUpgradeClaim(ctx, plane, slog.New(slog.DiscardHandler), LoopOptions{
				UpgradeClaimEvery: 30 * time.Second, ReadUpgradeClaim: plane.read,
			})
		}()

		time.Sleep(100 * time.Second)
		cancel()
		<-done

		plane.mu.Lock()
		defer plane.mu.Unlock()

		want := []string{
			"read 1", "report 1 for , asked a", // 0 s, and the question answered at once
			"read 2", "report 2 for a, asked a", // still asked, so again in two seconds
			"read 3", "report 3 for a, asked b", // 2 s, a new one, answered at once
			"read 4", "report 4 for b, asked ", // asked no more
			"read 5", "report 5 for , asked ", // 32 s
			"read 6", "report 6 for , asked c", // 62 s
			"read 7", "report 7 for c, failed", // dropped, and reported again as any failure is
			"read 8", "report 8 for , asked ", // 67 s
			"read 9", "report 9 for , asked ", // 97 s
		}
		if !slices.Equal(plane.did, want) {
			t.Fatalf("the loop did\n%q\nwant\n%q", plane.did, want)
		}

		start := plane.at[0]
		for i, after := range []int{0, 0, 2, 2, 32, 62, 62, 67, 97} {
			if got := plane.at[i].Sub(start); got != time.Duration(after)*time.Second {
				t.Errorf("report %d came %s after the first, want %ds", i, got, after)
			}
		}
	})
}

// heardReporter keeps which reading each report it was sent carried.
type heardReporter struct{ heard []string }

func (r *heardReporter) ReportUpgradeClaim(_ context.Context, report nodeapi.UpgradeClaimRequest) (string, error) {
	r.heard = append(r.heard, report.Reason)

	return "", nil
}

// A CLAIM HELD LONGER THAN AN INTERVAL AFTER ITS READ IS NEVER SENT (#2346): its report's time began
// before the read, so a plane that dates a claim by its report's arrival takes no older one.
func TestAReadThatOutlivesItsIntervalIsNotSent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &heardReporter{}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		reads := 0

		go func() {
			defer close(done)

			reportUpgradeClaim(ctx, plane, slog.New(slog.DiscardHandler), LoopOptions{
				UpgradeClaimEvery: 30 * time.Second,
				ReadUpgradeClaim: func() nodeapi.UpgradeClaimRequest {
					reads++
					if reads == 1 {
						time.Sleep(45 * time.Second)
					}

					return nodeapi.UpgradeClaimRequest{State: "unreadable", Reason: strconv.Itoa(reads)}
				},
			})
		}()

		time.Sleep(52 * time.Second)
		cancel()
		<-done

		if !slices.Equal(plane.heard, []string{"2"}) {
			t.Errorf("the plane heard readings %v, want the second alone, the first having outlived its interval",
				plane.heard)
		}
	})
}

// toldLate is a context whose deadline has passed and which has not been told so yet, as one stands
// between its time and its timer's goroutine.
type toldLate struct {
	context.Context
	deadline time.Time
}

func (c toldLate) Deadline() (time.Time, bool) { return c.deadline, true }

// NOR ONE WHOSE CONTEXT HAS NOT BEEN TOLD YET (#2342): a paused process resumes before its timers run.
func TestAReadPastItsTimeIsNotSentThoughItsContextSaysNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &heardReporter{}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		reads := 0

		go func() {
			defer close(done)

			reportUpgradeClaim(toldLate{ctx, time.Now()}, plane, slog.New(slog.DiscardHandler), LoopOptions{
				UpgradeClaimEvery: 30 * time.Second,
				ReadUpgradeClaim: func() nodeapi.UpgradeClaimRequest {
					reads++

					return nodeapi.UpgradeClaimRequest{State: "none"}
				},
			})
		}()

		time.Sleep(12 * time.Second)
		cancel()
		<-done

		if reads != 3 || len(plane.heard) != 0 {
			t.Errorf("of %d readings past their time the plane heard %d, want 3 and none", reads, len(plane.heard))
		}
	})
}
