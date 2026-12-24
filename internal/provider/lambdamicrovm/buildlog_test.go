package lambdamicrovm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/provider"
)

// fakeLogs is an account's log groups, its calls recorded beside the rig's.
type fakeLogs struct {
	order                         *[]string
	tail                          []byte
	createErr, tailErr, deleteErr error
	tailedAt                      []time.Time
	// hangs answers nothing until its caller gives up.
	hangs bool
}

func (f *fakeLogs) answer(ctx context.Context, err error) error {
	if f.hangs {
		<-ctx.Done()

		return ctx.Err()
	}

	return err
}

func (f *fakeLogs) Create(ctx context.Context, image string, tags map[string]string, days int) error {
	*f.order = append(*f.order, fmt.Sprintf("make-log %s %v %d", image, tags, days))

	return f.answer(ctx, f.createErr)
}

func (f *fakeLogs) Tail(ctx context.Context, image string, limit int) ([]byte, error) {
	*f.order = append(*f.order, fmt.Sprintf("read-log %s %d", image, limit))
	f.tailedAt = append(f.tailedAt, time.Now())

	return f.tail, f.answer(ctx, f.tailErr)
}

func (f *fakeLogs) Delete(ctx context.Context, image string) error {
	*f.order = append(*f.order, "delete-log "+image)

	return f.answer(ctx, f.deleteErr)
}

func logRig(t *testing.T) (*buildRig, *fakeLogs) {
	t.Helper()

	br := newBuildRig(t)
	logs := &fakeLogs{order: &br.order}
	br.p.cfg.Build.Logs = logs

	return br, logs
}

const madeLog = "make-log " + testBuilder + " map[" + OwnerTagKey + ":deployment-1] 7"

// AN IMAGE'S LOG GROUP IS MADE BEFORE ITS IMAGE IS ASKED, tagged its deployment's (#2459), and one
// that cannot be made costs the build nothing: a node whose grant is from before it still builds.
func TestAnImagesLogGroupIsMadeBeforeItsImage(t *testing.T) {
	t.Parallel()

	for _, refused := range []error{nil, errors.New("denied")} {
		br, logs := logRig(t)
		logs.createErr = refused

		if inst, err := br.launchBuild(t); err != nil || !inst.Running {
			t.Fatalf("a build whose log group answered %v: %+v %v", refused, inst, err)
		}

		if want := []string{"put", madeLog, "create-image"}; !slices.Equal(br.order, want) {
			t.Errorf("a build whose log group answered %v asked %q, want %q", refused, br.order, want)
		}
	}
}

// A FAILED BUILD'S HOLD ANSWERS HOW ITS LOG ENDS, read once its last lines have had time to arrive,
// that wait spent once, and answered again as it was read, whatever AWS says after; one empty or
// unreadable is asked again. Its end leaves its log, which nothing says was kept.
func TestAFailedBuildAnswersHowItsLogEnds(t *testing.T) {
	t.Parallel()

	const said = "error: failed to solve: exit code: 7\n"

	denied := errors.New("denied")

	for name, tc := range map[string]struct {
		tail    string
		tailErr error
	}{
		"read": {said, nil}, "empty": {"", nil}, "unreadable": {"", denied},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				br, logs := logRig(t)
				br.images.fails = true
				logs.tail, logs.tailErr = []byte(tc.tail), tc.tailErr

				if _, err := br.launchBuild(t); err != nil {
					t.Fatal(err)
				}

				// STILL BUILDING AT THE FIRST, failed at the second.
				for range 2 {
					if _, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil {
						t.Fatal(err)
					}
				}

				if len(logs.tailedAt) != 1 {
					t.Fatalf("a failed build's first hold read its log %d times", len(logs.tailedAt))
				}

				br.order, logs.tailedAt = nil, nil

				hold := func() {
					t.Helper()

					got, err := br.p.GoldenHold(t.Context(), testBuilder)
					if err != nil || got.State != provider.HoldUnfit || got.Reason != guesthold.RefusedBuild ||
						string(got.Output) != tc.tail {
						t.Fatalf("a failed build's hold: %+v %v, want unfit saying %q", got, err, tc.tail)
					}
				}

				began := time.Now()

				hold()

				if waited := time.Since(began); waited >= logSettle {
					t.Errorf("a later hold waited %s again", waited)
				}

				want := 1
				if tc.tail != "" {
					want = 0
				}

				if n := len(logs.tailedAt); n != want {
					t.Errorf("a later hold read the log %d times, want %d", n, want)
				}

				// AWS NO LONGER ANSWERS, and what was read is still said.
				logs.tail, logs.tailErr = nil, denied

				hold()

				br.order = nil

				if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
					t.Fatalf("its end: %v %v", td, err)
				}

				if want := []string{"delete-image"}; !slices.Equal(br.order, want) {
					t.Errorf("its end asked %q, want %q", br.order, want)
				}
			})
		})
	}
}

// AN IMAGE DELETED BEFORE ITS CAPTURE MAY HAVE BUILT, so its log is never answered as why it did not.
func TestADeletedImagesLogIsNotItsReason(t *testing.T) {
	t.Parallel()

	br, logs := logRig(t)
	logs.tail = []byte("built")

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	br.images.deleted = true

	hold, err := br.p.GoldenHold(t.Context(), testBuilder)
	if err != nil || hold.State != provider.HoldUnfit || hold.Output != nil || len(logs.tailedAt) != 0 {
		t.Errorf("a deleted image's hold: %+v %v, its log read %d times", hold, err, len(logs.tailedAt))
	}
}

// A LOG IS NOT READ BEFORE ITS LAST LINES CAN HAVE ARRIVED, and a hold whose caller gives up
// meanwhile is still answered unfit, its log never deleted.
func TestAFailedBuildsLogIsGivenTimeToArrive(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		br, logs := logRig(t)
		br.images.fails = true
		logs.tail = []byte("said")

		if _, err := br.launchBuild(t); err != nil {
			t.Fatal(err)
		}

		for range 5 {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)

			if _, err := br.p.GoldenHold(ctx, testBuilder); err != nil {
				t.Fatal(err)
			}

			cancel()
		}

		if len(logs.tailedAt) != 0 {
			t.Fatalf("a log was read %d times within %s of its build's failure", len(logs.tailedAt), logSettle)
		}

		if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
			t.Fatalf("its end: %v %v", td, err)
		}

		if got := strings.Join(br.order, " "); strings.Contains(got, "delete-log") {
			t.Errorf("a log never answered was deleted: %s", got)
		}
	})
}

// A RECLAIMED GOLDEN'S LOG GOES WITH ITS IMAGE, and one refused reclaims the golden all the same; an
// image that is not its deployment's has neither touched.
func TestAReclaimDeletesTheImagesLog(t *testing.T) {
	t.Parallel()

	for _, refused := range []error{nil, errors.New("denied")} {
		br, logs := logRig(t)
		logs.deleteErr = refused
		name := provider.InstanceName(otherBuilder)
		br.images.plant(name, ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)

		if err := br.p.ReclaimGolden(t.Context(), otherBuilder); err != nil {
			t.Errorf("a reclaim whose log answered %v: %v", refused, err)
		}

		if want := []string{"delete-image", "delete-log " + name}; !slices.Equal(br.order, want) {
			t.Errorf("a reclaim asked %q, want %q", br.order, want)
		}
	}

	failed, _ := logRig(t)
	failed.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionFailed)

	if err := failed.p.ReclaimGolden(t.Context(), otherBuilder); err != nil ||
		!slices.Equal(failed.order, []string{"delete-image"}) {
		t.Errorf("a failed image's reclaim: %v, asked %q, want its log left", err, failed.order)
	}

	br, _ := logRig(t)
	br.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-2"), awsmicrovm.VersionSuccessful)

	if err := br.p.ReclaimGolden(t.Context(), otherBuilder); err == nil || len(br.order) != 0 {
		t.Errorf("another deployment's golden: %v, asked %q", err, br.order)
	}
}

// NO BUILD IS HELD FOR ITS LOG: a service that answers nothing costs its launch, its hold and a
// reclaim a bounded wait each, and none of them its answer.
func TestALogThatNeverAnswersHoldsNoBuild(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		br, logs := logRig(t)
		br.images.fails, logs.hangs = true, true
		br.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)

		within := func(what string, bound time.Duration, do func() error) {
			t.Helper()

			began := time.Now()
			if err := do(); err != nil {
				t.Fatalf("%s: %v", what, err)
			}

			if took := time.Since(began); took > bound {
				t.Errorf("%s took %s, want at most %s", what, took, bound)
			}
		}

		// WRITTEN OUT, so a bound raised is seen: a hold is asked for at most 35 s.
		// THE REST OF A LAUNCH waits a little of its own.
		const slack = 5 * time.Second

		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()

		within("a launch", 10*time.Second+slack, func() error {
			_, err := br.p.Launch(ctx, provider.Spec{Name: testBuilder, Workload: provider.WorkloadGoldenBuild,
				Trust: provider.TrustTrusted})

			return err
		})

		for range 2 {
			within("a hold", 25*time.Second+slack, func() error {
				_, err := br.p.GoldenHold(ctx, testBuilder)

				return err
			})
		}

		within("a reclaim", 10*time.Second+slack, func() error { return br.p.ReclaimGolden(ctx, otherBuilder) })
	})
}
