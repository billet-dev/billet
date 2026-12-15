package workspace

import "github.com/billet-dev/billet/internal/config"

// GoldenRequestState is where a request for a repository's first golden is (#1588). A closed
// set.
type GoldenRequestState string

const (
	// GoldenRequestRequested is a request recorded and not yet decided.
	GoldenRequestRequested GoldenRequestState = "requested"
	// GoldenRequestBuilding is a request approved, its golden recorded with the approval.
	GoldenRequestBuilding GoldenRequestState = "building"
	// GoldenRequestBuilt is a request whose golden was published.
	GoldenRequestBuilt GoldenRequestState = "built"
	// GoldenRequestFailed is a request whose golden failed, or ended before it published.
	GoldenRequestFailed GoldenRequestState = "failed"
	// GoldenRequestRefused is a request an operator refused, or whose pre-approved build was
	// not admitted.
	GoldenRequestRefused GoldenRequestState = "refused"
	// GoldenRequestCancelled is a request its requester withdrew.
	GoldenRequestCancelled GoldenRequestState = "cancelled"
)

// GoldenRequestStates is every state a request for a first golden may be in.
func GoldenRequestStates() []GoldenRequestState {
	return []GoldenRequestState{GoldenRequestRequested, GoldenRequestBuilding, GoldenRequestBuilt, GoldenRequestFailed,
		GoldenRequestRefused, GoldenRequestCancelled}
}

// Open says the request is still to be decided or built: one a repository at most.
func (s GoldenRequestState) Open() bool {
	return s == GoldenRequestRequested || s == GoldenRequestBuilding
}

// MaxGoldenRequestNote bounds a request's note, the requester's own words.
const MaxGoldenRequestNote = 512

// GoldenRequest is a person's request for a repository's first golden, as the ledger records it
// (migration 133).
type GoldenRequest struct {
	ID string
	// RepositoryID and Scope are the repository by GitHub's id and its name when it was asked;
	// OrganisationID is its owner's id.
	RepositoryID   int64
	Scope          string
	OrganisationID int64
	// RequestedByID and RequestedBy are the requester by GitHub's id and the login GitHub gave
	// for it then; Note is their own words, never read by billet and always printed quoted.
	RequestedByID int64
	RequestedBy   string
	Note          string
	State         GoldenRequestState
	RequestedAt   string
	// Image, VCPU, Memory and Network are what it was approved to build with, and GoldenID the
	// golden its approval recorded.
	Image    string
	VCPU     int
	Memory   config.ByteSize
	Network  string
	GoldenID string
	// DecidedBy, DecidedAt and Detail are who decided it, when, and why it ended as it did.
	DecidedBy, DecidedAt, Detail string
}
