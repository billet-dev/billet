package alloc

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// A PERSON'S HOME IS REMOVED THROUGH A RECORD OF ITS REMOVAL (#1465, migration 153). The
// record is admitted in one transaction with what refuses it: a workspace of the owner's
// that is neither destroyed nor failed, which holds or may again hold the home, and a
// compute key to the home still owed its revocation. It stays open until its backend
// proves the home gone, and a start that would give the owner a home reads it and waits,
// so a home is never made again under a removal, nor reported removed on an answer that
// could not tell.

// ErrHomeRemovalRefused is a removal refused as things stand; its words say why.
var ErrHomeRemovalRefused = errors.New("alloc: the home cannot be removed")

// ErrHomeRemovalOpen is a home's key, or a home, that cannot be given while its owner's home
// is being removed: a start waits on it, and is given a new home once the removal is done.
var ErrHomeRemovalOpen = errors.New("alloc: the owner's home is being removed")

// HomeRemoval is one removal of an owner's home, as the ledger records it.
type HomeRemoval struct {
	ID        string
	Org, User int64
	Backend   string
	// Place is where the backend reached the home when the removal was admitted (a CephFS
	// cluster's fsid, volume and group), and the only place it is proved done.
	Place       string
	RequestedBy string
	RequestedAt string
	// Open is a removal not yet proved done, nor abandoned.
	Open bool
	// Abandoned is one an operator gave up, which proved nothing.
	Abandoned bool
	// Removed is one proved done: the ledger's own word for it, never read from Open and Abandoned both false.
	Removed bool
	// Detail is billet's own words for what became of it, or for what its last attempt
	// could not tell.
	Detail     string
	FinishedAt string
	// Target is what a removal is bound to at its admission and acts on alone: an EFS removal's access point,
	// never found or made again (migration 167), or a CephFS removal's home's incarnation, the uuid ending its
	// subvolume's path (#2278); '' for an EFS removal that found none, a CephFS home read absent, or a CephFS
	// removal admitted before incarnations were recorded.
	Target string
	// Phase is how far an open removal has gone: HomeRemovalAdmitted, then HomeRemovalEmptied.
	Phase string
	// AttemptedUntil is when the last step of a run of it may still run, on the control plane's clock
	// (a dispatch to a node, a delete of its target, a tag of it); '' for none.
	AttemptedUntil string
	// Run is the run of its operator's command that last claimed it, '' for none.
	Run string
	// Guard is the CephFS home's generation and guard as its admission read them (#2244, migration 174), the zero
	// HomeGuard for an EFS removal, a home read absent, and a removal admitted before they were recorded.
	Guard HomeGuard
}

// HomeGuard is what a CephFS home's removal is held to beside its incarnation (#2244): the generation the home's
// metadata held, which every giving of a key moves ("" for none), and whether it held its guard, a snapshot taken
// while it was empty, which the removal deletes just before `rm` so a run that asks after the home was made again
// is refused by the cluster.
type HomeGuard struct {
	Generation string
	Guarded    bool
}

// homeGenerationRe is a generation as a home's metadata holds one: 16 lower-case hex digits.
var homeGenerationRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

// check refuses a guard no read of a CephFS home answers for backend and target.
func (g HomeGuard) check(backend, target string) error {
	switch {
	case g == HomeGuard{}:
		return nil
	case backend != config.HomesCephFS || target == "":
		return errors.New("only a CephFS home read there is held to a generation or a guard")
	case g.Generation != "" && !homeGenerationRe.MatchString(g.Generation):
		return fmt.Errorf("generation %q is not 16 lower-case hex digits", g.Generation)
	}

	return nil
}

// ErrHomeRemovalDamaged is a removal whose record holds what this ledger never writes: a phase none of
// the three, a window that is not one of its timestamps, or a run without a window or a window without
// a run. Whether a step of it may still run cannot be told, so no run claims it and no abandon gives it
// up.
var ErrHomeRemovalDamaged = errors.New("the home removal's record holds what this ledger never writes")

// removalWindow reads removal id in q and answers it with its window, held to what this ledger writes:
// refused for a removal not recorded, ErrHomeRemovalDamaged for one it never wrote, and the read's own
// error for anything else. A window never attempted is the zero time.
func removalWindow(ctx context.Context, q state.WriteOps, id string) (ledgerdb.HomeRemoval, time.Time, error) {
	r, err := q.ReadHomeRemoval(ctx, id)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return r, time.Time{}, fmt.Errorf("%w: home removal %s is not recorded", ErrHomeRemovalRefused, id)
	case err != nil:
		return r, time.Time{}, fmt.Errorf("alloc: read home removal %s: %w", id, err)
	}

	until, err := homeRemovalOf(&r).Window()

	return r, until, err
}

// Window is the instant the last step of a run of r may still run, the zero time for none, held to what
// this ledger writes (#1465): ErrHomeRemovalDamaged for a phase none of the three, a run without a
// window or a window without a run, a removal past admitted that no run ever held, an open EFS removal
// bound to no access point, or a window that is not one of the ledger's own timestamps byte for byte,
// since the queries compare windows as text. Every decision a removal's window or phase feeds is taken
// only on one this answers nil for.
func (r HomeRemoval) Window() (time.Time, error) {
	damaged := func(what string) (time.Time, error) {
		return time.Time{}, fmt.Errorf("%w: %w: removal %s's %s", ErrHomeRemovalRefused, ErrHomeRemovalDamaged,
			r.ID, what)
	}

	switch {
	case !askerAsWritten(r.RequestedBy) || !finishedAsWritten(r.RequestedAt):
		// EVERY ADMISSION WRITES WHO ASKED AND WHEN, in the ledger's own timestamp.
		return damaged(fmt.Sprintf("admission by %q at %q, which every admission writes as who asked and the "+
			"ledger's own timestamp", r.RequestedBy, r.RequestedAt))
	case !r.Open && !r.Abandoned && !r.Removed:
		return damaged("state, which is none of removing, removed and abandoned")
	case r.Open && r.FinishedAt != "":
		// AN OPEN REMOVAL NEVER CARRIES A FINISH: one that does was finished and reopened by no move of ours.
		return damaged(fmt.Sprintf("finish at %s, which an open removal never carries", r.FinishedAt))
	case r.Abandoned && r.Backend == config.HomesCephFS && r.Run != "" &&
		(!strings.HasPrefix(r.Run, AbandonRunPrefix) || r.FinishedAt >= r.AttemptedUntil):
		// A CLAIMED CEPHFS REMOVAL IS ABANDONED ONLY UNDER AN ABANDON'S OWN CLAIM, inside its window.
		return damaged(fmt.Sprintf("abandonment under run %s, its window %s, finished %s, which only an abandon's "+
			"own claim, finished inside it, leaves", r.Run, r.AttemptedUntil, r.FinishedAt))
	case r.Removed && strings.HasPrefix(r.Run, AbandonRunPrefix):
		// AN ABANDON'S CLAIM NEVER FINISHES ONE AS REMOVED.
		return damaged(fmt.Sprintf("removal recorded removed under abandon %s, which only gives a removal up", r.Run))
	case r.Removed && r.Run != "" && r.Phase != HomeRemovalDeleting:
		// A RUN FINISHES A REMOVAL ONLY AT ITS DELETE, so one removed under a run elsewhere was finished by none.
		return damaged(fmt.Sprintf("removal under run %s at phase %s, which a run finishes only at deleting", r.Run,
			r.Phase))
	case !r.Open && !finishedAsWritten(r.FinishedAt):
		// A FINISHED REMOVAL CARRIES THE INSTANT IT WAS FINISHED, as every move that finishes one writes it.
		return damaged(fmt.Sprintf("finish %q, which a removal that is not open carries as one of the ledger's "+
			"own timestamps", r.FinishedAt))
	case !knownRemovalPhase(r.Phase):
		return damaged(fmt.Sprintf("phase %q", r.Phase))
	case (r.Run == "") != (r.AttemptedUntil == ""):
		return damaged(fmt.Sprintf("run %q and window %q", r.Run, r.AttemptedUntil))
	case r.Phase != HomeRemovalAdmitted && r.Run == "":
		// ONLY A RUN MOVES A REMOVAL ON, so one past admitted names the run that moved it.
		return damaged(fmt.Sprintf("phase %s, which no run moved it to", r.Phase))
	case r.Open && r.Backend == config.HomesEFS && r.Target == "":
		return damaged("access point, which an open EFS removal is bound to and this one names none of")
	case r.Backend == config.HomesEFS && r.Target != "" && !homeAccessPointRe.MatchString(r.Target):
		return damaged(fmt.Sprintf("access point %q", r.Target))
	case r.Backend == config.HomesCephFS && r.Target != "" && !config.CephFSIncarnationValid(r.Target):
		// A CEPHFS REMOVAL IS BOUND TO ITS HOME'S INCARNATION (#2278), or to none.
		return damaged(fmt.Sprintf("incarnation %q", r.Target))
	case r.Guard.check(r.Backend, r.Target) != nil:
		// A GENERATION AND A GUARD ARE A CEPHFS HOME'S, read there (#2244).
		return damaged(fmt.Sprintf("generation %q and guard %v, which %v", r.Guard.Generation, r.Guard.Guarded,
			r.Guard.check(r.Backend, r.Target)))
	case r.Backend == config.HomesCephFS && r.Phase == HomeRemovalEmptied:
		// A CEPHFS REMOVAL'S RUN MOVES IT FROM ADMITTED TO DELETING ALONE (#2274).
		return damaged("cephfs record, which carries an EFS removal's phase emptied")
	case r.Backend != config.HomesEFS && r.Backend != config.HomesCephFS:
		return damaged(fmt.Sprintf("backend %q", r.Backend))
	case r.AttemptedUntil == "":
		return time.Time{}, nil
	}

	until, err := time.Parse(timestampFormat, r.AttemptedUntil)
	if err != nil || ts(until) != r.AttemptedUntil {
		return damaged(fmt.Sprintf("window %q", r.AttemptedUntil))
	}

	return until, nil
}

// HomeRemovalActor is who moved a removal, as its trail records it (migration 168): its owner, by GitHub's
// user id, or an operator, by the name they gave.
type HomeRemovalActor struct {
	// Owner is true for the home's own owner, through the API.
	Owner bool
	// ID is the owner's GitHub user id, 0 for an operator.
	ID int64
	// Name is the operator's name, "" for an owner.
	Name string
}

// OperatorActor is an operator named by.
func OperatorActor(by string) HomeRemovalActor { return HomeRemovalActor{Name: by} }

// OwnerActor is a home's owner, by their GitHub user id.
func OwnerActor(user int64) HomeRemovalActor { return HomeRemovalActor{Owner: true, ID: user} }

// String is how a removal's row names who asked for it.
func (a HomeRemovalActor) String() string {
	if a.Owner {
		return fmt.Sprintf("owner github:%d", a.ID)
	}

	return a.Name
}

// check refuses an actor the trail could not name.
func (a HomeRemovalActor) check() error {
	switch {
	case a.Owner && (a.ID <= 0 || a.Name != ""):
		return fmt.Errorf("%w: an owner is named by their GitHub user id alone", ErrHomeRemovalRefused)
	case !a.Owner && (a.ID != 0 || strings.TrimSpace(a.Name) == ""):
		return fmt.Errorf("%w: it names no one who asked", ErrHomeRemovalRefused)
	case !utf8.ValidString(a.Name) || strings.ContainsRune(a.Name, 0):
		// A NAME THE TRAIL CAN HOLD: PostgreSQL refuses invalid UTF-8 and a NUL in text, and a refusal there
		// would come only when the move it records is written, after what it carried out.
		return fmt.Errorf("%w: who asked is not valid UTF-8 text", ErrHomeRemovalRefused)
	case len(a.String()) > MaxHomeRemovalAsker:
		return fmt.Errorf("%w: who asked is longer than %d bytes", ErrHomeRemovalRefused, MaxHomeRemovalAsker)
	}

	return nil
}

// CheckHomeRemovalOperator refuses an operator name a removal's trail could not record (empty, or too
// long), as a finish would refuse it: a command asks it before anything of a removal is touched, so a
// home is never removed by a run whose record would then be refused.
func CheckHomeRemovalOperator(by string) error {
	return OperatorActor(by).check()
}

// The moves a removal's trail records (migration 168).
const (
	// HomeRemovalRequested is a removal admitted.
	HomeRemovalRequested = "requested"
	// HomeRemovalCarriedOut is a removal recorded done.
	HomeRemovalCarriedOut = "carried_out"
	// HomeRemovalAbandonedEvent is a removal an operator gave up.
	HomeRemovalAbandonedEvent = "abandoned"
)

// HomeRemovalEvent is one move in a removal's trail.
type HomeRemovalEvent struct {
	ID string
	// Seq orders the trail: each event one past the one before it.
	Seq       int64
	At        string
	RemovalID string
	Org       int64
	User      int64
	Kind      string
	Actor     HomeRemovalActor
	Detail    string
}

// recordRemovalEventTx writes one move of removal r in its trail, in the transaction of the move.
func recordRemovalEventTx(ctx context.Context, q state.WriteOps, r *ledgerdb.HomeRemoval, at, kind string,
	actor HomeRemovalActor, detail string,
) error {
	id, err := newHomeRemovalID()
	if err != nil {
		return err
	}

	actorKind := "operator"
	if actor.Owner {
		actorKind = "owner"
	}

	if err := q.InsertHomeRemovalEvent(ctx, ledgerdb.InsertHomeRemovalEventParams{ID: id, At: at, RemovalID: r.ID,
		OrgID: r.OrgID, UserID: r.UserID, Kind: kind, ActorKind: actorKind, ActorID: actor.ID, Actor: actor.Name,
		Detail: boundRemovalDetail(detail)}); err != nil {
		return fmt.Errorf("alloc: record removal %s's %s in its trail: %w", r.ID, kind, err)
	}

	return nil
}

// recordFinishedTx writes the carried_out move of removal id, read in the transaction that finished it.
func recordFinishedTx(ctx context.Context, q state.WriteOps, id string, actor HomeRemovalActor, at, detail string,
) error {
	r, err := q.ReadHomeRemoval(ctx, id)
	if err != nil {
		return fmt.Errorf("alloc: read home removal %s: %w", id, err)
	}

	return recordRemovalEventTx(ctx, q, &r, at, HomeRemovalCarriedOut, actor, detail)
}

// HomeRemovalEvents is the trail of owner org/user's removals, or every owner's where org and user are 0,
// newest first, at most limit.
func (a *Allocator) HomeRemovalEvents(ctx context.Context, org, user int64, limit int) ([]HomeRemovalEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}

	var out []HomeRemovalEvent

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		var (
			rows []ledgerdb.HomeRemovalEvent
			err  error
		)

		if org == 0 && user == 0 {
			rows, err = q.ListHomeRemovalEvents(ctx, int64(limit))
		} else {
			rows, err = q.ListHomeRemovalEventsOfOwner(ctx, ledgerdb.ListHomeRemovalEventsOfOwnerParams{OrgID: org,
				UserID: user, RowLimit: int64(limit)})
		}

		if err != nil {
			return fmt.Errorf("alloc: list home removals' trail: %w", err)
		}

		for i := range rows {
			r := &rows[i]
			out = append(out, HomeRemovalEvent{ID: r.ID, Seq: r.Seq, At: r.At, RemovalID: r.RemovalID, Org: r.OrgID,
				User: r.UserID, Kind: r.Kind, Actor: HomeRemovalActor{Owner: r.ActorKind == "owner", ID: r.ActorID,
					Name: r.Actor}, Detail: r.Detail})
		}

		return nil
	})

	return out, err
}

// HomeGiven is whether billet gave owner org/user a home: a workspace of theirs in that organisation, in
// any state, or an EFS uid given them. An owner's request to remove their home is taken only for one.
func (a *Allocator) HomeGiven(ctx context.Context, org, user int64) (bool, error) {
	var n int64

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		n, err = state.ReadQueries(tx).CountHomeEvidenceOfOwner(ctx, ledgerdb.CountHomeEvidenceOfOwnerParams{
			OrgID: org, UserID: user})
		if err != nil {
			return fmt.Errorf("alloc: read owner %d/%d's home: %w", org, user, err)
		}

		return nil
	})

	return n > 0, err
}

// OpenHomeRemovals is every removal not yet proved done, oldest first, at most limit.
func (a *Allocator) OpenHomeRemovals(ctx context.Context, limit int) ([]HomeRemoval, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}

	var out []HomeRemoval

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListOpenHomeRemovals(ctx, int64(limit))
		if err != nil {
			return fmt.Errorf("alloc: list the open home removals: %w", err)
		}

		for i := range rows {
			out = append(out, homeRemovalOf(&rows[i]))
		}

		return nil
	})

	return out, err
}

// askerAsWritten is whether who is one an admission writes as who asked: text the trail can hold, not blank,
// and within its bound, as HomeRemovalActor's check holds an asker to.
func askerAsWritten(who string) bool {
	return strings.TrimSpace(who) != "" && utf8.ValidString(who) && !strings.ContainsRune(who, 0) &&
		len(who) <= MaxHomeRemovalAsker
}

// finishedAsWritten is whether at is one of the ledger's own timestamps, byte for byte.
func finishedAsWritten(at string) bool {
	t, err := time.Parse(timestampFormat, at)

	return err == nil && ts(t) == at
}

// knownRemovalPhase is whether phase is one an open removal moves through.
func knownRemovalPhase(phase string) bool {
	return phase == HomeRemovalAdmitted || phase == HomeRemovalEmptied || phase == HomeRemovalDeleting
}

// The phases an open removal moves through (migration 167), each by a step's proof.
const (
	// HomeRemovalAdmitted is a removal nothing has yet emptied.
	HomeRemovalAdmitted = "admitted"
	// HomeRemovalEmptied is one a node read the home back empty for, through its target: only
	// the target's delete and its proof remain.
	HomeRemovalEmptied = "emptied"
	// HomeRemovalDeleting is one whose target's delete is claimed.
	HomeRemovalDeleting = "deleting"
)

// nothingToRemove is what an EFS removal that found no access point of the owner's says, recorded
// done in the transaction that admits it.
const nothingToRemove = "no uid or access point of the owner's is recorded, and none is listed on the file " +
	"system: there is nothing to remove"

// homeAccessPointRe is an EFS access point's id, as a removal's target names it.
var homeAccessPointRe = regexp.MustCompile(`^fsap-[0-9a-f]{8,40}$`)

// maxHomeRemovalDetail is what a removal's detail holds, in bytes, cut at a rune.
const maxHomeRemovalDetail = 512

// MaxHomeRemovalAsker is how long who asked for a removal may be, in bytes.
const MaxHomeRemovalAsker = 256

func homeRemovalOf(r *ledgerdb.HomeRemoval) HomeRemoval {
	return HomeRemoval{
		ID: r.ID, Org: r.OrgID, User: r.UserID, Backend: r.Backend, Place: r.Place, RequestedBy: r.RequestedBy,
		RequestedAt: r.RequestedAt, Open: r.State == "removing", Abandoned: r.State == "abandoned",
		Removed: r.State == "removed", Detail: r.Detail,
		FinishedAt: r.FinishedAt, Target: r.Target, Phase: r.Phase, AttemptedUntil: r.AttemptedUntil, Run: r.Run,
		Guard: HomeGuard{Generation: r.Generation, Guarded: r.Guarded == 1},
	}
}

// HomeRemoval reads removal id, open or finished, and false for none of that id.
func (a *Allocator) HomeRemoval(ctx context.Context, id string) (HomeRemoval, bool, error) {
	var (
		out   HomeRemoval
		found bool
	)

	err := a.db.View(ctx, func(q state.Querier) error {
		r, err := state.ReadQueries(q).ReadHomeRemoval(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read home removal %s: %w", id, err)
		}

		out, found = homeRemovalOf(&r), true

		return nil
	})

	return out, found, err
}

// BeginHomeRemoval admits the removal of an owner's home on backend at place, asked by by,
// or answers the removal already open for them, which a run resumes only on the same backend
// at the same place, and only while nothing holds the home. The owner is named by GitHub's
// numeric ids. A removal is bound to target, which it acts on alone: an EFS one to the owner's access point
// as the admission found it (migration 167), a CephFS one to its home's incarnation as the cluster answered it
// (#2278), "" for none. A resumed removal keeps the target it was admitted with; a CephFS resume is refused while
// the home there is another incarnation, or there for a removal bound to none.
func (a *Allocator) BeginHomeRemoval(ctx context.Context, org, user int64, backend, place, target, by string,
) (HomeRemoval, error) {
	return a.BeginHomeRemovalAs(ctx, org, user, backend, place, target, OperatorActor(by))
}

// BeginHomeRemovalAs is BeginHomeRemoval asked by actor, an operator or the home's own owner, the move
// recorded in the removal's trail in the transaction that admits it (migration 168).
func (a *Allocator) BeginHomeRemovalAs(ctx context.Context, org, user int64, backend, place, target string,
	actor HomeRemovalActor,
) (HomeRemoval, error) {
	if actor.Owner {
		return HomeRemoval{}, fmt.Errorf("%w: an owner's request is RequestHomeRemoval's, which finds their access "+
			"point where it admits it", ErrHomeRemovalRefused)
	}

	return a.beginHomeRemoval(ctx, "", org, user, backend, place, target, HomeGuard{}, actor, "")
}

// BeginCephFSHomeRemoval is BeginHomeRemoval of a CephFS home bound to its incarnation and to guard, its
// generation and guard as they were read with it (#2244), asked by operator by. A CephFS removal begun through
// BeginHomeRemoval is bound to neither, as one admitted before they were recorded, which a run refuses for a
// home that holds its guard.
func (a *Allocator) BeginCephFSHomeRemoval(ctx context.Context, org, user int64, place, incarnation string,
	guard HomeGuard, by string,
) (HomeRemoval, error) {
	return a.beginHomeRemoval(ctx, "", org, user, config.HomesCephFS, place, incarnation, guard, OperatorActor(by), "")
}

// ResumeCephFSHomeRemoval is ResumeHomeRemoval of a CephFS home read as incarnation and guard (#2244): refused
// while the home was given again since (its generation moved), or holds a guard the removal was not admitted
// with. A guard the removal was admitted with and that is gone now resumes, for its run to judge.
func (a *Allocator) ResumeCephFSHomeRemoval(ctx context.Context, id string, org, user int64, place, incarnation string,
	guard HomeGuard, by string,
) (HomeRemoval, error) {
	if strings.TrimSpace(id) == "" {
		return HomeRemoval{}, fmt.Errorf("%w: it names no removal to resume", ErrHomeRemovalRefused)
	}

	return a.beginHomeRemoval(ctx, id, org, user, config.HomesCephFS, place, incarnation, guard, OperatorActor(by), "")
}

// RequestCephFSHomeRemoval is RequestHomeRemoval of the owner's CephFS home, bound to its incarnation and guard
// as the control plane read them before it asked (#2244).
func (a *Allocator) RequestCephFSHomeRemoval(ctx context.Context, org, user int64, place, incarnation string,
	guard HomeGuard,
) (HomeRemoval, error) {
	return a.beginHomeRemoval(ctx, "", org, user, config.HomesCephFS, place, incarnation, guard, OwnerActor(user), "")
}

// RequestHomeRemoval is the owner org/user's own request for their home's removal (#1465): admitted as an
// operator's is and nothing more, by their GitHub user id. An EFS home's is bound to the access point the
// ledger records for them on fileSystem, read in the transaction that admits it, so a record replaced
// meanwhile is never bound; one with none recorded is ErrNoAccessPointRecorded. A CephFS home's names no
// file system, and is bound to incarnation, its home's as the control plane read it from the cluster before
// it asked, or "" for a home read absent (#2278). An open removal is answered as it is.
func (a *Allocator) RequestHomeRemoval(ctx context.Context, org, user int64, backend, place, fileSystem,
	incarnation string,
) (HomeRemoval, error) {
	switch {
	case backend == config.HomesEFS && strings.TrimSpace(fileSystem) == "":
		return HomeRemoval{}, fmt.Errorf("%w: an EFS home's request names its file system", ErrHomeRemovalRefused)
	case backend != config.HomesEFS && fileSystem != "":
		return HomeRemoval{}, fmt.Errorf("%w: only an EFS home's request names a file system", ErrHomeRemovalRefused)
	}

	return a.beginHomeRemoval(ctx, "", org, user, backend, place, incarnation, HomeGuard{}, OwnerActor(user),
		fileSystem)
}

// ErrNoAccessPointRecorded is an owner's request for an EFS home the ledger records no access point of
// theirs for: whatever it holds is an operator's to see to.
var ErrNoAccessPointRecorded = errors.New("no access point of the owner's is recorded")

// ResumeHomeRemoval is BeginHomeRemoval held to removal id, by an operator: it resumes that removal,
// open in the transaction that reads it, and refuses anything else, never admitting one. An operator who
// carries out the request a listing showed them names it, so a request closed meanwhile is never followed
// by another of the owner's home, which may since be a new one.
func (a *Allocator) ResumeHomeRemoval(ctx context.Context, id string, org, user int64, backend, place, target,
	by string,
) (HomeRemoval, error) {
	if strings.TrimSpace(id) == "" {
		return HomeRemoval{}, fmt.Errorf("%w: it names no removal to resume", ErrHomeRemovalRefused)
	}

	return a.beginHomeRemoval(ctx, id, org, user, backend, place, target, HomeGuard{}, OperatorActor(by), "")
}

// ErrHomeReadStale is a CephFS removal asked for an incarnation of the home a removal has since carried out
// (#2278): the home was read before that removal, so what is there now is unknown; read it again.
var ErrHomeReadStale = errors.New("the home was read before a removal of it was carried out, so whether the " +
	"owner has one now is not known; ask again")

// ErrHomeAlreadyRemoved is a removal bound to an access point a removal already carried out, and so
// deleted: the owner has been given no home through another since.
var ErrHomeAlreadyRemoved = errors.New("the home was removed already, and none has been given since")

// beginHomeRemoval is BeginHomeRemovalAs, held to the open removal expect where it names one; an owner's
// EFS request names fileSystem, and its target is read where it is admitted.
func (a *Allocator) beginHomeRemoval(ctx context.Context, expect string, org, user int64, backend, place,
	target string, guard HomeGuard, actor HomeRemovalActor, fileSystem string,
) (HomeRemoval, error) {
	if err := actor.check(); err != nil {
		return HomeRemoval{}, err
	}

	switch {
	case actor.Owner && actor.ID != user:
		return HomeRemoval{}, fmt.Errorf("%w: an owner asks for their own home's removal alone", ErrHomeRemovalRefused)
	case actor.Owner && backend == config.HomesEFS && target != "":
		return HomeRemoval{}, fmt.Errorf("%w: an owner's request is bound where it is admitted, never by its asker",
			ErrHomeRemovalRefused)
	case !actor.Owner && fileSystem != "":
		return HomeRemoval{}, fmt.Errorf("%w: an operator's removal names its access point", ErrHomeRemovalRefused)
	}

	by := actor.String()

	if err := guard.check(backend, target); err != nil {
		return HomeRemoval{}, fmt.Errorf("%w: %w", ErrHomeRemovalRefused, err)
	}

	switch {
	case backend == config.HomesCephFS && target != "" && !config.CephFSIncarnationValid(target):
		return HomeRemoval{}, fmt.Errorf("%w: a CephFS home's removal is bound to its home's incarnation, by the "+
			"uuid its subvolume's path ends with", ErrHomeRemovalRefused)
	case backend == config.HomesEFS && target != "" && !homeAccessPointRe.MatchString(target):
		return HomeRemoval{}, fmt.Errorf("%w: an EFS home's removal names its access point by its id",
			ErrHomeRemovalRefused)
	case org <= 0 || user <= 0:
		return HomeRemoval{}, fmt.Errorf("%w: its owner is a GitHub organisation and user, each by a positive id",
			ErrHomeRemovalRefused)
	case backend != config.HomesCephFS && backend != config.HomesEFS:
		return HomeRemoval{}, fmt.Errorf("%w: %q is not a homes backend", ErrHomeRemovalRefused, backend)
	case strings.TrimSpace(place) == "" || len(place) > 512:
		return HomeRemoval{}, fmt.Errorf("%w: it names no place the home is reached at", ErrHomeRemovalRefused)
	}

	id, err := newHomeRemovalID()
	if err != nil {
		return HomeRemoval{}, err
	}

	var out HomeRemoval

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		open, err := q.ReadOpenHomeRemoval(ctx, ledgerdb.ReadOpenHomeRemovalParams{OrgID: org, UserID: user})

		// COULD-NOT-TELL WHETHER ONE IS OPEN DECIDES NOTHING ELSE: never a refusal read after it.
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: read owner %d/%d's open home removal: %w", org, user, err)
		}

		resume := err == nil

		// THE REMOVAL NAMED, OPEN NOW, OR NOTHING: none is admitted in its place.
		if expect != "" {
			switch {
			case !resume && !errors.Is(err, sql.ErrNoRows):
				return fmt.Errorf("alloc: read owner %d/%d's open home removal: %w", org, user, err)
			case !resume:
				return fmt.Errorf("%w: removal %s is not open, and the owner has no open removal; none is begun in "+
					"its place", ErrHomeRemovalRefused, expect)
			case open.ID != expect:
				return fmt.Errorf("%w: removal %s is not open, and the owner's open removal is %s; none is begun in "+
					"its place", ErrHomeRemovalRefused, expect, open.ID)
			}
		}

		// AN OWNER'S REQUEST IS ANSWERED THE OPEN REMOVAL AS IT IS, whoever opened it and wherever: the checks
		// below are an operator's resume, and their words name access points and places the owner is not told.
		if resume && actor.Owner {
			out = homeRemovalOf(&open)

			return nil
		}

		// AN OWNER'S EFS REQUEST IS BOUND TO THE ACCESS POINT THE LEDGER RECORDS FOR THEM NOW, read here, so a
		// record replaced since anything else read it is never bound; with none recorded, nothing is admitted.
		// AN OWNER NEVER CARRIES A REMOVAL OUT, not even one of nothing: an EFS removal bound to no access point
		// is done as it is admitted, which only an operator's admission may be.
		if actor.Owner && backend == config.HomesEFS {
			ap, err := state.ReadQueries(tx).ReadEFSHomeAccessPoint(ctx, ledgerdb.ReadEFSHomeAccessPointParams{
				FileSystemID: fileSystem, OrgID: org, UserID: user})

			switch {
			case errors.Is(err, sql.ErrNoRows):
				return fmt.Errorf("%w: %w", ErrHomeRemovalRefused, ErrNoAccessPointRecorded)
			case err != nil:
				return fmt.Errorf("alloc: read owner %d/%d's access point: %w", org, user, err)
			case !homeAccessPointRe.MatchString(ap.AccessPointID):
				return fmt.Errorf("%w: the owner's access point is recorded as %q, which is no access point's id",
					ErrHomeRemovalDamaged, ap.AccessPointID)
			}

			target = ap.AccessPointID
		}

		// A CEPHFS INCARNATION A REMOVAL REMOVED IS A STALE READ (#2278), judged before it is compared with an open
		// removal's: it was read before that removal carried it out, so it says nothing of the home there now, nor
		// of a removal opened since. Could-not-tell, never a refusal: read the home again.
		if backend == config.HomesCephFS && target != "" {
			removed, err := q.CountRemovedHomeRemovalsOfTarget(ctx, ledgerdb.CountRemovedHomeRemovalsOfTargetParams{
				OrgID: org, UserID: user, Target: target})

			switch {
			case err != nil:
				return fmt.Errorf("alloc: read owner %d/%d's removals of incarnation %s: %w", org, user, target, err)
			case removed > 0:
				return fmt.Errorf("%w: incarnation %s", ErrHomeReadStale, target)
			}
		}

		switch {
		case resume && backend == config.HomesCephFS && open.Backend == backend && open.Place == place &&
			target != "" && open.Target != target:
			// A CEPHFS HOME THERE NOW IS ANOTHER INCARNATION THAN THE ONE ADMITTED (#2278), or one a removal bound
			// to none cannot say is the one it was asked for: a home given since, never removed. One absent now
			// resumes, and its run proves it gone.
			return fmt.Errorf("%w: removal %s of this owner's home is bound to incarnation %q, and their home was "+
				"read as %q; read it again by that removal's id (--removal %s), never by a command that names none, "+
				"and abandon the removal only if the home is still another", ErrHomeRemovalRefused, open.ID,
				open.Target, target, open.ID)
		case resume && backend == config.HomesCephFS && open.Backend == backend && open.Place == place &&
			target != "" && (open.Generation != guard.Generation || (open.Guarded == 0 && guard.Guarded)):
			// THE SAME INCARNATION GIVEN AGAIN SINCE (its generation moved, a restored ledger's removal), or holding
			// a guard this removal was not admitted with (#2244): not the home it was asked for. A guard admitted
			// and gone now resumes, for its run to judge whether a run of it deleted it.
			return fmt.Errorf("%w: removal %s of this owner's home was admitted at generation %q, guarded %v, and "+
				"their home was read at generation %q, guarded %v: it was given again since; abandon the removal and "+
				"ask again", ErrHomeRemovalRefused, open.ID, open.Generation, open.Guarded == 1, guard.Generation,
				guard.Guarded)
		case resume && backend == config.HomesCephFS && open.Backend == backend && open.Place == place:
		case resume && open.Backend == backend && open.Place == place && open.Target != target:
			// BOUND FOR GOOD: a removal never acts on another access point than the one it was
			// admitted for, and one found now is not it.
			return fmt.Errorf("%w: removal %s of this owner's home is bound to access point %q, and their access "+
				"point is now %q; abandon it to begin another", ErrHomeRemovalRefused, open.ID, open.Target, target)
		case resume && (open.Backend != backend || open.Place != place):
			// THE OPEN ONE IS RESUMED ONLY WHERE IT WAS BEGUN: a home on another backend, or
			// another cluster, is not the one this removal was asked for, and no proof there
			// says anything of it. An operator abandons it (AbandonHomeRemoval).
			return fmt.Errorf("%w: removal %s of this owner's %s home at %s is open, and this control plane's "+
				"homes are %s at %s; abandon it to begin another", ErrHomeRemovalRefused, open.ID, open.Backend,
				open.Place, backend, place)
		case !resume && !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read owner %d/%d's open home removal: %w", org, user, err)
		}

		// NOTHING MAY HOLD THE HOME, ON A RESUME TOO: a start waits while a removal is open,
		// and a key is refused under one (RecordComputeHome), so these find nothing there, and
		// are read again in case anything did.
		live, err := q.CountLiveWorkspacesOfHome(ctx, ledgerdb.CountLiveWorkspacesOfHomeParams{OrgID: org,
			UserID: user})
		if err != nil {
			return fmt.Errorf("alloc: count owner %d/%d's workspaces: %w", org, user, err)
		}

		if live > 0 {
			return fmt.Errorf("%w: the owner has %d workspace(s) that are not destroyed, which hold or may "+
				"again hold the home; destroy them first", ErrHomeRemovalRefused, live)
		}

		owed, err := q.CountOwedComputeHomesOfOwner(ctx, ledgerdb.CountOwedComputeHomesOfOwnerParams{
			OwnerOrg: org, OwnerUser: user})
		if err != nil {
			return fmt.Errorf("alloc: count owner %d/%d's owed home keys: %w", org, user, err)
		}

		if owed > 0 {
			return fmt.Errorf("%w: %d compute key(s) to the home are still owed their revocation; the control "+
				"plane revokes each once its compute is proved gone", ErrHomeRemovalRefused, owed)
		}

		if resume {
			out = homeRemovalOf(&open)

			return nil
		}

		// AN ACCESS POINT A REMOVAL DELETED IS NEVER BOUND AGAIN: the ledger's record of the owner's access
		// point outlives its removal until a start gives them a new one, and a removal bound to the one deleted
		// could only find it gone.
		if backend == config.HomesEFS && target != "" {
			removed, err := q.CountRemovedHomeRemovalsOfTarget(ctx, ledgerdb.CountRemovedHomeRemovalsOfTargetParams{
				OrgID: org, UserID: user, Target: target})
			if err != nil {
				return fmt.Errorf("alloc: read owner %d/%d's removals of access point %s: %w", org, user, target, err)
			}

			if removed > 0 {
				return fmt.Errorf("%w: %w: through access point %s", ErrHomeRemovalRefused, ErrHomeAlreadyRemoved,
					target)
			}
		}

		// NOTHING TO REMOVE IS PROVED AGAIN WHERE IT IS RECORDED: an owner the ledger gave a uid or an
		// access point since the admission looked has a home, which this removal, bound to none, would
		// say was removed.
		if backend == config.HomesEFS && target == "" {
			if err := noEFSHomeRecorded(ctx, state.ReadQueries(tx), org, user); err != nil {
				return err
			}
		}

		now := ts(a.now())
		guarded := int64(0)
		if guard.Guarded {
			guarded = 1
		}

		if err := q.InsertHomeRemoval(ctx, ledgerdb.InsertHomeRemovalParams{ID: id, OrgID: org, UserID: user,
			Backend: backend, Place: place, RequestedBy: by, RequestedAt: now, Target: target,
			Generation: guard.Generation, Guarded: guarded}); err != nil {
			return fmt.Errorf("alloc: record owner %d/%d's home removal: %w", org, user, err)
		}

		out = HomeRemoval{ID: id, Org: org, User: user, Backend: backend, Place: place, RequestedBy: by,
			RequestedAt: now, Open: true, Target: target, Phase: HomeRemovalAdmitted, Guard: guard}

		admitted := ledgerdb.HomeRemoval{ID: id, OrgID: org, UserID: user}
		if err := recordRemovalEventTx(ctx, q, &admitted, now, HomeRemovalRequested, actor,
			fmt.Sprintf("%s home at %s, bound to %q", backend, place, target)); err != nil {
			return err
		}

		// AN EFS REMOVAL OF NOTHING is done in the transaction that admits it, so no removal bound to
		// nothing is ever left open.
		if backend == config.HomesEFS && target == "" {
			n, err := q.FinishHomeRemoval(ctx, ledgerdb.FinishHomeRemovalParams{ID: id, Detail: nothingToRemove,
				FinishedAt: now})
			if err != nil || n != 1 {
				return fmt.Errorf("alloc: record owner %d/%d's home removal done: %w", org, user, err)
			}

			if err := recordRemovalEventTx(ctx, q, &admitted, now, HomeRemovalCarriedOut, actor,
				nothingToRemove); err != nil {
				return err
			}

			out.Open, out.Removed, out.Detail, out.FinishedAt = false, true, nothingToRemove, now
		}

		return nil
	})

	return out, err
}

// noEFSHomeRecorded refuses an owner the ledger gave an EFS uid or recorded an access point for.
func noEFSHomeRecorded(ctx context.Context, q state.ReadOps, org, user int64) error {
	switch _, err := q.ReadEFSHomeOwner(ctx, ledgerdb.ReadEFSHomeOwnerParams{OrgID: org, UserID: user}); {
	case err == nil:
		return fmt.Errorf("%w: owner %d/%d was given an EFS home's uid, so a removal finding no access point "+
			"to bind to is not one of nothing; run it again", ErrHomeRemovalRefused, org, user)
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("alloc: read owner %d/%d's EFS uid: %w", org, user, err)
	}

	points, err := q.CountEFSHomeAccessPointsOfOwner(ctx, ledgerdb.CountEFSHomeAccessPointsOfOwnerParams{
		OrgID: org, UserID: user})

	switch {
	case err != nil:
		return fmt.Errorf("alloc: count owner %d/%d's EFS access points: %w", org, user, err)
	case points > 0:
		return fmt.Errorf("%w: owner %d/%d has an EFS access point recorded, so a removal finding none to bind "+
			"to is not one of nothing; run it again", ErrHomeRemovalRefused, org, user)
	}

	return nil
}

// FinishHomeRemoval records removal id proved done, in billet's own words, detail. A
// removal already finished is left as it is and answered with an error.
func (a *Allocator) FinishHomeRemoval(ctx context.Context, id, by, detail string) error {
	if err := OperatorActor(by).check(); err != nil {
		return err
	}

	return a.homeRemovalWrite(ctx, id, func(q state.WriteOps) (int64, error) {
		now := ts(a.now())

		// A REMOVAL BOUND TO A TARGET IS RECORDED REMOVED BY ITS RUN ALONE (#2278), which proved that target gone:
		// a target recorded removed is never bound again.
		r, err := q.ReadHomeRemoval(ctx, id)

		switch {
		case err != nil:
			return 0, fmt.Errorf("alloc: read home removal %s: %w", id, err)
		case r.Target != "":
			return 0, fmt.Errorf("%w: removal %s is bound to %q, and only its run records it removed",
				ErrHomeRemovalRefused, id, r.Target)
		}

		n, err := q.FinishHomeRemoval(ctx, ledgerdb.FinishHomeRemovalParams{ID: id, Detail: boundRemovalDetail(detail),
			FinishedAt: now})
		if err != nil || n != 1 {
			return n, err
		}

		return n, recordFinishedTx(ctx, q, id, OperatorActor(by), now, detail)
	})
}

// AbandonHomeRemoval records open removal id given up by by, an operator: one this deployment
// can no longer carry out (its backend or its cluster changed, or its access point went
// outside it). It proves nothing, so the home may remain where the removal was begun, and the
// words say so. REFUSED WHILE A DISPATCH OF IT MAY STILL RUN (attempted_until, migration 167):
// an abandonment lets the owner's starts go on, and none may be given the home a node is
// emptying.
func (a *Allocator) AbandonHomeRemoval(ctx context.Context, id, by string) error {
	return a.abandonHomeRemoval(ctx, id, by, nil)
}

// HomeRemovalMark is an abandon's own claim of a removal: the run it claimed it as and the window it
// recorded, as the ledger holds them.
type HomeRemovalMark struct {
	Run            string
	AttemptedUntil string
}

// AbandonHomeRemovalHeld abandons open EFS removal id only while the abandon still holds it under mark,
// its own claim not yet passed (#1465): refused where a ledger restored from before its claim puts back
// another run's, or its claim passed.
func (a *Allocator) AbandonHomeRemovalHeld(ctx context.Context, id, by string, mark HomeRemovalMark) error {
	// AN ABANDON'S OWN CLAIM ALONE: a run's mark, copied, would abandon a removal while that run may still ask.
	if !strings.HasPrefix(mark.Run, AbandonRunPrefix) {
		return fmt.Errorf("%w: removal %s is abandoned only under an abandon's own claim, never run %q's",
			ErrHomeRemovalRefused, id, mark.Run)
	}

	return a.abandonHomeRemoval(ctx, id, by, &mark)
}

// AbandonRunPrefix begins the run an abandon claims a removal under: what AbandonHomeRemovalHeld takes, and
// the record check knows a claimed CephFS abandonment by (#2274).
const AbandonRunPrefix = "abandon."

func (a *Allocator) abandonHomeRemoval(ctx context.Context, id, by string, mark *HomeRemovalMark) error {
	if err := CheckHomeRemovalOperator(by); err != nil {
		return fmt.Errorf("an abandonment names the operator: %w", err)
	}

	detail := "abandoned by " + by + ", unproved: the home may remain where the removal was begun"

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := ts(a.now())

		// A WINDOW THAT DOES NOT READ AS ONE THIS LEDGER WRITES IS NO WINDOW THAT HAS PASSED.
		r, _, err := removalWindow(ctx, q, id)

		switch {
		case err != nil:
			return err
		case r.State != "removing":
			return fmt.Errorf("%w: home removal %s is not open", ErrHomeRemovalRefused, id)
		}

		var n int64

		if mark == nil {
			n, err = q.AbandonHomeRemoval(ctx, ledgerdb.AbandonHomeRemovalParams{ID: id,
				Detail: boundRemovalDetail(detail), FinishedAt: now})
		} else {
			n, err = q.AbandonHomeRemovalHeld(ctx, ledgerdb.AbandonHomeRemovalHeldParams{ID: id,
				Detail: boundRemovalDetail(detail), FinishedAt: now, Run: mark.Run,
				AttemptedUntil: mark.AttemptedUntil})
		}

		switch {
		case err != nil:
			return fmt.Errorf("alloc: write home removal %s: %w", id, err)
		case n == 1:
			return recordRemovalEventTx(ctx, q, &r, now, HomeRemovalAbandonedEvent, OperatorActor(by), detail)
		case mark != nil:
			return fmt.Errorf("%w: the abandon no longer holds removal %s (its claim passed, or the ledger was "+
				"put back to before it), so it is not abandoned; abandon it again", ErrHomeRemovalRefused, id)
		case r.Backend == config.HomesCephFS && r.Run != "":
			return fmt.Errorf("%w: removal %s was claimed by a run, so it is abandoned only by an abandon's own "+
				"claim, which waits that run out (billet workspaces homes abandon %s)", ErrHomeRemovalRefused, id, id)
		default:
			return fmt.Errorf("%w: a run of removal %s may still be emptying its home, deleting its access point "+
				"or tagging it until %s; abandon it after", ErrHomeRemovalRefused, id, r.AttemptedUntil)
		}
	})
}

// ClaimHomeRemovalRun claims open removal id, bound to target, for run, a run of its operator's command,
// its first step running until until (migration 167): refused while a step of another run may still
// run, so two runs never overlap, and for a removal finished or bound to another target.
func (a *Allocator) ClaimHomeRemovalRun(ctx context.Context, id, target, run string, until time.Time) error {
	if run == "" {
		return fmt.Errorf("%w: a run of removal %s names itself", ErrHomeRemovalRefused, id)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		// THE TIME A WINDOW IS JUDGED AT IS READ ONCE THE WRITE HOLDS THE LEDGER, never before it waited, and
		// compared on the wall clock, which the ledger's windows are written in, never a monotonic reading.
		now := a.now().Round(0)
		if !until.Round(0).After(now) {
			return fmt.Errorf("%w: a run of removal %s asks a window already passed", ErrHomeRemovalRefused, id)
		}

		// A ROW THAT DOES NOT READ AS ONE THIS LEDGER WRITES is could-not-tell, never one whose window
		// has passed.
		if _, _, err := removalWindow(ctx, q, id); err != nil {
			return err
		}

		n, err := q.ClaimHomeRemovalRun(ctx, ledgerdb.ClaimHomeRemovalRunParams{ID: id, Target: target, Run: run,
			AttemptedUntil: ts(until), Now: ts(now)})
		if err != nil {
			return fmt.Errorf("alloc: claim a run of home removal %s: %w", id, err)
		}

		if n == 1 {
			return nil
		}

		r, err := q.ReadHomeRemoval(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: home removal %s is not recorded", ErrHomeRemovalRefused, id)
		case err != nil:
			return fmt.Errorf("alloc: read home removal %s: %w", id, err)
		case r.State != "removing":
			return fmt.Errorf("%w: home removal %s is not open", ErrHomeRemovalRefused, id)
		case r.Target != target:
			return fmt.Errorf("%w: home removal %s is bound to %q, not %q", ErrHomeRemovalRefused, id, r.Target, target)
		default:
			return fmt.Errorf("%w: another run of removal %s may still be running until %s; run this again after",
				ErrHomeRemovalRefused, id, r.AttemptedUntil)
		}
	})
}

// AttemptHomeRemoval records that run is about to dispatch a step of open removal id, at phase and
// bound to target, to a node that may run until until (migration 167): refused, and nothing sent, when
// it moved meanwhile (abandoned, finished, at another phase), or run no longer holds it with its window
// not yet passed.
func (a *Allocator) AttemptHomeRemoval(ctx context.Context, id, phase, target, run string, until time.Time) error {
	if !knownRemovalPhase(phase) {
		return fmt.Errorf("%w: removal %s's phase %q is none this ledger writes", ErrHomeRemovalRefused, id, phase)
	}

	if err := refuseAbandonStep(id, run); err != nil {
		return err
	}

	return a.homeRemovalStep(ctx, id, until, func(q state.WriteOps, now string) (int64, error) {
		return q.AttemptHomeRemoval(ctx, ledgerdb.AttemptHomeRemovalParams{ID: id, Phase: phase, Target: target,
			Run: run, AttemptedUntil: ts(until), Now: now})
	})
}

// ClaimHomeRemovalDeleting records that run is about to delete emptied removal id's target, and no
// other, the delete running until until, which an abandonment waits out (migration 167). Refused when
// it moved meanwhile, or run no longer holds it with its window not yet passed.
func (a *Allocator) ClaimHomeRemovalDeleting(ctx context.Context, id, target, run string, until time.Time) error {
	if err := refuseAbandonStep(id, run); err != nil {
		return err
	}

	return a.homeRemovalStep(ctx, id, until, func(q state.WriteOps, now string) (int64, error) {
		return q.ClaimHomeRemovalDeleting(ctx, ledgerdb.ClaimHomeRemovalDeletingParams{ID: id, Target: target,
			Run: run, AttemptedUntil: ts(until), Now: now})
	})
}

// ClaimCephFSHomeRemovalDeleting records that run is about to ask the cluster to remove open CephFS removal
// id's subvolume, its window extended to until (#2274): only while run holds it, admitted or already deleting,
// and its window not yet passed, so a run that lost its claim, or waited past it, asks nothing.
func (a *Allocator) ClaimCephFSHomeRemovalDeleting(ctx context.Context, id, target, run string, until time.Time,
) error {
	if err := refuseAbandonStep(id, run); err != nil {
		return err
	}

	return a.homeRemovalStep(ctx, id, until, func(q state.WriteOps, now string) (int64, error) {
		return q.ClaimCephFSHomeRemovalDeleting(ctx, ledgerdb.ClaimCephFSHomeRemovalDeletingParams{ID: id,
			Target: target, Run: run, AttemptedUntil: ts(until), Now: now})
	})
}

// refuseAbandonStep refuses a step of removal id under an abandon's claim: it holds a removal to give it up,
// never to carry it out, whatever backend's step is asked.
func refuseAbandonStep(id, run string) error {
	if strings.HasPrefix(run, AbandonRunPrefix) {
		return fmt.Errorf("%w: an abandon's claim of removal %s takes no step of it", ErrHomeRemovalRefused, id)
	}

	return nil
}

// homeRemovalStep is a run's step: its time read once the write holds the ledger, so a run that waited
// for it past its window extends nothing, and a window already passed refused.
func (a *Allocator) homeRemovalStep(ctx context.Context, id string, until time.Time,
	write func(q state.WriteOps, now string) (int64, error),
) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		now := a.now().Round(0)
		if !until.Round(0).After(now) {
			return fmt.Errorf("%w: a step of removal %s asks a window already passed", ErrHomeRemovalRefused, id)
		}

		q := state.WriteQueries(tx)

		// THE WINDOW THE STEP EXTENDS IS ONE THIS LEDGER WROTE AND NOT YET PASSED, read by its time.
		switch _, held, err := removalWindow(ctx, q, id); {
		case err != nil:
			return err
		case !held.After(now):
			return fmt.Errorf("%w: home removal %s's window passed, so this run takes no step", ErrHomeRemovalRefused,
				id)
		}

		n, err := write(q, ts(now))
		if err != nil {
			return fmt.Errorf("alloc: write home removal %s: %w", id, err)
		}

		if n != 1 {
			return fmt.Errorf("%w: home removal %s moved, or this run no longer holds it", ErrHomeRemovalRefused, id)
		}

		return nil
	})
}

// MarkHomeRemovalEmptied records that a node read open removal id's home back holding nothing,
// through target, in run (migration 167), saying so in detail: only its target's delete and proof
// remain. Refused when it moved meanwhile, or run no longer holds it.
func (a *Allocator) MarkHomeRemovalEmptied(ctx context.Context, id, target, run, detail string) error {
	// AN ABANDON'S CLAIM EMPTIED NOTHING: it holds a removal to give it up.
	if err := refuseAbandonStep(id, run); err != nil {
		return err
	}

	return a.homeRemovalRunWrite(ctx, id, func(q state.WriteOps) (int64, error) {
		// A RECORD THIS LEDGER NEVER WROTE IS WRITTEN NOTHING.
		if _, _, err := removalWindow(ctx, q, id); err != nil {
			return 0, err
		}

		return q.MarkHomeRemovalEmptied(ctx, ledgerdb.MarkHomeRemovalEmptiedParams{ID: id, Target: target,
			Run: run, Detail: boundRemovalDetail(detail)})
	})
}

// NoteHomeRemovalOfRun records what run said of open removal id, only while run holds it, so a run
// that lost its claim never writes over the one that holds it.
func (a *Allocator) NoteHomeRemovalOfRun(ctx context.Context, id, run, detail string) error {
	return a.homeRemovalRunWrite(ctx, id, func(q state.WriteOps) (int64, error) {
		// A RECORD THIS LEDGER NEVER WROTE IS WRITTEN NOTHING, as a finish of it is not.
		if _, _, err := removalWindow(ctx, q, id); err != nil {
			return 0, err
		}

		return q.NoteHomeRemovalOfRun(ctx, ledgerdb.NoteHomeRemovalOfRunParams{ID: id, Run: run,
			Detail: boundRemovalDetail(detail)})
	})
}

// FinishHomeRemovalOfRun records open removal id proved done by run, only while run holds it, its record
// one this ledger wrote, at deleting, through target.
func (a *Allocator) FinishHomeRemovalOfRun(ctx context.Context, id, target, run, by, detail string) error {
	if err := OperatorActor(by).check(); err != nil {
		return err
	}

	// AN ABANDON'S CLAIM FINISHES NOTHING AS REMOVED: it gives a removal up, proving nothing gone.
	if strings.HasPrefix(run, AbandonRunPrefix) {
		return fmt.Errorf("%w: an abandon's claim of removal %s records it removed never", ErrHomeRemovalRefused, id)
	}

	return a.homeRemovalRunWrite(ctx, id, func(q state.WriteOps) (int64, error) {
		if _, _, err := removalWindow(ctx, q, id); err != nil {
			return 0, err
		}

		now := ts(a.now())

		n, err := q.FinishHomeRemovalOfRun(ctx, ledgerdb.FinishHomeRemovalOfRunParams{ID: id, Run: run,
			Target: target, Detail: boundRemovalDetail(detail), FinishedAt: now})
		if err != nil || n != 1 {
			return n, err
		}

		return n, recordFinishedTx(ctx, q, id, OperatorActor(by), now, detail)
	})
}

// homeRemovalRunWrite is a write of a run's that moves one row, or refuses: the removal moved, or the
// run no longer holds it.
func (a *Allocator) homeRemovalRunWrite(ctx context.Context, id string, write func(state.WriteOps) (int64, error),
) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := write(state.WriteQueries(tx))
		if err != nil {
			return fmt.Errorf("alloc: write home removal %s: %w", id, err)
		}

		if n != 1 {
			return fmt.Errorf("%w: home removal %s moved, or this run no longer holds it", ErrHomeRemovalRefused, id)
		}

		return nil
	})
}

// NoteHomeRemoval records what an open removal's last attempt could not tell, leaving it
// open for the next run.
func (a *Allocator) NoteHomeRemoval(ctx context.Context, id, detail string) error {
	return a.homeRemovalWrite(ctx, id, func(q state.WriteOps) (int64, error) {
		return q.NoteHomeRemoval(ctx, ledgerdb.NoteHomeRemovalParams{ID: id, Detail: boundRemovalDetail(detail)})
	})
}

func (a *Allocator) homeRemovalWrite(ctx context.Context, id string, write func(state.WriteOps) (int64, error),
) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		// A RECORD THIS LEDGER NEVER WROTE IS WRITTEN NOTHING, by these writers as by a run's.
		if _, _, err := removalWindow(ctx, q, id); err != nil {
			return err
		}

		n, err := write(q)
		if err != nil {
			return fmt.Errorf("alloc: write home removal %s: %w", id, err)
		}

		if n != 1 {
			return fmt.Errorf("alloc: home removal %s is not open", id)
		}

		return nil
	})
}

// OpenHomeRemoval is an owner's removal not yet proved done, and false for none: what a
// start that would give the owner a home reads, and waits on while it is open.
func (a *Allocator) OpenHomeRemoval(ctx context.Context, org, user int64) (HomeRemoval, bool, error) {
	var (
		out   HomeRemoval
		found bool
	)

	err := a.db.View(ctx, func(tx querier) error {
		r, err := state.ReadQueries(tx).ReadOpenHomeRemoval(ctx, ledgerdb.ReadOpenHomeRemovalParams{OrgID: org,
			UserID: user})

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read owner %d/%d's open home removal: %w", org, user, err)
		}

		out, found = homeRemovalOf(&r), true

		return nil
	})

	return out, found, err
}

// HomeRemovals is an owner's removals, newest first, at most limit.
func (a *Allocator) HomeRemovals(ctx context.Context, org, user int64, limit int) ([]HomeRemoval, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}

	var out []HomeRemoval

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListHomeRemovalsOfOwner(ctx, ledgerdb.ListHomeRemovalsOfOwnerParams{
			OrgID: org, UserID: user, RowLimit: int64(limit)})
		if err != nil {
			return fmt.Errorf("alloc: list owner %d/%d's home removals: %w", org, user, err)
		}

		for i := range rows {
			out = append(out, homeRemovalOf(&rows[i]))
		}

		return nil
	})

	return out, err
}

// boundRemovalDetail holds detail to what the record keeps, cut at a rune boundary.
func boundRemovalDetail(detail string) string {
	// A CLUSTER'S WORDS MAY CARRY BYTES NO TEXT COLUMN TAKES.
	detail = strings.ToValidUTF8(detail, "\uFFFD")
	if len(detail) <= maxHomeRemovalDetail {
		return detail
	}

	cut := maxHomeRemovalDetail
	for cut > 0 && (detail[cut]&0xC0) == 0x80 {
		cut--
	}

	return detail[:cut]
}

func newHomeRemovalID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("alloc: generate home removal id: %w", err)
	}

	return hex.EncodeToString(buf), nil
}
