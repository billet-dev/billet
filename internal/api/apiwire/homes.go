package apiwire

// HomeRemovalState is where a person's request to remove their home stands (#1465).
type HomeRemovalState string

// The states a removal is read in.
const (
	// HomeRemovalOpen is a removal admitted and not yet carried out: the person's workspace creates in
	// its organisation are refused until an operator carries it out or declines it.
	HomeRemovalOpen HomeRemovalState = "open"
	// HomeRemovalRemoved is a removal an operator carried out, the home proved gone.
	HomeRemovalRemoved HomeRemovalState = "removed"
	// HomeRemovalAbandoned is a removal an operator declined or gave up: the home may remain.
	HomeRemovalAbandoned HomeRemovalState = "abandoned"
)

// HomeRemovalRequestBody asks that the caller's own home in one organisation be removed (#1465).
type HomeRemovalRequestBody struct {
	// Confirm is the organisation's id, as the path names it, so a request made by mistake, or sent to
	// another organisation's path, opens nothing. A request asked again while its removal is open is
	// answered that removal; once it is carried out or declined, asking again asks anew.
	Confirm string `json:"confirm"`
}

// HomeRemoval is the caller's own removal of their home in one organisation, as they read it.
type HomeRemoval struct {
	ID string `json:"id"`
	// Organisation is the organisation's GitHub id, the home's.
	Organisation int64            `json:"organisation"`
	State        HomeRemovalState `json:"state"`
	RequestedAt  string           `json:"requested_at"`
	// AskedByOwner says the person asked for it themselves; otherwise an operator did.
	AskedByOwner bool   `json:"asked_by_owner"`
	FinishedAt   string `json:"finished_at,omitempty"`
	// Message is billet's own words for where it stands and what follows.
	Message string `json:"message"`
}

// HomeRemovalResponse is the caller's removal of their home in one organisation; Removal is absent
// where there is none.
type HomeRemovalResponse struct {
	Removal *HomeRemoval `json:"removal,omitempty"`
}
