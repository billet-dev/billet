-- migration 168: home_removal_events
--
-- THE TRAIL OF A PERSON'S HOME REMOVED (#1465). Removing a home destroys someone's data for good, so
-- every move of a removal is kept in an append-only trail of its own, as sealing, workspace secrets,
-- workspace shares and applications keep theirs, rather than in fields of the removal's row, whose
-- detail changes as it goes. Each event is written in the transaction of the move it records:
--
--   - requested: a removal admitted, by its owner (by GitHub's ids, through the API) or by an
--     operator (by the name they gave `billet workspaces homes remove`);
--   - carried_out: a removal recorded done, by the operator whose command carried it out;
--   - abandoned: a removal an operator gave up.
--
-- actor_kind says which, its shape held by a CHECK: owner with actor_id the person's GitHub user id, the
-- home's own user_id, and no name, or operator with an actor_id of 0 and actor the operator's name. seq
-- orders the trail: one past the greatest, taken under the ledger's one writer, so events written in one
-- instant keep the order of their moves. org_id and user_id are the owner's GitHub ids, the
-- home's. detail is billet's own words for the move. Its rows carry no credential and are kept as
-- long as the ledger is; `billet workspaces homes removals --history` reads them.
--
-- NO FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE home_removal_events (
    id TEXT PRIMARY KEY NOT NULL,
    seq INTEGER NOT NULL UNIQUE CHECK (seq > 0),
    at TEXT NOT NULL,
    removal_id TEXT NOT NULL CHECK (length(removal_id) > 0),
    org_id INTEGER NOT NULL CHECK (org_id > 0),
    user_id INTEGER NOT NULL CHECK (user_id > 0),
    kind TEXT NOT NULL CHECK (kind IN ('requested', 'carried_out', 'abandoned')),
    actor_kind TEXT NOT NULL CHECK (actor_kind IN ('owner', 'operator')),
    actor_id INTEGER NOT NULL CHECK (actor_id >= 0),
    actor TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    CHECK ((actor_kind = 'owner' AND actor_id = user_id AND actor = '')
        OR (actor_kind = 'operator' AND actor_id = 0 AND length(trim(actor)) > 0))
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX home_removal_events_owner_idx ON home_removal_events(org_id, user_id, seq)
-- +billet:end

