package workspace

// RebuildReason is why a repository's golden is owed a rebuild (#1588). A closed set.
type RebuildReason string

const (
	// RebuildChanged is a change on the default branch to the declaration or a path its
	// rebuild names, as GitHub's comparison listed it.
	RebuildChanged RebuildReason = "changed"
	// RebuildTruncated is a comparison that could not list every changed file (GitHub's cap,
	// billet's bound, or a history that went back or diverged), which may hold one.
	RebuildTruncated RebuildReason = "truncated"
	// RebuildCadence is the newest golden, or the last rebuild's start, older than the
	// rebuild's cadence.
	RebuildCadence RebuildReason = "cadence"
)

// Valid says the reason is one billet writes.
func (r RebuildReason) Valid() bool {
	switch r {
	case RebuildChanged, RebuildTruncated, RebuildCadence:
		return true
	}

	return false
}

// RebuildOutcome is what became of a repository's last rebuild. A closed set.
type RebuildOutcome string

const (
	// RebuildPublished is a rebuild whose golden was published; the golden it replaced, its
	// repository's newest when it was asked, is retired with it.
	RebuildPublished RebuildOutcome = "published"
	// RebuildSuperseded is a rebuild whose golden was published after another golden of its
	// repository, an operator's say, that was published since it was asked: it is retired
	// itself, and the newer one stays the newest.
	RebuildSuperseded RebuildOutcome = "superseded"
	// RebuildFailed is a rebuild whose golden failed, or was ended before it published: its
	// repository's newest golden stays its newest.
	RebuildFailed RebuildOutcome = "failed"
	// RebuildRefused is a rebuild never asked: its declaration no longer opted in, or what it
	// would be built with is no longer admitted.
	RebuildRefused RebuildOutcome = "refused"
)

// GoldenRebuild is one repository's rebuilds as the ledger records them (migration 132).
type GoldenRebuild struct {
	// RepositoryID is GitHub's id for the repository, and Scope its name when it was last
	// watched.
	RepositoryID int64
	Scope        string
	// Head is the default branch's commit the last poll read, HeadETag GitHub's tag for that
	// answer, and HeadSeenAt when it was read; PollDetail is why the last poll could not tell,
	// empty when it could.
	Head, HeadETag, HeadSeenAt, PollDetail string
	// QueuedCommit is the head a rebuild is owed at, for QueuedReason, since QueuedAt; empty
	// when none is owed.
	QueuedCommit string
	QueuedReason RebuildReason
	QueuedAt     string
	// QueuedAgainst is the golden that was the repository's newest when the rebuild was owed;
	// one owed against a golden no longer the newest is dropped and decided again.
	QueuedAgainst string
	// BuildingGolden is the golden its rebuild is building, empty for none, and Replaces the
	// golden that was the repository's newest when it was asked; StartedAt is when the last
	// rebuild was asked.
	BuildingGolden, Replaces, StartedAt string
	// LastGolden, LastOutcome, LastDetail and LastAt are what became of the last rebuild;
	// FailedHead is the head whose rebuild failed or was refused.
	LastGolden  string
	LastOutcome RebuildOutcome
	LastDetail  string
	LastAt      string
	FailedHead  string
}
